package modelupgrade

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	docker "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/module/inference/domain/entity"
)

type retentionDocker struct {
	*coordinatorDocker
	attempts []string
	fail     bool
}

func (d *retentionDocker) RemoveStoppedPredecessor(_ context.Context, id, image string, stopped int64) error {
	d.attempts = append(d.attempts, id)
	if d.fail {
		return errors.New("Docker busy")
	}
	return nil
}

func TestOnlyNewlyStoppedPredecessorsAreRecorded(t *testing.T) {
	for _, scenario := range []string{"stopped by upgrade", "already stopped", "still running", "record failed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			db, mock := newPropagationTestDatabase(t)
			f.coordinator.config.Retention = &PredecessorRetention{Age: 24 * time.Hour, DB: db.database}
			inspections := 0
			f.docker.inspectOld = func() (docker.GetContainerInfoResult, error) {
				inspections++
				info := f.docker.activeInfo
				if scenario == "already stopped" || (inspections > 1 && scenario != "still running") {
					info.Lifecycle = docker.LifecycleStopped
					info.FinishedAt = time.Unix(100, 10)
				}
				return info, nil
			}
			if scenario == "stopped by upgrade" || scenario == "record failed" {
				insert := mock.ExpectExec("INSERT INTO model_deployment_predecessors").
					WithArgs("tenant-1", "registration-1", testActiveContainerID, "sha256:old", time.Unix(100, 10).UnixNano(), testCandidateID, testImageID)
				if scenario == "record failed" {
					insert.WillReturnError(errors.New("database unavailable"))
				} else {
					insert.WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			result, err := f.upgrade(t)
			want := map[string]string{"record failed": "retention_record_failed", "still running": "retention_unverified"}[scenario]
			if err != nil || result.CleanupWarning != want || result.Active.ContainerID != testCandidateID {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRetentionRequiresExpiredVerifiedUnreferencedPredecessors(t *testing.T) {
	for _, scenario := range []string{"disabled", "latest only", "expired", "young", "other model", "active", "restarted",
		"wrong image", "referenced", "job", "deployment", "retry", "missing rollback", "wrong successor"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			db, mock := newPropagationTestDatabase(t)
			engine := &retentionDocker{coordinatorDocker: f.docker}
			engine.fail = scenario == "retry"
			models := f.coordinator.models.(*coordinatorModels)
			active := &models.registrations[0]
			active.Deployment = &entity.InferenceModelDeployment{ContainerID: testCandidateID, LocalImageID: testImageID}
			clock := time.Unix(1900000000, 0)
			old := strings.Repeat("d", 64)
			rollback := testActiveContainerID
			age := 60 * 24 * time.Hour
			stopped := clock.Add(-age)
			recent := clock.Add(-40 * 24 * time.Hour)
			if scenario == "young" {
				recent = clock.Add(-time.Minute)
			}
			engine.infos[rollback] = docker.GetContainerInfoResult{ID: rollback, ImageID: "rollback", Lifecycle: docker.LifecycleStopped, FinishedAt: recent}
			info := docker.GetContainerInfoResult{ID: old, Name: "/old", ImageID: "old", Lifecycle: docker.LifecycleStopped, FinishedAt: stopped}
			owner, successor := active.ID, active.ContainerID
			recorded := stopped
			switch scenario {
			case "young":
				recorded = clock.Add(-time.Hour)
			case "other model":
				owner = "unrelated"
			case "active":
				info.Lifecycle = docker.LifecycleRunning
			case "restarted":
				info.FinishedAt = stopped.Add(time.Hour)
			case "wrong image":
				info.ImageID = "unexpected"
			case "referenced":
				models.registrations = append(models.registrations, entity.InferenceModel{TenantID: "other", ContainerID: old[:12]})
			case "missing rollback":
				delete(engine.infos, rollback)
				engine.activeInfo = docker.GetContainerInfoResult{}
			case "wrong successor":
				successor = strings.Repeat("f", 64)
			}
			engine.infos[old] = info
			retention := &PredecessorRetention{
				DB: db.database, Docker: engine, Models: models, Age: 30 * 24 * time.Hour,
				Busy: func(context.Context) (bool, error) { return scenario == "deployment", nil },
			}
			if scenario == "disabled" {
				retention.Age = 0
			}
			expect := func() {
				rows := sqlmock.NewRows([]string{"tenant_id", "registration_id", "container_id", "image_id", "stopped_ns", "successor_id", "successor_image", "recorded_at"})
				if scenario != "latest only" {
					rows.AddRow(active.TenantID, owner, old, "old", stopped.UnixNano(), rollback, "rollback", recorded)
				}
				rows.AddRow(active.TenantID, active.ID, rollback, "rollback", recent.UnixNano(), successor, testImageID, recent)
				mock.ExpectQuery("SELECT tenant_id, registration_id").WillReturnRows(rows)
				if scenario == "expired" || scenario == "job" || scenario == "retry" {
					mock.ExpectQuery("SELECT EXISTS").WithArgs(old, "old").WillReturnRows(sqlmock.NewRows([]string{"used"}).AddRow(scenario == "job"))
				}
				if scenario == "expired" || (scenario == "retry" && !engine.fail) {
					mock.ExpectExec("DELETE FROM model_deployment_predecessors").WithArgs(old, stopped.UnixNano()).WillReturnResult(sqlmock.NewResult(0, 1))
				}
			}
			if scenario != "disabled" && scenario != "deployment" {
				expect()
			}
			err := retention.sweep(context.Background(), clock)
			if scenario == "retry" {
				if err == nil || len(engine.attempts) != 1 {
					t.Fatalf("expected a retryable failure: %v", err)
				}
				engine.fail = false
				expect()
				err = retention.sweep(context.Background(), clock)
			}
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]int{"expired": 1, "retry": 2}[scenario]
			if len(engine.attempts) != want || len(engine.removed) != 0 {
				t.Fatalf("unexpected removal attempts: %v forced=%v", engine.attempts, engine.removed)
			}
			for _, id := range engine.attempts {
				if id != old {
					t.Fatalf("wrong removal target %s", id)
				}
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

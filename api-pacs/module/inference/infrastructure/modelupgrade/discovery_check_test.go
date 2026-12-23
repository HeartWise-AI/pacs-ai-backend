package modelupgrade

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

func linkedJobsPlan(statuses ...entity.InferenceIngestionJobStatus) *IngestionJobPropagationPlan {
	plan := &IngestionJobPropagationPlan{
		TenantID: "tenant-1", RegistrationID: "registration-1",
		Target: entity.InferenceModelDeployment{ContainerID: testCandidateID},
	}
	for _, status := range statuses {
		plan.Jobs = append(plan.Jobs, ingestionJobPropagationSnapshot{ID: "job", TenantID: "tenant-1", Status: status})
	}
	return plan
}

// Study-service answers 409 to every refresh when managed discovery is off.
func TestStoppedJobsDoNotRequireStudyService(t *testing.T) {
	f := newCoordinatorFixture(t)
	jobs := &coordinatorIngestionJobs{events: f.events, plan: linkedJobsPlan(
		entity.InferenceIngestionJobStatusStopped, entity.InferenceIngestionJobStatusStopped,
	)}
	f.coordinator.ingestionJobs = jobs
	refused := func() error {
		t.Error("study-service was asked although no job resumes")
		return errors.New(apiError.InferenceUpgradeUnavailable)
	}
	f.coordinator.config.CheckDiscovery = func(context.Context) error { return refused() }
	f.coordinator.config.ConfirmDeployment = func(context.Context, entity.ActiveDeployment) error { return refused() }

	result, err := f.upgrade(t)
	if err != nil || result.UpdatedIngestionJobs != 2 || jobs.activatedPlan != jobs.plan {
		t.Fatalf("result=%+v err=%v events=%v", result, err, *f.events)
	}
}

func TestRunningJobsWithoutDiscoveryFailBeforeTheModelIsTouched(t *testing.T) {
	for _, tc := range []struct {
		name        string
		answers     []error // one per check
		startedLate bool
		paused      bool
	}{
		{name: "before the pause", answers: []error{errors.New(apiError.InferenceUpgradeUnavailable)}},
		{name: "lost during the pause", answers: []error{nil, errors.New(apiError.InferenceUpgradeUnavailable)}, paused: true},
		{name: "job started late", answers: []error{errors.New(apiError.InferenceUpgradeUnavailable)}, startedLate: true, paused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			jobs := &coordinatorIngestionJobs{events: f.events, startedLate: tc.startedLate, plan: linkedJobsPlan(
				entity.InferenceIngestionJobStatusStopped, entity.InferenceIngestionJobStatusRunning,
			)}
			f.coordinator.ingestionJobs = jobs
			f.coordinator.config.DrainTimeout = time.Nanosecond // used up by the drain
			asked := 0
			f.coordinator.config.CheckDiscovery = func(ctx context.Context) error {
				if deadline, ok := ctx.Deadline(); !ok || ctx.Err() != nil ||
					time.Until(deadline) < 20*time.Second || time.Until(deadline) > 30*time.Second {
					t.Error("the check needs its own 30 s deadline")
				}
				asked++
				return tc.answers[asked-1]
			}

			_, err := f.upgrade(t)
			failure := assertUpgradeStage(t, err, UpgradeStageDrain)
			if !errors.Is(err, tc.answers[len(tc.answers)-1]) || asked != len(tc.answers) ||
				!failure.RollbackAttempted || failure.RollbackErr != nil {
				t.Fatalf("asked=%d err=%v events=%v", asked, err, *f.events)
			}
			for _, event := range *f.events {
				if strings.HasPrefix(event, "manager.") || strings.HasPrefix(event, "registration.") {
					t.Fatalf("the live model was touched: %v", *f.events)
				}
			}
			if tc.paused {
				assertEventsEndWith(t, *f.events, "ingestion.prepare", "docker.remove:"+testCandidateID, "ingestion.restore")
			} else {
				assertEventsEndWith(t, *f.events, "ingestion.running", "docker.remove:"+testCandidateID)
			}
		})
	}
}

func TestUnreadableJobsFailBeforeThePause(t *testing.T) {
	f := newCoordinatorFixture(t)
	unreadable := errors.New(apiError.DatabaseError)
	f.coordinator.ingestionJobs = &coordinatorIngestionJobs{events: f.events, runningErr: unreadable}
	f.coordinator.config.CheckDiscovery = func(context.Context) error { return nil }
	_, err := f.upgrade(t)
	if failure := assertUpgradeStage(t, err, UpgradeStageDrain); !errors.Is(err, unreadable) || failure.RollbackErr != nil {
		t.Fatalf("err=%v", err)
	}
	assertEventAbsent(t, *f.events, "ingestion.prepare")
}

func TestFailedRollbackStepIsLogged(t *testing.T) {
	f := newCoordinatorFixture(t)
	f.coordinator.ingestionJobs = &coordinatorIngestionJobs{events: f.events, activateErr: errors.New("conflict")}
	f.registrations.restoreErr = errors.New("registration refused")
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	_, err := f.upgrade(t)
	if failure := assertUpgradeStage(t, err, UpgradeStageActivate); !errors.Is(failure.RollbackErr, f.registrations.restoreErr) {
		t.Fatalf("err=%v", err)
	}
	if !strings.Contains(logged.String(), "event=rollback_step_failed") ||
		!strings.Contains(logged.String(), "step=restore_registration err=registration refused") {
		t.Fatalf("log = %q", logged.String())
	}
}

func TestHasRunningJobsQuery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous *entity.InferenceModelDeployment
		args     []string // container, artifact, artifact
		rows     []string
		err      error
	}{
		{name: "running", previous: &entity.InferenceModelDeployment{ContainerID: " old ", ArtifactModelID: "artifact"}, args: []string{"old", "artifact", "artifact"}, rows: []string{"job"}},
		{name: "none, no artifact", previous: &entity.InferenceModelDeployment{ContainerID: "old"}, args: []string{"old", "", ""}},
		{name: "no previous deployment", args: []string{"", "", ""}},
		{name: "database error", args: []string{"", "", ""}, err: errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, mock := newPropagationTestDatabase(t)
			propagator, err := NewIngestionJobPropagator(database, IngestionJobPropagatorConfig{})
			if err != nil {
				t.Fatal(err)
			}
			rows := sqlmock.NewRows([]string{"id"})
			for _, id := range tc.rows {
				rows.AddRow(id)
			}
			mock.ExpectBegin()
			query := mock.ExpectQuery(`SELECT id FROM ingestion_jobs(.|\n)*COALESCE\(paused_from_status, status\)`).
				WithArgs("tenant-1", "registration-1", tc.args[0], tc.args[1], tc.args[2], "RUNNING")
			if tc.err != nil {
				query.WillReturnError(tc.err)
			} else {
				query.WillReturnRows(rows)
			}
			mock.ExpectRollback()
			request := propagationRequest()
			request.Previous = tc.previous
			running, err := propagator.HasRunningJobs(context.Background(), request)
			if running != (len(tc.rows) > 0) || (err != nil) != (tc.err != nil) {
				t.Fatalf("running=%v err=%v", running, err)
			}
			if err = mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRecoveryOfStoppedJobsDoesNotRequireStudyService(t *testing.T) {
	for _, switched := range []bool{true, false} {
		for _, configured := range []bool{true, false} {
			f := newCoordinatorFixture(t)
			op, plan := recoveryFixture()
			plan.RequireRefresh = true
			for i := range plan.Jobs {
				plan.Jobs[i].Status = entity.InferenceIngestionJobStatusStopped
			}
			jobs := &coordinatorIngestionJobs{events: f.events, plan: &plan}
			f.coordinator.ingestionJobs = jobs
			active := op.Source
			if switched {
				active = plan.Target
			}
			model := &f.coordinator.models.(*coordinatorModels).model
			model.ContainerID, model.DockerImage, model.Deployment = active.ContainerID, active.ImageReference, &active
			if configured {
				f.coordinator.config.ConfirmDeployment = func(context.Context, entity.ActiveDeployment) error {
					return errors.New(apiError.InferenceUpgradeUnavailable)
				}
			}
			n, err := f.coordinator.RecoverIngestion(context.Background(), op)
			if err != nil || n != 2 || (jobs.activatedPlan != nil) != switched || (jobs.restoredPlan != nil) == switched {
				t.Fatalf("switched=%v configured=%v jobs=%d err=%v", switched, configured, n, err)
			}
			// A running job still needs the integration it was paused under.
			plan.Jobs[0].Status = entity.InferenceIngestionJobStatusRunning
			if _, err = f.coordinator.RecoverIngestion(context.Background(), op); err == nil {
				t.Fatal("a running job was resumed without confirmation")
			}
		}
	}
}

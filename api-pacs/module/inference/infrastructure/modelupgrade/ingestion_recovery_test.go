package modelupgrade

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"

	"api-pacs/module/inference/domain/entity"
)

type savedIngestionPause struct{}

func (savedIngestionPause) Match(value driver.Value) bool {
	raw, ok := value.(string)
	var plan IngestionJobPropagationPlan
	if !ok || json.Unmarshal([]byte(raw), &plan) != nil || plan.OperationID != "op" ||
		plan.TenantID != "tenant-1" || plan.RegistrationID != "registration-1" ||
		plan.Target.ContainerID != "new-container" || len(plan.Jobs) != 2 {
		return false
	}
	running, stopped := plan.Jobs[0], plan.Jobs[1]
	return running.ID == "job-running" && running.ContainerID == "old-container" &&
		running.ModelVersion == "1.0.0" && running.ModelID == "registration-1" &&
		running.Status == entity.InferenceIngestionJobStatusRunning &&
		stopped.ID == "job-stopped" && stopped.ModelID == "artifact-model" &&
		stopped.Status == entity.InferenceIngestionJobStatusStopped
}

func recoveryFixture() (entity.InferenceModelDeploymentOperation, IngestionJobPropagationPlan) {
	op := entity.InferenceModelDeploymentOperation{
		ID: "op", TenantID: "tenant-1", ModelID: "registration-1", Stage: UpgradeStageActivate,
		Source: entity.InferenceModelDeployment{
			ContainerID: testActiveContainerID, LocalImageID: "sha256:old", ImageReference: testOldImageReference,
			ModelName: "Dummy", ModelVersion: "1.0.0", ArtifactModelID: "artifact",
		},
	}
	plan := IngestionJobPropagationPlan{
		OperationID: op.ID, TenantID: op.TenantID, RegistrationID: op.ModelID,
		Target: entity.InferenceModelDeployment{
			ContainerID: testCandidateID, LocalImageID: testImageID, ImageReference: "heartwisehub/model:2.0.0",
			ModelName: "Dummy", ModelVersion: "2.0.0", ImageDigest: testDigest, ArtifactModelID: "artifact",
		},
		Jobs: []ingestionJobPropagationSnapshot{
			{ID: "running", TenantID: op.TenantID, ContainerID: op.Source.ContainerID, ModelID: op.ModelID, ModelVersion: "1.0.0", Status: entity.InferenceIngestionJobStatusRunning},
			{ID: "stopped", TenantID: op.TenantID, ContainerID: op.Source.ContainerID, ModelID: "artifact", ModelVersion: "1.0.0", Status: entity.InferenceIngestionJobStatusStopped},
		},
	}
	return op, plan
}

func TestInterruptedIngestionRecovery(t *testing.T) {
	for _, scenario := range []string{"source", "target", "edited", "unknown", "drift", "stale discovery", "other tenant"} {
		t.Run(scenario, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			db, mock := newPropagationTestDatabase(t)
			p, err := NewIngestionJobPropagator(db, IngestionJobPropagatorConfig{})
			if err != nil {
				t.Fatal(err)
			}
			f.coordinator.ingestionJobs = p
			op, plan := recoveryFixture()
			active := plan.Target
			if scenario == "source" {
				active = op.Source
				op.Stage = UpgradeStageDrain
			}
			if scenario == "unknown" {
				active.ContainerID = "unrelated"
			}
			if scenario == "drift" {
				active.ImageDigest = "unexpected"
			}
			model := &f.coordinator.models.(*coordinatorModels).model
			model.ContainerID, model.DockerImage, model.Deployment = active.ContainerID, active.ImageReference, &active
			if scenario == "other tenant" {
				model.TenantID = "other"
			}
			if scenario == "target" {
				// plan.Target has no minted activation; live registration does.
				live := active
				live.ActivationID = "act-live-target"
				live.ActivationSeq = 7
				live.OperationID = op.ID
				live.Generation = 7
				live.DeployedAt = 1700000007
				model.Deployment = &live
			}
			if scenario == "source" {
				live := active
				live.ActivationID = "act-live-source"
				live.ActivationSeq = 3
				live.OperationID = "op-restore"
				live.Generation = 3
				live.RestoredFromActivationID = "act-prior"
				live.DeployedAt = 1700000003
				model.Deployment = &live
			}
			confirmed := false
			f.coordinator.config.ConfirmDeployment = func(_ context.Context, d entity.ActiveDeployment) error {
				if d.ContainerID != active.ContainerID || d.ModelVersion != active.ModelVersion || d.RegistrationID != op.ModelID {
					t.Fatalf("incorrect confirmation target: %+v", d)
				}
				if scenario == "target" {
					if d.ActivationID != "act-live-target" || d.ActivationSeq != 7 || d.OperationID != op.ID || d.Generation != 7 {
						t.Fatalf("confirmation must use live activation identity: %+v", d)
					}
				}
				if scenario == "source" {
					if d.ActivationID != "act-live-source" || d.ActivationSeq != 3 || d.OperationID != "op-restore" || d.Generation != 3 {
						t.Fatalf("rollback confirmation must use live restored activation: %+v", d)
					}
				}
				confirmed = true
				if scenario == "stale discovery" {
					return errors.New("stale")
				}
				return nil
			}
			paused := time.Unix(10, 0)
			payload, err := json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT snapshot, paused_at").WithArgs(op.ID).
				WillReturnRows(sqlmock.NewRows([]string{"snapshot", "paused_at"}).AddRow(payload, paused))
			mock.ExpectRollback()
			if scenario == "source" || scenario == "target" || scenario == "edited" {
				mock.ExpectBegin()
				mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses").WithArgs(op.ID).WillReturnResult(sqlmock.NewResult(0, 1))
				rows := sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status", "updated_at"})
				for _, job := range plan.Jobs {
					stamp := paused
					if scenario == "edited" && job.ID == "running" {
						stamp = paused.Add(time.Second)
					}
					rows.AddRow(job.ID, job.TenantID, job.ContainerID, job.ModelID, job.ModelVersion, "STOPPED", stamp)
				}
				mock.ExpectQuery("SELECT id, tenant_id, container_id").WillReturnRows(rows)
				switch scenario {
				case "edited":
					mock.ExpectRollback()
				case "source":
					for _, job := range plan.Jobs {
						mock.ExpectExec("UPDATE ingestion_jobs SET container_id").
							WithArgs(job.ContainerID, job.ModelID, job.ModelVersion, string(job.Status), job.ID, job.TenantID, job.ContainerID, job.ModelID, job.ModelVersion, "STOPPED").
							WillReturnResult(sqlmock.NewResult(0, 1))
					}
					mock.ExpectCommit()
				case "target":
					mock.ExpectExec("UPDATE ingestion_jobs AS job").
						WithArgs(active.ContainerID, op.ModelID, active.ModelVersion, `{"running"}`, "RUNNING", "STOPPED", op.TenantID,
							`{"running","stopped"}`, "STOPPED", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
						WillReturnResult(sqlmock.NewResult(0, 2))
					mock.ExpectCommit()
				}
			}
			n, err := f.coordinator.RecoverIngestion(context.Background(), op)
			if scenario == "target" || scenario == "source" {
				if err != nil || n != 2 || !confirmed {
					t.Fatalf("jobs=%d confirmed=%v err=%v", n, confirmed, err)
				}
				// A crash after SQL commit but before terminal persistence is a no-op.
				mock.ExpectBegin()
				mock.ExpectQuery("SELECT snapshot, paused_at").WithArgs(op.ID).
					WillReturnRows(sqlmock.NewRows([]string{"snapshot", "paused_at"}))
				mock.ExpectRollback()
				if n, err := f.coordinator.RecoverIngestion(context.Background(), op); err != nil || n != 0 {
					t.Fatalf("replay jobs=%d err=%v", n, err)
				}
			} else if err == nil || n != 0 {
				t.Fatalf("unsafe recovery: jobs=%d err=%v", n, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

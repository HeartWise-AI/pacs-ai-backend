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
	"github.com/jmoiron/sqlx"

	postgresTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

func TestActivateIngestionJobsCastsEnumStatusAndCompilesAsNamedQuery(t *testing.T) {
	if strings.Contains(activateIngestionJobs, "::") {
		t.Fatal("named query must use CAST instead of PostgreSQL :: syntax")
	}
	compiled, _, err := sqlx.Named(activateIngestionJobs, map[string]interface{}{
		"container_id": "container", "registration_id": "registration", "model_version": "2.2.6",
		"running_ids": []string{"running"}, "running_status": entity.InferenceIngestionJobStatusRunning,
		"stopped_status": entity.InferenceIngestionJobStatusStopped, "tenant_id": "tenant",
		"job_ids":                   []string{"running", "stopped"},
		"candidate_queued_status":   entity.InferenceIngestionCandidateProcessingStatusQueued,
		"candidate_running_status":  entity.InferenceIngestionCandidateProcessingStatusRunning,
		"processing_pending_status": entity.InferenceIngestionProcessingJobStatusPending,
		"processing_queued_status":  entity.InferenceIngestionProcessingJobStatusQueued,
		"processing_running_status": entity.InferenceIngestionProcessingJobStatusRunning,
	})
	if err != nil {
		t.Fatalf("compile activation named query: %v", err)
	}
	if got := strings.Count(compiled, "CAST(? AS inference_ingestion_job_status)"); got != 2 {
		t.Fatalf("compiled activation query has %d enum casts, want 2: %s", got, compiled)
	}
}

type propagationTestDatabase struct {
	postgresTypes.PostgresSQLDBHandlerInterface
	database *sqlx.DB
}

func (database *propagationTestDatabase) Begin() (*sqlx.Tx, error) {
	return database.database.Beginx()
}

func (database *propagationTestDatabase) QueryRow(
	statement string,
	model interface{},
	result interface{},
) error {
	query, args, err := sqlx.Named(statement, model)
	if err != nil {
		return err
	}
	return database.database.Get(result, database.database.Rebind(query), args...)
}

func newPropagationTestDatabase(t *testing.T) (*propagationTestDatabase, sqlmock.Sqlmock) {
	t.Helper()
	raw, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return &propagationTestDatabase{database: sqlx.NewDb(raw, "sqlmock")}, mock
}

func propagationRequest() IngestionJobPropagationRequest {
	return IngestionJobPropagationRequest{
		OperationID: "op",
		TenantID: "tenant-1", RegistrationID: "registration-1",
		Previous: &entity.InferenceModelDeployment{
			ContainerID: "old-container", ArtifactModelID: "artifact-model", ModelVersion: "1.0.0",
		},
		Target: entity.InferenceModelDeployment{
			ContainerID: "new-container", ArtifactModelID: "artifact-model", ModelVersion: "2.0.0",
		},
	}
}

func TestIngestionPauseRequiresDurableSnapshot(t *testing.T) {
	db, mock := newPropagationTestDatabase(t)
	p, err := NewIngestionJobPropagator(db, IngestionJobPropagatorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	req := propagationRequest()
	req.OperationID = "op"
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, tenant_id, container_id").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status"}).
			AddRow("job", req.TenantID, req.Previous.ContainerID, req.RegistrationID, "1.0.0", "RUNNING"))
	mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses(.|\\n)*operation_id <>").
		WithArgs("op", "tenant-1", "registration-1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO model_deployment_ingestion_pauses").WithArgs(req.OperationID, sqlmock.AnyArg()).
		WillReturnError(context.DeadlineExceeded)
	mock.ExpectRollback()
	if _, err := p.PrepareAndDrain(context.Background(), req); err == nil {
		t.Fatal("paused a job without durable recovery data")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// The superseded records are deleted in the transaction of the pause: a pause
// that fails keeps them, and a delete that fails pauses nothing.
func TestSupersededPausesAreDroppedWithThePause(t *testing.T) {
	for _, tc := range []struct {
		name      string
		deleteErr error
		deleted   int64
	}{
		{name: "two records dropped", deleted: 2},
		{name: "the delete fails", deleteErr: errors.New("connection lost")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock := newPropagationTestDatabase(t)
			propagator, err := NewIngestionJobPropagator(db, IngestionJobPropagatorConfig{PollInterval: time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT id, tenant_id, container_id(.|\n)*paused_from_status IS NOT NULL AS paused").
				WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status", "paused"}).
					AddRow("job", "tenant-1", "old-container", "registration-1", "1.0.0", "RUNNING", true))
			drop := mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses(.|\n)*operation_id <>").
				WithArgs("op", "tenant-1", "registration-1")
			if tc.deleteErr != nil {
				drop.WillReturnError(tc.deleteErr)
				// A trap: the record of the pause must not be attempted.
				mock.ExpectExec("INSERT INTO model_deployment_ingestion_pauses").WillReturnResult(sqlmock.NewResult(0, 1))
			} else {
				drop.WillReturnResult(sqlmock.NewResult(0, tc.deleted))
				mock.ExpectExec("INSERT INTO model_deployment_ingestion_pauses").WithArgs("op", sqlmock.AnyArg()).WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectExec("UPDATE ingestion_jobs(.|\n)*SET status").WillReturnResult(sqlmock.NewResult(0, 1))
				mock.ExpectCommit()
				mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"active"}).AddRow(false))
			}
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			plan, err := propagator.PrepareAndDrain(context.Background(), propagationRequest())
			if tc.deleteErr != nil {
				if plan != nil || err == nil || err.Error() != apiError.DatabaseError {
					t.Fatalf("plan=%+v err=%v", plan, err)
				}
				if unmet := mock.ExpectationsWereMet(); unmet == nil || !strings.Contains(unmet.Error(), "INSERT INTO model_deployment_ingestion_pauses") {
					t.Fatalf("the pause was recorded after the delete failed: %v", unmet)
				}
				return
			}
			if err != nil || !plan.Jobs[0].Paused ||
				!strings.Contains(logged.String(), "event=superseded_ingestion_pauses_dropped deployment_id=op model_id=registration-1 count=2") {
				t.Fatalf("plan=%+v err=%v log=%q", plan, err, logged.String())
			}
			if err = mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestIngestionJobPropagatorNoLinkedJobsIsNoop(t *testing.T) {
	database, mock := newPropagationTestDatabase(t)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, tenant_id, container_id, model_id, model_version").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status"}))
	mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses(.|\\n)*operation_id <>").
		WithArgs("op", "tenant-1", "registration-1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	propagator, err := NewIngestionJobPropagator(database, IngestionJobPropagatorConfig{})
	if err != nil {
		t.Fatal(err)
	}

	plan, err := propagator.PrepareAndDrain(context.Background(), propagationRequest())
	if err != nil {
		t.Fatal(err)
	}
	updated, err := propagator.Activate(context.Background(), plan)
	if err != nil || updated != 0 || len(plan.Jobs) != 0 {
		t.Fatalf("activate result updated=%d plan=%+v err=%v", updated, plan, err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIngestionJobPropagatorDrainsRetargetsAndResumesPriorRunningJobs(t *testing.T) {
	database, mock := newPropagationTestDatabase(t)
	linkedRows := sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status"}).
		AddRow("job-running", "tenant-1", "old-container", "registration-1", "1.0.0", entity.InferenceIngestionJobStatusRunning).
		AddRow("job-stopped", "tenant-1", "old-container", "artifact-model", "1.0.0", entity.InferenceIngestionJobStatusStopped)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT id, tenant_id, container_id, model_id, model_version").WillReturnRows(linkedRows)
	mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses(.|\\n)*operation_id <>").
		WithArgs("op", "tenant-1", "registration-1").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("INSERT INTO model_deployment_ingestion_pauses").WithArgs("op", savedIngestionPause{}).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE ingestion_jobs(.|\\n)*SET status").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	mock.ExpectQuery("SELECT EXISTS").WillReturnRows(sqlmock.NewRows([]string{"active"}).AddRow(false))

	pausedRows := sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status"}).
		AddRow("job-running", "tenant-1", "old-container", "registration-1", "1.0.0", entity.InferenceIngestionJobStatusPausedForDeploy).
		AddRow("job-stopped", "tenant-1", "old-container", "artifact-model", "1.0.0", entity.InferenceIngestionJobStatusPausedForDeploy)
	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses").WithArgs("op").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id, tenant_id, container_id, model_id, model_version").WillReturnRows(pausedRows)
	mock.ExpectExec("UPDATE ingestion_jobs AS job").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()

	propagator, err := NewIngestionJobPropagator(database, IngestionJobPropagatorConfig{PollInterval: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := propagator.PrepareAndDrain(context.Background(), propagationRequest())
	if err != nil {
		t.Fatal(err)
	}
	updated, err := propagator.Activate(context.Background(), plan)
	if err != nil || updated != 2 {
		t.Fatalf("activate updated=%d err=%v", updated, err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestIngestionJobPropagatorActivationConflictRollsBack(t *testing.T) {
	database, mock := newPropagationTestDatabase(t)
	plan := &IngestionJobPropagationPlan{
		OperationID: "op",
		TenantID: "tenant-1", RegistrationID: "registration-1",
		Target: propagationRequest().Target,
		Jobs: []ingestionJobPropagationSnapshot{{
			ID: "job-1", TenantID: "tenant-1", ContainerID: "old-container",
			ModelID: "registration-1", ModelVersion: "1.0.0", Status: entity.InferenceIngestionJobStatusRunning,
		}},
	}
	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM model_deployment_ingestion_pauses").WithArgs("op").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT id, tenant_id, container_id, model_id, model_version").
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "container_id", "model_id", "model_version", "status"}).
			AddRow("job-1", "tenant-1", "old-container", "registration-1", "1.0.0", entity.InferenceIngestionJobStatusPausedForDeploy))
	mock.ExpectExec("UPDATE ingestion_jobs AS job").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	propagator, err := NewIngestionJobPropagator(database, IngestionJobPropagatorConfig{})
	if err != nil {
		t.Fatal(err)
	}

	updated, err := propagator.Activate(context.Background(), plan)
	if updated != 0 || err == nil {
		t.Fatalf("activate updated=%d err=%v", updated, err)
	}
	if err.Error() != apiError.InferenceIngestionJobUpgradeConflict {
		t.Fatalf("unexpected conflict error: %v", err)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

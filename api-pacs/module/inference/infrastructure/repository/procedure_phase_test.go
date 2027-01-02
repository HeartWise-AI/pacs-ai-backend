package repository

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// A viewer run whose phase the user declared has an execution here. It is
// stored with that phase, and waits only for a run of the same phase.
func TestCreateProcessingRunPlanStoresTheDeclaredPhaseAndChecksThatPhaseOnly(t *testing.T) {
	database, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	now := time.Now()

	mock.ExpectBegin()
	mock.ExpectExec("pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT COUNT\\(\\*\\) FROM ingestion_processing_jobs jobs(.|\\n)*jobs.procedure_phase = \\$4").
		WithArgs("tenant-a", "1.2.3", sqlmock.AnyArg(), "post_pci").
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery("SELECT COALESCE").WillReturnRows(sqlmock.NewRows([]string{"run_number"}).AddRow(2))
	mock.ExpectQuery("INSERT INTO ingestion_processing_runs").WillReturnRows(processingRunRows(now))
	mock.ExpectQuery("INSERT INTO ingestion_processing_jobs(.|\\n)*procedure_phase(.|\\n)*\\$9").
		WithArgs("execution-1", "run-2", "candidate-1", "tenant-a", "EchoModel", nil, nil,
			entity.InferenceIngestionProcessingJobStatusPending, "post_pci").
		WillReturnRows(processingExecutionRows(now))
	mock.ExpectCommit()

	plan := viewerRunPlan()
	plan.Executions[0].ProcedurePhase = "post_pci"
	repository := InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: &processingRunTestHandler{db: sqlx.NewDb(database, "sqlmock")}}
	_, err = repository.CreateProcessingRunPlan(context.Background(), plan)

	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestExecutionProcedurePhaseDefaultsToDiagnostic(t *testing.T) {
	require.Equal(t, "diagnostic", types.ExecutionProcedurePhase(""))
	require.Equal(t, "diagnostic", types.ExecutionProcedurePhase("  "))
	require.Equal(t, "post_pci", types.ExecutionProcedurePhase(" post_pci "))

	execution := entity.InferenceIngestionProcessingJob{}
	require.True(t, execution.Diagnostic(), "a row read without the column")
	execution.ProcedurePhase = "diagnostic"
	require.True(t, execution.Diagnostic())
	execution.ProcedurePhase = "post_pci"
	require.False(t, execution.Diagnostic())
}

// Every reader that means "the model's result for the exam" keeps to the
// diagnostic executions: a declared post-PCI run is in none of them.
func TestDefaultReadersKeepToDiagnosticExecutions(t *testing.T) {
	const diagnosticJobs = "j.procedure_phase = 'diagnostic'"
	const noOtherPhaseRun = "phase_jobs.procedure_phase <> 'diagnostic'"

	t.Run("reports returned", func(t *testing.T) {
		query, _ := buildCountReturnedReportsQuery(types.CountReturnedReports{TenantID: "tenant-a", From: time.Unix(0, 0), To: time.Unix(10, 0)})
		require.Contains(t, query, diagnosticJobs)
	})
	t.Run("AI Predictions executions and CSV", func(t *testing.T) {
		require.Contains(t, predictionExecutionJoins, diagnosticJobs)
	})
	t.Run("AI Predictions exams", func(t *testing.T) {
		handler := &processingRunTestHandler{}
		seen := ""
		handler.query = func(query string, _ interface{}, _ interface{}) error {
			seen += query
			return nil
		}
		handler.queryRow = func(query string, _ interface{}, _ interface{}) error {
			seen += query
			return nil
		}
		from := time.Unix(0, 0)
		_, _ = (&InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler}).ListPredictionExams(
			context.Background(), types.ListPredictionExams{
				TenantID: "tenant-a", RequestedByUserID: "user-a", Scope: types.PredictionsScopeAll, Limit: 10, From: &from,
				StalledBefore: time.Unix(5, 0),
			})
		require.Contains(t, seen, diagnosticJobs)
		require.Contains(t, seen, "activity_jobs.procedure_phase = 'diagnostic'")
	})
	t.Run("AI Predictions scopes and launchers", func(t *testing.T) {
		for _, scope := range []types.PredictionsScope{types.PredictionsScopeRequestedBy, types.PredictionsScopeAutomatic, types.PredictionsScopePeople} {
			fragment, err := predictionsScopeFragment(scope)
			require.NoError(t, err)
			require.Contains(t, fragment, "phase_jobs.processing_run_id = scope_runs.id")
			require.Contains(t, fragment, noOtherPhaseRun)
		}
		handler := &processingRunTestHandler{}
		handler.query = func(query string, _ interface{}, _ interface{}) error {
			require.Contains(t, query, "phase_jobs.processing_run_id = r.id")
			require.Contains(t, query, noOtherPhaseRun)
			// The named query compiles (no stray colon).
			_, _, err := sqlx.Named(query, map[string]interface{}{"tenant_id": "t", "study_instance_uids": "s"})
			require.NoError(t, err)
			return nil
		}
		_, err := (&InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler}).ListPredictionLaunchers(
			context.Background(), "tenant-a", []string{"1.2.3"})
		require.NoError(t, err)
	})
	t.Run("run history of an exam", func(t *testing.T) {
		handler := &processingRunTestHandler{}
		handler.query = func(query string, _ interface{}, _ interface{}) error {
			require.Contains(t, query, noOtherPhaseRun)
			return nil
		}
		_, err := (&InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}).ListProcessingRunHistory(
			context.Background(), types.ListInferenceIngestionProcessingRuns{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Limit: 5})
		require.NoError(t, err)
	})
	// The queries as they are sent, and compiled as named queries: a "::"
	// or a stray ":" would fail here.
	sent := func(t *testing.T, run func(*InferenceQueryRepository) error) string {
		var statement string
		handler := &processingRunTestHandler{}
		handler.query = func(query string, model interface{}, target interface{}) error {
			statement = query
			if candidates, ok := target.(*[]entity.InferenceIngestionCandidate); ok {
				*candidates = append(*candidates, entity.InferenceIngestionCandidate{ID: "candidate-1"})
			}
			_, _, err := sqlx.Named(query, model)
			return err
		}
		require.NoError(t, run(&InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}))
		return statement
	}
	t.Run("worklist status", func(t *testing.T) {
		query := sent(t, func(repository *InferenceQueryRepository) error {
			_, err := repository.ListWorklistStudyStatuses(types.ListWorklistStudyStatuses{TenantID: "tenant-a", Limit: 5})
			return err
		})
		require.Contains(t, query, "phase_jobs.processing_run_id = selected_run.id")
		require.Contains(t, query, "phase_jobs.procedure_phase <> 'diagnostic'")
	})
	t.Run("ingestion candidates", func(t *testing.T) {
		query := sent(t, func(repository *InferenceQueryRepository) error {
			_, err := repository.ListInferenceIngestionCandidates(types.ListInferenceIngestionCandidates{TenantID: "tenant-a"})
			return err
		})
		require.Regexp(t, `jobs\.candidate_id = candidates\.id\s+AND jobs\.procedure_phase = 'diagnostic'`, query)
	})
}

func TestSelectExecutionProcedurePhaseIsTenantScoped(t *testing.T) {
	handler := &processingRunTestHandler{}
	handler.queryRow = func(query string, model interface{}, target interface{}) error {
		require.Contains(t, query, "id = :execution_id AND tenant_id = :tenant_id")
		arguments := model.(map[string]interface{})
		require.Equal(t, "tenant-a", arguments["tenant_id"])
		require.Equal(t, "execution-9", arguments["execution_id"])
		require.Contains(t, query, "COALESCE(study_service_job_id, '') AS study_service_job_id")
		row := reflect.ValueOf(target).Elem()
		row.FieldByName("Phase").SetString("post_pci")
		row.FieldByName("JobID").SetString(" job-9 ")
		return nil
	}
	phase, job, err := (&InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}).SelectExecutionProcedurePhase(
		context.Background(), "tenant-a", "execution-9")
	require.NoError(t, err)
	require.Equal(t, "post_pci", phase)
	require.Equal(t, "job-9", job)
}

// A callback without a run is a diagnostic job's: it never finds the
// execution of another phase.
func TestTheExecutionOfACallbackWithoutARunIsADiagnosticOne(t *testing.T) {
	handler := &processingRunTestHandler{}
	handler.queryRow = func(query string, model interface{}, _ interface{}) error {
		require.Contains(t, query, "AND jobs.procedure_phase = 'diagnostic'")
		_, _, err := sqlx.Named(query, model)
		require.NoError(t, err)
		return nil
	}
	_, err := (&InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}).SelectInferenceIngestionProcessingJobByCandidateModel("candidate-1", "DeepCORO-JEPA")
	require.NoError(t, err)
}

func TestTheMigrationAddsTheColumnWithADiagnosticDefault(t *testing.T) {
	up, err := os.ReadFile("../../../../infrastructures/database/postgresql/migrations/000033_execution_procedure_phase.up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("../../../../infrastructures/database/postgresql/migrations/000033_execution_procedure_phase.down.sql")
	require.NoError(t, err)
	require.Contains(t, string(up), "ADD COLUMN IF NOT EXISTS procedure_phase TEXT NOT NULL DEFAULT 'diagnostic'")
	// Can be run again after a failure half-way, each step in a transaction.
	require.Less(t, strings.Index(string(up), "DROP CONSTRAINT IF EXISTS ck_ingestion_processing_jobs_procedure_phase"),
		strings.Index(string(up), "ADD CONSTRAINT ck_ingestion_processing_jobs_procedure_phase"))
	// The status of a candidate is that of its diagnostic runs: the rollup
	// function reads the phase in both places, and the down migration
	// restores the one of 000030 before the column goes.
	rollup := "CREATE OR REPLACE FUNCTION func_refresh_inference_ingestion_candidate_processing_rollup"
	body := string(up)[strings.Index(string(up), rollup):]
	require.Equal(t, 2, strings.Count(body, "AND jobs.procedure_phase = 'diagnostic'"))
	restored := string(down)[strings.Index(string(down), rollup):]
	require.NotContains(t, restored, "procedure_phase = 'diagnostic'")
	before, err := os.ReadFile("../../../../infrastructures/database/postgresql/migrations/000030_run_outcome.up.sql")
	require.NoError(t, err)
	original := string(before)[strings.Index(string(before), rollup):]
	original = original[:strings.Index(original, "$$ LANGUAGE plpgsql;")]
	require.True(t, strings.HasPrefix(restored, original))
	require.Less(t, strings.Index(string(down), rollup), strings.Index(string(down), "DROP COLUMN IF EXISTS procedure_phase"))
	require.Equal(t, 3, strings.Count(string(up), "BEGIN;"))
	require.Equal(t, 3, strings.Count(string(up), "COMMIT;"))
	require.Contains(t, string(up), "NOT VALID")
	// The AI usage log is told the phase of an execution of another phase.
	require.Contains(t, string(up), "'procedure_phase', NULLIF(NEW.procedure_phase, 'diagnostic')")
	require.NotContains(t, string(down), "NEW.procedure_phase")
	require.Contains(t, string(down), "CREATE OR REPLACE FUNCTION medlog_processing_job_events()")
	require.Contains(t, string(up), "VALIDATE CONSTRAINT ck_ingestion_processing_jobs_procedure_phase")
	require.Contains(t, string(down), "DROP COLUMN IF EXISTS procedure_phase")
	// Never dropped over executions of another phase: they would read as diagnostic.
	require.Less(t, strings.Index(string(down), "RAISE EXCEPTION"), strings.Index(string(down), "DROP COLUMN"))
	// The table is locked before the check: nothing is stored in between.
	require.Less(t, strings.Index(string(down), "LOCK TABLE ingestion_processing_jobs IN ACCESS EXCLUSIVE MODE;"), strings.Index(string(down), "IF EXISTS (SELECT 1 FROM ingestion_processing_jobs"))
	require.Contains(t, string(down), "procedure_phase <> 'diagnostic'")
}

// The circuit breaker returns the phase and the job together, through the
// circuit: nothing is written after it gave up (go test -race).
func TestCircuitBreakerReturnsThePhaseAndTheJobOfAnExecution(t *testing.T) {
	handler := &processingRunTestHandler{}
	handler.queryRow = func(_ string, _ interface{}, target interface{}) error {
		row := reflect.ValueOf(target).Elem()
		row.FieldByName("Phase").SetString("post_pci")
		row.FieldByName("JobID").SetString("job-9")
		return nil
	}
	breaker := &InferenceProcessingRunRepositoryCircuitBreaker{
		InferenceProcessingRunRepositoryInterface: &InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler},
	}
	for range 50 {
		phase, job, err := breaker.SelectExecutionProcedurePhase(context.Background(), "tenant-a", "execution-9")
		require.NoError(t, err)
		require.Equal(t, "post_pci", phase)
		require.Equal(t, "job-9", job)
	}
}

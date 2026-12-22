package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const retryJobID = "5f0f5c0e-0000-4000-8000-000000000002"

// skipRetryFixture has an automatic run whose EchoModel was skipped as job
// "skipped-job", and the real repositories.
func skipRetryFixture(t *testing.T) (*sqlx.DB, *InferenceCommandService, *recordingWorklistNotificationPublisher) {
	t.Helper()
	database := raceDatabase(t)
	handler := &postgresql.PostgreSQLDBHandler{Conn: database}
	publisher := &recordingWorklistNotificationPublisher{}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface:         &repository.InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler},
		InferenceCommandRepositoryInterface:       &repository.InferenceCommandRepository{PostgresSQLDBHandlerInterface: handler},
		InferenceProcessingRunRepositoryInterface: &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler},
		WorklistNotificationPublisherInterface:    publisher,
		RequireProcessingRunID:                    true,
	}
	database.MustExec(`INSERT INTO ingestion_processing_run_origins (run_id, origin) VALUES ('race-run', 'wake-run')`)
	endExecution(t, service, "race-run", "race-execution", "EchoModel", "skipped-job", entity.InferenceIngestionProcessingJobStatusSkipped)
	return database, service, publisher
}

func endExecution(t *testing.T, service *InferenceCommandService, runID, executionID, model, jobID string, status entity.InferenceIngestionProcessingJobStatus) {
	t.Helper()
	_, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(context.Background(),
		repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID: raceTenant, ProcessingRunID: runID, ExecutionID: executionID,
			CandidateID: "race-cand", ModelName: model, Status: status, StudyServiceJobID: &jobID,
		})
	require.NoError(t, err)
}

func retryCallback(jobID, retryOf, status string, sequence int64) serviceTypes.HandleStudyServiceProcessingCallback {
	callback := serviceTypes.HandleStudyServiceProcessingCallback{
		CandidateID: "race-cand", PayloadCandidateID: "race-cand", TenantID: raceTenant, IngestionJobID: "race-job",
		StudyInstanceUID: "6.1", ModelName: "EchoModel", ModelVersion: "2.0.0", Modality: "echocardiogram",
		Status: status, StudyServiceJobID: jobID, RetryOfJobID: retryOf,
		EventID: jobID + status, Sequence: &sequence,
	}
	if status == "queued" { // sent with the time the job was created
		now := time.Now()
		callback.OccurredAt = &now
	}
	return callback
}

type storedRun struct {
	ID          string  `db:"id"`
	RunNumber   int     `db:"run_number"`
	Trigger     string  `db:"run_trigger"`
	Phase       string  `db:"phase"`
	Outcome     *string `db:"outcome"`
	RequestedBy *string `db:"requested_by_user_id"`
	Origin      *string `db:"origin"`
	Status      string  `db:"status"`
	JobID       *string `db:"study_service_job_id"`
	Version     *string `db:"model_version"`
}

func storedRuns(t *testing.T, database *sqlx.DB) []storedRun {
	t.Helper()
	var runs []storedRun
	require.NoError(t, database.Select(&runs, `
		SELECT runs.id, runs.run_number, runs.run_trigger, runs.phase, runs.outcome, runs.requested_by_user_id, origins.origin,
			jobs.status, jobs.study_service_job_id, jobs.model_version
		FROM ingestion_processing_runs runs
		JOIN ingestion_processing_jobs jobs ON jobs.processing_run_id = runs.id
		LEFT JOIN ingestion_processing_run_origins origins ON origins.run_id = runs.id
		WHERE runs.tenant_id = $1 ORDER BY runs.run_number, jobs.id`, raceTenant))
	return runs
}

// study-service runs a skipped study again by itself when more series arrive.
// Its result used to be dropped, because the skipped execution is final.
func TestRetryOfASkippedJobGetsItsOwnRunAgainstPostgreSQL(t *testing.T) {
	database, service, publisher := skipRetryFixture(t)
	ctx := context.Background()

	for index, step := range []struct{ status, outcome, phase string }{
		{"queued", "applied", "QUEUED"}, {"queued", "replayed", "QUEUED"},
		{"running", "applied", "PROCESSING"},
		{"completed", "applied", "TERMINAL"}, {"completed", "replayed", "TERMINAL"},
		{"running", "ignored", "TERMINAL"},
	} {
		sequence := map[string]int64{"queued": 1, "running": 2, "completed": 3}[step.status]
		result, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback(retryJobID, "skipped-job", step.status, sequence))
		require.NoError(t, err)
		require.Equal(t, step.outcome, result.Outcome, "step %d", index)
		runs := storedRuns(t, database)
		require.Len(t, runs, 2, "one new run, however often its job is reported")
		require.Equal(t, step.phase, runs[1].Phase)
	}

	runs := storedRuns(t, database)
	require.Equal(t, "skipped", runs[0].Status, "the skipped execution stays final")
	require.Equal(t, "NO_RESULT", *runs[0].Outcome)
	retry := runs[1]
	require.Equal(t, entity.SkipRetryRunID(raceTenant, retryJobID), retry.ID)
	require.Equal(t, 2, retry.RunNumber)
	require.Equal(t, "AUTO", retry.Trigger)
	require.Nil(t, retry.RequestedBy, "no user, so no quota")
	require.Equal(t, "wake-run", *retry.Origin, "labelled like the automatic run it retries")
	require.Equal(t, "completed", retry.Status)
	require.Equal(t, retryJobID, *retry.JobID)
	require.Equal(t, "2.0.0", *retry.Version)

	require.Len(t, publisher.notifications, 3, "one event for each change")
	last := publisher.notifications[2]
	require.Equal(t, retry.ID, last.RunID)
	require.Equal(t, 90, last.OutcomeRank)

	statuses, err := (&InferenceQueryService{InferenceQueryRepositoryInterface: service.InferenceQueryRepositoryInterface}).
		GetWorklistStudyStatuses(ctx, serviceTypes.GetWorklistStudyStatuses{TenantID: raceTenant, StudyInstanceUIDs: []string{"6.1"}, Limit: 10})
	require.NoError(t, err)
	require.Equal(t, retry.ID, *statuses.Studies[0].RunID)
	require.Equal(t, 90, *statuses.Studies[0].OutcomeRank)

	// Lookups of the study-wide run do not see the retry.
	latest, err := service.InferenceProcessingRunRepositoryInterface.SelectLatestStudyWideProcessingRun(ctx, raceTenant, "6.1")
	require.NoError(t, err)
	require.Equal(t, "race-run", latest.ID)
}

func TestRetryReportedTwiceAtOnceOpensOneRunAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	service.WorklistNotificationPublisherInterface = nil
	var group sync.WaitGroup
	errs := make([]error, 6)
	for index := range errs {
		group.Add(1)
		go func() {
			defer group.Done()
			_, errs[index] = service.HandleStudyServiceProcessingCallback(context.Background(), retryCallback(retryJobID, "skipped-job", "running", 2))
		}()
	}
	group.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	runs := storedRuns(t, database)
	require.Len(t, runs, 2)
	require.Equal(t, "running", runs[1].Status)
}

// The first run may still compute another model, and several of its models may
// be retried at once.
func TestRetriesRunBesideAnOpenRunAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	ctx := context.Background()
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-open', $1, '6.1', 2, 'AUTO', 'QUEUED')`, raceTenant)
	for _, model := range []string{"OtherModel", "SlowModel"} {
		database.MustExec(`
			INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
			VALUES ($1, 'race-open', 'race-cand', $2, $3, 'queued')`, "race-"+model, raceTenant, model)
	}
	endExecution(t, service, "race-open", "race-OtherModel", "OtherModel", "other-skipped-job", entity.InferenceIngestionProcessingJobStatusSkipped)

	other := retryCallback("other-retry", "other-skipped-job", "queued", 1)
	other.ModelName = "OtherModel"
	for _, callback := range []serviceTypes.HandleStudyServiceProcessingCallback{retryCallback(retryJobID, "skipped-job", "queued", 1), other} {
		result, err := service.HandleStudyServiceProcessingCallback(ctx, callback)
		require.NoError(t, err)
		require.Equal(t, "applied", result.Outcome)
	}
	active, err := service.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(ctx, raceTenant, "6.1")
	require.NoError(t, err)
	require.Equal(t, "race-open", active.ID, "a retry never stands for the study's own run")

	// Two study-wide runs are still refused.
	_, err = database.Exec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-second', $1, '6.1', 9, 'MANUAL_REPROCESS', 'QUEUED')`, raceTenant)
	require.ErrorContains(t, err, "uq_inference_ingestion_processing_runs_active_study")

	// Taking migration 000030 back restores an index that allows one open run.
	tx := database.MustBegin()
	defer tx.Rollback()
	script, err := os.ReadFile("../../../../infrastructures/database/postgresql/migrations/000030_run_outcome.down.sql")
	require.NoError(t, err)
	_, err = tx.Exec(regexp.MustCompile(`(?m)^(BEGIN|COMMIT);$`).ReplaceAllString(string(script), ""))
	require.NoError(t, err)
	var open []string
	require.NoError(t, tx.Select(&open, `SELECT id FROM ingestion_processing_runs WHERE tenant_id = $1 AND phase <> 'TERMINAL'`, raceTenant))
	require.Equal(t, []string{"race-open"}, open)
}

func TestRetryCallbackThatRetriesNoSkipAgainstPostgreSQL(t *testing.T) {
	ctx := context.Background()
	t.Run("without the marker the job is handled as before", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		callback := retryCallback(retryJobID, "", "completed", 3)
		_, err := service.HandleStudyServiceProcessingCallback(ctx, callback)
		require.EqualError(t, err, "INVALID_PAYLOAD", "a run ID is required")
		service.RequireProcessingRunID = false
		result, err := service.HandleStudyServiceProcessingCallback(ctx, callback)
		require.NoError(t, err)
		require.Equal(t, "ignored", result.Outcome)
		require.Len(t, storedRuns(t, database), 1)
	})
	t.Run("with a run ID the marker is ignored", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		callback := retryCallback("skipped-job", "earlier-job", "completed", 3)
		callback.ProcessingRunID = "race-run"
		result, err := service.HandleStudyServiceProcessingCallback(ctx, callback)
		require.NoError(t, err)
		require.Equal(t, "ignored", result.Outcome)
		require.Len(t, storedRuns(t, database), 1)
	})
	t.Run("a model never seen on the candidate", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		callback := retryCallback(retryJobID, "unknown-job", "completed", 3)
		callback.ModelName = "UnknownModel"
		result, err := service.HandleStudyServiceProcessingCallback(ctx, callback)
		require.NoError(t, err)
		require.Equal(t, "ignored", result.Outcome)
		require.Len(t, storedRuns(t, database), 1)
	})
	t.Run("a retried job that is unknown here", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		result, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback(retryJobID, "unreported-job", "completed", 3))
		require.NoError(t, err)
		require.Equal(t, "ignored", result.Outcome, "though the model of the candidate was skipped")
		require.Len(t, storedRuns(t, database), 1)
	})
	t.Run("the skip has not arrived yet, or the model ended otherwise", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		database.MustExec(`
			INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
			VALUES ('race-late', $1, '6.1', 2, 'AUTO', 'QUEUED')`, raceTenant)
		database.MustExec(`
			INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id)
			VALUES ('race-late-x', 'race-late', 'race-cand', $1, 'EchoModel', 'running', 'late-job')`, raceTenant)
		_, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback(retryJobID, "late-job", "queued", 1))
		require.ErrorContains(t, err, "still running", "an error makes study-service send it again")
		require.Len(t, storedRuns(t, database), 2)

		endExecution(t, service, "race-late", "race-late-x", "EchoModel", "late-job", entity.InferenceIngestionProcessingJobStatusCompleted)
		result, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback(retryJobID, "late-job", "queued", 1))
		require.NoError(t, err)
		require.Equal(t, "ignored", result.Outcome)
		require.Len(t, storedRuns(t, database), 2)
	})
	t.Run("the retry of a run a user asked for is nobody's", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		database.MustExec(`UPDATE ingestion_processing_runs SET run_trigger = 'VIEWER_REQUEST', requested_by_user_id = 'user-a' WHERE id = 'race-run'`)
		_, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback(retryJobID, "skipped-job", "skipped", 1))
		require.NoError(t, err)
		retry := storedRuns(t, database)[1]
		require.Equal(t, "AUTO", retry.Trigger)
		require.Nil(t, retry.RequestedBy)
		require.Nil(t, retry.Origin)
		require.Equal(t, "NO_RESULT", *retry.Outcome, "a retry may be skipped again")
	})
}

const otherTenant = "race-other-tenant"

// addCandidate adds a candidate whose EchoModel was skipped as jobID in a run of
// its own.
func addSkippedCandidate(t *testing.T, database *sqlx.DB, tenant, id, study string, runNumber int, jobID string) {
	t.Helper()
	database.MustExec(`
		INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version, modalities,
			stability_minutes, recent_window_minutes, missing_polls_threshold, schedule_start_timestamp, schedule_end_timestamp, status)
		SELECT $1, $2, dicom_modality, $1, $1, $1, model_version, modalities,
			stability_minutes, recent_window_minutes, missing_polls_threshold, now(), now(), status FROM ingestion_jobs WHERE id = 'race-job'`, id, tenant)
	database.MustExec(`
		INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status)
		VALUES ($1, $2, $1, $3, now(), now(), now(), 'RETRIEVED')`, id, tenant, study)
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, outcome)
		VALUES ($1, $2, $3, $4, 'AUTO', 'TERMINAL', 'NO_RESULT')`, id, tenant, study, runNumber)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id, completed_at)
		VALUES ($1, $1, $1, $2, 'EchoModel', 'skipped', $3, now())`, id, tenant, jobID)
}

func clearOtherTenant(t *testing.T, database *sqlx.DB) {
	t.Helper()
	clear := func() {
		database.MustExec(`DELETE FROM ingestion_processing_runs WHERE tenant_id = $1`, otherTenant)
		database.MustExec(`DELETE FROM ingestion_jobs WHERE tenant_id = $1`, otherTenant)
	}
	clear()
	t.Cleanup(clear)
}

func countRuns(t *testing.T, database *sqlx.DB, tenant string) (count int) {
	t.Helper()
	require.NoError(t, database.Get(&count, `SELECT COUNT(*) FROM ingestion_processing_runs WHERE tenant_id = $1`, tenant))
	return count
}

func callbackOf(tenant, candidate, study, jobID, retryOf string) serviceTypes.HandleStudyServiceProcessingCallback {
	callback := retryCallback(jobID, retryOf, "completed", 3)
	callback.CandidateID, callback.PayloadCandidateID, callback.IngestionJobID = candidate, candidate, candidate
	callback.TenantID, callback.StudyInstanceUID = tenant, study
	return callback
}

// Job IDs come from the caller. One of another tenant or candidate is unknown
// here, and one tenant can never take the run of another.
func TestRetryCallbackIsScopedToItsCandidateAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	ctx := context.Background()
	clearOtherTenant(t, database)
	addSkippedCandidate(t, database, otherTenant, "race-other-cand", "6.9", 1, "other-job-1")
	addSkippedCandidate(t, database, raceTenant, "race-same-study", "6.1", 2, "same-study-job")

	for _, test := range []struct{ name, jobID, retryOf string }{
		{"the retried job is of another tenant", retryJobID, "other-job-1"},
		{"the retried job is of another candidate of the study", retryJobID, "same-study-job"},
		{"the retried job is the job itself", "skipped-job", "skipped-job"},
	} {
		result, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback(test.jobID, test.retryOf, "completed", 3))
		require.NoError(t, err, test.name)
		require.Equal(t, "ignored", result.Outcome, test.name)
		require.Equal(t, 2, countRuns(t, database, raceTenant), test.name)
	}

	// A callback that names the job of another tenant does not keep that tenant
	// from getting its run.
	result, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback("shared-job", "skipped-job", "running", 2))
	require.NoError(t, err)
	require.Equal(t, "ignored", result.Outcome, "a newer run exists, and this event does not say when the job was created")
	result, err = service.HandleStudyServiceProcessingCallback(ctx, retryCallback("shared-job", "skipped-job", "queued", 1))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	result, err = service.HandleStudyServiceProcessingCallback(ctx, callbackOf(otherTenant, "race-other-cand", "6.9", "shared-job", "other-job-1"))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, 2, countRuns(t, database, otherTenant))

	// The same job for another candidate of the study.
	result, err = service.HandleStudyServiceProcessingCallback(ctx, callbackOf(raceTenant, "race-same-study", "6.1", "shared-job", "same-study-job"))
	require.NoError(t, err)
	require.Equal(t, "ignored", result.Outcome)
}

// The same job reported at once for two studies: the study lock covers neither.
func TestRetryReportedForTwoStudiesAtOnceIsNoErrorAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	service.WorklistNotificationPublisherInterface = nil
	addSkippedCandidate(t, database, raceTenant, "race-two", "6.2", 1, "job-of-two")
	// Holds the insertion of the first one, so that both have looked.
	hold := database.MustBegin()
	defer hold.Rollback()
	hold.MustExec(`LOCK TABLE ingestion_processing_runs IN SHARE MODE`)
	outcomes, errs := make([]string, 2), make([]error, 2)
	var group sync.WaitGroup
	for index, callback := range []serviceTypes.HandleStudyServiceProcessingCallback{
		callbackOf(raceTenant, "race-two", "6.2", "shared-job", "job-of-two"), retryCallback("shared-job", "skipped-job", "completed", 3),
	} {
		group.Add(1)
		go func() {
			defer group.Done()
			result, err := service.HandleStudyServiceProcessingCallback(context.Background(), callback)
			outcomes[index], errs[index] = result.Outcome, err
		}()
	}
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, database.Get(&waiting, `
			SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'
			  AND query LIKE '%INSERT INTO ingestion_processing_runs%'`))
		return waiting == 2
	}, 5*time.Second, 5*time.Millisecond)
	require.NoError(t, hold.Commit())
	group.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.ElementsMatch(t, []string{"applied", "ignored"}, outcomes)
}

// The reconciler asked for the jobs of one candidate of one tenant.
func TestAdoptionKeepsToTheRequestedCandidateAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	ctx := context.Background()
	clearOtherTenant(t, database)
	addSkippedCandidate(t, database, otherTenant, "race-other-cand", "6.9", 1, "other-job-1")
	foreign := listedRetry("retry-9", "other-job-1", "completed", 1)
	tenant, candidate := otherTenant, "race-other-cand"
	foreign.TenantID, foreign.CandidateID, foreign.StudyInstanceUID = &tenant, &candidate, "6.9"
	unnamed := foreign
	unnamed.TenantID = nil
	jobs := []serviceTypes.StudyServiceJob{foreign, unnamed}

	require.NoError(t, service.adoptSkipRetries(ctx, raceTenant, "race-cand", jobs))
	require.Error(t, service.adoptSkipRetries(ctx, raceTenant, "race-other-cand", jobs), "a candidate of another tenant")
	require.Equal(t, 1, countRuns(t, database, otherTenant))
	require.NoError(t, service.adoptSkipRetries(ctx, otherTenant, "race-other-cand", jobs))
	require.Equal(t, 2, countRuns(t, database, otherTenant))
}

// A retry that becomes known late does not take the place of a newer run.
func TestLateRetryDoesNotReplaceANewerRunAgainstPostgreSQL(t *testing.T) {
	ctx := context.Background()
	before, after := time.Now().Add(-time.Hour), time.Now().Add(time.Minute)
	for _, test := range []struct {
		name, trigger, model, status, phase string
		outcome                             any
		createdAt                           *time.Time
		opened                              bool
	}{
		{"older than a reprocess that gave a result", "MANUAL_REPROCESS", "EchoModel", "completed", "TERMINAL", "SUCCESS", &before, false},
		{"older than a viewer run that computes", "VIEWER_REQUEST", "EchoModel", "running", "PROCESSING", nil, &before, false},
		{"older than a run of another model", "VIEWER_REQUEST", "OtherModel", "completed", "TERMINAL", "SUCCESS", &before, false},
		{"of unknown age", "MANUAL_REPROCESS", "OtherModel", "completed", "TERMINAL", "SUCCESS", nil, false},
		{"newer, but the model has its result", "VIEWER_REQUEST", "EchoModel", "completed", "TERMINAL", "SUCCESS", &after, false},
		{"newer than a run of another model", "VIEWER_REQUEST", "OtherModel", "completed", "TERMINAL", "SUCCESS", &after, true},
		{"newer than a run that failed", "MANUAL_REPROCESS", "EchoModel", "failed", "TERMINAL", "FAILED", &after, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, service, _ := skipRetryFixture(t)
			database.MustExec(`
				INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, outcome)
				VALUES ('race-newer', $1, '6.1', 2, $2, $3, $4)`, raceTenant, test.trigger, test.phase, test.outcome)
			database.MustExec(`
				INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, completed_at)
				VALUES ('race-newer-x', 'race-newer', 'race-cand', $1, $2, $3, CASE WHEN $4 THEN now() END)`,
				raceTenant, test.model, test.status, test.phase == "TERMINAL")
			candidate := func() (status string) {
				require.NoError(t, database.Get(&status, `SELECT processing_status FROM ingestion_candidates WHERE id = 'race-cand'`))
				return status
			}
			status := candidate()
			retry := listedRetry("late-retry", "skipped-job", "failed", 1)
			retry.CreatedAt = test.createdAt
			require.NoError(t, service.adoptSkipRetries(ctx, raceTenant, "race-cand", []serviceTypes.StudyServiceJob{retry}))
			require.Equal(t, test.opened, countRuns(t, database, raceTenant) == 3)
			if !test.opened {
				require.Equal(t, status, candidate())
			}
		})
	}
}

// study-service answered the dispatch of a later run with the retry itself.
func TestRetryThatALaterRunHoldsGetsNoSecondRunAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-later', $1, '6.1', 2, 'AUTO', 'QUEUED')`, raceTenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id)
		VALUES ('race-later-x', 'race-later', 'race-cand', $1, 'EchoModel', 'queued', $2)`, raceTenant, retryJobID)
	result, err := service.HandleStudyServiceProcessingCallback(context.Background(), retryCallback(retryJobID, "skipped-job", "completed", 3))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	runs := storedRuns(t, database)
	require.Len(t, runs, 2)
	require.Equal(t, "race-later", runs[1].ID)
	require.Equal(t, "SUCCESS", *runs[1].Outcome)
}

// listedRetry is a retry as the job API lists it.
func listedRetry(jobID, retryOf, status string, minute int) serviceTypes.StudyServiceJob {
	tenant, candidate, version := raceTenant, "race-cand", "2.0.0"
	created := time.Date(2026, 12, 1, 8, minute, 0, 0, time.UTC)
	return serviceTypes.StudyServiceJob{
		JobID: jobID, StudyInstanceUID: "6.1", TenantID: &tenant, CandidateID: &candidate, RetryOfJobID: &retryOf,
		ModelName: "EchoModel", ModelVersion: &version, Modality: "echocardiogram", Status: status, CreatedAt: &created,
	}
}

// Of a chain of retries the last one is the state of the study.
func TestChainOfRetriesEndsWithTheLastOneAgainstPostgreSQL(t *testing.T) {
	ctx := context.Background()
	second, third := listedRetry("retry-2", "skipped-job", "skipped", 2), listedRetry("a-retry-3", "retry-2", "completed", 2)
	latestIs := func(t *testing.T, database *sqlx.DB) {
		t.Helper()
		runs := storedRuns(t, database)
		require.Len(t, runs, 3)
		require.Equal(t, "a-retry-3", *runs[2].JobID)
		require.Equal(t, "SUCCESS", *runs[2].Outcome)
		var status string
		require.NoError(t, database.Get(&status, `SELECT processing_status FROM ingestion_candidates WHERE id = 'race-cand'`))
		require.Equal(t, "completed", status)
	}
	t.Run("listed newest first, created at the same time", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		require.NoError(t, service.adoptSkipRetries(ctx, raceTenant, "race-cand", []serviceTypes.StudyServiceJob{third, second}))
		latestIs(t, database)
	})
	t.Run("a second retry of the first one", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		require.NoError(t, service.adoptSkipRetries(ctx, raceTenant, "race-cand", []serviceTypes.StudyServiceJob{third, second}))
		again := listedRetry("retry-9", "skipped-job", "failed", 9)
		require.NoError(t, service.adoptSkipRetries(ctx, raceTenant, "race-cand", []serviceTypes.StudyServiceJob{again}))
		latestIs(t, database)
	})
	t.Run("the middle one is reported by a dead letter only", func(t *testing.T) {
		database, service, _ := skipRetryFixture(t)
		result, err := service.HandleStudyServiceProcessingCallback(ctx, retryCallback("a-retry-3", "retry-2", "completed", 3))
		require.NoError(t, err)
		require.Equal(t, "ignored", result.Outcome, "what it retries is unknown")
		service.ProcessingDispatcherInterface = &deadLetterDispatcher{
			letters: map[string][]serviceTypes.StudyServiceCallbackDeadLetter{raceTenant: {retryDeadLetter("letter-1", "retry-2", "race-cand")}},
			jobs:    map[string][]serviceTypes.StudyServiceJob{"race-cand": {third, second}},
		}
		service.adoptUnreportedSkipRetries(ctx)
		latestIs(t, database)
	})
}

type deadLetterDispatcher struct {
	reconciliationWorkerDispatcher
	letters map[string][]serviceTypes.StudyServiceCallbackDeadLetter
	jobs    map[string][]serviceTypes.StudyServiceJob
	failing map[string]bool
	listed  []string
}

func (dispatcher *deadLetterDispatcher) GetCallbackDeadLetters(_ context.Context, tenantID string) ([]serviceTypes.StudyServiceCallbackDeadLetter, error) {
	return dispatcher.letters[tenantID], nil
}

func (dispatcher *deadLetterDispatcher) GetJobsByCandidate(_ context.Context, _, candidateID string) ([]serviceTypes.StudyServiceJob, error) {
	dispatcher.listed = append(dispatcher.listed, candidateID)
	if dispatcher.failing[candidateID] {
		return nil, errors.New("study-service answered 500")
	}
	return dispatcher.jobs[candidateID], nil
}

func retryDeadLetter(id, jobID, candidateID string) serviceTypes.StudyServiceCallbackDeadLetter {
	return serviceTypes.StudyServiceCallbackDeadLetter{DeadLetterID: id, JobID: jobID, Payload: serviceTypes.StudyServiceCallbackDeadLetterPayload{
		CandidateID: candidateID, ModelName: "EchoModel", RetryOfJobID: "skipped-job",
	}}
}

// The skipped run ended long ago and every callback of its retry was lost: only
// the dead letters of study-service still know of it. One that opens no run is
// looked at once, and one that cannot be read does not hold up the others.
func TestReconcilerAdoptsARetryAfterItsSkippedRunHasEndedAgainstPostgreSQL(t *testing.T) {
	database, service, _ := skipRetryFixture(t)
	addSkippedCandidate(t, database, raceTenant, "race-ignored", "6.3", 1, "ignored-1")
	tenant, ignored := raceTenant, "race-ignored"
	unknown := listedRetry("ignored-3", "ignored-2", "completed", 3)
	unknown.TenantID, unknown.CandidateID, unknown.StudyInstanceUID = &tenant, &ignored, "6.3"
	other := retryDeadLetter("letter-0", "other-job", "race-not-a-retry")
	other.Payload.RetryOfJobID = ""
	dispatcher := &deadLetterDispatcher{
		letters: map[string][]serviceTypes.StudyServiceCallbackDeadLetter{raceTenant: {
			other, retryDeadLetter("letter-1", "broken", "race-broken"), retryDeadLetter("letter-2", "ignored-3", ignored),
			retryDeadLetter("letter-3", "retry-2", "race-cand"), retryDeadLetter("letter-4", "retry-2", "race-cand"),
		}},
		jobs: map[string][]serviceTypes.StudyServiceJob{
			"race-cand": {listedRetry("retry-2", "skipped-job", "completed", 2)}, ignored: {unknown},
		},
		failing: map[string]bool{"race-broken": true},
	}
	service.ProcessingDispatcherInterface = dispatcher
	cycle := func() []string {
		dispatcher.listed = nil
		require.NoError(t, service.ExecuteInferenceIngestionReconciliationWorker(context.Background()))
		return dispatcher.listed
	}
	require.ElementsMatch(t, []string{"race-broken", ignored, "race-cand"}, cycle())
	runs := storedRuns(t, database)
	require.Len(t, runs, 3)
	require.Equal(t, 3, countRuns(t, database, raceTenant))
	var outcome string
	require.NoError(t, database.Get(&outcome, `SELECT outcome FROM ingestion_processing_runs WHERE id = $1`, entity.SkipRetryRunID(raceTenant, "retry-2")))
	require.Equal(t, "SUCCESS", outcome)

	for range skipRetryDeadLetterAttempts - 1 {
		require.Equal(t, []string{"race-broken"}, cycle(), "only what failed is tried again")
	}
	require.Empty(t, cycle(), "and not for ever")

	// A new dead letter is looked at whatever happened to the older ones.
	dispatcher.letters[raceTenant] = append(dispatcher.letters[raceTenant][:1], retryDeadLetter("letter-5", "ignored-3", ignored))
	require.Equal(t, []string{ignored}, cycle())
	require.Len(t, service.skipRetryDeadLetters.attempts[raceTenant], 1, "nothing is kept of what is no longer listed")
}

// Many dead letters that fail take turns with the others, a bounded number each cycle.
func TestDeadLettersOfRetriesTakeTurns(t *testing.T) {
	var letters []serviceTypes.StudyServiceCallbackDeadLetter
	for index := range 60 {
		letters = append(letters, retryDeadLetter(fmt.Sprintf("letter-%d", index), "job", fmt.Sprintf("candidate-%02d", index)))
	}
	memory := &deadLetterMemory{}
	seen := map[string]bool{}
	for range 3 {
		candidates, byCandidate := memory.open("tenant-a", letters)
		for _, candidate := range candidates[:skipRetryCandidatesPerCycle] {
			seen[candidate] = true
			memory.record("tenant-a", byCandidate[candidate], false)
		}
	}
	require.Len(t, seen, 60)
}

type candidateJobsDispatcher struct {
	reconciliationWorkerDispatcher
	candidateJobs []serviceTypes.StudyServiceJob
}

func (dispatcher *candidateJobsDispatcher) GetJobsByCandidate(context.Context, string, string) ([]serviceTypes.StudyServiceJob, error) {
	return dispatcher.candidateJobs, nil
}

// Every callback was lost: the reconciler learns of the skip, and with it of
// the retry; the next cycle keeps the retry's own run in step.
func TestReconcilerAdoptsTheRetryOfASkippedJobAgainstPostgreSQL(t *testing.T) {
	t.Run("found by its job", func(t *testing.T) { reconcilerAdoptsTheRetry(t, true) })
	t.Run("found by its run", func(t *testing.T) { reconcilerAdoptsTheRetry(t, false) })
}

func reconcilerAdoptsTheRetry(t *testing.T, storedJobID bool) {
	database, service, _ := skipRetryFixture(t)
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-lost', $1, '6.1', 2, 'AUTO', 'QUEUED')`, raceTenant)
	old := time.Now().UTC().Add(-24 * time.Hour)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id, created_at, updated_at)
		VALUES ('race-lost-x', 'race-lost', 'race-cand', $1, 'EchoModel', 'queued', 'lost-job', $2, $2)`, raceTenant, old)

	tenant, candidate, lostRun, retryOf, version := raceTenant, "race-cand", "race-lost", "lost-job", "2.0.0"
	skippedJob := serviceTypes.StudyServiceJob{
		JobID: "lost-job", StudyInstanceUID: "6.1", TenantID: &tenant, CandidateID: &candidate, ProcessingRunID: &lostRun,
		ModelName: "EchoModel", ModelVersion: &version, Modality: "echocardiogram", Status: "skipped",
	}
	retry := serviceTypes.StudyServiceJob{
		JobID: retryJobID, StudyInstanceUID: "6.1", TenantID: &tenant, CandidateID: &candidate, RetryOfJobID: &retryOf,
		ModelName: "EchoModel", ModelVersion: &version, Modality: "echocardiogram", Status: "running",
	}
	dispatcher := &candidateJobsDispatcher{candidateJobs: []serviceTypes.StudyServiceJob{retry, skippedJob}}
	if storedJobID {
		dispatcher.jobsByID = map[string]serviceTypes.StudyServiceJob{"lost-job": skippedJob}
	} else {
		database.MustExec(`UPDATE ingestion_processing_jobs SET study_service_job_id = NULL WHERE id = 'race-lost-x'`)
		dispatcher.jobsByID = map[string]serviceTypes.StudyServiceJob{}
		dispatcher.jobsByRunID = map[string][]serviceTypes.StudyServiceJob{"race-lost": {skippedJob}}
	}
	service.ProcessingDispatcherInterface = dispatcher

	reconcile := func(runID string) {
		t.Helper()
		run, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(context.Background(), raceTenant, runID)
		require.NoError(t, err)
		_, repaired, err := service.reconcileProcessingRun(context.Background(), run, time.Now().UTC().Add(48*time.Hour),
			processingReconciliationConfig{QueuedStaleAfter: 10 * time.Minute, RunningStaleAfter: 10 * time.Minute}, &ProcessingReconciliationCycleMetrics{})
		require.NoError(t, err)
		require.True(t, repaired)
	}
	reconcile("race-lost")
	runs := storedRuns(t, database)
	require.Len(t, runs, 3)
	require.Equal(t, "skipped", runs[1].Status)
	require.Equal(t, "running", runs[2].Status)

	retry.Status = "completed"
	dispatcher.jobsByID[retryJobID] = retry
	reconcile(entity.SkipRetryRunID(raceTenant, retryJobID))
	runs = storedRuns(t, database)
	require.Len(t, runs, 3)
	require.Equal(t, "completed", runs[2].Status)
	require.Equal(t, "SUCCESS", *runs[2].Outcome)
}

// The job of a retry does not name its run: the viewer finds the run by the job.
func TestViewerResultOfASkipRetryNamesItsRun(t *testing.T) {
	service, provider, runs := viewerResultsService()
	runID, jobID, retryOf := entity.SkipRetryRunID("tenant-a", "job-2"), "job-2", "job-1"
	runs.runs[runID] = entity.InferenceIngestionProcessingRun{
		ID: runID, TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
	}
	runs.executions[runID] = []entity.InferenceIngestionProcessingJob{{
		ID: "execution-2", ProcessingRunID: &runID, ModelName: "DeepCORO-JEPA",
		Status: entity.InferenceIngestionProcessingJobStatusCompleted, StudyServiceJobID: &jobID,
	}}
	require.NoError(t, json.Unmarshal([]byte(`{"studyInstanceUID":"1.2.3","results":[
		{"jobId":"job-2","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","retryOfJobId":"`+retryOf+`"},
		{"jobId":"job-3","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed"}]}`), &provider.results))

	response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
	})
	require.NoError(t, err)
	require.Equal(t, runID, *response.Results[0].RunID)
	require.Equal(t, "execution-2", *response.Results[0].ExecutionID)
	require.Nil(t, response.Results[1].RunID)
}

func TestExecutionResultOfASkipRetryIsBoundByItsJob(t *testing.T) {
	results, dispatcher, input := validExecutionResultFixture()
	results.run.RunTrigger = entity.InferenceIngestionProcessingRunTriggerAuto
	dispatcher.job.ProcessingRunID, dispatcher.job.ProcessingExecutionID = nil, nil
	service := InferenceQueryService{InferenceProcessingRunRepositoryInterface: results, ProcessingResultProviderInterface: dispatcher}

	_, err := service.GetProcessingRunExecutionResult(context.Background(), input)
	require.Error(t, err, "another automatic run must be named by its job")

	other := "another-run"
	dispatcher.job.ProcessingRunID = &other
	input.RunID = entity.SkipRetryRunID("tenant-a", "python-job-1")
	results.run.ID, results.execution.ProcessingRunID = input.RunID, &input.RunID
	_, err = service.GetProcessingRunExecutionResult(context.Background(), input)
	require.Error(t, err, "the job names another run")

	dispatcher.job.ProcessingRunID = nil
	result, err := service.GetProcessingRunExecutionResult(context.Background(), input)
	require.NoError(t, err)
	require.JSONEq(t, `{"syntax_score":24.5}`, string(result.Result))
}

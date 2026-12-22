package service

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// Every screen and export says the same thing of a run: the outcome the Go
// aggregate stored. One run per study ends through the real transition function
// and is then read back through each of them.
func TestEverySurfaceGivesTheStoredRunOutcomeAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	handler := &postgresql.PostgreSQLDBHandler{Conn: database}
	runs := &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}
	queries := &repository.InferenceQueryRepository{PostgresSQLDBHandlerInterface: handler}
	queryService := &InferenceQueryService{
		InferenceQueryRepositoryInterface: queries, InferenceProcessingRunRepositoryInterface: runs,
	}
	predictions := &InferencePredictionsService{
		Repository:         &repository.InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler},
		ExportPseudonymKey: testExportKey, ExportLog: &exportLogFake{},
	}
	ctx := context.Background()

	const (
		completed = entity.InferenceIngestionProcessingJobStatusCompleted
		failed    = entity.InferenceIngestionProcessingJobStatusFailed
		skipped   = entity.InferenceIngestionProcessingJobStatusSkipped
		cancelled = entity.InferenceIngestionProcessingJobStatusCancelled
		running   = entity.InferenceIngestionProcessingJobStatusRunning
	)
	for index, test := range []struct {
		name           string
		executions     []entity.InferenceIngestionProcessingJobStatus
		cancelledAt    bool
		outcome        string
		rank           int
		filter, legacy string
	}{
		{"completed", []entity.InferenceIngestionProcessingJobStatus{completed, completed}, false, "SUCCESS", 90, "completed", "completed"},
		{"all skipped", []entity.InferenceIngestionProcessingJobStatus{skipped, skipped}, false, "NO_RESULT", 60, "attention", "completed"},
		{"completed and skipped", []entity.InferenceIngestionProcessingJobStatus{completed, skipped}, false, "SUCCESS_WITH_SKIPS", 80, "completed", "completed"},
		{"cancelled by a user", []entity.InferenceIngestionProcessingJobStatus{cancelled, cancelled}, true, "CANCELLED", 50, "", "failed"},
		{"cancelled by a user after a skip", []entity.InferenceIngestionProcessingJobStatus{skipped, cancelled}, true, "CANCELLED", 50, "", "failed"},
		{"cancelled without a user", []entity.InferenceIngestionProcessingJobStatus{cancelled, cancelled}, false, "FAILED", 40, "attention", "failed"},
		{"cancelled after a result", []entity.InferenceIngestionProcessingJobStatus{completed, cancelled}, true, "PARTIAL_SUCCESS", 70, "attention", "partial"},
		{"failed", []entity.InferenceIngestionProcessingJobStatus{failed, skipped}, false, "FAILED", 40, "attention", "failed"},
		{"partial", []entity.InferenceIngestionProcessingJobStatus{completed, failed}, false, "PARTIAL_SUCCESS", 70, "attention", "partial"},
		{"still running", []entity.InferenceIngestionProcessingJobStatus{completed, running}, false, "", 30, "active", "running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			suffix := strconv.Itoa(index)
			study, candidateID, runID := "6.2."+suffix, "race-cand-"+suffix, "race-run-"+suffix
			database.MustExec(`
				INSERT INTO ingestion_candidates (
					id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status
				) VALUES ($1, $2, 'race-job', $3, now(), now(), now(), 'RETRIEVED')`, candidateID, raceTenant, study)
			database.MustExec(`
				INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
				VALUES ($1, $2, $3, 1, 'AUTO', 'QUEUED')`, runID, raceTenant, study)
			for number := range test.executions {
				model := "Model-" + strconv.Itoa(number)
				database.MustExec(`
					INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
					VALUES ($1, $2, $3, $4, $5, 'queued')`, runID+model, runID, candidateID, raceTenant, model)
			}
			if test.cancelledAt {
				_, err := runs.MarkProcessingRunCancelled(ctx, repositoryTypes.MarkInferenceIngestionProcessingRunCancelled{
					ID: runID, TenantID: raceTenant, CancelledByUserID: "user-a", CancelledAt: time.Now().UTC(),
				})
				require.NoError(t, err)
			}
			publisher := &recordingWorklistNotificationPublisher{}
			commands := &InferenceCommandService{WorklistNotificationPublisherInterface: publisher}
			for number, status := range test.executions {
				model := "Model-" + strconv.Itoa(number)
				result, err := runs.ApplyProcessingRunExecutionTransition(ctx, repositoryTypes.ApplyInferenceIngestionProcessingTransition{
					TenantID: raceTenant, ProcessingRunID: runID, ExecutionID: runID + model,
					CandidateID: candidateID, ModelName: model, Status: status,
				})
				require.NoError(t, err)
				commands.publishCommittedWorklistNotification(ctx, result)
			}
			var expected any
			if test.outcome != "" {
				expected = test.outcome
			}
			requireRunStatus := func(surface string, payload any) {
				t.Helper()
				body, err := json.Marshal(payload)
				require.NoError(t, err)
				fields := map[string]any{}
				require.NoError(t, json.Unmarshal(body, &fields))
				require.Contains(t, fields, "outcome", surface)
				require.Equal(t, expected, fields["outcome"], surface)
				require.EqualValues(t, test.rank, fields["outcomeRank"], surface)
			}

			requireRunStatus("SSE event", publisher.notifications[len(publisher.notifications)-1])

			statuses, err := queryService.GetWorklistStudyStatuses(ctx, serviceTypes.GetWorklistStudyStatuses{
				TenantID: raceTenant, StudyInstanceUIDs: []string{study}, Limit: 10,
			})
			require.NoError(t, err)
			require.Len(t, statuses.Studies, 1)
			requireRunStatus("worklist status", statuses.Studies[0])

			detail, err := queryService.GetProcessingRunDetail(ctx, serviceTypes.GetProcessingRunDetail{TenantID: raceTenant, RunID: runID})
			require.NoError(t, err)
			requireRunStatus("run detail", detail)

			candidates, err := queries.ListInferenceIngestionCandidates(repositoryTypes.ListInferenceIngestionCandidates{TenantID: raceTenant})
			require.NoError(t, err)
			for _, candidate := range candidates {
				if candidate.ID != candidateID {
					continue
				}
				require.EqualValues(t, test.legacy, *candidate.ProcessingStatus)
				require.Equal(t, test.rank, *entity.OptionalProcessingRunOutcomeRank(candidate.RunPhase, candidate.RunOutcome))
				require.Equal(t, detail.Outcome, candidate.RunOutcome)
			}

			selection := serviceTypes.ListPredictions{
				TenantID: raceTenant, UserID: "user-a", CanViewAll: true,
				View: serviceTypes.PredictionsViewAll, Search: study, Limit: 10,
			}
			for _, filter := range []string{"active", "attention", "completed"} {
				filtered := selection
				filtered.Status = filter
				page, err := predictions.ListPredictions(ctx, filtered)
				require.NoError(t, err)
				require.Equal(t, filter == test.filter, page.Total == 1, "filter %s", filter)
			}

			var csvBody, jsonlBody bytes.Buffer
			_, err = predictions.ExportPredictions(ctx, selection, func(bool) io.Writer { return &csvBody })
			require.NoError(t, err)
			lines, err := csv.NewReader(&csvBody).ReadAll()
			require.NoError(t, err)
			require.Len(t, lines, 1+len(test.executions))
			require.Equal(t, "Run outcome", lines[0][len(lines[0])-1])
			for _, line := range lines[1:] {
				require.Equal(t, test.outcome, line[len(line)-1], "CSV")
			}
			_, err = predictions.ExportPredictionsJSONL(ctx, selection, serviceTypes.PredictionsJSONLOptions{},
				func(bool) io.Writer { return &jsonlBody })
			require.NoError(t, err)
			for _, line := range readJSONLLines(t, jsonlBody.Bytes()) {
				if line["record"] == "prediction" {
					require.Contains(t, line, "run_outcome")
					require.Equal(t, expected, line["run_outcome"], "JSON Lines")
				}
			}
		})
	}
}

// A candidate shows its latest run, whichever of its runs is written last.
func TestCandidateStatusFollowsTheLatestRunAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	handler := &postgresql.PostgreSQLDBHandler{Conn: database}
	runs := &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler}
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-run-2', $1, '6.1', 2, 'VIEWER_REQUEST', 'QUEUED')`, raceTenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
		VALUES ('race-execution-2', 'race-run-2', 'race-cand', $1, 'EchoModel', 'pending')`, raceTenant)
	end := func(runID, executionID string, status entity.InferenceIngestionProcessingJobStatus) string {
		t.Helper()
		_, err := runs.ApplyProcessingRunExecutionTransition(context.Background(), repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID: raceTenant, ProcessingRunID: runID, ExecutionID: executionID,
			CandidateID: "race-cand", ModelName: "EchoModel", Status: status,
		})
		require.NoError(t, err)
		var stored string
		require.NoError(t, database.Get(&stored, `SELECT processing_status FROM ingestion_candidates WHERE id = 'race-cand'`))
		return stored
	}
	require.Equal(t, "completed", end("race-run-2", "race-execution-2", entity.InferenceIngestionProcessingJobStatusCompleted))
	require.Equal(t, "completed", end("race-run", "race-execution", entity.InferenceIngestionProcessingJobStatusFailed))
}

// Two runs of one candidate end at the same moment. The second transaction used
// to read the other run before it was committed, wait for it, and then write
// the state it had read: a finished candidate stayed "running" for good.
func TestCandidateStatusSurvivesTwoRunsEndingTogetherAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	database.MustExec(`
		INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase)
		VALUES ('race-run-2', $1, '6.1', 2, 'VIEWER_REQUEST', 'PROCESSING')`, raceTenant)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
		VALUES ('race-execution-2', 'race-run-2', 'race-cand', $1, 'EchoModel', 'running')`, raceTenant)

	latest := database.MustBegin()
	defer latest.Rollback()
	latest.MustExec(`UPDATE ingestion_processing_jobs SET status = 'completed' WHERE id = 'race-execution-2'`)
	latest.MustExec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = 'SUCCESS' WHERE id = 'race-run-2'`)

	done := make(chan error, 1)
	go func() {
		_, err := database.Exec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = 'FAILED' WHERE id = 'race-run'`)
		done <- err
	}()
	require.Eventually(t, func() bool {
		var waiting int
		require.NoError(t, database.Get(&waiting, `
			SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE '%race-run%'`))
		return waiting == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, latest.Commit())
	require.NoError(t, <-done)

	var status string
	require.NoError(t, database.Get(&status, `SELECT processing_status FROM ingestion_candidates WHERE id = 'race-cand'`))
	require.Equal(t, "completed", status)
}

func TestRedisWorklistNotificationBrokerRanksEventsOfAnOlderGateway(t *testing.T) {
	transport := newSharedWorklistTransport()
	broker := NewRedisWorklistNotificationBroker(transport)
	require.NoError(t, broker.Start(context.Background()))
	t.Cleanup(broker.Close)
	events, unsubscribe := broker.SubscribeWorklistNotifications("tenant-a", 1)
	t.Cleanup(unsubscribe)

	require.NoError(t, transport.Publish(context.Background(), []byte(`{"tenantId":"tenant-a","notification":{
		"type":"study_status.updated","studyInstanceUID":"study-1","runId":"run-1","phase":"TERMINAL","outcome":"NO_RESULT","version":4}}`)))
	select {
	case event := <-events:
		require.Equal(t, 60, event.OutcomeRank)
	case <-time.After(time.Second):
		t.Fatal("the event was not delivered")
	}
}

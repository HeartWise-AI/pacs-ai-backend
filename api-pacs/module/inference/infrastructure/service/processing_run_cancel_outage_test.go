package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/database/postgresql"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// outageDispatcher is a study-service that refuses connections while down.
// Every attempt is announced on attempts; hang blocks an attempt meanwhile.
type outageDispatcher struct {
	application.ProcessingDispatcherInterface
	mu       sync.Mutex
	down     bool
	calls    int
	attempts chan struct{}
	hang     chan struct{}
}

func (*outageDispatcher) BuildDispatchStudyRequest(_ context.Context, data serviceTypes.BuildStudyServiceDispatchRequestInput) (serviceTypes.DispatchStudyRequest, error) {
	return serviceTypes.DispatchStudyRequest{ProcessingRunID: data.ProcessingRunID, Modality: "US"}, nil
}

func (dispatcher *outageDispatcher) DispatchStudy(context.Context, serviceTypes.DispatchStudyRequest) (serviceTypes.DispatchStudyResponse, error) {
	dispatcher.mu.Lock()
	dispatcher.calls++
	down, hang := dispatcher.down, dispatcher.hang
	dispatcher.mu.Unlock()
	dispatcher.attempts <- struct{}{}
	if hang != nil {
		<-hang
	}
	if down {
		return serviceTypes.DispatchStudyResponse{}, errors.New("dial tcp: connect: connection refused")
	}
	return serviceTypes.DispatchStudyResponse{JobID: "study-job-1"}, nil
}

func (dispatcher *outageDispatcher) attempted() int {
	dispatcher.mu.Lock()
	defer dispatcher.mu.Unlock()
	return dispatcher.calls
}

func outageService(t *testing.T, dispatcher *outageDispatcher, waits ...time.Duration) *InferenceCommandService {
	t.Helper()
	database := raceDatabase(t)
	original := studyServiceDispatchRetrySchedule
	studyServiceDispatchRetrySchedule = waits
	t.Cleanup(func() { studyServiceDispatchRetrySchedule = original })
	handler := &postgresql.PostgreSQLDBHandler{Conn: database}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       &repository.InferenceCommandRepository{PostgresSQLDBHandlerInterface: handler},
		InferenceProcessingRunRepositoryInterface: &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: handler},
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)
	return service
}

func dispatchRaceExecution(service *InferenceCommandService) chan error {
	done := make(chan error, 1)
	go func() {
		done <- service.dispatchRetrievedCandidateToStudyService(
			context.Background(),
			entity.InferenceIngestionJob{ID: "race-job", ContainerID: "container", ModelName: "EchoModel"},
			entity.InferenceIngestionCandidate{ID: "race-cand", TenantID: raceTenant},
			"race-run", "request-1",
		)
	}()
	return done
}

func cancelRaceRun(service *InferenceCommandService) (serviceTypes.ProcessingRunDetail, error) {
	return service.CancelProcessingRun(context.Background(), serviceTypes.CancelProcessingRun{
		TenantID: raceTenant, RunID: "race-run", UserID: "user-a",
	})
}

func waitFor[T any](t *testing.T, channel <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func requireRunEndedCancelled(t *testing.T, service *InferenceCommandService) {
	t.Helper()
	run, executions, err := service.loadProcessingRunWithExecutions(context.Background(), raceTenant, "race-run")
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, run.Phase)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomeCancelled, *run.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, executions[0].Status)
	require.Nil(t, executions[0].StudyServiceJobID)
}

// Live case: study-service was down, the cancellation answered 200 with no
// model cancelled, and the model ran once study-service was back.
func TestCancelWhileStudyServiceIsDownIsDurable(t *testing.T) {
	dispatcher := &outageDispatcher{down: true, attempts: make(chan struct{}, 8)}
	service := outageService(t, dispatcher, 0, 2*time.Second)
	dispatched := dispatchRaceExecution(service)
	waitFor(t, dispatcher.attempts, "the refused attempt")

	started := time.Now()
	detail, err := cancelRaceRun(service)

	require.NoError(t, err)
	require.Less(t, time.Since(started), 1500*time.Millisecond, "a dispatch that waits to try again does not hold the cancellation")
	require.Equal(t, 1, detail.Cancelled)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, detail.Phase)
	requireRunEndedCancelled(t, service)

	// study-service is back before the next attempt: nothing is sent.
	dispatcher.mu.Lock()
	dispatcher.down = false
	dispatcher.mu.Unlock()
	require.NoError(t, waitFor(t, dispatched, "the dispatch to stop"))
	require.Equal(t, 1, dispatcher.attempted())
	requireRunEndedCancelled(t, service)

	// The refused attempt may have reached study-service after all. Its start
	// and its result change nothing.
	jobID := "study-job-1"
	for _, status := range []entity.InferenceIngestionProcessingJobStatus{
		entity.InferenceIngestionProcessingJobStatusRunning, entity.InferenceIngestionProcessingJobStatusCompleted,
	} {
		eventID := "event-" + string(status)
		result, applyErr := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(context.Background(), repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID: raceTenant, ProcessingRunID: "race-run", ExecutionID: "race-execution", CandidateID: "race-cand",
			ModelName: "EchoModel", Status: status, EventID: &eventID, StudyServiceJobID: &jobID,
		})
		require.NoError(t, applyErr)
		require.Equal(t, repositoryTypes.ProcessingTransitionOutcomeIgnored, result.Outcome)
	}
	requireRunEndedCancelled(t, service)
}

// An attempt in flight is waited for: it takes at most its own timeout, and
// then the answer is known.
func TestCancelWaitsForTheAttemptInFlight(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		hang := make(chan struct{})
		dispatcher := &outageDispatcher{down: !accepted, attempts: make(chan struct{}, 8), hang: hang}
		service := outageService(t, dispatcher, 0, 2*time.Second)
		dispatched := dispatchRaceExecution(service)
		waitFor(t, dispatcher.attempts, "the attempt")

		type answer struct {
			detail serviceTypes.ProcessingRunDetail
			err    error
		}
		cancelled := make(chan answer, 1)
		go func() {
			detail, err := cancelRaceRun(service)
			cancelled <- answer{detail, err}
		}()
		select {
		case <-cancelled:
			t.Fatal("the cancellation answered before the attempt did")
		case <-time.After(100 * time.Millisecond):
		}
		close(hang)

		got := waitFor(t, cancelled, "the cancellation")
		require.NoError(t, waitFor(t, dispatched, "the dispatch"))
		if !accepted {
			require.NoError(t, got.err)
			require.Equal(t, 1, got.detail.Cancelled)
			requireRunEndedCancelled(t, service)
			require.Equal(t, 1, dispatcher.attempted())
			continue
		}
		// study-service took it: nothing was cancelled, and the answer says so.
		require.EqualError(t, got.err, apiError.ProcessingRunNotCancellable)
		run, executions, err := service.loadProcessingRunWithExecutions(context.Background(), raceTenant, "race-run")
		require.NoError(t, err)
		require.Nil(t, run.CancelledAt, "a refused cancellation leaves no mark on the run")
		require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, executions[0].Status)
	}
}

// Who cancelled a run is written with the cancellation of a model, or not at
// all, and the first user stays.
func TestCancellationIsRecordedWithTheModelItCancelsAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status, study_service_job_id)
		VALUES ('sent', 'race-run', 'race-cand', $1, 'SentModel', 'queued', 'job-sent'), ('waiting', 'race-run', 'race-cand', $1, 'WaitingModel', 'pending', NULL)`, raceTenant)
	database.MustExec(`
		UPDATE ingestion_processing_runs SET attention_required = true, attention_reasons = '[{"code":"PENDING_STALE"},{"code":"QUEUE_STALE"}]'
		WHERE id = 'race-run'`)
	runs := &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: &postgresql.PostgreSQLDBHandler{Conn: database}}
	message := processingRunCancelledByUserMessage
	cancel := func(userID, executionID, model string) repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult {
		result, err := runs.ApplyProcessingRunExecutionTransition(context.Background(), repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID: raceTenant, ProcessingRunID: "race-run", ExecutionID: executionID, CandidateID: "race-cand", ModelName: model,
			Status: entity.InferenceIngestionProcessingJobStatusCancelled, ErrorMessage: &message,
			OnlyIfCancellableBeforeCompute: true, CancelledByUserID: userID,
		})
		require.NoError(t, err)
		return result
	}
	attention := func() []string {
		run, err := runs.SelectProcessingRun(context.Background(), raceTenant, "race-run")
		require.NoError(t, err)
		codes := []string{}
		for _, reason := range run.AttentionReasons {
			codes = append(codes, reason.Code)
		}
		return codes
	}

	require.False(t, cancel("user-a", "sent", "SentModel").Changed)
	run, err := runs.SelectProcessingRun(context.Background(), raceTenant, "race-run")
	require.NoError(t, err)
	require.Nil(t, run.CancelledAt)
	require.Nil(t, run.CancelledByUserID)
	require.Equal(t, []string{"PENDING_STALE", "QUEUE_STALE"}, attention())

	first := cancel("user-a", "race-execution", "EchoModel")
	require.True(t, first.Changed)
	require.Equal(t, "user-a", *first.Run.CancelledByUserID)
	require.Equal(t, *first.Execution.CompletedAt, *first.Run.CancelledAt)
	require.Equal(t, []string{"PENDING_STALE", "QUEUE_STALE"}, attention(), "another model is still pending")

	second := cancel("user-b", "waiting", "WaitingModel")
	require.True(t, second.Changed)
	require.Equal(t, "user-a", *second.Run.CancelledByUserID)
	require.Equal(t, *first.Run.CancelledAt, *second.Run.CancelledAt)
	require.Equal(t, []string{"QUEUE_STALE"}, attention(), "the model that was sent still waits")
	require.True(t, second.Run.AttentionRequired)
}

// Two users cancel the same run while one of its models is being sent: both
// learn that the whole run is cancelled, and the first is recorded.
func TestConcurrentCancellationsOfARunTakeTurnsAgainstPostgreSQL(t *testing.T) {
	service := outageService(t, &outageDispatcher{attempts: make(chan struct{}, 1)}, 0)
	database := service.InferenceProcessingRunRepositoryInterface.(*repository.InferenceProcessingRunRepository).
		PostgresSQLDBHandlerInterface.(*postgresql.PostgreSQLDBHandler).Conn
	database.MustExec(`
		INSERT INTO ingestion_processing_jobs (id, processing_run_id, candidate_id, tenant_id, model_name, status)
		VALUES ('idle', 'race-run', 'race-cand', $1, 'IdleModel', 'pending')`, raceTenant)
	attemptEnds := studyServiceDispatchHandoffs.acquire(studyServiceDispatchKey(raceTenant, "race-run", "race-cand", "EchoModel"))
	type answer struct {
		detail serviceTypes.ProcessingRunDetail
		err    error
	}
	answers := make(chan answer, 2)
	for range 2 {
		go func() {
			detail, err := cancelRaceRun(service)
			answers <- answer{detail, err}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, answers)
	attemptEnds()
	first, second := waitFor(t, answers, "a cancellation"), waitFor(t, answers, "the other cancellation")
	for _, got := range []answer{first, second} {
		require.NoError(t, got.err)
		require.Equal(t, 2, got.detail.Cancelled)
		require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, got.detail.Phase)
	}
	require.Equal(t, first.detail.Version, second.detail.Version, "the second changes nothing")
}

// The reconciler finds a lost job again between the read of a cancellation
// and its lock: the job runs, so the queued execution is left alone.
func TestCancelLeavesAQueuedModelWhoseLostJobWasFoundAgainstPostgreSQL(t *testing.T) {
	database := raceDatabase(t)
	database.MustExec(`UPDATE ingestion_processing_jobs SET status = 'queued', study_service_job_id = 'job-1' WHERE id = 'race-execution'`)
	lost := func() {
		database.MustExec(`
			UPDATE ingestion_processing_runs SET attention_required = true,
				attention_reasons = '[{"code":"STUDY_SERVICE_JOB_MISSING","studyServiceJobIds":["job-1"]}]' WHERE id = 'race-run'`)
	}
	runs := &foundAgainRepository{
		InferenceProcessingRunRepository: &repository.InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: &postgresql.PostgreSQLDBHandler{Conn: database}},
		found: func() {
			database.MustExec(`UPDATE ingestion_processing_runs SET attention_required = false, attention_reasons = '[]' WHERE id = 'race-run'`)
		},
	}
	service := &InferenceCommandService{InferenceProcessingRunRepositoryInterface: runs}

	lost()
	_, err := cancelRaceRun(service)
	require.EqualError(t, err, apiError.ProcessingRunNotCancellable)
	run, executions, err := service.loadProcessingRunWithExecutions(context.Background(), raceTenant, "race-run")
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, executions[0].Status)
	require.Nil(t, run.CancelledAt)

	lost()
	runs.found = func() {}
	detail, err := cancelRaceRun(service)
	require.NoError(t, err, "a job that is still lost is cancelled")
	require.Equal(t, 1, detail.Cancelled)
}

type foundAgainRepository struct {
	*repository.InferenceProcessingRunRepository
	found func()
}

func (runs *foundAgainRepository) ApplyProcessingRunExecutionTransition(ctx context.Context, data repositoryTypes.ApplyInferenceIngestionProcessingTransition) (repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult, error) {
	runs.found()
	return runs.InferenceProcessingRunRepository.ApplyProcessingRunExecutionTransition(ctx, data)
}

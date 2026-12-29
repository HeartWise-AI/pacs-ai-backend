package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// cancelRunRepository keeps one run in memory and applies execution
// transitions with the domain state machine, like the PostgreSQL repository.
type cancelRunRepository struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	run         *entity.InferenceIngestionProcessingRun
	executions  []entity.InferenceIngestionProcessingJob
	transitions []repositoryTypes.ApplyInferenceIngestionProcessingTransition
	created     []repositoryTypes.CreateInferenceIngestionProcessingRunPlan
	// beforeTransition lets a test change state between the read and the lock.
	beforeTransition func(*cancelRunRepository)
}

func (repository *cancelRunRepository) ownsRun(tenantID, runID string) bool {
	return repository.run != nil && repository.run.TenantID == tenantID && repository.run.ID == runID
}

func (repository *cancelRunRepository) SelectProcessingRun(_ context.Context, tenantID, runID string) (entity.InferenceIngestionProcessingRun, error) {
	if !repository.ownsRun(tenantID, runID) {
		return entity.InferenceIngestionProcessingRun{}, errors.New(apiError.MissingRecord)
	}
	return *repository.run, nil
}

func (repository *cancelRunRepository) ListProcessingRunExecutions(_ context.Context, tenantID, runID string) ([]entity.InferenceIngestionProcessingJob, error) {
	if !repository.ownsRun(tenantID, runID) {
		return nil, nil
	}
	return append([]entity.InferenceIngestionProcessingJob(nil), repository.executions...), nil
}

func (repository *cancelRunRepository) SelectProcessingRunExecution(_ context.Context, _, _, candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	for _, execution := range repository.executions {
		if execution.CandidateID == candidateID && execution.ModelName == modelName {
			return execution, nil
		}
	}
	return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
}

func (repository *cancelRunRepository) SelectActiveProcessingRun(_ context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	if repository.run == nil || repository.run.TenantID != tenantID || repository.run.StudyInstanceUID != studyInstanceUID ||
		repository.run.Phase == entity.InferenceIngestionProcessingRunPhaseTerminal {
		return entity.InferenceIngestionProcessingRun{}, errors.New(apiError.MissingRecord)
	}
	return *repository.run, nil
}

func (repository *cancelRunRepository) SelectLatestStudyWideProcessingRun(_ context.Context, tenantID, studyInstanceUID string) (entity.InferenceIngestionProcessingRun, error) {
	if repository.run == nil || repository.run.TenantID != tenantID || repository.run.StudyInstanceUID != studyInstanceUID {
		return entity.InferenceIngestionProcessingRun{}, errors.New(apiError.MissingRecord)
	}
	return *repository.run, nil
}

func (repository *cancelRunRepository) applyAggregate() entity.InferenceIngestionProcessingRunExecutionCounts {
	aggregate := entity.AggregateInferenceIngestionProcessingRun(entity.InferenceIngestionProcessingRunAggregationInput{
		Run: *repository.run, Executions: repository.executions,
	})
	repository.run.Phase = aggregate.Phase
	repository.run.Outcome = aggregate.Outcome
	repository.run.AttentionRequired = aggregate.AttentionRequired
	repository.run.AttentionReasons = aggregate.AttentionReasons
	repository.run.StartedAt = aggregate.StartedAt
	repository.run.CompletedAt = aggregate.CompletedAt
	repository.run.Version++
	return aggregate.Counts
}

func (repository *cancelRunRepository) ApplyProcessingRunExecutionTransition(
	_ context.Context,
	data repositoryTypes.ApplyInferenceIngestionProcessingTransition,
) (repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult, error) {
	if repository.beforeTransition != nil {
		repository.beforeTransition(repository)
	}
	repository.transitions = append(repository.transitions, data)
	for index := range repository.executions {
		execution := &repository.executions[index]
		if execution.ID != data.ExecutionID {
			continue
		}
		ignored := repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
			Outcome: "ignored", Execution: *execution, Run: *repository.run,
		}
		if !execution.Status.CanTransitionTo(data.Status) {
			return ignored, nil
		}
		if data.OnlyIfCancellableBeforeCompute && !execution.IsCancellableBeforeCompute(entity.ProcessingRunExecutionStudyServiceJobMissing(repository.run.AttentionReasons, *execution)) {
			return ignored, nil
		}
		execution.Status = data.Status
		execution.ErrorMessage = data.ErrorMessage
		if data.StartedAt != nil {
			execution.StartedAt = data.StartedAt
		}
		if data.CompletedAt != nil {
			execution.CompletedAt = data.CompletedAt
		}
		if data.CancelledByUserID != "" {
			if repository.run.CancelledAt == nil {
				userID := data.CancelledByUserID
				repository.run.CancelledByUserID, repository.run.CancelledAt = &userID, data.CompletedAt
			}
			repository.run.DropAttentionResolvedByCancellation(repository.executions)
		}
		counts := repository.applyAggregate()
		return repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
			Outcome: "applied", Changed: true, Execution: *execution, Run: *repository.run, Counts: counts,
		}, nil
	}
	return repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{}, errors.New(apiError.MissingRecord)
}

func (repository *cancelRunRepository) UpdateProcessingRunAggregate(_ context.Context, data repositoryTypes.UpdateInferenceIngestionProcessingRunAggregate) (entity.InferenceIngestionProcessingRun, error) {
	if data.ExpectedVersion != repository.run.Version {
		return entity.InferenceIngestionProcessingRun{}, errors.New(apiError.DuplicateRecord)
	}
	repository.run.Phase = data.Phase
	repository.run.Outcome = data.Outcome
	repository.run.AttentionRequired = data.AttentionRequired
	repository.run.AttentionReasons = data.AttentionReasons
	repository.run.StartedAt = data.StartedAt
	repository.run.CompletedAt = data.CompletedAt
	repository.run.Version++
	return *repository.run, nil
}

func (repository *cancelRunRepository) CreateProcessingRunPlan(_ context.Context, data repositoryTypes.CreateInferenceIngestionProcessingRunPlan) (repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult, error) {
	repository.created = append(repository.created, data)
	return repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult{
		Run:     entity.InferenceIngestionProcessingRun{ID: data.Run.ID, RunTrigger: data.Run.RunTrigger},
		Created: true,
	}, nil
}

type recordingQuotaManager struct {
	allowAllInferenceQuotaManager
	refunded []serviceTypes.InferenceQuotaReservation
	released []serviceTypes.InferenceQuotaReservation
}

func (manager *recordingQuotaManager) Refund(_ context.Context, reservation serviceTypes.InferenceQuotaReservation) (serviceTypes.InferenceQuotaStatus, error) {
	manager.refunded = append(manager.refunded, reservation)
	return serviceTypes.InferenceQuotaStatus{}, nil
}

func (manager *recordingQuotaManager) Release(_ context.Context, reservation serviceTypes.InferenceQuotaReservation) (serviceTypes.InferenceQuotaStatus, error) {
	manager.released = append(manager.released, reservation)
	return serviceTypes.InferenceQuotaStatus{}, nil
}

func cancelExecution(id string, status entity.InferenceIngestionProcessingJobStatus, studyServiceJobID string) entity.InferenceIngestionProcessingJob {
	runID := "run-1"
	execution := entity.InferenceIngestionProcessingJob{
		ID: id, ProcessingRunID: &runID, CandidateID: "candidate-" + id, TenantID: "tenant-a",
		ModelName: "model-" + id, Status: status,
	}
	if studyServiceJobID != "" {
		execution.StudyServiceJobID = &studyServiceJobID
	}
	if status == entity.InferenceIngestionProcessingJobStatusCompleted {
		completedAt := time.Date(2026, time.November, 16, 9, 0, 0, 0, time.UTC)
		execution.StartedAt, execution.CompletedAt = &completedAt, &completedAt
	}
	return execution
}

func cancelFixture(
	trigger entity.InferenceIngestionProcessingRunTrigger,
	executions ...entity.InferenceIngestionProcessingJob,
) (*InferenceCommandService, *cancelRunRepository, *recordingWorklistNotificationPublisher) {
	run := entity.InferenceIngestionProcessingRun{
		ID: "run-1", TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 1, RunTrigger: trigger,
		Phase: entity.InferenceIngestionProcessingRunPhaseQueued, Version: 1,
	}
	repository := &cancelRunRepository{run: &run, executions: executions}
	// Start from the state the aggregate would have persisted.
	repository.applyAggregate()
	publisher := &recordingWorklistNotificationPublisher{}
	service := &InferenceCommandService{
		InferenceProcessingRunRepositoryInterface: repository,
		WorklistNotificationPublisherInterface:    publisher,
	}
	return service, repository, publisher
}

func cancelRun(service *InferenceCommandService) (serviceTypes.ProcessingRunDetail, error) {
	return service.CancelProcessingRun(context.Background(), serviceTypes.CancelProcessingRun{
		TenantID: " tenant-a ", RunID: " run-1 ", UserID: " user-a ",
	})
}

func executionStatuses(executions []entity.InferenceIngestionProcessingJob) map[string]entity.InferenceIngestionProcessingJobStatus {
	statuses := make(map[string]entity.InferenceIngestionProcessingJobStatus, len(executions))
	for _, execution := range executions {
		statuses[execution.ID] = execution.Status
	}
	return statuses
}

func TestCancelProcessingRunCancelsWaitingModelsOfAPartialRun(t *testing.T) {
	service, repository, publisher := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("a", entity.InferenceIngestionProcessingJobStatusCompleted, "job-a"),
		cancelExecution("b", entity.InferenceIngestionProcessingJobStatusCompleted, "job-b"),
		cancelExecution("c", entity.InferenceIngestionProcessingJobStatusCompleted, "job-c"),
		cancelExecution("d", entity.InferenceIngestionProcessingJobStatusPending, ""),
		cancelExecution("e", entity.InferenceIngestionProcessingJobStatusPending, ""),
		cancelExecution("f", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	repository.run.AttentionRequired = true
	repository.run.AttentionReasons = entity.InferenceIngestionProcessingRunAttentionReasons{
		{Code: entity.InferenceIngestionProcessingRunAttentionPendingStale},
		{Code: entity.InferenceIngestionProcessingRunAttentionExpectedJobMissing},
	}

	detail, err := cancelRun(service)

	require.NoError(t, err)
	require.Equal(t, map[string]entity.InferenceIngestionProcessingJobStatus{
		"a": entity.InferenceIngestionProcessingJobStatusCompleted,
		"b": entity.InferenceIngestionProcessingJobStatusCompleted,
		"c": entity.InferenceIngestionProcessingJobStatusCompleted,
		"d": entity.InferenceIngestionProcessingJobStatusCancelled,
		"e": entity.InferenceIngestionProcessingJobStatusCancelled,
		"f": entity.InferenceIngestionProcessingJobStatusCancelled,
	}, executionStatuses(repository.executions))

	// The run reached its terminal phase through the ordinary transition.
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, detail.Phase)
	require.NotNil(t, detail.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomePartialSuccess, *detail.Outcome)
	require.Equal(t, 3, detail.Completed)
	require.Equal(t, 3, detail.Cancelled)
	require.Zero(t, detail.Active)
	require.False(t, detail.Cancellable)
	require.NotNil(t, detail.CancelledAt)
	require.Empty(t, detail.WaitingReason)
	// The stale flags only concerned the cancelled executions.
	require.False(t, detail.AttentionRequired)
	require.Empty(t, detail.AttentionReasons)

	// Who and when.
	require.Equal(t, "user-a", *repository.run.CancelledByUserID)
	require.WithinDuration(t, time.Now(), *repository.run.CancelledAt, time.Minute)

	require.Len(t, repository.transitions, 3)
	for _, transition := range repository.transitions {
		require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, transition.Status)
		require.True(t, transition.OnlyIfCancellableBeforeCompute)
		require.Equal(t, "user-a", transition.CancelledByUserID)
		require.Equal(t, "Cancelled by user", *transition.ErrorMessage)
		require.NotNil(t, transition.CompletedAt)
		require.Nil(t, transition.EventID)
	}

	// One committed worklist event per cancelled execution; the last is terminal.
	require.Len(t, publisher.notifications, 3)
	last := publisher.notifications[2]
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, last.Phase)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomePartialSuccess, *last.Outcome)
	require.Equal(t, 3, last.CancelledModels)
	require.Equal(t, 3, last.CompletedModels)
	require.False(t, last.AttentionRequired)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, last.Status)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseQueued, publisher.notifications[0].Phase)
}

func TestCancelProcessingRunWithoutCompletedModelEndsCancelledAndRefundsQuota(t *testing.T) {
	service, repository, publisher := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerViewerRequest,
		cancelExecution("a", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	userID := "user-a"
	repository.run.RequestedByUserID = &userID
	quota := &recordingQuotaManager{}
	service.InferenceQuotaManagerInterface = quota

	detail, err := cancelRun(service)

	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, detail.Phase)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomeCancelled, *detail.Outcome)
	require.Equal(t, 1, detail.Cancelled)
	require.Len(t, publisher.notifications, 1)
	// Nothing was computed: the reserved unit goes back to the requester.
	require.Len(t, quota.refunded, 1)
	require.Equal(t, "run-1", quota.refunded[0].ReservationID)
	require.Empty(t, quota.released)
}

func TestCancelProcessingRunLetsARunningModelFinishAndRecordItsResult(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("running", entity.InferenceIngestionProcessingJobStatusRunning, "job-running"),
		cancelExecution("dispatched", entity.InferenceIngestionProcessingJobStatusQueued, "job-dispatched"),
		cancelExecution("undispatched", entity.InferenceIngestionProcessingJobStatusQueued, ""),
		cancelExecution("pending", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)

	detail, err := cancelRun(service)

	require.NoError(t, err)
	require.Equal(t, map[string]entity.InferenceIngestionProcessingJobStatus{
		// Handed to study-service: not interrupted.
		"running":      entity.InferenceIngestionProcessingJobStatusRunning,
		"dispatched":   entity.InferenceIngestionProcessingJobStatusQueued,
		"undispatched": entity.InferenceIngestionProcessingJobStatusCancelled,
		"pending":      entity.InferenceIngestionProcessingJobStatusCancelled,
	}, executionStatuses(repository.executions))
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseProcessing, detail.Phase)
	require.Nil(t, detail.Outcome)
	require.Equal(t, 2, detail.Active)
	require.False(t, detail.Cancellable)
	require.NotNil(t, detail.CancelledAt)

	// The models left to finish report through the same transition and the
	// run then ends with their results kept.
	completedAt := time.Now().UTC()
	for _, id := range []string{"running", "dispatched"} {
		_, err = repository.ApplyProcessingRunExecutionTransition(context.Background(), repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID: "tenant-a", ProcessingRunID: "run-1", ExecutionID: id,
			Status: entity.InferenceIngestionProcessingJobStatusCompleted, CompletedAt: &completedAt,
		})
		require.NoError(t, err)
	}
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, repository.run.Phase)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomePartialSuccess, *repository.run.Outcome)

	// Repeating the request on the ended run changes nothing.
	transitions := len(repository.transitions)
	again, err := cancelRun(service)
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, again.Phase)
	require.Len(t, repository.transitions, transitions)
}

func TestCancelProcessingRunCancelsAQueuedModelStudyServiceLost(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("done", entity.InferenceIngestionProcessingJobStatusCompleted, "job-done"),
		cancelExecution("lost", entity.InferenceIngestionProcessingJobStatusQueued, "job-lost"),
	)
	repository.run.AttentionRequired = true
	repository.run.AttentionReasons = entity.InferenceIngestionProcessingRunAttentionReasons{
		{Code: entity.InferenceIngestionProcessingRunAttentionQueueStale},
		{Code: entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing, StudyServiceJobIDs: []string{"job-lost"}},
	}

	detail, err := cancelRun(service)

	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, repository.executions[1].Status)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, detail.Phase)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomePartialSuccess, *detail.Outcome)
	require.False(t, detail.AttentionRequired)
}

func TestCancelProcessingRunRejectsARunThatIsOnlyComputing(t *testing.T) {
	service, repository, publisher := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerViewerRequest,
		cancelExecution("running", entity.InferenceIngestionProcessingJobStatusRunning, "job-running"),
	)

	_, err := cancelRun(service)

	require.EqualError(t, err, apiError.ProcessingRunNotCancellable)
	require.Empty(t, repository.transitions)
	require.Empty(t, publisher.notifications)
	require.Nil(t, repository.run.CancelledAt)
}

func TestCancelProcessingRunIsIdempotent(t *testing.T) {
	t.Run("already cancelled run with a model still running", func(t *testing.T) {
		service, repository, publisher := cancelFixture(
			entity.InferenceIngestionProcessingRunTriggerAuto,
			cancelExecution("running", entity.InferenceIngestionProcessingJobStatusRunning, "job-running"),
			cancelExecution("pending", entity.InferenceIngestionProcessingJobStatusPending, ""),
		)
		first, err := cancelRun(service)
		require.NoError(t, err)
		firstCancelledAt := *repository.run.CancelledAt

		second, err := cancelRun(service)

		require.NoError(t, err)
		require.Equal(t, first.Phase, second.Phase)
		require.Equal(t, first.Version, second.Version)
		require.Len(t, repository.transitions, 1)
		require.Len(t, publisher.notifications, 1)
		require.Equal(t, firstCancelledAt, *repository.run.CancelledAt)
	})

	t.Run("run that ended on its own", func(t *testing.T) {
		service, repository, publisher := cancelFixture(
			entity.InferenceIngestionProcessingRunTriggerAuto,
			cancelExecution("a", entity.InferenceIngestionProcessingJobStatusCompleted, "job-a"),
		)

		detail, err := cancelRun(service)

		require.NoError(t, err)
		require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, detail.Phase)
		require.Equal(t, entity.InferenceIngestionProcessingRunOutcomeSuccess, *detail.Outcome)
		require.Nil(t, detail.CancelledAt)
		require.Empty(t, repository.transitions)
		require.Empty(t, publisher.notifications)
	})
}

func TestCancelProcessingRunIsTenantScoped(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("pending", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)

	for name, input := range map[string]serviceTypes.CancelProcessingRun{
		"unknown run":  {TenantID: "tenant-a", RunID: "run-missing", UserID: "user-a"},
		"other tenant": {TenantID: "tenant-b", RunID: "run-1", UserID: "user-b"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := service.CancelProcessingRun(context.Background(), input)
			require.EqualError(t, err, apiError.MissingRecord)
		})
	}
	for name, input := range map[string]serviceTypes.CancelProcessingRun{
		"missing tenant": {RunID: "run-1", UserID: "user-a"},
		"missing run":    {TenantID: "tenant-a", UserID: "user-a"},
		"missing user":   {TenantID: "tenant-a", RunID: "run-1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := service.CancelProcessingRun(context.Background(), input)
			require.EqualError(t, err, apiError.InvalidPayload)
		})
	}
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusPending, repository.executions[0].Status)
}

func TestCancelProcessingRunLeavesAModelDispatchedMeanwhile(t *testing.T) {
	service, repository, publisher := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("racing", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	attention := entity.InferenceIngestionProcessingRunAttentionReasons{{Code: entity.InferenceIngestionProcessingRunAttentionPendingStale}}
	repository.run.AttentionRequired, repository.run.AttentionReasons = true, attention
	// The dispatcher hands the execution to study-service after the
	// cancellation read it as pending, before the transition locks it.
	repository.beforeTransition = func(repository *cancelRunRepository) {
		jobID := "job-racing"
		repository.executions[0].Status = entity.InferenceIngestionProcessingJobStatusQueued
		repository.executions[0].StudyServiceJobID = &jobID
	}

	// Nothing was cancelled, and neither this request nor the next claims it.
	for range 2 {
		_, err := cancelRun(service)
		require.EqualError(t, err, apiError.ProcessingRunNotCancellable)
	}
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, repository.executions[0].Status)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseQueued, repository.run.Phase)
	require.Empty(t, publisher.notifications)
	// The run is not marked: a mark would keep automatic processing from the
	// study and refund the quota of a run that computes.
	require.Nil(t, repository.run.CancelledAt)
	require.Nil(t, repository.run.CancelledByUserID)
	require.Equal(t, attention, repository.run.AttentionReasons)
}

func TestAutomaticIngestionDoesNotRecreateAUserCancelledRun(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("done", entity.InferenceIngestionProcessingJobStatusCompleted, "job-done"),
		cancelExecution("growing", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	candidate := entity.InferenceIngestionCandidate{
		ID: "candidate-growing", TenantID: "tenant-a", IngestionJobID: "ingestion-job-growing",
		StudyInstanceUID: "1.2.3", Status: entity.InferenceIngestionCandidateStatusRetrieved,
	}
	ingestionJob := entity.InferenceIngestionJob{
		ID: "ingestion-job-growing", TenantID: "tenant-a", ModelName: "model-growing", DICOMModality: "XA",
	}
	service.InferenceQueryRepositoryInterface = &processingRunPlannerQueryRepository{
		candidates: []entity.InferenceIngestionCandidate{candidate},
		jobs:       map[string]entity.InferenceIngestionJob{ingestionJob.ID: ingestionJob},
	}
	commandRepository := &cancelCandidateCommandRepository{}
	service.InferenceCommandRepositoryInterface = commandRepository
	planInput := serviceTypes.CreateStudyProcessingRun{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"}

	_, err := cancelRun(service)
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, repository.run.Phase)

	// The study's remaining candidate later becomes stable and is retrieved.
	_, err = service.CreateAutomaticStudyProcessingRun(context.Background(), planInput)
	require.ErrorIs(t, err, errAutomaticProcessingSuppressedByCancellation)
	require.Empty(t, repository.created)

	// The retrieval worker treats the suppression as handled, not as a failure.
	err = service.persistCandidateRetrievalResult(context.Background(), ingestionJob, candidate, candidateRetrievalResult{
		Outcome: candidateRetrievalOutcomeLocal,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"candidate-growing"}, commandRepository.retrieved)
	require.Empty(t, repository.created)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, repository.executions[1].Status)
}

func TestAutomaticIngestionDoesNotDispatchCancelledModelsOfAStillActiveRun(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("running", entity.InferenceIngestionProcessingJobStatusRunning, "job-running"),
		cancelExecution("growing", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	_, err := cancelRun(service)
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseProcessing, repository.run.Phase)

	// The active run is reused, not replaced...
	plan, err := service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
	})
	require.NoError(t, err)
	require.False(t, plan.Created)
	require.Equal(t, "run-1", plan.Run.ID)
	require.Empty(t, repository.created)

	// ...and its cancelled execution is no longer eligible for dispatch.
	shouldDispatch, _, err := service.shouldDispatchCommittedProcessingExecution(
		context.Background(),
		entity.InferenceIngestionCandidate{ID: "candidate-growing", TenantID: "tenant-a"},
		entity.InferenceIngestionJob{ModelName: "model-growing"},
		"run-1", "", serviceTypes.DispatchStudyIntentAutomatic,
	)
	require.NoError(t, err)
	require.False(t, shouldDispatch)
}

func TestManualReprocessStillWorksAfterAUserCancellation(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("pending", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	_, err := cancelRun(service)
	require.NoError(t, err)

	// A manual plan does not consult the cancellation; it fails later, on the
	// missing user, only after passing the point where automatic plans stop.
	service.InferenceQueryRepositoryInterface = &processingRunPlannerQueryRepository{}
	_, err = service.CreateManualStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
	})
	require.NotErrorIs(t, err, errAutomaticProcessingSuppressedByCancellation)
	require.EqualError(t, err, apiError.MissingRecord)
	require.Empty(t, repository.created)
}

type cancelCandidateCommandRepository struct {
	domainRepository.InferenceCommandRepositoryInterface
	retrieved []string
}

func (repository *cancelCandidateCommandRepository) MarkCandidateRetrievedWithContext(data repositoryTypes.UpdateCandidateRetrievalState) error {
	repository.retrieved = append(repository.retrieved, data.ID)
	return nil
}

func TestUserCancelledRunOutcome(t *testing.T) {
	cancelledAt := time.Date(2026, time.November, 16, 10, 0, 0, 0, time.UTC)
	statuses := func(values ...entity.InferenceIngestionProcessingJobStatus) []entity.InferenceIngestionProcessingJob {
		executions := make([]entity.InferenceIngestionProcessingJob, 0, len(values))
		for _, status := range values {
			executions = append(executions, entity.InferenceIngestionProcessingJob{Status: status})
		}
		return executions
	}
	const (
		completed = entity.InferenceIngestionProcessingJobStatusCompleted
		cancelled = entity.InferenceIngestionProcessingJobStatusCancelled
		failed    = entity.InferenceIngestionProcessingJobStatusFailed
		skipped   = entity.InferenceIngestionProcessingJobStatusSkipped
		running   = entity.InferenceIngestionProcessingJobStatusRunning
	)

	for _, test := range []struct {
		name          string
		userCancelled bool
		executions    []entity.InferenceIngestionProcessingJob
		phase         entity.InferenceIngestionProcessingRunPhase
		outcome       entity.InferenceIngestionProcessingRunOutcome
	}{
		{"some completed, rest cancelled", true, statuses(completed, completed, cancelled), entity.InferenceIngestionProcessingRunPhaseTerminal, entity.InferenceIngestionProcessingRunOutcomePartialSuccess},
		{"all cancelled", true, statuses(cancelled, cancelled), entity.InferenceIngestionProcessingRunPhaseTerminal, entity.InferenceIngestionProcessingRunOutcomeCancelled},
		{"cancelled with failed and skipped, none completed", true, statuses(cancelled, failed, skipped), entity.InferenceIngestionProcessingRunPhaseTerminal, entity.InferenceIngestionProcessingRunOutcomeCancelled},
		{"cancelled while one still runs", true, statuses(cancelled, running), entity.InferenceIngestionProcessingRunPhaseProcessing, ""},
		{"cancel requested but everything completed", true, statuses(completed, completed), entity.InferenceIngestionProcessingRunPhaseTerminal, entity.InferenceIngestionProcessingRunOutcomeSuccess},
		{"study-service cancellation without a user keeps the earlier rule", false, statuses(cancelled, failed), entity.InferenceIngestionProcessingRunPhaseTerminal, entity.InferenceIngestionProcessingRunOutcomeFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := entity.InferenceIngestionProcessingRun{ID: "run-1"}
			if test.userCancelled {
				run.CancelledAt = &cancelledAt
			}

			aggregate := entity.AggregateInferenceIngestionProcessingRun(entity.InferenceIngestionProcessingRunAggregationInput{
				Run: run, Executions: test.executions,
			})

			require.Equal(t, test.phase, aggregate.Phase)
			if test.outcome == "" {
				require.Nil(t, aggregate.Outcome)
				return
			}
			require.NotNil(t, aggregate.Outcome)
			require.Equal(t, test.outcome, *aggregate.Outcome)
		})
	}
}

// STUDY_SERVICE_JOB_MISSING is recorded for the jobs study-service lost. A
// queued execution whose job study-service still has is waiting normally and
// is not cancelled with the lost one: its result would be ignored.
func TestCancelProcessingRunCancelsOnlyTheQueuedModelWhoseJobIsMissing(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("lost", entity.InferenceIngestionProcessingJobStatusQueued, "job-lost"),
		cancelExecution("valid", entity.InferenceIngestionProcessingJobStatusQueued, "job-valid"),
	)
	repository.run.AttentionRequired = true
	repository.run.AttentionReasons = entity.InferenceIngestionProcessingRunAttentionReasons{
		{Code: entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing, StudyServiceJobIDs: []string{"job-lost"}},
	}

	detail, err := cancelRun(service)

	require.NoError(t, err)
	require.Equal(t, map[string]entity.InferenceIngestionProcessingJobStatus{
		"lost":  entity.InferenceIngestionProcessingJobStatusCancelled,
		"valid": entity.InferenceIngestionProcessingJobStatusQueued,
	}, executionStatuses(repository.executions))
	require.Len(t, repository.transitions, 1)
	require.Equal(t, 1, detail.Active)
}

// A reason written before job IDs were recorded names no execution: a queued
// execution already handed to study-service is left to finish.
func TestCancelProcessingRunLeavesDispatchedModelsWhenTheMissingReasonNamesNoJob(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("queued", entity.InferenceIngestionProcessingJobStatusQueued, "job-queued"),
	)
	repository.run.AttentionReasons = entity.InferenceIngestionProcessingRunAttentionReasons{
		{Code: entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing},
	}

	_, err := cancelRun(service)

	require.EqualError(t, err, apiError.ProcessingRunNotCancellable)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, repository.executions[0].Status)
}

// A dispatch attempt that never ends does not keep the user from cancelling:
// the row decides, and what the attempt records later changes nothing.
func TestCancelProcessingRunDoesNotWaitForeverForADispatchAttempt(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("stuck", entity.InferenceIngestionProcessingJobStatusPending, ""),
		cancelExecution("free", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	defer studyServiceDispatchHandoffs.acquire(studyServiceDispatchKey("tenant-a", "run-1", "candidate-stuck", "model-stuck"))()
	started := time.Now()

	detail, err := cancelRun(service)

	require.NoError(t, err)
	require.Less(t, time.Since(started), processingRunCancelHandoffWait+2*time.Second)
	require.Equal(t, 2, detail.Cancelled)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, detail.Phase)

	require.NoError(t, service.recordAcceptedDispatch(
		context.Background(), entity.InferenceIngestionCandidate{ID: "candidate-stuck", TenantID: "tenant-a"},
		entity.InferenceIngestionJob{ModelName: "model-stuck"}, "run-1", "stuck", "US", "job-late",
	))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCancelled, repository.executions[0].Status)
}

// The dispatch takes the execution before checking it is still pending, so a
// dispatch that starts while a cancellation holds it sends nothing.
func TestDispatchHandoffLockSerializesDispatchAndCancellation(t *testing.T) {
	lock := &dispatchHandoffLock{held: map[string]*dispatchHandoff{}}
	release, ok := lock.tryAcquire("k")
	require.True(t, ok)
	_, ok = lock.tryAcquire("k")
	require.False(t, ok)

	acquired := make(chan struct{})
	go func() {
		releaseDispatch := lock.acquire("k")
		close(acquired)
		releaseDispatch()
	}()
	select {
	case <-acquired:
		t.Fatal("dispatch took the execution while the cancellation held it")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	<-acquired
	require.Eventually(t, func() bool {
		lock.mu.Lock()
		defer lock.mu.Unlock()
		return len(lock.held) == 0
	}, time.Second, time.Millisecond)
	_, ok = lock.tryAcquire("k")
	require.True(t, ok)
}

// One attempt in flight does not leave the other models free to go: they are
// held first, whatever their order.
func TestCancelHoldsIdleModelsWhileItWaitsForABusyOne(t *testing.T) {
	busy := cancelExecution("busy", entity.InferenceIngestionProcessingJobStatusPending, "")
	idle := cancelExecution("idle", entity.InferenceIngestionProcessingJobStatusPending, "")
	key := func(execution entity.InferenceIngestionProcessingJob) string {
		return studyServiceDispatchKey("tenant-a", "run-1", execution.CandidateID, execution.ModelName)
	}
	attemptEnds := studyServiceDispatchHandoffs.acquire(key(busy))
	held := make(chan func(), 1)
	go func() {
		held <- holdStudyServiceDispatches("tenant-a", "run-1", []entity.InferenceIngestionProcessingJob{busy, idle})
	}()
	require.Eventually(t, func() bool {
		release, free := studyServiceDispatchHandoffs.tryAcquire(key(idle))
		if free {
			release()
		}
		return !free
	}, time.Second, 5*time.Millisecond, "the idle model can still be dispatched")

	attemptEnds()
	(<-held)()
	for _, execution := range []entity.InferenceIngestionProcessingJob{busy, idle} {
		release, free := studyServiceDispatchHandoffs.tryAcquire(key(execution))
		require.True(t, free, execution.ID)
		release()
	}
}

// Two attempts in flight are waited for together: the second is taken when it
// ends, not when the first one's wait is over and it already tries again.
func TestCancelTakesEveryBusyModelWhenItsAttemptEnds(t *testing.T) {
	stuck := cancelExecution("stuck", entity.InferenceIngestionProcessingJobStatusPending, "")
	brief := cancelExecution("brief", entity.InferenceIngestionProcessingJobStatusPending, "")
	key := func(execution entity.InferenceIngestionProcessingJob) string {
		return studyServiceDispatchKey("tenant-a", "run-1", execution.CandidateID, execution.ModelName)
	}
	stuckEnds, briefEnds := studyServiceDispatchHandoffs.acquire(key(stuck)), studyServiceDispatchHandoffs.acquire(key(brief))
	held := make(chan func(), 1)
	go func() {
		held <- holdStudyServiceDispatches("tenant-a", "run-1", []entity.InferenceIngestionProcessingJob{stuck, brief})
	}()
	time.Sleep(50 * time.Millisecond)
	briefEnds()
	time.Sleep(50 * time.Millisecond)
	release, free := studyServiceDispatchHandoffs.tryAcquire(key(brief))
	if free {
		release()
	}
	stuckEnds()
	(<-held)()
	require.False(t, free, "the next attempt of the second model got in")
}

// accessLookups counts what deciding on a role costs.
type accessLookups struct {
	resultModelsRepository
	dockerTypes.DockerSDKInterface
	calls, probes int
	jobsErr       error
}

func (lookups *accessLookups) SelectInferenceModels(ctx context.Context, tenantID string) ([]entity.InferenceModel, error) {
	lookups.calls++
	return lookups.resultModelsRepository.SelectInferenceModels(ctx, tenantID)
}

func (lookups *accessLookups) SelectInferenceIngestionJobs(*string) ([]entity.InferenceIngestionJob, error) {
	return nil, lookups.jobsErr
}

func (lookups *accessLookups) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	lookups.probes++
	return dockerTypes.GetContainerInfoResult{}, errors.New("not running")
}

func restrictedCancelFixture(executions ...entity.InferenceIngestionProcessingJob) (*InferenceCommandService, *cancelRunRepository, *accessLookups) {
	registration := func(name string) entity.InferenceModel {
		return entity.InferenceModel{ID: "reg-" + name, TenantID: "tenant-a", Name: name, ContainerID: "c-" + name, DockerImage: "img",
			Deployment: &entity.InferenceModelDeployment{ContainerID: "c-" + name, ImageReference: "img", ArtifactModelID: "id-" + name}}
	}
	service, repository, _ := cancelFixture(entity.InferenceIngestionProcessingRunTriggerAuto, executions...)
	lookups := &accessLookups{resultModelsRepository: resultModelsRepository{inferenceModelsQueryRepository{models: []entity.InferenceModel{
		registration("model-a"), registration("model-b"),
		{ID: "reg-c", TenantID: "tenant-a", Name: "model-c", ContainerID: "c-c"}, // modelId not known
	}}}}
	service.ModelAccess = &InferenceQueryService{
		InferenceQueryRepositoryInterface: lookups, DockerSDKInterface: lookups, DockerInferenceAPIInterface: silentModels{},
	}
	return service, repository, lookups
}

type silentModels struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
}

func cancelAs(service *InferenceCommandService, role accessEntity.CustomRole) (serviceTypes.ProcessingRunDetail, error) {
	access := accessEntity.ForRole("USER", &role)
	return service.CancelProcessingRun(context.Background(), serviceTypes.CancelProcessingRun{
		TenantID: "tenant-a", RunID: "run-1", UserID: "user-a", AllowModelName: access.AllowsModelName, AllowModel: access.AllowsModel,
	})
}

// A run is cancelled as a whole: a role that lacks one of the models it would
// cancel is refused and nothing changes.
func TestCancelProcessingRunNeedsEveryModelItWouldCancel(t *testing.T) {
	const (
		pending   = entity.InferenceIngestionProcessingJobStatusPending
		running   = entity.InferenceIngestionProcessingJobStatusRunning
		cancelled = entity.InferenceIngestionProcessingJobStatusCancelled
	)
	only := func(ids ...string) accessEntity.CustomRole { return accessEntity.CustomRole{ModelIDs: ids} }
	for _, test := range []struct {
		name       string
		research   string
		role       accessEntity.CustomRole
		a, b       entity.InferenceIngestionProcessingJobStatus
		wantA      entity.InferenceIngestionProcessingJobStatus
		wantErr    string
		modelNameB string
	}{
		{name: "both models", role: only("id-model-a", "id-model-b"), a: pending, b: pending, wantA: cancelled},
		{name: "one of two", role: only("id-model-a"), a: pending, b: pending, wantA: pending, wantErr: apiError.ForbiddenAccess},
		{name: "neither", role: only("id-other"), a: pending, b: pending, wantA: pending, wantErr: apiError.ForbiddenAccess},
		{name: "the other model already computes", role: only("id-model-a"), a: pending, b: running, wantA: cancelled},
		{name: "research-only model by its modelId", research: "id-model-b", role: accessEntity.CustomRole{AllModels: true}, a: pending, b: pending, wantA: pending, wantErr: apiError.ForbiddenAccess},
		{name: "research-only model by its name", research: "model-b", role: accessEntity.CustomRole{AllModels: true}, a: pending, b: pending, wantA: pending, wantErr: apiError.ForbiddenAccess},
		{name: "modelId not known", research: "id-hidden", role: accessEntity.CustomRole{AllModels: true}, a: pending, b: pending, modelNameB: "model-c", wantA: pending, wantErr: apiError.AccessUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.research != "" {
				t.Setenv("PACS_RESEARCH_MODEL_IDS", test.research)
			}
			jobID := ""
			if test.b == running {
				jobID = "job-b"
			}
			executionB := cancelExecution("b", test.b, jobID)
			if test.modelNameB != "" {
				executionB.ModelName = test.modelNameB
			}
			service, repository, lookups := restrictedCancelFixture(cancelExecution("a", test.a, ""), executionB)

			detail, err := cancelAs(service, test.role)

			require.Equal(t, test.wantA, repository.executions[0].Status)
			require.Zero(t, lookups.probes, "no container is asked")
			require.LessOrEqual(t, lookups.calls, 1)
			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				require.Equal(t, serviceTypes.ProcessingRunDetail{}, detail)
				require.Equal(t, test.b, repository.executions[1].Status)
				require.Nil(t, repository.run.CancelledAt)
				require.Empty(t, repository.transitions)
				return
			}
			require.NoError(t, err)
			require.False(t, detail.Cancellable, "nothing is left to cancel")
		})
	}
}

func TestCancelProcessingRunCannotDecideWithoutTheRegistrations(t *testing.T) {
	role := accessEntity.CustomRole{ModelIDs: []string{"id-model-a"}}
	for name, breakLookup := range map[string]func(*InferenceCommandService, *accessLookups){
		"registrations": func(_ *InferenceCommandService, lookups *accessLookups) {
			lookups.err = errors.New("firestore unavailable")
		},
		"ingestion jobs": func(_ *InferenceCommandService, lookups *accessLookups) {
			lookups.jobsErr = errors.New(apiError.DatabaseError)
		},
		"not wired": func(service *InferenceCommandService, _ *accessLookups) { service.ModelAccess = nil },
	} {
		t.Run(name, func(t *testing.T) {
			service, repository, lookups := restrictedCancelFixture(cancelExecution("a", entity.InferenceIngestionProcessingJobStatusPending, ""))
			breakLookup(service, lookups)
			_, err := cancelAs(service, role)
			require.EqualError(t, err, apiError.AccessUnavailable)
			require.Empty(t, repository.transitions)
		})
	}

	// With nothing to cancel there is nothing to decide.
	service, _, lookups := restrictedCancelFixture(cancelExecution("a", entity.InferenceIngestionProcessingJobStatusCompleted, "job-a"))
	_, err := cancelAs(service, role)
	require.NoError(t, err)
	require.Zero(t, lookups.calls+lookups.probes)
}

// An earlier cancellation does not make a success of a later one whose own
// target was taken by study-service meanwhile.
func TestCancelProcessingRunDoesNotClaimAnEarlierCancellation(t *testing.T) {
	service, repository, _ := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("earlier", entity.InferenceIngestionProcessingJobStatusCancelled, ""),
		cancelExecution("racing", entity.InferenceIngestionProcessingJobStatusPending, ""),
	)
	cancelledAt := time.Now().UTC()
	repository.run.CancelledAt = &cancelledAt
	repository.beforeTransition = func(repository *cancelRunRepository) {
		jobID := "job-racing"
		repository.executions[1].Status, repository.executions[1].StudyServiceJobID = entity.InferenceIngestionProcessingJobStatusQueued, &jobID
	}
	_, err := cancelRun(service)
	require.EqualError(t, err, apiError.ProcessingRunNotCancellable)

	// Asked again there is nothing left to cancel: the current state.
	detail, err := cancelRun(service)
	require.NoError(t, err)
	require.Equal(t, 1, detail.Cancelled)
}

// betweenReadsRepository changes the run between the first read of a
// cancellation and the read it makes once it holds the dispatches.
type betweenReadsRepository struct {
	*cancelRunRepository
	reads  int
	change func(*cancelRunRepository)
}

func (repository *betweenReadsRepository) SelectProcessingRun(ctx context.Context, tenantID, runID string) (entity.InferenceIngestionProcessingRun, error) {
	if repository.reads++; repository.reads == 2 {
		repository.change(repository.cancelRunRepository)
	}
	return repository.cancelRunRepository.SelectProcessingRun(ctx, tenantID, runID)
}

// The model asked for was sent meanwhile, and the job of another one was found
// lost: that one is cancelled, so the answer is a success.
func TestCancelProcessingRunAnswersForAModelThatJoinedOnTheSecondRead(t *testing.T) {
	service, repository, publisher := cancelFixture(
		entity.InferenceIngestionProcessingRunTriggerAuto,
		cancelExecution("asked", entity.InferenceIngestionProcessingJobStatusPending, ""),
		cancelExecution("lost", entity.InferenceIngestionProcessingJobStatusQueued, "job-lost"),
	)
	service.InferenceProcessingRunRepositoryInterface = &betweenReadsRepository{
		cancelRunRepository: repository,
		change: func(repository *cancelRunRepository) {
			jobID := "job-asked"
			repository.executions[0].Status, repository.executions[0].StudyServiceJobID = entity.InferenceIngestionProcessingJobStatusQueued, &jobID
			repository.run.AttentionRequired = true
			repository.run.AttentionReasons = entity.InferenceIngestionProcessingRunAttentionReasons{
				{Code: entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing, StudyServiceJobIDs: []string{"job-lost"}},
			}
		},
	}

	detail, err := cancelRun(service)

	require.Equal(t, map[string]entity.InferenceIngestionProcessingJobStatus{
		"asked": entity.InferenceIngestionProcessingJobStatusQueued,
		"lost":  entity.InferenceIngestionProcessingJobStatusCancelled,
	}, executionStatuses(repository.executions))
	require.Len(t, publisher.notifications, 1)
	require.NoError(t, err)
	require.Equal(t, 1, detail.Cancelled)
	require.Equal(t, 1, detail.Active)
	require.NotNil(t, detail.CancelledAt)
}

func (repository *cancelRunRepository) ViewerRunActiveForModel(context.Context, string, string, string) (bool, error) {
	return false, nil
}

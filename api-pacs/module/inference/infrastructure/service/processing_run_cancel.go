package service

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

// processingRunCancelledByUserMessage is stored on each execution a user
// cancellation ended, next to the run's cancelled_by_user_id/cancelled_at.
const processingRunCancelledByUserMessage = "Cancelled by user"

// processingRunCancelHandoffWait bounds how long a cancellation waits for the
// dispatch attempts in flight: one attempt and the write of its answer.
const processingRunCancelHandoffWait = studyServiceDispatchAttemptTimeout + time.Second

// errAutomaticProcessingSuppressedByCancellation stops automatic ingestion
// from planning a new run for a study whose latest study-wide run a user
// cancelled. A manual reprocess or a viewer run is not affected, and a later
// manual reprocess lifts the suppression because it becomes the latest run.
var errAutomaticProcessingSuppressedByCancellation = errors.New(
	"automatic processing suppressed: the latest study run was cancelled by a user",
)

// CancelProcessingRun cancels every execution of the run that has not started
// computing and lets the run reach its terminal phase through the ordinary
// execution transition. Executions already handed to study-service are left to
// finish and record their result; when that is all that remains, the answer is
// ProcessingRunNotCancellable. The run is missing for a user who may not read
// its study, as it is for the run detail. A run is cancelled as a whole: the
// user must be allowed every model it would cancel, otherwise the answer is
// ForbiddenAccess and nothing changes. Cancelling a terminal or
// already-cancelled run returns its current state.
func (service *InferenceCommandService) CancelProcessingRun(ctx context.Context, data types.CancelProcessingRun) (types.ProcessingRunDetail, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	runID := strings.TrimSpace(data.RunID)
	userID := strings.TrimSpace(data.UserID)
	if tenantID == "" || runID == "" || userID == "" {
		return types.ProcessingRunDetail{}, errors.New(apiError.InvalidPayload)
	}

	run, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(ctx, tenantID, runID)
	if err != nil {
		return types.ProcessingRunDetail{}, err
	}
	if err := requireStudyResultsVisible(ctx, service.ResultVisibility, tenantID, run.StudyInstanceUID); err != nil {
		return types.ProcessingRunDetail{}, err
	}
	executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, runID)
	if err != nil {
		return types.ProcessingRunDetail{}, err
	}
	requested := entity.CancellableProcessingRunExecutions(run, executions)
	if len(requested) == 0 {
		return processingRunCancelResult(run, executions, nil)
	}
	authorize, err := service.cancelAuthorization(ctx, tenantID, data)
	if err != nil {
		return types.ProcessingRunDetail{}, err
	}
	if err := authorize(requested); err != nil {
		return types.ProcessingRunDetail{}, err
	}

	// From here on the cancellation completes even if the caller goes away.
	ctx = context.WithoutCancel(ctx)

	// Keep the dispatches from sending what is about to be cancelled, then
	// read what the attempts in flight did.
	defer takeProcessingRunCancellationTurn(tenantID, runID)()
	defer holdStudyServiceDispatches(tenantID, runID, requested)()
	if run, executions, err = service.loadProcessingRunWithExecutions(ctx, tenantID, runID); err != nil {
		return types.ProcessingRunDetail{}, err
	}
	targets := entity.CancellableProcessingRunExecutions(run, executions)
	// A model whose job was found lost meanwhile may have joined.
	if err := authorize(targets); err != nil {
		return types.ProcessingRunDetail{}, err
	}

	now := time.Now().UTC()
	cancelled := 0
	message := processingRunCancelledByUserMessage
	for _, target := range targets {
		transition, transitionErr := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
			ctx,
			repositoryTypes.ApplyInferenceIngestionProcessingTransition{
				TenantID:                       tenantID,
				ProcessingRunID:                runID,
				ExecutionID:                    target.ID,
				CandidateID:                    target.CandidateID,
				ModelName:                      target.ModelName,
				Status:                         entity.InferenceIngestionProcessingJobStatusCancelled,
				ErrorMessage:                   &message,
				CompletedAt:                    &now,
				OnlyIfCancellableBeforeCompute: true,
				CancelledByUserID:              userID,
			},
		)
		if transitionErr != nil {
			// Executions cancelled so far stay cancelled; repeating the request resumes.
			return types.ProcessingRunDetail{}, transitionErr
		}
		if transition.Changed {
			cancelled++
			service.publishCommittedWorklistNotification(ctx, transition)
		}
	}

	run, executions, err = service.loadProcessingRunWithExecutions(ctx, tenantID, runID)
	if err != nil {
		return types.ProcessingRunDetail{}, err
	}
	// The models of the first read and those that joined on the second.
	detail, err := processingRunCancelResult(run, executions, slices.Concat(requested, targets))
	log.Printf(
		"[Processing run cancel] run_id=%s tenant_id=%s user_id=%s trigger=%s cancelled_executions=%d not_cancelled=%d phase=%s",
		runID, tenantID, userID, run.RunTrigger, cancelled, len(targets)-cancelled, run.Phase,
	)
	return detail, err
}

// cancelAuthorization returns the check that the user may use the model of
// every execution given.
func (service *InferenceCommandService) cancelAuthorization(ctx context.Context, tenantID string, data types.CancelProcessingRun) (func([]entity.InferenceIngestionProcessingJob) error, error) {
	if data.AllowModel == nil {
		return func([]entity.InferenceIngestionProcessingJob) error { return nil }, nil
	}
	if service.ModelAccess == nil {
		return nil, errors.New(apiError.AccessUnavailable)
	}
	access, err := service.ModelAccess.RecordedModelAccess(ctx, tenantID, data.AllowModel)
	if err != nil {
		return nil, err
	}
	return func(executions []entity.InferenceIngestionProcessingJob) error {
		for _, execution := range executions {
			if data.AllowModelName != nil && !data.AllowModelName(execution.ModelName) {
				return errors.New(apiError.ForbiddenAccess)
			}
			if err := access(execution.ModelName, trimmedPointerValue(execution.ModelVersion)); err != nil {
				return err
			}
		}
		return nil
	}, nil
}

// processingRunCancelResult is the answer to a cancellation: the run as it is
// now, or ProcessingRunNotCancellable when the run goes on and none of the
// requested executions is cancelled. Without any, the request only repeats an
// earlier cancellation, if there was one.
func processingRunCancelResult(
	run entity.InferenceIngestionProcessingRun,
	executions, requested []entity.InferenceIngestionProcessingJob,
) (types.ProcessingRunDetail, error) {
	detail := buildProcessingRunDetail(run, executions)
	cancelled := len(requested) == 0 && run.IsUserCancelled() && detail.Cancelled > 0 ||
		slices.ContainsFunc(requested, func(asked entity.InferenceIngestionProcessingJob) bool {
			return slices.ContainsFunc(executions, func(execution entity.InferenceIngestionProcessingJob) bool {
				return execution.ID == asked.ID && execution.Status == entity.InferenceIngestionProcessingJobStatusCancelled
			})
		})
	if run.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal && !cancelled {
		return types.ProcessingRunDetail{}, errors.New(apiError.ProcessingRunNotCancellable)
	}
	if shownRun, shown, ok := entity.WithoutHiddenModels(run, executions); ok && len(shown) != len(executions) {
		detail = buildProcessingRunDetail(shownRun, shown)
	}
	return detail, nil
}

// holdStudyServiceDispatches keeps the dispatches of the executions from
// sending them until the returned function is called. The idle ones are held at
// once; then it waits for the attempts in flight, all at the same time and at
// most processingRunCancelHandoffWait, so that each is held when it ends and
// not after its next attempt. An execution it could not hold is cancelled all
// the same: its row decides (see studyServiceDispatchHandoffs).
func holdStudyServiceDispatches(tenantID, runID string, executions []entity.InferenceIngestionProcessingJob) func() {
	releases := make([]func(), len(executions))
	busy := make([]int, 0, len(executions))
	key := func(index int) string {
		return studyServiceDispatchKey(tenantID, runID, executions[index].CandidateID, executions[index].ModelName)
	}
	for index := range executions {
		release, held := studyServiceDispatchHandoffs.tryAcquire(key(index))
		if !held {
			busy = append(busy, index)
			continue
		}
		releases[index] = release
	}
	deadline := time.Now().Add(processingRunCancelHandoffWait)
	var waits sync.WaitGroup
	for _, index := range busy {
		waits.Add(1)
		go func() {
			defer waits.Done()
			release, held := studyServiceDispatchHandoffs.acquireBefore(key(index), deadline)
			if !held {
				log.Printf("[Processing run cancel] a dispatch attempt did not end in time run_id=%s execution_id=%s model_name=%s",
					runID, executions[index].ID, executions[index].ModelName)
				return
			}
			releases[index] = release
		}()
	}
	waits.Wait()
	return func() {
		for _, release := range releases {
			if release != nil {
				release()
			}
		}
	}
}

// processingRunCancellations lets one cancellation of a run work at a time: a
// second one would take the executions the first one holds for attempts in
// flight. It waits for the first to end, then finds what is left to cancel.
// The wait is bounded; without the turn the rows still decide.
var processingRunCancellations = &dispatchHandoffLock{held: map[string]*dispatchHandoff{}}

func takeProcessingRunCancellationTurn(tenantID, runID string) func() {
	release, taken := processingRunCancellations.acquireBefore(tenantID+"\x1f"+runID, time.Now().Add(2*processingRunCancelHandoffWait))
	if !taken {
		return func() {}
	}
	return release
}

func (service *InferenceCommandService) loadProcessingRunWithExecutions(
	ctx context.Context,
	tenantID, runID string,
) (entity.InferenceIngestionProcessingRun, []entity.InferenceIngestionProcessingJob, error) {
	run, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(ctx, tenantID, runID)
	if err != nil {
		return entity.InferenceIngestionProcessingRun{}, nil, err
	}
	executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, runID)
	if err != nil {
		return entity.InferenceIngestionProcessingRun{}, nil, err
	}
	return run, executions, nil
}

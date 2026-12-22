package service

import (
	"context"
	"errors"
	"log"
	"strings"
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
// its study, as it is for the run detail. Cancelling a terminal or
// already-cancelled run returns its current state.
func (service *InferenceCommandService) CancelProcessingRun(ctx context.Context, data types.CancelProcessingRun) (types.ProcessingRunDetail, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	runID := strings.TrimSpace(data.RunID)
	userID := strings.TrimSpace(data.UserID)
	if tenantID == "" || runID == "" || userID == "" {
		return types.ProcessingRunDetail{}, errors.New(apiError.InvalidPayload)
	}

	run, executions, err := service.loadProcessingRunWithExecutions(ctx, tenantID, runID)
	if err != nil {
		return types.ProcessingRunDetail{}, err
	}
	if err := requireStudyResultsVisible(ctx, service.ResultVisibility, tenantID, run.StudyInstanceUID); err != nil {
		return types.ProcessingRunDetail{}, err
	}
	// From here on the cancellation completes even if the caller goes away.
	ctx = context.WithoutCancel(ctx)

	// Keep the dispatches from sending what is about to be cancelled, then
	// read what the attempts in flight did.
	waiting := entity.CancellableProcessingRunExecutions(run, executions)
	if len(waiting) > 0 {
		defer holdStudyServiceDispatches(tenantID, runID, waiting)()
		if run, executions, err = service.loadProcessingRunWithExecutions(ctx, tenantID, runID); err != nil {
			return types.ProcessingRunDetail{}, err
		}
	}
	targets := entity.CancellableProcessingRunExecutions(run, executions)
	if len(targets) == 0 {
		return processingRunCancelResult(run, executions)
	}

	now := time.Now().UTC()
	if _, err := service.InferenceProcessingRunRepositoryInterface.MarkProcessingRunCancelled(ctx, repositoryTypes.MarkInferenceIngestionProcessingRunCancelled{
		ID: runID, TenantID: tenantID, CancelledByUserID: userID, CancelledAt: now,
	}); err != nil {
		if err.Error() != apiError.MissingRecord {
			return types.ProcessingRunDetail{}, err
		}
		// The run ended between the read and the mark.
		run, executions, err = service.loadProcessingRunWithExecutions(ctx, tenantID, runID)
		if err != nil {
			return types.ProcessingRunDetail{}, err
		}
		return buildProcessingRunDetail(run, executions), nil
	}

	service.clearAttentionResolvedByCancellation(ctx, run, executions, targets)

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
				StudyServiceJobMissing:         entity.ProcessingRunExecutionStudyServiceJobMissing(run.AttentionReasons, target),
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
	detail, err := processingRunCancelResult(run, executions)
	log.Printf(
		"[Processing run cancel] run_id=%s tenant_id=%s user_id=%s trigger=%s cancelled_executions=%d not_cancelled=%d phase=%s",
		runID, tenantID, userID, run.RunTrigger, cancelled, len(targets)-cancelled, run.Phase,
	)
	return detail, err
}

// processingRunCancelResult is the answer to a cancellation: the run as it is
// now, or ProcessingRunNotCancellable when the run goes on and none of its
// models is cancelled. A success therefore always means that the run has ended
// or that at least one model will not run.
func processingRunCancelResult(
	run entity.InferenceIngestionProcessingRun,
	executions []entity.InferenceIngestionProcessingJob,
) (types.ProcessingRunDetail, error) {
	detail := buildProcessingRunDetail(run, executions)
	if run.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal && !(run.IsUserCancelled() && detail.Cancelled > 0) {
		return types.ProcessingRunDetail{}, errors.New(apiError.ProcessingRunNotCancellable)
	}
	return detail, nil
}

// holdStudyServiceDispatches keeps the dispatches of the executions from
// sending them until the returned function is called. It waits for the attempts
// in flight, all together at most processingRunCancelHandoffWait. An execution
// it could not hold is cancelled all the same: its row decides (see
// studyServiceDispatchHandoffs).
func holdStudyServiceDispatches(tenantID, runID string, executions []entity.InferenceIngestionProcessingJob) func() {
	deadline := time.Now().Add(processingRunCancelHandoffWait)
	releases := make([]func(), 0, len(executions))
	for _, execution := range executions {
		release, held := studyServiceDispatchHandoffs.acquireBefore(
			studyServiceDispatchKey(tenantID, runID, execution.CandidateID, execution.ModelName), deadline)
		if !held {
			log.Printf("[Processing run cancel] a dispatch attempt did not end in time run_id=%s execution_id=%s model_name=%s",
				runID, execution.ID, execution.ModelName)
			continue
		}
		releases = append(releases, release)
	}
	return func() {
		for _, release := range releases {
			release()
		}
	}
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

// clearAttentionResolvedByCancellation removes, before the executions are
// cancelled, the stale-execution reasons that only concerned them, so the
// transitions publish a run whose attention flags are already consistent. It
// is best effort: the reconciler re-adds a reason that still applies.
func (service *InferenceCommandService) clearAttentionResolvedByCancellation(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	executions []entity.InferenceIngestionProcessingJob,
	targets []entity.InferenceIngestionProcessingJob,
) {
	cancelledIDs := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		cancelledIDs[target.ID] = struct{}{}
	}
	pendingLeft, undispatchedLeft, queuedLeft, activeLeft := false, false, false, false
	for index := range executions {
		execution := &executions[index]
		if _, cancelled := cancelledIDs[execution.ID]; cancelled || execution.Status.IsTerminal() {
			continue
		}
		activeLeft = true
		pendingLeft = pendingLeft || execution.Status == entity.InferenceIngestionProcessingJobStatusPending
		queuedLeft = queuedLeft || execution.Status == entity.InferenceIngestionProcessingJobStatusQueued
		undispatchedLeft = undispatchedLeft || !execution.HasStudyServiceJob()
	}

	resolved := make([]string, 0, 4)
	addResolved := func(stillApplies bool, code string) {
		if !stillApplies && entity.ProcessingRunHasAttentionReason(run.AttentionReasons, code) {
			resolved = append(resolved, code)
		}
	}
	addResolved(pendingLeft, entity.InferenceIngestionProcessingRunAttentionPendingStale)
	addResolved(undispatchedLeft, entity.InferenceIngestionProcessingRunAttentionExpectedJobMissing)
	addResolved(queuedLeft, entity.InferenceIngestionProcessingRunAttentionQueueStale)
	addResolved(activeLeft, entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing)
	if len(resolved) == 0 {
		return
	}

	if _, err := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID: run.TenantID, ProcessingRunID: run.ID, AttentionReasonCodesToRemove: resolved,
	}); err != nil {
		log.Printf("[Processing run cancel] cannot clear resolved attention run_id=%s tenant_id=%s err=%v",
			run.ID, run.TenantID, err)
	}
}

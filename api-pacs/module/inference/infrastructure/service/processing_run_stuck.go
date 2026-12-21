package service

import (
	"context"
	"expvar"
	"fmt"
	"log"
	"strings"
	"time"

	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

// Every execution that is not finished has something that moves it on, and a
// deadline after which the reconciliation worker ends it:
//
//	pending, automatic run    dispatch; closed as skipped after
//	                          RedispatchMaxAge once its study is retrieved, else
//	                          by the expiry of automatic runs
//	pending, requested run    dispatch; failed after StuckCloseAfter
//	queued, running           study-service callbacks (or the state read from
//	                          study-service when one was lost); failed once
//	                          study-service no longer has the job, after
//	                          JobMissingCloseAfter, or after StuckCloseAfter when
//	                          no usable job can be tied to it
//
// Nothing is closed while study-service cannot be reached: the job may well
// exist. A job study-service still reports as queued or running is
// study-service's to finish.
type stuckExecutionReason string

const (
	stuckExecutionJobMissing  stuckExecutionReason = "study_service_job_missing"
	stuckExecutionNeverSent   stuckExecutionReason = "never_dispatched"
	stuckExecutionJobConflict stuckExecutionReason = "study_service_job_conflict"
)

// processingExecutionStuckCloses counts the executions closed by the worker,
// by reason and by the status they were stuck in.
var processingExecutionStuckCloses = expvar.NewMap("processing_execution_stuck_closes_total")

func (reason stuckExecutionReason) message() string {
	switch reason {
	case stuckExecutionJobMissing:
		return "The model did not finish: study-service no longer has its job. Run the model again if the result is still needed."
	case stuckExecutionNeverSent:
		return "The study was not sent to the model in time. Run the model again if the result is still needed."
	default:
		return "The model did not finish: study-service holds a job that does not match this run. Run the model again if the result is still needed."
	}
}

// stuckExecutionDue reports whether an execution has not changed for at least
// closeAfter.
func stuckExecutionDue(
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	closeAfter time.Duration,
) bool {
	since := processingExecutionStateChangedAt(execution, run)
	return closeAfter > 0 && !since.IsZero() && !now.Before(since.Add(closeAfter))
}

// missingJobCloseDue reports whether an execution whose job study-service just
// failed to find may be closed. An earlier cycle must have found the same job
// missing (the reason it recorded on the run names the job), so one wrong
// answer never ends a running model.
func missingJobCloseDue(
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	config processingReconciliationConfig,
) bool {
	return entity.ProcessingRunExecutionStudyServiceJobMissing(run.AttentionReasons, execution) &&
		stuckExecutionDue(run, execution, now, config.JobMissingCloseAfter)
}

// neverSentCloseDue reports whether an execution without a study-service job
// will never get one. A pending execution of an automatic run is left to
// redispatchOrphanedExecution and to the expiry of automatic runs.
func neverSentCloseDue(
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	config processingReconciliationConfig,
) bool {
	if execution.Status == entity.InferenceIngestionProcessingJobStatusPending && !run.RunTrigger.IsUserRequested() {
		return false
	}
	return stuckExecutionDue(run, execution, now, config.StuckCloseAfter)
}

// closeStuckExecution fails an execution nothing will move on. It reports
// false, and changes nothing, when the execution moved in the meantime or a
// dispatch of it is under way.
func (service *InferenceCommandService) closeStuckExecution(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	reason stuckExecutionReason,
	metrics *ProcessingReconciliationCycleMetrics,
) (bool, error) {
	key := studyServiceDispatchKey(run.TenantID, run.ID, execution.CandidateID, execution.ModelName)
	if liveStudyServiceDispatches.isLive(key) {
		return false, nil
	}
	release, claimed := studyServiceDispatchHandoffs.tryAcquire(key)
	if !claimed {
		return false, nil
	}
	defer release()

	from := execution.Status
	message := reason.message()
	completedAt := now.UTC()
	event := repositoryTypes.ApplyInferenceIngestionProcessingTransition{
		TenantID:        run.TenantID,
		ProcessingRunID: run.ID,
		ExecutionID:     execution.ID,
		CandidateID:     execution.CandidateID,
		ModelName:       execution.ModelName,
		Status:          entity.InferenceIngestionProcessingJobStatusFailed,
		ExpectedStatus:  &from,
		ErrorMessage:    &message,
		CompletedAt:     &completedAt,
	}
	if reason == stuckExecutionNeverSent {
		// As for any failed dispatch: nothing ran, so the user's allowance
		// is given back.
		event.AttentionReasonsToAdd = entity.InferenceIngestionProcessingRunAttentionReasons{{
			Code: entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
		}}
	}
	transition, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(ctx, event)
	if err != nil {
		return false, err
	}
	if !transition.Changed {
		return false, nil
	}
	service.publishCommittedWorklistNotification(ctx, transition)
	metrics.ClosedStuck++
	processingExecutionStuckCloses.Add(fmt.Sprintf("reason=%s,from=%s", reason, from), 1)
	log.Printf("[Ingestion reconciliation worker] closed stuck execution processing_run_id=%s execution_id=%s candidate_id=%s model_name=%s study_service_job_id=%s from=%s reason=%s unchanged_since=%s",
		run.ID, execution.ID, execution.CandidateID, execution.ModelName, strings.TrimSpace(trimmedPointerValue(execution.StudyServiceJobID)),
		from, reason, formatEasternTime(processingExecutionStateChangedAt(execution, run)))
	return true, nil
}

// resolveReconciliationConflict handles a study-service job that cannot be
// applied to its execution. It is reported for an operator, as before; once
// the execution has been stuck on it for StuckCloseAfter it is closed.
func (service *InferenceCommandService) resolveReconciliationConflict(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	conflict *processingReconciliationStateConflictError,
	now time.Time,
	config processingReconciliationConfig,
	repaired bool,
	metrics *ProcessingReconciliationCycleMetrics,
) (bool, bool, error) {
	if stuckExecutionDue(run, conflict.execution, now, config.StuckCloseAfter) {
		closed, err := service.closeStuckExecution(ctx, run, conflict.execution, now, stuckExecutionJobConflict, metrics)
		if err != nil {
			return true, repaired, err
		}
		if closed {
			// The other executions of the run are examined in the next cycle.
			return true, true, service.syncProcessingRunReconciliationAttention(ctx, run, now, processingReconciliationAttentionFindings{})
		}
	}
	if conflict.rejected {
		return true, repaired, conflict.cause
	}
	return true, repaired, service.markProcessingRunStateConflict(ctx, run, conflict.cause)
}

package entity

import (
	"fmt"
	"strings"
	"time"
)

const (
	InferenceIngestionProcessingRunAttentionEmptyModelPlan         = "EMPTY_MODEL_PLAN"
	InferenceIngestionProcessingRunAttentionInvalidExecutionState  = "INVALID_EXECUTION_STATE"
	InferenceIngestionProcessingRunAttentionRetrievalFailed        = "RETRIEVAL_FAILED"
	InferenceIngestionProcessingRunAttentionDispatchFailed         = "DISPATCH_FAILED"
	InferenceIngestionProcessingRunAttentionExpectedJobMissing     = "EXPECTED_JOB_MISSING"
	InferenceIngestionProcessingRunAttentionPendingStale           = "PENDING_STALE"
	InferenceIngestionProcessingRunAttentionQueueStale             = "QUEUE_STALE"
	InferenceIngestionProcessingRunAttentionProcessingStale        = "PROCESSING_STALE"
	InferenceIngestionProcessingRunAttentionCallbackDeadLettered   = "CALLBACK_DEAD_LETTERED"
	InferenceIngestionProcessingRunAttentionStudyServiceJobMissing = "STUDY_SERVICE_JOB_MISSING"
	InferenceIngestionProcessingRunAttentionStateConflict          = "STATE_CONFLICT"
	InferenceIngestionProcessingRunAttentionReconciliationFailed   = "RECONCILIATION_FAILED"

	// InferenceIngestionProcessingRunAttentionEmptyExpectedPlan is retained so
	// aggregates can clear the structural reason written by earlier releases.
	InferenceIngestionProcessingRunAttentionEmptyExpectedPlan = "EMPTY_EXPECTED_PLAN"
)

// ProcessingRunHasAttentionReason reports whether the reasons include a code.
func ProcessingRunHasAttentionReason(reasons InferenceIngestionProcessingRunAttentionReasons, code string) bool {
	for _, reason := range reasons {
		if reason.Code == code {
			return true
		}
	}
	return false
}

// ProcessingRunExecutionStudyServiceJobMissing reports whether the run's
// STUDY_SERVICE_JOB_MISSING reason names this execution's study-service job.
// The reason is recorded per job: a run with one lost job may also hold
// queued executions study-service still knows, and those are not lost. A
// reason without job IDs (written by an earlier release) names no execution;
// the reconciler rewrites it with the IDs on its next pass.
func ProcessingRunExecutionStudyServiceJobMissing(
	reasons InferenceIngestionProcessingRunAttentionReasons,
	execution InferenceIngestionProcessingJob,
) bool {
	if !execution.HasStudyServiceJob() {
		return false
	}
	jobID := strings.TrimSpace(*execution.StudyServiceJobID)
	for _, reason := range reasons {
		if reason.Code != InferenceIngestionProcessingRunAttentionStudyServiceJobMissing {
			continue
		}
		for _, missing := range reason.StudyServiceJobIDs {
			if strings.TrimSpace(missing) == jobID {
				return true
			}
		}
	}
	return false
}

// CancellableProcessingRunExecutions returns the executions of an active run a
// user cancellation would end; none for a terminal run.
func CancellableProcessingRunExecutions(run InferenceIngestionProcessingRun, executions []InferenceIngestionProcessingJob) []InferenceIngestionProcessingJob {
	cancellable := make([]InferenceIngestionProcessingJob, 0, len(executions))
	if run.Phase == InferenceIngestionProcessingRunPhaseTerminal {
		return cancellable
	}
	for index := range executions {
		studyServiceJobMissing := ProcessingRunExecutionStudyServiceJobMissing(run.AttentionReasons, executions[index])
		if executions[index].IsCancellableBeforeCompute(studyServiceJobMissing) {
			cancellable = append(cancellable, executions[index])
		}
	}
	return cancellable
}

// DropAttentionResolvedByCancellation removes, after an execution was
// cancelled, the stale-execution reasons that none of the executions still
// open can have. The reconciler adds a reason that applies again.
func (entity *InferenceIngestionProcessingRun) DropAttentionResolvedByCancellation(executions []InferenceIngestionProcessingJob) {
	pending, undispatched, queued, active := false, false, false, false
	for index := range executions {
		execution := &executions[index]
		if execution.Status.IsTerminal() {
			continue
		}
		active = true
		pending = pending || execution.Status == InferenceIngestionProcessingJobStatusPending
		queued = queued || execution.Status == InferenceIngestionProcessingJobStatusQueued
		undispatched = undispatched || !execution.HasStudyServiceJob()
	}
	applies := map[string]bool{
		InferenceIngestionProcessingRunAttentionPendingStale:           pending,
		InferenceIngestionProcessingRunAttentionExpectedJobMissing:     undispatched,
		InferenceIngestionProcessingRunAttentionQueueStale:             queued,
		InferenceIngestionProcessingRunAttentionStudyServiceJobMissing: active,
	}
	kept := make(InferenceIngestionProcessingRunAttentionReasons, 0, len(entity.AttentionReasons))
	for _, reason := range entity.AttentionReasons {
		if still, stale := applies[reason.Code]; !stale || still {
			kept = append(kept, reason)
		}
	}
	if len(kept) == 0 && len(entity.AttentionReasons) > 0 {
		entity.AttentionRequired = false
	}
	entity.AttentionReasons = kept
}

// InferenceIngestionProcessingRunExecutionCounts summarizes the frozen expected-model plan.
type InferenceIngestionProcessingRunExecutionCounts struct {
	Expected  int
	Pending   int
	Queued    int
	Running   int
	Completed int
	Failed    int
	Skipped   int
	Cancelled int
	Active    int
}

// InferenceIngestionProcessingRunAggregationInput contains everything needed for a pure calculation.
type InferenceIngestionProcessingRunAggregationInput struct {
	Run               InferenceIngestionProcessingRun
	Executions        []InferenceIngestionProcessingJob
	WholeRunCancelled bool
}

// InferenceIngestionProcessingRunAggregation is the authoritative calculated run state.
type InferenceIngestionProcessingRunAggregation struct {
	Phase             InferenceIngestionProcessingRunPhase
	Outcome           *InferenceIngestionProcessingRunOutcome
	Counts            InferenceIngestionProcessingRunExecutionCounts
	AttentionRequired bool
	AttentionReasons  InferenceIngestionProcessingRunAttentionReasons
	StartedAt         *time.Time
	CompletedAt       *time.Time
	NextVersion       int64
}

// AggregateInferenceIngestionProcessingRun calculates aggregate state without persistence or side effects.
func AggregateInferenceIngestionProcessingRun(input InferenceIngestionProcessingRunAggregationInput) InferenceIngestionProcessingRunAggregation {
	counts := InferenceIngestionProcessingRunExecutionCounts{Expected: len(input.Executions)}
	reasons := preservedProcessingRunAttentionReasons(input.Run.AttentionReasons)
	preserveUnstructuredAttention := input.Run.AttentionRequired && len(input.Run.AttentionReasons) == 0
	startedAt := earliestProcessingTimestamp(input.Run.StartedAt, nil)
	latestCompletedAt := latestProcessingTimestamp(input.Run.CompletedAt, nil)
	allTerminal := len(input.Executions) > 0

	if len(input.Executions) == 0 {
		reasons = appendProcessingRunAttentionReason(reasons, InferenceIngestionProcessingRunAttentionReason{
			Code: InferenceIngestionProcessingRunAttentionEmptyModelPlan,
		})
	}

	for _, execution := range input.Executions {
		startedAt = earliestProcessingTimestamp(startedAt, execution.StartedAt)
		latestCompletedAt = latestProcessingTimestamp(latestCompletedAt, execution.CompletedAt)

		switch execution.Status {
		case InferenceIngestionProcessingJobStatusPending:
			counts.Pending++
		case InferenceIngestionProcessingJobStatusQueued:
			counts.Queued++
		case InferenceIngestionProcessingJobStatusRunning:
			counts.Running++
		case InferenceIngestionProcessingJobStatusCompleted:
			counts.Completed++
		case InferenceIngestionProcessingJobStatusFailed:
			counts.Failed++
		case InferenceIngestionProcessingJobStatusSkipped:
			counts.Skipped++
		case InferenceIngestionProcessingJobStatusCancelled:
			counts.Cancelled++
		default:
			allTerminal = false
			message := fmt.Sprintf("execution %s has invalid status %q", execution.ID, execution.Status)
			reasons = appendProcessingRunAttentionReason(reasons, InferenceIngestionProcessingRunAttentionReason{
				Code: InferenceIngestionProcessingRunAttentionInvalidExecutionState, Message: &message,
			})
			continue
		}

		if !execution.Status.IsTerminal() {
			allTerminal = false
		}
	}
	counts.Active = counts.Pending + counts.Queued + counts.Running

	phase := InferenceIngestionProcessingRunPhaseQueued
	if allTerminal {
		phase = InferenceIngestionProcessingRunPhaseTerminal
	} else if counts.Running > 0 {
		phase = InferenceIngestionProcessingRunPhaseProcessing
	}

	var outcome *InferenceIngestionProcessingRunOutcome
	var completedAt *time.Time
	if phase == InferenceIngestionProcessingRunPhaseTerminal {
		// A user cancellation that left no completed model is a cancelled run.
		// With at least one completed model the ordinary rules apply, so the
		// run ends PARTIAL_SUCCESS and its results stay first-class.
		wholeRunCancelled := input.WholeRunCancelled ||
			(input.Run.IsUserCancelled() && counts.Cancelled > 0 && counts.Completed == 0)
		calculatedOutcome := aggregateProcessingRunOutcome(counts, wholeRunCancelled)
		outcome = &calculatedOutcome
		completedAt = latestCompletedAt
	}

	return InferenceIngestionProcessingRunAggregation{
		Phase:             phase,
		Outcome:           outcome,
		Counts:            counts,
		AttentionRequired: preserveUnstructuredAttention || len(reasons) > 0,
		AttentionReasons:  reasons,
		StartedAt:         startedAt,
		CompletedAt:       completedAt,
		NextVersion:       input.Run.Version + 1,
	}
}

func aggregateProcessingRunOutcome(counts InferenceIngestionProcessingRunExecutionCounts, wholeRunCancelled bool) InferenceIngestionProcessingRunOutcome {
	if wholeRunCancelled {
		return InferenceIngestionProcessingRunOutcomeCancelled
	}
	if counts.Completed == counts.Expected {
		return InferenceIngestionProcessingRunOutcomeSuccess
	}
	if counts.Completed > 0 && counts.Failed+counts.Cancelled > 0 {
		return InferenceIngestionProcessingRunOutcomePartialSuccess
	}
	if counts.Completed > 0 && counts.Skipped > 0 {
		return InferenceIngestionProcessingRunOutcomeSuccessWithSkips
	}
	if counts.Skipped == counts.Expected {
		return InferenceIngestionProcessingRunOutcomeNoResult
	}
	return InferenceIngestionProcessingRunOutcomeFailed
}

// ProcessingRunOutcomeRank orders runs from the furthest from a complete result
// to a full success. It is computed from the stored phase and outcome of a run
// and sent next to them (outcomeRank), so no reader ranks outcomes itself.
// Steps of 10 leave room for a new outcome. A study without a run has no rank;
// the viewer uses 0 and 10 for the states before a run exists.
func ProcessingRunOutcomeRank(phase InferenceIngestionProcessingRunPhase, outcome *InferenceIngestionProcessingRunOutcome) int {
	const failed = 40
	switch phase {
	case InferenceIngestionProcessingRunPhaseQueued:
		return 20
	case InferenceIngestionProcessingRunPhaseProcessing:
		return 30
	}
	if outcome == nil {
		return failed
	}
	switch *outcome {
	case InferenceIngestionProcessingRunOutcomeCancelled:
		return 50
	case InferenceIngestionProcessingRunOutcomeNoResult:
		return 60
	case InferenceIngestionProcessingRunOutcomePartialSuccess:
		return 70
	case InferenceIngestionProcessingRunOutcomeSuccessWithSkips:
		return 80
	case InferenceIngestionProcessingRunOutcomeSuccess:
		return 90
	default:
		return failed
	}
}

// OptionalProcessingRunOutcomeRank is the rank of a study's run, or nil when
// the study has none (no phase).
func OptionalProcessingRunOutcomeRank(phase *InferenceIngestionProcessingRunPhase, outcome *InferenceIngestionProcessingRunOutcome) *int {
	if phase == nil {
		return nil
	}
	rank := ProcessingRunOutcomeRank(*phase, outcome)
	return &rank
}

func preservedProcessingRunAttentionReasons(reasons InferenceIngestionProcessingRunAttentionReasons) InferenceIngestionProcessingRunAttentionReasons {
	preserved := make(InferenceIngestionProcessingRunAttentionReasons, 0, len(reasons))
	for _, reason := range reasons {
		if reason.Code == InferenceIngestionProcessingRunAttentionEmptyModelPlan ||
			reason.Code == InferenceIngestionProcessingRunAttentionEmptyExpectedPlan ||
			reason.Code == InferenceIngestionProcessingRunAttentionInvalidExecutionState {
			continue
		}
		preserved = appendProcessingRunAttentionReason(preserved, reason)
	}
	return preserved
}

func appendProcessingRunAttentionReason(reasons InferenceIngestionProcessingRunAttentionReasons, reason InferenceIngestionProcessingRunAttentionReason) InferenceIngestionProcessingRunAttentionReasons {
	for _, existing := range reasons {
		if existing.Code == reason.Code && equalOptionalProcessingMessage(existing.Message, reason.Message) {
			return reasons
		}
	}
	return append(reasons, reason)
}

func equalOptionalProcessingMessage(left, right *string) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func earliestProcessingTimestamp(current, candidate *time.Time) *time.Time {
	if candidate == nil {
		return cloneProcessingTimestamp(current)
	}
	if current == nil || candidate.Before(*current) {
		return cloneProcessingTimestamp(candidate)
	}
	return cloneProcessingTimestamp(current)
}

func latestProcessingTimestamp(current, candidate *time.Time) *time.Time {
	if candidate == nil {
		return cloneProcessingTimestamp(current)
	}
	if current == nil || candidate.After(*current) {
		return cloneProcessingTimestamp(candidate)
	}
	return cloneProcessingTimestamp(current)
}

func cloneProcessingTimestamp(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

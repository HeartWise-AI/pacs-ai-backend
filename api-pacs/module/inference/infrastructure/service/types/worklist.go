package types

import (
	"encoding/json"
	"time"

	"api-pacs/module/inference/domain/entity"
)

// GetWorklistStudyStatuses scopes the current study-status snapshot to the
// authenticated tenant. StudyInstanceUIDs is optional and is intended for the
// studies visible on the current frontend page.
type GetWorklistStudyStatuses struct {
	TenantID          string
	StudyInstanceUIDs []string
	Limit             int
	Offset            int
}

// GetStudyProcessingRunHistory scopes paginated run history to one tenant and
// one logical study.
type GetStudyProcessingRunHistory struct {
	TenantID         string
	StudyInstanceUID string
	Limit            int
	Offset           int
}

// GetProcessingRunDetail scopes one run-detail lookup to the authenticated
// tenant. Run IDs alone are never treated as authorization.
type GetProcessingRunDetail struct {
	TenantID string
	RunID    string
}

// GetProcessingRunExecutionResult scopes one lazy result lookup to the
// authenticated tenant, parent run, and stable model execution identifier.
type GetProcessingRunExecutionResult struct {
	TenantID    string
	RunID       string
	ExecutionID string
	// AllowModel, when set, must accept the result's model-info modelId
	// (custom-role model access); otherwise the call is ForbiddenAccess.
	AllowModel func(modelID string) bool
}

// WorklistPage describes bounded list results without requiring a separate
// total-count query.
type WorklistPage struct {
	Limit   int  `json:"limit"`
	Offset  int  `json:"offset"`
	HasMore bool `json:"hasMore"`
}

// ProcessingRunCounts exposes aggregate model outcomes without inference
// result payloads.
type ProcessingRunCounts struct {
	Expected  int `json:"expectedModels"`
	Pending   int `json:"pendingModels"`
	Queued    int `json:"queuedModels"`
	Running   int `json:"runningModels"`
	Completed int `json:"completedModels"`
	Failed    int `json:"failedModels"`
	Skipped   int `json:"skippedModels"`
	Cancelled int `json:"cancelledModels"`
	Active    int `json:"activeModels"`
}

// WorklistStudyStatus is the current flattened status for one logical
// tenant/study. Run fields are nullable because retrieval can exist before the
// first processing run is created.
type WorklistStudyStatus struct {
	StudyInstanceUID string                                         `json:"studyInstanceUID"`
	IngestionStatus  entity.InferenceIngestionCandidateStatus       `json:"ingestionStatus"`
	RetrievalState   *string                                        `json:"retrievalState"`
	RetrievalError   *string                                        `json:"retrievalError"`
	RunID            *string                                        `json:"runId"`
	RunNumber        *int                                           `json:"runNumber"`
	Trigger          *entity.InferenceIngestionProcessingRunTrigger `json:"trigger"`
	Phase            *entity.InferenceIngestionProcessingRunPhase   `json:"phase"`
	Outcome          *entity.InferenceIngestionProcessingRunOutcome `json:"outcome"`
	// OutcomeRank sorts studies by status; null without a run.
	OutcomeRank       *int                                                   `json:"outcomeRank"`
	AttentionRequired bool                                                   `json:"attentionRequired"`
	AttentionReasons  entity.InferenceIngestionProcessingRunAttentionReasons `json:"attentionReasons"`
	ProcessingRunCounts
	Version     *int64     `json:"version"`
	StartedAt   *time.Time `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	// PartialExam: a result the exam shows is based on a partial exam, and
	// no result of that model on the whole exam exists yet.
	PartialExam bool `json:"partialExam,omitempty"`
}

// WorklistStudyStatusPage is the authoritative REST snapshot used for initial
// load and SSE reconnect recovery.
type WorklistStudyStatusPage struct {
	Studies []WorklistStudyStatus `json:"studies"`
	WorklistPage
}

// ProcessingRunSummary contains the persisted run aggregate and its model
// counts. It is shared by history and detail responses.
type ProcessingRunSummary struct {
	RunID             string                                                 `json:"runId"`
	StudyInstanceUID  string                                                 `json:"studyInstanceUID"`
	RunNumber         int                                                    `json:"runNumber"`
	Trigger           entity.InferenceIngestionProcessingRunTrigger          `json:"trigger"`
	Phase             entity.InferenceIngestionProcessingRunPhase            `json:"phase"`
	Outcome           *entity.InferenceIngestionProcessingRunOutcome         `json:"outcome"`
	OutcomeRank       int                                                    `json:"outcomeRank"`
	AttentionRequired bool                                                   `json:"attentionRequired"`
	AttentionReasons  entity.InferenceIngestionProcessingRunAttentionReasons `json:"attentionReasons"`
	ProcessingRunCounts
	Version     int64      `json:"version"`
	StartedAt   *time.Time `json:"startedAt"`
	CompletedAt *time.Time `json:"completedAt"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

// ProcessingRunExecutionSummary exposes model state and operator-facing
// failure/skip context. Detailed Python inference results are intentionally not
// part of this contract.
type ProcessingRunExecutionSummary struct {
	// RunPhase is the procedure phase of an execution of another phase than
	// the diagnostic one (a viewer run the user declared post_pci); absent
	// for a diagnostic execution. Such a result is never the model's result.
	RunPhase     string                                            `json:"runPhase,omitempty"`
	ExecutionID  string                                            `json:"executionId"`
	ModelName    string                                            `json:"modelName"`
	ModelVersion *string                                           `json:"modelVersion"`
	Modality     *string                                           `json:"modality"`
	Status       entity.InferenceIngestionProcessingJobStatus      `json:"status"`
	ErrorMessage *string                                           `json:"errorMessage"`
	SkipReason   *entity.InferenceIngestionProcessingJobSkipReason `json:"skipReason"`
	StartedAt    *time.Time                                        `json:"startedAt"`
	CompletedAt  *time.Time                                        `json:"completedAt"`
	UpdatedAt    time.Time                                         `json:"updatedAt"`
}

// ProcessingRunWaitingReason tells a client why an active run is not computing.
type ProcessingRunWaitingReason string

const (
	// ProcessingRunWaitingReasonStudyGrowing: the remaining models wait for
	// the study to stop receiving images (the exam is still in progress).
	ProcessingRunWaitingReasonStudyGrowing ProcessingRunWaitingReason = "study_growing"
	// ProcessingRunWaitingReasonStale: the remaining models were never started
	// and the reconciler flagged the run (PENDING_STALE, EXPECTED_JOB_MISSING).
	ProcessingRunWaitingReasonStale ProcessingRunWaitingReason = "stale"
)

// ProcessingRunDetail contains one run aggregate and its frozen model plan.
type ProcessingRunDetail struct {
	ProcessingRunSummary
	Executions []ProcessingRunExecutionSummary `json:"executions"`
	// Cancellable is true while the run is active and has at least one model
	// that has not started computing.
	Cancellable bool `json:"cancellable"`
	// CancelledAt is when a user cancelled the run's waiting models.
	CancelledAt *time.Time `json:"cancelledAt,omitempty"`
	// WaitingReason is absent while the run is computing, or when it is merely
	// queued. "study_growing" is reported by the run-detail endpoint only.
	WaitingReason ProcessingRunWaitingReason `json:"waitingReason,omitempty"`
	// StableAfter is the earliest time the study is considered stable if no
	// further image arrives; set only with WaitingReason "study_growing".
	StableAfter *time.Time `json:"stableAfter,omitempty"`
	// PartialExam lists the models of the run whose result is based on a
	// partial exam: sent before the exam was wholly stored, and not yet
	// followed by a run on the complete exam. Counts only. Absent once that
	// run exists, and for every other run.
	PartialExam []PartialExamResult `json:"partialExam,omitempty"`
}

// PartialExamResult says what the result of one model was based on.
type PartialExamResult struct {
	ModelName string `json:"modelName"`
	// Stage: "early" (the model's minimum was met) or "timeout" (no new
	// series for the time the model's facts give).
	Stage           string `json:"stage"`
	CompleteSeries  int    `json:"completeSeries"`
	AnnouncedSeries int    `json:"announcedSeries"`
	MinimumSeries   int    `json:"minimumSeries"`
}

// CancelProcessingRun scopes a user cancellation to the authenticated tenant.
type CancelProcessingRun struct {
	TenantID string
	RunID    string
	UserID   string
	// AllowModelName and AllowModel, when set, must accept the recorded name
	// and the model-info modelId of every model the request would cancel.
	AllowModelName func(modelName string) bool
	AllowModel     func(modelID string) bool
}

// ProcessingRunExecutionResult is the stable public envelope for one completed
// execution. Result remains opaque JSON so the transport is model-agnostic.
type ProcessingRunExecutionResult struct {
	RunID            string                                       `json:"runId"`
	ExecutionID      string                                       `json:"executionId"`
	StudyInstanceUID string                                       `json:"studyInstanceUID"`
	ModelName        string                                       `json:"modelName"`
	ModelVersion     *string                                      `json:"modelVersion"`
	Status           entity.InferenceIngestionProcessingJobStatus `json:"status"`
	CompletedAt      time.Time                                    `json:"completedAt"`
	Result           json.RawMessage                              `json:"result"`
	// SelectedViews is null when the run did not record its view selection.
	SelectedViews json.RawMessage `json:"selectedViews"`
	// RunPhase is the procedure phase of a result of another phase than the
	// diagnostic one: the one stored at dispatch, else the one the job says
	// (a run reclassified later). Absent for a diagnostic result.
	RunPhase string `json:"runPhase,omitempty"`
}

// StudyProcessingRunHistoryPage returns complete runs newest first.
type StudyProcessingRunHistoryPage struct {
	Runs []ProcessingRunDetail `json:"runs"`
	WorklistPage
}

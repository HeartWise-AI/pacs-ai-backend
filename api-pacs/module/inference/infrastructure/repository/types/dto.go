package types

import (
	"strings"
	"time"

	"api-pacs/module/inference/domain/entity"
)

type AddInferenceModel struct {
	ID                  string
	TenantID            string
	ContainerID         string
	Name                string
	DockerImage         string
	Envs                []string
	DisallowedDICOMTags []string
	OutputMode          entity.OutputMode
}

type AddModelFeedbackAnswer struct {
	ID                     string
	ModelFeedbackID        string
	QuestionnaireID        string
	QuestionnaireQuestion  string
	QuestionnaireAnswerIDs []string
	QuestionnaireAnswers   []string
}

type AddOnboardingModelQuestionnaireAnswer struct {
	ID                     string
	TenantID               string
	UserID                 string
	ModelID                string
	QuestionnaireID        string
	QuestionnaireQuestion  string
	QuestionnaireAnswerIDs []string
	QuestionnaireAnswers   []string
}

type AddInferenceIngestionProcessingJob struct {
	ID                string
	CandidateID       string
	TenantID          string
	ModelName         string
	ModelVersion      *string
	Modality          *string
	Status            entity.InferenceIngestionProcessingJobStatus
	StudyServiceJobID *string
	ErrorMessage      *string
	LastEventID       *string
	LastEventSequence *int64
	StartedAt         *time.Time
	CompletedAt       *time.Time
}

// CreateInferenceIngestionProcessingRun contains immutable values supplied when a run is created.
// The repository allocates RunNumber and initializes the aggregate version transactionally.
type CreateInferenceIngestionProcessingRun struct {
	ID                string
	TenantID          string                                        `db:"tenant_id"`
	StudyInstanceUID  string                                        `db:"study_instance_uid"`
	RunTrigger        entity.InferenceIngestionProcessingRunTrigger `db:"run_trigger"`
	Phase             entity.InferenceIngestionProcessingRunPhase   `db:"phase"`
	RequestedByUserID *string                                       `db:"requested_by_user_id"`
	// RunOrigin says what started the run beyond RunTrigger (upload-autorun,
	// wake-run, reprocess-batch); empty records none. AI usage log only.
	RunOrigin string `db:"-"`
}

// CreateInferenceIngestionProcessingExecution contains one frozen expected-model execution.
type CreateInferenceIngestionProcessingExecution struct {
	ID           string
	CandidateID  string
	ModelName    string
	ModelVersion *string
	Modality     *string
	// ProcedurePhase is the phase the user declared for a viewer run on
	// chosen series; empty is the diagnostic phase.
	ProcedurePhase string
}

// ExecutionProcedurePhase is the phase an execution is stored with.
func ExecutionProcedurePhase(declared string) string {
	if declared = strings.TrimSpace(declared); declared != "" {
		return declared
	}
	return entity.DiagnosticProcedurePhase
}

// ClaimExecutionForDispatch names the execution of a study-wide run that is
// about to be sent.
type ClaimExecutionForDispatch struct {
	TenantID, StudyInstanceUID, ProcessingRunID, CandidateID, ModelName string
	// Token is the claimant's own mark, new for every claim: it is stored
	// with the claim, and only the one who holds it ends the claim.
	Token string
}

// The origins and states of a run on a partial exam (migration 000035).
const (
	PartialExamOriginEarly   = "early"
	PartialExamOriginTimeout = "timeout"
	PartialExamOriginViewer  = "viewer"

	PartialExamStateClaimed  = "claimed"
	PartialExamStateSent     = "sent"
	PartialExamStateDeferred = "deferred"
	PartialExamStateFailed   = "failed"
)

// PartialExamRun is the record of a run started on an exam that was not
// wholly stored: counts only.
type PartialExamRun struct {
	TenantID         string `db:"tenant_id"`
	StudyInstanceUID string `db:"study_instance_uid"`
	ProcessingRunID  string `db:"processing_run_id"`
	CandidateID      string `db:"candidate_id"`
	ModelName        string `db:"model_name"`
	Origin           string `db:"origin"`
	State            string `db:"state"`
	// CompleteSeries of AnnouncedSeries of the model's modality were wholly
	// stored; MinimumSeries is what the rule asked for.
	CompleteSeries  int `db:"complete_series"`
	AnnouncedSeries int `db:"announced_series"`
	MinimumSeries   int `db:"minimum_series"`
	// Read only. Abandoned: claimed and never sent. ExecutionStatus and
	// SkipReasonCode: of the run's execution, empty when it has none.
	Abandoned       bool   `db:"abandoned"`
	ExecutionStatus string `db:"execution_status"`
	SkipReasonCode  string `db:"skip_reason_code"`
}

// PartialExamMark names a run whose result is based on a partial exam and
// still stands as the model's result.
type PartialExamMark struct {
	StudyInstanceUID string `db:"study_instance_uid"`
	ProcessingRunID  string `db:"processing_run_id"`
	CandidateID      string `db:"candidate_id"`
	ModelName        string `db:"model_name"`
	Origin           string `db:"origin"`
	CompleteSeries   int    `db:"complete_series"`
	AnnouncedSeries  int    `db:"announced_series"`
	MinimumSeries    int    `db:"minimum_series"`
}

// CreateInferenceIngestionProcessingRunPlan creates a run and its expected executions as one unit.
type CreateInferenceIngestionProcessingRunPlan struct {
	Run        CreateInferenceIngestionProcessingRun
	Executions []CreateInferenceIngestionProcessingExecution
}

// CreateInferenceIngestionProcessingRunPlanResult reports whether a plan was created or reused.
type CreateInferenceIngestionProcessingRunPlanResult struct {
	Run        entity.InferenceIngestionProcessingRun
	Executions []entity.InferenceIngestionProcessingJob
	Created    bool
}

// ListInferenceIngestionProcessingRuns scopes a paginated study run-history query.
type ListInferenceIngestionProcessingRuns struct {
	TenantID         string `db:"tenant_id"`
	StudyInstanceUID string `db:"study_instance_uid"`
	Limit            int    `db:"limit"`
	Offset           int    `db:"offset"`
}

// InferenceIngestionProcessingRunHistoryPage carries limit+1 pagination
// information without requiring a separate total-count query.
type InferenceIngestionProcessingRunHistoryPage struct {
	Runs    []entity.InferenceIngestionProcessingRun
	HasMore bool
}

// ListInferenceIngestionProcessingRunExecutions scopes a batch execution read
// to one tenant and the processing runs visible on the requested history page.
type ListInferenceIngestionProcessingRunExecutions struct {
	TenantID         string
	ProcessingRunIDs []string
}

// ListInferenceIngestionProcessingRunsForReconciliation bounds the internal
// cross-tenant worker query. ActiveStaleBefore is the earliest configured
// threshold; state-specific thresholds are applied by the service.
// ListNeverRanAutomaticProcessingRuns selects automatic runs created before
// CreatedBefore that are not finished and whose executions all never ran.
type ListNeverRanAutomaticProcessingRuns struct {
	CreatedBefore time.Time
	Limit         int
}

// ExpireNeverRanProcessingRun closes one such run: every execution becomes
// skipped with the EXPIRED_NEVER_RAN reason and the run is re-aggregated.
type ExpireNeverRanProcessingRun struct {
	ID            string
	TenantID      string
	CreatedBefore time.Time
	Message       string
	ExpiredAt     time.Time
}

// ExpireNeverRanProcessingRunResult tells whether the run was changed; when
// not, NotExpiredReason says why (it changed since it was selected).
type ExpireNeverRanProcessingRunResult struct {
	Expired bool
	// Empty is true when the run had no execution and was closed as NO_RESULT.
	Empty            bool
	NotExpiredReason string
	Executions       int
	Run              entity.InferenceIngestionProcessingRun
}

type ListInferenceIngestionProcessingRunsForReconciliation struct {
	ActiveStaleBefore time.Time `db:"active_stale_before"`
	Limit             int       `db:"limit"`
}

// RecordInferenceIngestionProcessingRunReconciliationAttempt updates durable
// worker health without relying on process-local counters.
type RecordInferenceIngestionProcessingRunReconciliationAttempt struct {
	ID          string    `db:"id"`
	TenantID    string    `db:"tenant_id"`
	Succeeded   bool      `db:"succeeded"`
	AttemptedAt time.Time `db:"attempted_at"`
}

// UpdateInferenceIngestionProcessingRunAggregate applies one optimistic aggregate transition.
type UpdateInferenceIngestionProcessingRunAggregate struct {
	ID                string
	TenantID          string                                                 `db:"tenant_id"`
	ExpectedVersion   int64                                                  `db:"expected_version"`
	Phase             entity.InferenceIngestionProcessingRunPhase            `db:"phase"`
	Outcome           *entity.InferenceIngestionProcessingRunOutcome         `db:"outcome"`
	AttentionRequired bool                                                   `db:"attention_required"`
	AttentionReasons  entity.InferenceIngestionProcessingRunAttentionReasons `db:"attention_reasons"`
	StartedAt         *time.Time                                             `db:"started_at"`
	CompletedAt       *time.Time                                             `db:"completed_at"`
}

type ApplyInferenceIngestionProcessingTransition struct {
	TenantID string
	// ProcessingRunID is empty only for an execution that belongs to no run.
	ProcessingRunID   string
	ExecutionID       string
	CandidateID       string
	ModelName         string
	Status            entity.InferenceIngestionProcessingJobStatus
	ModelVersion      *string
	Modality          *string
	StudyServiceJobID *string
	ErrorMessage      *string
	SkipReason        *entity.InferenceIngestionProcessingJobSkipReason
	EventID           *string
	EventSequence     *int64
	StartedAt         *time.Time
	CompletedAt       *time.Time
	// OnlyIfCancellableBeforeCompute makes the transition a no-op ("ignored")
	// unless the locked execution has still not started computing. A user
	// cancellation sets it so a job that was dispatched meanwhile keeps running.
	// A queued execution whose job the locked run records as missing in
	// study-service has not started either.
	OnlyIfCancellableBeforeCompute bool
	// CancelledByUserID is the user who cancels the execution. When, and only
	// when, the execution is cancelled, the run records its first such user and
	// time, and drops the attention reasons that concerned no other execution.
	CancelledByUserID string
	// ExpectedStatus makes the transition a no-op ("ignored") unless the locked
	// execution still has the status the caller decided on: a failed dispatch
	// only fails an execution that is still pending.
	ExpectedStatus *entity.InferenceIngestionProcessingJobStatus
	// AttentionReasonsToAdd are recorded on the run with the transition.
	AttentionReasonsToAdd entity.InferenceIngestionProcessingRunAttentionReasons
}

// Outcomes of ApplyInferenceIngestionProcessingTransition.
const (
	ProcessingTransitionOutcomeApplied  = "applied"
	ProcessingTransitionOutcomeIgnored  = "ignored"
	ProcessingTransitionOutcomeReplayed = "replayed"
)

// OpenSkipRetryRun names a study-service job (StudyServiceJobID) that runs the
// skipped job RetryOfJobID again for the same candidate.
type OpenSkipRetryRun struct {
	TenantID          string
	StudyInstanceUID  string
	CandidateID       string
	StudyServiceJobID string
	RetryOfJobID      string
	// JobCreatedAt is when study-service started the retry. Without it, it is
	// taken to be older than every run that follows the skipped one.
	JobCreatedAt *time.Time
	// ExecutionID is used when the run is created.
	ExecutionID string
}

// OpenSkipRetryRunResult has no run ID when the job retries nothing that is
// stored as skipped; Reason then says why.
type OpenSkipRetryRunResult struct {
	RunID   string
	Created bool
	Reason  string
	// NotYet: the retried execution is still open here, because its own skip has
	// not arrived. The job must be reported again.
	NotYet bool
}

type ApplyInferenceIngestionProcessingTransitionResult struct {
	Outcome   string
	Changed   bool
	Execution entity.InferenceIngestionProcessingJob
	Run       entity.InferenceIngestionProcessingRun
	Counts    entity.InferenceIngestionProcessingRunExecutionCounts
}

// LegacyProcessingRunBackfillRow is the read-only projection used to plan
// LEGACY_IMPORT runs without loading patient, DICOM, or inference-result data.
type LegacyProcessingRunBackfillRow struct {
	ExecutionID       string                                       `db:"execution_id"`
	CandidateID       string                                       `db:"candidate_id"`
	ExecutionTenantID string                                       `db:"execution_tenant_id"`
	CandidateTenantID string                                       `db:"candidate_tenant_id"`
	StudyInstanceUID  string                                       `db:"study_instance_uid"`
	ModelName         string                                       `db:"model_name"`
	Status            entity.InferenceIngestionProcessingJobStatus `db:"status"`
	ExistingRun       bool                                         `db:"existing_run"`
}

// ImportLegacyProcessingRun identifies one preflight-approved logical study.
type ImportLegacyProcessingRun struct {
	RunID              string
	TenantID           string
	StudyInstanceUID   string
	ExpectedExecutions int
}

// ImportLegacyProcessingRunResult returns the committed legacy aggregate and
// linked execution count without exposing detailed inference results.
type ImportLegacyProcessingRunResult struct {
	Run              entity.InferenceIngestionProcessingRun
	Counts           entity.InferenceIngestionProcessingRunExecutionCounts
	LinkedExecutions int
}

type RollbackLegacyProcessingRun struct {
	RunID              string
	ExpectedExecutions int
}

type RollbackLegacyProcessingRunResult struct {
	UnlinkedExecutions int
}

// LegacyProcessingRunVerificationExecution adds candidate ownership evidence
// to a linked execution without selecting patient or inference-result data.
type LegacyProcessingRunVerificationExecution struct {
	entity.InferenceIngestionProcessingJob
	CandidateTenantID         string `db:"candidate_tenant_id"`
	CandidateStudyInstanceUID string `db:"candidate_study_instance_uid"`
}

type LegacyProcessingRunVerificationSnapshot struct {
	Runs       []entity.InferenceIngestionProcessingRun
	Executions []LegacyProcessingRunVerificationExecution
	Orphans    []LegacyProcessingRunBackfillRow
}

type CreateInferenceIngestionJob struct {
	ID                     string
	TenantID               string
	DICOMModality          string
	ContainerID            string
	ModelID                string
	ModelName              string
	ModelVersion           string
	Modalities             []string
	StabilityMinutes       uint
	RecentWindowMinutes    uint
	MissingPollsThreshold  uint
	StudyTimeStart         *string
	StudyTimeEnd           *string
	ScheduleStartTimestamp time.Time
	ScheduleEndTimestamp   time.Time
	Status                 entity.InferenceIngestionJobStatus
	CreatedByUserID        *string
	NotificationsEnabled   bool
}

type GetModelFeedbackByUserModelID struct {
	TenantID string
	UserID   string
	ModelID  string
	// ExecutionID scopes the vote to one report. Empty matches only the votes
	// stored without an execution id (legacy and output-mode-modal votes).
	ExecutionID string
	// InferenceModelID, when set, leaves out the votes on other registrations
	// of the model.
	InferenceModelID string
	// PreferredID, when set, selects that vote among the matching ones, so an
	// update addressed to one of several duplicate votes reaches it.
	PreferredID string
}

type ListInferenceIngestionCandidates struct {
	TenantID          string
	IngestionJobID    *string
	StudyInstanceUID  *string
	Status            *entity.InferenceIngestionCandidateStatus
	RetrievalFailures bool
}

// ListWorklistStudyStatuses scopes the current worklist snapshot to one tenant.
// StudyInstanceUIDs is optional and lets callers restrict the database query to
// the studies visible on the current worklist page.
type ListWorklistStudyStatuses struct {
	TenantID          string
	StudyInstanceUIDs []string
	// PrivateFrom: see ListPredictionExams.
	PrivateFrom *ResultsViewer
	Limit       int
	Offset      int
	// WithoutDeferredPartialRuns leaves out, for an exam that has another
	// run, the run on a partial exam that study-service did not start. Set
	// only with the partial-exam switch on: it reads migration 000035.
	WithoutDeferredPartialRuns bool
}

// WorklistStudyStatus is the repository projection for one logical study and
// its active run, or its latest terminal run when no active run exists.
type WorklistStudyStatus struct {
	StudyInstanceUID  string                                                 `db:"study_instance_uid"`
	IngestionStatus   entity.InferenceIngestionCandidateStatus               `db:"ingestion_status"`
	RetrievalState    *string                                                `db:"retrieval_state"`
	RetrievalError    *string                                                `db:"retrieval_error"`
	RunID             *string                                                `db:"run_id"`
	RunNumber         *int                                                   `db:"run_number"`
	RunTrigger        *entity.InferenceIngestionProcessingRunTrigger         `db:"run_trigger"`
	Phase             *entity.InferenceIngestionProcessingRunPhase           `db:"phase"`
	Outcome           *entity.InferenceIngestionProcessingRunOutcome         `db:"outcome"`
	AttentionRequired bool                                                   `db:"attention_required"`
	AttentionReasons  entity.InferenceIngestionProcessingRunAttentionReasons `db:"attention_reasons"`
	ExpectedModels    int                                                    `db:"expected_models"`
	PendingModels     int                                                    `db:"pending_models"`
	QueuedModels      int                                                    `db:"queued_models"`
	RunningModels     int                                                    `db:"running_models"`
	CompletedModels   int                                                    `db:"completed_models"`
	FailedModels      int                                                    `db:"failed_models"`
	SkippedModels     int                                                    `db:"skipped_models"`
	CancelledModels   int                                                    `db:"cancelled_models"`
	ActiveModels      int                                                    `db:"active_models"`
	Version           *int64                                                 `db:"version"`
	StartedAt         *time.Time                                             `db:"started_at"`
	CompletedAt       *time.Time                                             `db:"completed_at"`
	UpdatedAt         time.Time                                              `db:"updated_at"`
}

// WorklistStudyStatusPage carries limit+1 pagination information without a
// separate count query.
type WorklistStudyStatusPage struct {
	Studies []WorklistStudyStatus
	HasMore bool
}

type GetOnboardingModelQuestionnaireAnswer struct {
	TenantID string
	UserID   string
	ModelID  *string
}

type UpdateInferenceModel struct {
	ID                  string
	DisallowedDICOMTags []string
	OutputMode          entity.OutputMode
}

// ReplaceInferenceModelRegistration is a compare-and-swap request. Both
// expected fields must still match before the deployment can be replaced.
type ReplaceInferenceModelRegistration struct {
	ID                     string
	TenantID               string
	ExpectedContainerID    string
	ExpectedImageReference string
	Deployment             entity.InferenceModelDeployment
	// KeepsRunningImage marks a move of the running image to another GPU. Such
	// an image may be a local build, which has no registry digest.
	KeepsRunningImage bool
}

// RestoreInferenceModelRegistration atomically restores the rollback baseline
// if the candidate is still the registered deployment.
type RestoreInferenceModelRegistration struct {
	ID                     string
	TenantID               string
	ExpectedContainerID    string
	ExpectedImageReference string
	Previous               entity.InferenceModelDeployment
}

type UpdateInferenceIngestionJob struct {
	ID                     string
	TenantID               string
	Modalities             []string
	StabilityMinutes       uint
	RecentWindowMinutes    uint
	MissingPollsThreshold  uint
	StudyTimeStart         *string
	StudyTimeEnd           *string
	ScheduleStartTimestamp time.Time
	ScheduleEndTimestamp   time.Time
	// NotificationsEnabled nil leaves the stored value unchanged.
	NotificationsEnabled *bool
}

type UpgradeInferenceIngestionJob struct {
	ID                   string
	TenantID             string
	ExpectedModelVersion string
	ContainerID          string
	ModelID              string
	ModelName            string
	ModelVersion         string
}

// ProcessingRunNotificationJob is one automatic ingestion job behind a
// processing run, reduced to what the notification audience needs.
type ProcessingRunNotificationJob struct {
	IngestionJobID       string  `db:"ingestion_job_id"`
	CreatedByUserID      *string `db:"created_by_user_id"`
	NotificationsEnabled bool    `db:"notifications_enabled"`
}

type UpsertModelFeedback struct {
	ID                string
	TenantID          string
	UserID            string
	InferenceModelID  string
	ModelID           string
	FeedbackType      entity.FeedbackType
	RunID             string
	ExecutionID       string
	StudyServiceJobID string
	// Answers replace the stored answers of the vote.
	Answers []AddModelFeedbackAnswer
}

type UpsertIngestionCandidate struct {
	ID                string
	TenantID          string
	IngestionJobID    string
	StudyInstanceUID  string
	StudyDate         *string
	StudyTime         *string
	ModalitiesInStudy *string
	PatientID         *string
	AccessionNumber   *string
	SeriesCount       *int
	InstanceCount     *int
}

type UpdateCandidateRetrievalState struct {
	ID                        string
	OrthancJobIDs             []string
	LastRetrievalState        *string
	LastRetrievalError        *string
	LastRetrievalErrorDetails *string
}

type UpdateCandidateDispatchState struct {
	ID                      string
	LastDispatchError       *string
	LastDispatchAttemptedAt *time.Time
}

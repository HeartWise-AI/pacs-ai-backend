package types

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type AddInferenceModel struct {
	TenantID    string
	Name        string
	DockerImage string
	OutputMode  entity.OutputMode
}

type DeployInferenceModelVersion struct {
	TargetGPUUUID       string
	ExpectedContainerID string
	TenantID            string
	ModelID             string
	VersionID           string
	ActorUserID         string
	// KeepRunningImage recreates the container from the image it runs (a GPU
	// move) instead of deploying VersionID. Automatic marks a move started by
	// the placement loop: it is refused rather than disturb a model in use.
	KeepRunningImage bool
	Automatic        bool
}

type DeployInferenceModelVersionResult struct {
	Operation entity.InferenceModelDeploymentOperation
}

type GetInferenceModelDeploymentOperation struct {
	TenantID     string
	ModelID      string
	DeploymentID string
}

type GetInferenceModelVersions struct {
	TenantID string
	ModelID  string
}

type GetInferenceModelVersionResult struct {
	Version entity.InferenceModelVersion
	Active  bool
}

type AddOnboardingModelQuestionnaireAnswer struct {
	ID                                  string
	TenantID                            string
	UserID                              string
	ModelID                             string
	OnboardingModelQuestionnaireAnswers []OnboardingModelQuestionnaireAnswer
}

type CreateInferenceIngestionJob struct {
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
	StudyTimeStart         string
	StudyTimeEnd           string
	ScheduleStartTimestamp uint64
	ScheduleEndTimestamp   uint64
	// CreatedByUserID is the authenticated user creating the job.
	CreatedByUserID string
	// NotificationsEnabled nil means on.
	NotificationsEnabled *bool
}

type CreateStudyProcessingRun struct {
	TenantID         string
	StudyInstanceUID string
	UserID           *string
	// RunOrigin is recorded in the AI usage log (reprocess-batch).
	RunOrigin string
}

// NotEnoughSeriesStoredError refuses a run on an exam that is not complete
// for a model that may run on a partial exam: it says how many wholly
// stored series the model needs and how many there are.
type NotEnoughSeriesStoredError struct {
	Needed int `json:"needed"`
	Stored int `json:"stored"`
}

func (*NotEnoughSeriesStoredError) Error() string { return apiError.NotEnoughSeriesStored }

// PartialExamDispatch is the part of POST /ingest/study for a run on an
// exam that is not complete: the wholly stored series the model may read,
// and how many of them must show one of the views it takes.
type PartialExamDispatch struct {
	SeriesInstanceUIDs   []string `json:"series_instance_uids"`
	MinimumEligibleViews int      `json:"minimum_eligible_views"`
	EligibleViews        []string `json:"eligible_views,omitempty"`
}

type CreateStudyProcessingRunResult struct {
	Run        entity.InferenceIngestionProcessingRun
	Executions []entity.InferenceIngestionProcessingJob
	Created    bool
}

type RecalculateStudyProcessingRun struct {
	TenantID                     string
	ProcessingRunID              string
	WholeRunCancelled            bool
	AttentionReasonsToAdd        entity.InferenceIngestionProcessingRunAttentionReasons
	AttentionReasonCodesToRemove []string
}

type RecalculateStudyProcessingRunResult struct {
	Run    entity.InferenceIngestionProcessingRun
	Counts entity.InferenceIngestionProcessingRunExecutionCounts
}

type DispatchStudyIntent string

const (
	DispatchStudyIntentAutomatic       DispatchStudyIntent = "automatic"
	DispatchStudyIntentManualReprocess DispatchStudyIntent = "manual_reprocess"
)

type BuildStudyServiceDispatchRequestInput struct {
	IngestionJob          entity.InferenceIngestionJob
	Candidate             entity.InferenceIngestionCandidate
	OrthancStudyID        *string
	RetrievalAttemptID    *string
	ProcessingRunID       *string
	ProcessingExecutionID *string
	DispatchIntent        DispatchStudyIntent
	RequestID             *string
	// SeriesInstanceUIDs is the caller-selected series of a viewer run; empty
	// lets study-service use every series of the modality.
	SeriesInstanceUIDs []string
	// RunPhase is the procedure phase the user declared for those series;
	// empty lets study-service decide.
	RunPhase string
	// PartialExam: the run is on an exam that is not complete.
	PartialExam *PartialExamDispatch
	// ExamCoverage is what the execution was given before it is sent; nil
	// while runs on a partial exam are off.
	ExamCoverage *entity.ExamCoverage
}

type DispatchStudyRequest struct {
	Deployment            *entity.ActiveDeployment `json:"deployment,omitempty"`
	XRequestID            string                   `json:"-"`
	TenantID              *string                  `json:"tenant_id"`
	IngestionJobID        *string                  `json:"ingestion_job_id"`
	CandidateID           *string                  `json:"candidate_id"`
	RetrievalAttemptID    *string                  `json:"retrieval_attempt_id"`
	ProcessingRunID       *string                  `json:"processing_run_id,omitempty"`
	ProcessingExecutionID *string                  `json:"processing_execution_id,omitempty"`
	DispatchIntent        DispatchStudyIntent      `json:"dispatch_intent,omitempty"`
	StudyInstanceUID      string                   `json:"study_instance_uid"`
	OrthancStudyID        string                   `json:"orthanc_study_id"`
	Modality              string                   `json:"modality"`
	ModelName             string                   `json:"model_name"`
	ModelVersion          string                   `json:"model_version"`
	// SeriesInstanceUIDs restricts the job to these series. It is omitted for
	// automatic and study-wide manual dispatches.
	SeriesInstanceUIDs []string `json:"series_instance_uids,omitempty"`
	// The phase the user declared for the picked series; not sent when empty.
	DeclaredRunPhase
	// PartialExam is sent for a run on an exam that is not complete.
	PartialExam *PartialExamDispatch `json:"partial_exam,omitempty"`
	// ExamCoverage says what the run is sent of its exam; study-service
	// keeps it on the job and in the stored result. Sent with every run
	// while runs on a partial exam are enabled, never otherwise.
	ExamCoverage *entity.ExamCoverageWire `json:"exam_coverage,omitempty"`
}

type DispatchStudyResponse struct {
	JobID                 string  `json:"job_id"`
	AlreadyPresent        bool    `json:"already_present"`
	ProcessingRunID       *string `json:"processing_run_id"`
	ProcessingExecutionID *string `json:"processing_execution_id"`
	RerunOf               *string `json:"rerun_of"`
	// ExamCoverage is the coverage of the job that answers; absent from a
	// study-service that does not know it.
	ExamCoverage *entity.ExamCoverageWire `json:"exam_coverage"`
	StatusCode   int                      `json:"-"`
}

type StudyServiceJob struct {
	JobID                 string     `json:"job_id"`
	StudyInstanceUID      string     `json:"study_instance_uid"`
	PatientID             string     `json:"patient_id"`
	TenantID              *string    `json:"tenant_id"`
	IngestionJobID        *string    `json:"ingestion_job_id"`
	CandidateID           *string    `json:"candidate_id"`
	RetrievalAttemptID    *string    `json:"retrieval_attempt_id"`
	ProcessingRunID       *string    `json:"processing_run_id"`
	ProcessingExecutionID *string    `json:"processing_execution_id"`
	Modality              string     `json:"modality"`
	ModelName             string     `json:"model_name"`
	ModelVersion          *string    `json:"model_version"`
	Status                string     `json:"status"`
	ErrorMessage          *string    `json:"error_message"`
	CreatedAt             *time.Time `json:"created_at"`
	StartedAt             *time.Time `json:"started_at"`
	CompletedAt           *time.Time `json:"completed_at"`

	// RetryOfJobID: see HandleStudyServiceProcessingCallback; null on other jobs
	// and from a study-service that does not send it.
	RetryOfJobID *string `json:"retry_of_job_id"`

	// ExamCoverage is the coverage study-service keeps on the job, as it
	// was sent with the dispatch; absent when the job has none.
	ExamCoverage *entity.ExamCoverageWire `json:"exam_coverage"`

	// RunPhase is the job's procedure phase and PhasePlan the plan it ran
	// with (GET /jobs/{id} run_phase, phase_plan); absent from a
	// study-service that predates phases. RunPhase is the phase recorded at
	// the dispatch: what matches or records an execution reads it.
	RunPhase  string          `json:"run_phase,omitempty"`
	PhasePlan json.RawMessage `json:"phase_plan,omitempty"`
	// EffectiveRunPhase is the phase the result counts as, and PhaseSource
	// what decided it: "run" (RunPhase) or "label" (a person's label, which
	// wins). What shows or judges a result reads them with Phase.
	EffectiveRunPhase string `json:"effective_run_phase,omitempty"`
	PhaseSource       string `json:"phase_source,omitempty"`
}

// Phase is the procedure phase the job's result counts as: the one a person
// labelled it with, else its own (RunPhaseOf).
func (job StudyServiceJob) Phase() (phase string, consistent bool) {
	if phase := labelledPhase(job.PhaseSource, job.EffectiveRunPhase); phase != "" {
		return phase, true
	}
	return RunPhaseOf(job.RunPhase, job.PhasePlan)
}

// labelledPhase is the phase a person's label gives a run, "" when none does.
func labelledPhase(phaseSource, phase string) string {
	if strings.TrimSpace(phaseSource) != PhaseSourceLabel {
		return ""
	}
	return strings.TrimSpace(phase)
}

// Diagnostic reports whether the job is a diagnostic run for certain: its
// phase is the diagnostic one and its plan names no other.
func (job StudyServiceJob) Diagnostic() bool {
	phase, consistent := job.Phase()
	return consistent && phase == DefaultRunPhase
}

// RunPhaseOf is the procedure phase of a study-service run: its run phase,
// else the phase its plan names, else the diagnostic one (a study-service that
// predates procedure phases). consistent is false when the run and its plan
// name different phases.
func RunPhaseOf(runPhase string, phasePlan json.RawMessage) (phase string, consistent bool) {
	phase, planned := strings.TrimSpace(runPhase), PhasePlanPhase(phasePlan)
	switch {
	case phase == "" && planned == "":
		return DefaultRunPhase, true
	case phase == "":
		return planned, true
	}
	return phase, planned == "" || planned == phase
}

// PhasePlanPhase is the "phase" a phase plan object names, "" when none.
func PhasePlanPhase(raw json.RawMessage) string {
	var plan struct {
		Phase *string `json:"phase"`
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &plan) != nil || plan.Phase == nil {
		return ""
	}
	return strings.TrimSpace(*plan.Phase)
}

// StudyServiceJobResult is used only by the user-triggered result lookup so
// reconciliation and list paths continue discarding detailed model payloads.
type StudyServiceJobResult struct {
	StudyServiceJob
	ResultJSON json.RawMessage `json:"result_json"`
	// SelectedViews is study-service's top-level selection audit. It stays
	// opaque; absent or null means the run did not record its selection.
	SelectedViews json.RawMessage `json:"selectedViews"`
}

// StudyServiceLatestResult is one latest completed study-service job per
// (model, modality), and per phase when every phase is asked for, from
// GET /jobs/by-study/{uid}/latest-results. Modality uses
// study-service values (for example "angiogram"), as dispatch does.
type StudyServiceLatestResult struct {
	JobID                 string          `json:"jobId"`
	ModelName             string          `json:"modelName"`
	ModelVersion          *string         `json:"modelVersion"`
	Modality              string          `json:"modality"`
	Status                string          `json:"status"`
	CreatedAt             *string         `json:"createdAt"`
	CompletedAt           *string         `json:"completedAt"`
	RerunOf               *string         `json:"rerunOf"`
	ProcessingRunID       *string         `json:"processingRunId"`
	ProcessingExecutionID *string         `json:"processingExecutionId"`
	SelectedViews         json.RawMessage `json:"selectedViews"`
	// DispatchSeriesInstanceUIDs is the series list the run was dispatched
	// with: null when study-service recorded none (the run used every series
	// of the modality), and absent from a study-service that predates the field.
	DispatchSeriesInstanceUIDs json.RawMessage `json:"dispatchSeriesInstanceUIDs,omitempty"`
	// InputVideoCount and EligibleVideoCount are the videos the run was given
	// and the ones it could use; nil when the run recorded none.
	InputVideoCount    *int `json:"inputVideoCount"`
	EligibleVideoCount *int `json:"eligibleVideoCount"`
	// Runs lists the model's completed runs for the study (newest first), the
	// reported one included; absent from a study-service that predates it. A
	// listed run carries no model name, modality or status of its own: it
	// shares the result's.
	Runs []StudyServiceLatestResult `json:"runs,omitempty"`
	// Best marks, inside Runs, the run study-service reports as the result.
	Best bool `json:"best,omitempty"`
	// Labels of the run (PACS-447); absent from an older study-service.
	Labels []string `json:"labels,omitempty"`
	// RunPhase is the run's procedure phase and PhasePlan the plan it ran
	// with; both absent from a study-service that predates procedure phases.
	// RunPhase is the one the run counts as: a person's label wins
	// (PhaseSource "label") over StoredRunPhase, the one of its dispatch.
	RunPhase       string          `json:"runPhase,omitempty"`
	StoredRunPhase string          `json:"storedRunPhase,omitempty"`
	PhaseSource    string          `json:"phaseSource,omitempty"`
	PhasePlan      json.RawMessage `json:"phasePlan,omitempty"`
	// LabelConflict: people's labels on the run name both phases; its own
	// phase then counts.
	LabelConflict *bool `json:"labelConflict,omitempty"`
	// SelectedBy says what made the run the model's result: "person" or
	// "rule"; nil on the other runs. Choice is the person's choice.
	SelectedBy *string    `json:"selectedBy,omitempty"`
	Choice     *RunChoice `json:"choice,omitempty"`

	// RetryOfJobID: see HandleStudyServiceProcessingCallback.
	RetryOfJobID *string `json:"retryOfJobId"`

	// ExamCoverage is the coverage study-service keeps on the job (under
	// either spelling of the key); absent when the job has none.
	ExamCoverage      *entity.ExamCoverageWire `json:"examCoverage,omitempty"`
	ExamCoverageSnake *entity.ExamCoverageWire `json:"exam_coverage,omitempty"`
}

// LabelledPhase is the phase a person's label gives the run, "" when none does.
func (result StudyServiceLatestResult) LabelledPhase() string {
	return labelledPhase(result.PhaseSource, result.RunPhase)
}

// ChosenByPerson tells whether a person chose the run as the result.
func (result StudyServiceLatestResult) ChosenByPerson() bool {
	return result.SelectedBy != nil && *result.SelectedBy == SelectedByPerson
}

// SaidExamCoverage is the coverage study-service says of the result.
func (result StudyServiceLatestResult) SaidExamCoverage() *entity.ExamCoverageWire {
	if result.ExamCoverage != nil {
		return result.ExamCoverage
	}
	return result.ExamCoverageSnake
}

// StudyServiceLatestResults is the study-service latest-results envelope.
type StudyServiceLatestResults struct {
	StudyInstanceUID string                     `json:"studyInstanceUID"`
	Results          []StudyServiceLatestResult `json:"results"`
	// NotShown lists the models without an entry in Results for their phase,
	// and why; absent from a study-service that predates it.
	NotShown []StudyServiceNotShown `json:"notShown,omitempty"`
}

// WithheldResult is the Kind of a completed run whose result is not shown.
const WithheldResult = "withheld"

// StudyServiceNotShown is a model that gave no result to show for the exam: its
// result is withheld, or its last run was skipped (Kind). At most one per
// model, modality and phase.
type StudyServiceNotShown struct {
	ModelName  string `json:"modelName"`
	Modality   string `json:"modality"`
	RunPhase   string `json:"runPhase"`
	JobID      string `json:"jobId"`
	Kind       string `json:"kind"`
	ReasonCode string `json:"reasonCode"`
	// Reason is study-service's sentence, passed on as written.
	Reason    NotShownReason `json:"reason"`
	CreatedAt *string        `json:"createdAt"`
}

// NotShownReason is one sentence in each language of the viewer.
type NotShownReason struct {
	FR string `json:"fr"`
	EN string `json:"en"`
}

type StudyServiceJobsResponse struct {
	Jobs     []StudyServiceJob `json:"jobs"`
	Page     int               `json:"page"`
	PageSize int               `json:"page_size"`
}

type StudyServiceCallbackDeadLetterPayload struct {
	CandidateID     string `json:"candidate_id"`
	ProcessingRunID string `json:"processing_run_id"`
	ModelName       string `json:"model_name"`
	RetryOfJobID    string `json:"retry_of_job_id"`
}

type StudyServiceCallbackDeadLetter struct {
	DeadLetterID string                                `json:"dead_letter_id"`
	JobID        string                                `json:"job_id"`
	CandidateID  *string                               `json:"candidate_id"`
	JobStatus    string                                `json:"job_status"`
	Payload      StudyServiceCallbackDeadLetterPayload `json:"payload_json"`
	Attempts     int                                   `json:"attempts"`
	LastError    string                                `json:"last_error"`
}

type StudyServiceCallbackDeadLettersResponse struct {
	DeadLetters []StudyServiceCallbackDeadLetter `json:"dead_letters"`
}

type HandleStudyServiceProcessingCallback struct {
	CandidateID           string
	RequestID             string
	EventID               string
	Sequence              *int64
	OccurredAt            *time.Time
	TenantID              string
	IngestionJobID        string
	PayloadCandidateID    string
	RetrievalAttemptID    string
	ProcessingRunID       string
	ProcessingExecutionID string
	StudyInstanceUID      string
	ModelName             string
	ModelVersion          string
	Modality              string
	Status                string
	SkipReason            *entity.InferenceIngestionProcessingJobSkipReason
	ErrorMessage          *string
	StudyServiceJobID     string
	StartedAt             *time.Time
	CompletedAt           *time.Time

	// RetryOfJobID is set when study-service started the job by itself for new
	// series of a study it had skipped: the study-service job it retries.
	RetryOfJobID string
	// JobCreatedAt is known when the job was read from study-service; an event
	// carries it only as the time of its first one (queued).
	JobCreatedAt *time.Time

	// RunPhase is the procedure phase the callback names; empty from a
	// study-service that does not say it.
	RunPhase string
}

type HandleStudyServiceProcessingCallbackResult struct {
	Outcome string
}

const WorklistNotificationTypeStudyStatusUpdated = "study_status.updated"

// WorklistNotification is the versioned aggregate published after a processing
// run change commits. TenantID is routing metadata for the broker and must
// never be exposed to the browser.
type WorklistNotification struct {
	Type              string                                                 `json:"type"`
	TenantID          string                                                 `json:"-"`
	StudyInstanceUID  string                                                 `json:"studyInstanceUID"`
	RunID             string                                                 `json:"runId"`
	RunNumber         int                                                    `json:"runNumber"`
	Trigger           entity.InferenceIngestionProcessingRunTrigger          `json:"trigger"`
	Phase             entity.InferenceIngestionProcessingRunPhase            `json:"phase"`
	Outcome           *entity.InferenceIngestionProcessingRunOutcome         `json:"outcome"`
	OutcomeRank       int                                                    `json:"outcomeRank"`
	AttentionRequired bool                                                   `json:"attentionRequired"`
	AttentionReasons  entity.InferenceIngestionProcessingRunAttentionReasons `json:"attentionReasons"`
	ExpectedModels    int                                                    `json:"expectedModels"`
	PendingModels     int                                                    `json:"pendingModels"`
	QueuedModels      int                                                    `json:"queuedModels"`
	RunningModels     int                                                    `json:"runningModels"`
	CompletedModels   int                                                    `json:"completedModels"`
	FailedModels      int                                                    `json:"failedModels"`
	SkippedModels     int                                                    `json:"skippedModels"`
	CancelledModels   int                                                    `json:"cancelledModels"`
	ActiveModels      int                                                    `json:"activeModels"`
	Version           int64                                                  `json:"version"`
	StartedAt         *time.Time                                             `json:"startedAt"`
	CompletedAt       *time.Time                                             `json:"completedAt"`
	UpdatedAt         time.Time                                              `json:"updatedAt"`
	// Optional execution context of the transition that produced this event.
	ExecutionID string                                       `json:"executionId,omitempty"`
	ModelName   string                                       `json:"modelName,omitempty"`
	Status      entity.InferenceIngestionProcessingJobStatus `json:"status,omitempty"`
	// ExamCoverage: what the result the row shows was made on; one that
	// does not say "whole" is provisional. Absent as on the REST status.
	ExamCoverage *entity.ExamCoverage `json:"examCoverage,omitempty"`
	// Audience is server-only routing metadata. It travels between gateway
	// instances inside the Redis envelope and is never serialised to browsers.
	Audience WorklistNotificationAudience `json:"-"`
}

type GetContainerInfoResult struct {
	ID         string
	Name       string
	Lifecycle  InferenceModelLifecycle
	StartedAt  time.Time
	FinishedAt time.Time
}

type InferenceModelLifecycle = dockerTypes.Lifecycle

const (
	InferenceModelLifecycleStarting = dockerTypes.LifecycleStarting
	InferenceModelLifecycleRunning  = dockerTypes.LifecycleRunning
	InferenceModelLifecyclePaused   = dockerTypes.LifecyclePaused
	InferenceModelLifecycleStopping = dockerTypes.LifecycleStopping
	InferenceModelLifecycleStopped  = dockerTypes.LifecycleStopped
	InferenceModelLifecycleDegraded = dockerTypes.LifecycleDegraded
	InferenceModelLifecycleUnknown  = dockerTypes.LifecycleUnknown
)

type GetInferenceModelResult struct {
	ID                  string
	TenantID            string
	Container           GetContainerInfoResult
	Name                string
	DockerImage         string
	DisallowedDICOMTags []string
	Envs                []string
	OutputMode          entity.OutputMode
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

type GetInferenceAvailableModelResult struct {
	ContainerID    string
	ContainerName  string
	RegistrationID string
	ModelID        string
	ModelName      string
	ModelFacts     ModelFacts
	Version        string
	Provenance     *dockerInferenceTypes.ModelProvenance
	// GPUMemoryMiB is the peak GPU memory the model declares (model-info
	// resources); waking a sleeping model needs this much free.
	GPUMemoryMiB int
	// Capabilities is the optional-endpoint list of the last good model-info,
	// so a busy or restarting container keeps its report capability.
	Capabilities                  *dockerInferenceTypes.ModelCapabilities
	DicomTargetLevel              string
	DicomUploadMin                int
	DicomUploadMax                int
	SupportedDicomModalities      []string
	SupportedDicomTags            []string
	SupportedAdditionalMetadata   []interface{}
	ApproveFeedbackQuestionnaires []interface{}
	RejectFeedbackQuestionnaires  []interface{}
	OnboardingModelQuestionnaires []interface{}
	UpstreamInputs                *dockerInferenceTypes.UpstreamInputs
	OutputMode                    entity.OutputMode
	// State is set only when sleeping models are listed: running, sleeping or
	// waking, as Docker sees the container (deployed viewers).
	State string
	// Power is the model's power state, one of the five entity.ModelPowers.
	Power entity.ModelPower
	// Retired is set only when retired models are asked for: the model is there
	// for its stored results and takes no run. ReplacedBy is the model to use.
	Retired    bool
	ReplacedBy string
}

type GetInferenceIngestionCandidates struct {
	TenantID          string
	IngestionJobID    *string
	StudyInstanceUID  *string
	Status            *string
	RetrievalFailures bool
}

type GetModelFeedbackByUser struct {
	TenantID string
	UserID   string
	ModelID  string
	// ExecutionID scopes the vote to one report; empty keeps the votes
	// stored without a report.
	ExecutionID string
}

type GetOnboardingModelQuestionnaireAnswer struct {
	TenantID string
	UserID   string
	ModelID  *string
}

type GetModelFeedbackResult struct {
	ID                   string
	TenantID             string
	UserID               string
	InferenceModelID     string
	ModelID              string
	FeedbackType         entity.FeedbackType
	ModelFeedbackAnswers []ModelFeedbackAnswerResult
}

type PredictInferenceModel struct {
	StudyInstanceUID   string
	SeriesInstanceUIDs []string
	AdditionalMetadata map[string]interface{}
	ForceJSON          *bool
	// AllowModel, when set, must accept the model of every upstream result
	// the request names (custom-role model access).
	AllowModel func(modelID string) bool
}

type RemoveModelFeedback struct {
	TenantID string
	UserID   string
	ModelID  string
	// ExecutionID scopes the vote to one report; empty keeps the votes
	// stored without a report.
	ExecutionID string
}

type UpdateInferenceModel struct {
	ID                  string
	DisallowedDICOMTags []string
	OutputMode          entity.OutputMode
}

type UpdateInferenceIngestionJob struct {
	ID                     string
	TenantID               string
	Modalities             []string
	StabilityMinutes       uint
	RecentWindowMinutes    uint
	MissingPollsThreshold  uint
	StudyTimeStart         string
	StudyTimeEnd           string
	ScheduleStartTimestamp uint64
	ScheduleEndTimestamp   uint64
	// NotificationsEnabled nil leaves the stored value unchanged.
	NotificationsEnabled *bool
}

type UpgradeInferenceIngestionJob struct {
	ID                   string
	TenantID             string
	ExpectedModelVersion string
}

type UpdateModelFeedback struct {
	ID                   *string
	TenantID             string
	UserID               string
	InferenceModelID     string
	ModelID              string
	FeedbackType         entity.FeedbackType
	ModelFeedbackAnswers []ModelFeedbackAnswer
	RunID                string
	ExecutionID          string
	StudyServiceJobID    string
}

type ModelFacts struct {
	En map[string]interface{}
}

type ModelFeedbackAnswer struct {
	ID                     string
	ModelFeedbackID        *string
	QuestionnaireID        string
	QuestionnaireQuestion  string
	QuestionnaireAnswerIDs []string
	QuestionnaireAnswers   []string
}

type ModelFeedbackAnswerResult struct {
	ID                     string
	ModelFeedbackID        string
	QuestionnaireID        string
	QuestionnaireQuestion  string
	QuestionnaireAnswerIDs []string
	QuestionnaireAnswers   []string
}

type OnboardingModelQuestionnaireAnswer struct {
	QuestionnaireID        string
	QuestionnaireQuestion  string
	QuestionnaireAnswerIDs []string
	QuestionnaireAnswers   []string
}

// WorklistNotificationAudience says who should be notified (bell + toast)
// about a worklist event. The status event itself reaches every tenant
// subscriber regardless; only the notification is filtered.
type WorklistNotificationAudience struct {
	// Resolved is false when the publisher could not determine the jobs behind
	// an automatic run (or the envelope came from an older gateway). Automatic
	// runs then notify workspace admins only.
	Resolved bool `json:"resolved"`
	// RequestedByUserID launched a manual or viewer run.
	RequestedByUserID string `json:"requestedByUserId,omitempty"`
	// CancelledByUserID cancelled the run's waiting executions, if anyone did.
	CancelledByUserID string `json:"cancelledByUserId,omitempty"`
	// AnyJobNotificationsEnabled is true when at least one automatic ingestion
	// job behind the run has notifications on.
	AnyJobNotificationsEnabled bool `json:"anyJobNotificationsEnabled"`
	// NotifyJobOwnerUserIDs are the creators of the jobs with notifications on.
	NotifyJobOwnerUserIDs []string `json:"notifyJobOwnerUserIds,omitempty"`
}

// WorklistNotificationViewer is one connected worklist client.
type WorklistNotificationViewer struct {
	UserID string
	// IsAdmin is true for workspace roles ADMIN and OWNER.
	IsAdmin bool
	// AutomaticRunsMuted is the user's personal opt-out of automatic-run notifications.
	AutomaticRunsMuted bool
}

// IsAutomaticWorklistTrigger reports whether a run was started by an
// automatic ingestion job rather than by a person.
func IsAutomaticWorklistTrigger(trigger entity.InferenceIngestionProcessingRunTrigger) bool {
	return trigger == entity.InferenceIngestionProcessingRunTriggerAuto ||
		trigger == entity.InferenceIngestionProcessingRunTriggerLegacyImport
}

// ShouldNotify applies the notification audience policy for one viewer:
//   - automatic runs notify the creators of the jobs behind the run that have
//     notifications on, plus workspace admins, unless every job has
//     notifications off, and never a viewer who muted automatic runs;
//   - every other run notifies only the user who launched it.
func (notification WorklistNotification) ShouldNotify(viewer WorklistNotificationViewer) bool {
	audience := notification.Audience
	userID := strings.TrimSpace(viewer.UserID)
	if IsAutomaticWorklistTrigger(notification.Trigger) {
		if viewer.AutomaticRunsMuted {
			return false
		}
		if !audience.Resolved {
			return viewer.IsAdmin
		}
		if !audience.AnyJobNotificationsEnabled {
			return false
		}
		if viewer.IsAdmin {
			return true
		}
		if userID == "" {
			return false
		}
		for _, ownerID := range audience.NotifyJobOwnerUserIDs {
			if ownerID == userID {
				return true
			}
		}
		return false
	}
	return userID != "" && audience.RequestedByUserID == userID
}

// CancelledByViewer reports whether this viewer cancelled the run.
func (notification WorklistNotification) CancelledByViewer(viewer WorklistNotificationViewer) bool {
	userID := strings.TrimSpace(viewer.UserID)
	return userID != "" && notification.Audience.CancelledByUserID == userID
}

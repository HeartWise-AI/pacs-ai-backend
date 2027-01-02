package http

import (
	"encoding/json"

	"github.com/go-playground/validator/v10"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// InferenceQuotaResponse exposes stable allowance and concurrency metadata.
type InferenceQuotaResponse struct {
	Allowance                    int64   `json:"allowance"`
	Used                         int64   `json:"used"`
	Remaining                    int64   `json:"remaining"`
	WindowSeconds                int64   `json:"windowSeconds"`
	ResetAfterSeconds            int64   `json:"resetAfterSeconds"`
	ResetAt                      *uint64 `json:"resetAt,omitempty"`
	MaxConcurrentExecutions      int64   `json:"maxConcurrentExecutions"`
	ActiveExecutions             int64   `json:"activeExecutions"`
	ConcurrencyRetryAfterSeconds int64   `json:"concurrencyRetryAfterSeconds"`
	MaxQueuedExecutions          int64   `json:"maxQueuedExecutions"`
	QueuedExecutions             int64   `json:"queuedExecutions"`
	QueuedRetryAfterSeconds      int64   `json:"queuedRetryAfterSeconds"`
}

var (
	Validate         *validator.Validate = validator.New(validator.WithRequiredStructEnabled())
	ValidationErrors map[string]string   = map[string]string{
		"AddInferenceModel.Name":                                                                                "Name is required.",
		"AddInferenceModel.DockerImage":                                                                         "Docker image is required.",
		"AddInferenceModel.OutputMode":                                                                          "Output mode is required.",
		"PredictInferenceModelRequest.StudyInstanceUID":                                                         "Study Instance UID is required.",
		"PredictInferenceModelRequest.SeriesInstanceUIDs":                                                       "Series Instance UIDs are required.",
		"AddOnboardingModelQuestionnaireAnswerRequest.ModelID":                                                  "Model ID is required.",
		"AddOnboardingModelQuestionnaireAnswerRequest.OnboardingModelQuestionnaireAnswers":                      "Questionnaire answers are required.",
		"AddOnboardingModelQuestionnaireAnswerRequest.OnboardingModelQuestionnaireAnswer.QuestionnaireID":       "Questionnaire answer IDs are required.",
		"AddOnboardingModelQuestionnaireAnswerRequest.OnboardingModelQuestionnaireAnswer.QuestionnaireQuestion": "Questionnaire answers are required.",
		"UpdateInferenceModelRequest.DisallowedDICOMTags":                                                       "Disallowed DICOM tags are required.",
		"UpdateInferenceModelRequest.OutputMode":                                                                "Output mode is required.",
		"UpdateInferenceModelContainerRequest.ContainerID":                                                      "Container ID is required.",
		"UpdateModelFeedbackRequest.InferenceModelID":                                                           "Inference Model ID is required.",
		"UpdateModelFeedbackRequest.ModelID":                                                                    "Model ID is required.",
		"UpdateModelFeedbackRequest.FeedbackType":                                                               "Feedback type is required.",
		"UpdateModelFeedbackRequest.RunID":                                                                      "Run ID must be at most 128 characters.",
		"UpdateModelFeedbackRequest.ExecutionID":                                                                "Execution ID must be at most 128 characters.",
		"UpdateModelFeedbackRequest.StudyServiceJobID":                                                          "Study service job ID must be at most 128 characters.",
		"ImportInferenceIngestionJob.DICOMModality":                                                             "DICOM modality is required.",
		"ImportInferenceIngestionJob.ContainerID":                                                               "Container ID is required.",
		"ImportInferenceIngestionJob.ModelID":                                                                   "Model ID is required.",
		"ImportInferenceIngestionJob.ModelName":                                                                 "Model name is required.",
		"ImportInferenceIngestionJob.ModelVersion":                                                              "Model version is required.",
		"ImportInferenceIngestionJob.Modalities":                                                                "Modalities are required.",
		"ImportInferenceIngestionJob.StabilityMinutes":                                                          "Stability minutes is required.",
		"StudyServiceProcessingCallbackRequest.StudyInstanceUID":                                                "Study Instance UID is required.",
		"StudyServiceProcessingCallbackRequest.ModelName":                                                       "Model name is required.",
		"StudyServiceProcessingCallbackRequest.ModelVersion":                                                    "Model version is required.",
		"StudyServiceProcessingCallbackRequest.Modality":                                                        "Modality is required.",
		"StudyServiceProcessingCallbackRequest.Status":                                                          "Status is required.",
		"StudyServiceProcessingCallbackRequest.StudyServiceJobID":                                               "Study-service job ID is required.",
		"StudyServiceProcessingCallbackRequest.EventID":                                                         "Event ID must be a UUID.",
		"StudyServiceProcessingCallbackRequest.Sequence":                                                        "Sequence must be greater than zero.",
		"StudyServiceProcessingCallbackRequest.RetryOfJobID":                                                    "Retried job ID must be at most 50 characters.",
	}
)

type AddInferenceModelRequest struct {
	Name        string            `json:"name" validate:"required"`
	DockerImage string            `json:"dockerImage" validate:"required"`
	OutputMode  entity.OutputMode `json:"outputMode" validate:"required"`
}

type PublishInferenceModelVersionRequest struct {
	ModelID        string                              `json:"modelId" validate:"required"`
	Version        string                              `json:"version" validate:"required"`
	ImageReference string                              `json:"imageReference" validate:"required"`
	ImageDigest    string                              `json:"imageDigest" validate:"required"`
	Channel        entity.InferenceModelVersionChannel `json:"channel" validate:"required"`
	BaseVersion    string                              `json:"baseVersion" validate:"required"`
	SourceBranch   string                              `json:"sourceBranch"`
	PullRequest    int64                               `json:"pullRequest"`
	WorkflowRun    string                              `json:"workflowRun"`
	Provenance     *entity.InferenceModelProvenance    `json:"provenance" validate:"required"`
}

// UnmarshalJSON holds the published provenance to the rules of model-info: an
// unknown, misspelled or null field is an error. Decoding into the entity alone
// would drop it, and the catalog would then contradict the image.
func (request *PublishInferenceModelVersionRequest) UnmarshalJSON(data []byte) error {
	type publishRequestAlias PublishInferenceModelVersionRequest

	var decoded publishRequestAlias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var served struct {
		Provenance *dockerInferenceTypes.ModelProvenance `json:"provenance"`
	}
	if err := json.Unmarshal(data, &served); err != nil {
		return err
	}
	*request = PublishInferenceModelVersionRequest(decoded)
	return nil
}

type InferenceModelVersionResponse struct {
	ID             string                              `json:"id"`
	ModelID        string                              `json:"modelId"`
	Version        string                              `json:"version"`
	ImageReference string                              `json:"imageReference"`
	ImageDigest    string                              `json:"imageDigest"`
	Channel        entity.InferenceModelVersionChannel `json:"channel"`
	BaseVersion    string                              `json:"baseVersion"`
	SourceBranch   string                              `json:"sourceBranch,omitempty"`
	PullRequest    int64                               `json:"pullRequest,omitempty"`
	WorkflowRun    string                              `json:"workflowRun,omitempty"`
	Provenance     *entity.InferenceModelProvenance    `json:"provenance"`
	Status         entity.InferenceModelVersionStatus  `json:"status"`
	PublishedAt    uint64                              `json:"publishedAt"`
	Active         bool                                `json:"active"`
}

type DeployInferenceModelVersionResponse struct {
	DeploymentID string                                         `json:"deploymentId"`
	Status       entity.InferenceModelDeploymentOperationStatus `json:"status"`
	Stage        entity.InferenceModelDeploymentOperationStage  `json:"stage"`
}

type GetInferenceModelDeploymentOperationResponse struct {
	Deployment entity.InferenceModelDeploymentOperation `json:"deployment"`
}

// InferenceModelDeploymentEventResponse is the safe, resumable progress
// contract exposed by the model deployment SSE endpoint.
type InferenceModelDeploymentEventResponse struct {
	DeploymentID        string                                         `json:"deploymentId"`
	Status              entity.InferenceModelDeploymentOperationStatus `json:"status"`
	Stage               entity.InferenceModelDeploymentOperationStage  `json:"stage"`
	Sequence            int64                                          `json:"sequence"`
	Timestamp           int64                                          `json:"timestamp"`
	ElapsedMilliseconds int64                                          `json:"elapsedMilliseconds"`
	Terminal            bool                                           `json:"terminal"`
	ErrorCode           string                                         `json:"errorCode,omitempty"`
	ErrorMessage        string                                         `json:"errorMessage,omitempty"`
	RollbackError       string                                         `json:"rollbackError,omitempty"`
}

type AddOnboardingModelQuestionnaireAnswerRequest struct {
	ModelID                             string                               `json:"modelId" validate:"required"`
	OnboardingModelQuestionnaireAnswers []OnboardingModelQuestionnaireAnswer `json:"onboardingModelQuestionnaireAnswers" validate:"required"`
}

type CreateInferenceIngestionJobRequest struct {
	DICOMModality          string   `json:"dicomModality" validate:"required"`
	ContainerID            string   `json:"containerId" validate:"required"`
	ModelID                string   `json:"modelId" validate:"required"`
	ModelName              string   `json:"modelName" validate:"required"`
	ModelVersion           string   `json:"modelVersion" validate:"required"`
	Modalities             []string `json:"modalities" validate:"required"`
	StabilityMinutes       uint     `json:"stabilityMinutes"`
	IntervalInMinutes      uint     `json:"intervalInMinutes,omitempty"`
	RecentWindowMinutes    uint     `json:"recentWindowMinutes,omitempty"`
	MissingPollsThreshold  uint     `json:"missingPollsThreshold,omitempty"`
	StudyTimeStart         string   `json:"studyTimeStart,omitempty"`
	StudyTimeEnd           string   `json:"studyTimeEnd,omitempty"`
	ScheduleStartTimestamp uint64   `json:"scheduleStartTimestamp"`
	ScheduleEndTimestamp   uint64   `json:"scheduleEndTimestamp"`
	// NotificationsEnabled is optional; absent means on.
	NotificationsEnabled *bool `json:"notificationsEnabled,omitempty"`
}

type CreateStudyProcessingRunResponse struct {
	RunID     string                                        `json:"runId"`
	RunNumber int                                           `json:"runNumber"`
	Trigger   entity.InferenceIngestionProcessingRunTrigger `json:"trigger"`
	Phase     entity.InferenceIngestionProcessingRunPhase   `json:"phase"`
	// Outcome is null while the run is active, as on every run payload.
	Outcome        *entity.InferenceIngestionProcessingRunOutcome `json:"outcome"`
	OutcomeRank    int                                            `json:"outcomeRank"`
	ExpectedModels int                                            `json:"expectedModels"`
}

type BulkReprocessStudiesRequest struct {
	StudyInstanceUIDs []string `json:"studyInstanceUIDs"`
}

type BulkReprocessStudyResultResponse struct {
	StudyInstanceUID  string                            `json:"studyInstanceUID"`
	Accepted          bool                              `json:"accepted"`
	Run               *CreateStudyProcessingRunResponse `json:"run,omitempty"`
	ErrorCode         string                            `json:"errorCode,omitempty"`
	Message           string                            `json:"message,omitempty"`
	RetryAfterSeconds int64                             `json:"retryAfterSeconds,omitempty"`
}

type BulkReprocessStudiesResponse struct {
	Results       []BulkReprocessStudyResultResponse `json:"results"`
	AcceptedCount int                                `json:"acceptedCount"`
	RejectedCount int                                `json:"rejectedCount"`
}

type PredictInferenceModelRequest struct {
	StudyInstanceUID   string                 `json:"studyInstanceUID" validate:"required"`
	SeriesInstanceUIDs []string               `json:"seriesInstanceUIDs" validate:"required"`
	AdditionalMetadata map[string]interface{} `json:"additionalMetadata"`
	ForceJSON          *bool                  `json:"forceJSON,omitempty"`
}

// ManagedInferencePredictRequest is the trusted study-service gateway payload.
type ManagedInferencePredictRequest struct {
	TenantID     string                              `json:"tenantId" validate:"required"`
	ContainerRef string                              `json:"containerRef" validate:"required"`
	Request      dockerInferenceTypes.PredictRequest `json:"request" validate:"required"`
}

type UpdateInferenceModelRequest struct {
	DisallowedDICOMTags []string          `json:"disallowedDICOMTags" validate:"required"`
	OutputMode          entity.OutputMode `json:"outputMode" validate:"required"`
}

type UpdateInferenceModelContainerRequest struct {
	ContainerID string `json:"containerId" validate:"required"`
}

type UpdateInferenceIngestionJobRequest struct {
	Modalities             []string `json:"modalities" validate:"required"`
	StabilityMinutes       uint     `json:"stabilityMinutes"`
	IntervalInMinutes      uint     `json:"intervalInMinutes,omitempty"`
	RecentWindowMinutes    uint     `json:"recentWindowMinutes,omitempty"`
	MissingPollsThreshold  uint     `json:"missingPollsThreshold,omitempty"`
	StudyTimeStart         string   `json:"studyTimeStart,omitempty"`
	StudyTimeEnd           string   `json:"studyTimeEnd,omitempty"`
	ScheduleStartTimestamp uint64   `json:"scheduleStartTimestamp"`
	ScheduleEndTimestamp   uint64   `json:"scheduleEndTimestamp"`
	// NotificationsEnabled is optional; absent leaves the stored value unchanged.
	NotificationsEnabled *bool `json:"notificationsEnabled,omitempty"`
}

// UpgradeInferenceIngestionJobRequest carries the job snapshot observed by the
// administrator. The server resolves the target model registration itself.
type UpgradeInferenceIngestionJobRequest struct {
	ExpectedModelVersion string `json:"expectedModelVersion" validate:"required"`
}

type UpdateModelFeedbackRequest struct {
	ID                   *string               `json:"id"`
	InferenceModelID     string                `json:"inferenceModelId" validate:"required"`
	ModelID              string                `json:"modelId" validate:"required"`
	FeedbackType         entity.FeedbackType   `json:"feedbackType" validate:"required"`
	ModelFeedbackAnswers []ModelFeedbackAnswer `json:"modelFeedbackAnswers"`
	// Optional reference to the report the vote was cast from.
	RunID             string `json:"runId,omitempty" validate:"omitempty,max=128"`
	ExecutionID       string `json:"executionId,omitempty" validate:"omitempty,max=128"`
	StudyServiceJobID string `json:"studyServiceJobId,omitempty" validate:"omitempty,max=128"`
}

type StudyServiceProcessingCallbackRequest struct {
	EventID               string                                            `json:"event_id" validate:"omitempty,uuid"`
	Sequence              *int64                                            `json:"sequence" validate:"omitempty,gt=0"`
	OccurredAt            *string                                           `json:"occurred_at"`
	TenantID              string                                            `json:"tenant_id"`
	IngestionJobID        string                                            `json:"ingestion_job_id"`
	CandidateID           string                                            `json:"candidate_id"`
	RetrievalAttemptID    string                                            `json:"retrieval_attempt_id"`
	StudyInstanceUID      string                                            `json:"study_instance_uid" validate:"required"`
	ProcessingRunID       *string                                           `json:"processing_run_id"`
	ProcessingExecutionID *string                                           `json:"processing_execution_id"`
	ModelName             string                                            `json:"model_name" validate:"required"`
	ModelVersion          string                                            `json:"model_version" validate:"required"`
	Modality              string                                            `json:"modality" validate:"required"`
	Status                string                                            `json:"status" validate:"required"`
	SkipReason            *entity.InferenceIngestionProcessingJobSkipReason `json:"skip_reason"`
	ErrorMessage          *string                                           `json:"error_message"`
	StudyServiceJobID     string                                            `json:"study_service_job_id" validate:"required"`
	StartedAt             *string                                           `json:"started_at"`
	CompletedAt           *string                                           `json:"completed_at"`

	// RetryOfJobID is the skipped study-service job this one runs again; only
	// jobs study-service started by itself carry it.
	RetryOfJobID *string `json:"retry_of_job_id" validate:"omitempty,max=50"`

	// RunPhase is the procedure phase of the job, from a study-service that
	// says it. It is compared with the phase stored at dispatch, never stored.
	RunPhase *string `json:"run_phase" validate:"omitempty,max=64"`
}

type GetContainerInfoResponse struct {
	ID         string                               `json:"id"`
	Name       string                               `json:"name"`
	Lifecycle  serviceTypes.InferenceModelLifecycle `json:"lifecycle"`
	StartedAt  uint64                               `json:"startedAt"`
	FinishedAt uint64                               `json:"finishedAt"`
}

type GetInferenceModelContainerResponse struct {
	ID         string                               `json:"id"`
	Name       string                               `json:"name"`
	Lifecycle  serviceTypes.InferenceModelLifecycle `json:"lifecycle"`
	StartedAt  uint64                               `json:"startedAt"`
	FinishedAt uint64                               `json:"finishedAt"`
}

type GetInferenceModelResponse struct {
	ID                  string                             `json:"id"`
	TenantID            string                             `json:"tenantId"`
	Container           GetInferenceModelContainerResponse `json:"container"`
	Name                string                             `json:"name"`
	DockerImage         string                             `json:"dockerImage"`
	Envs                []string                           `json:"envs"`
	DisallowedDICOMTags []string                           `json:"disallowedDICOMTags"`
	OutputMode          entity.OutputMode                  `json:"outputMode"`
	CreatedAt           uint64                             `json:"createdAt"`
	UpdatedAt           uint64                             `json:"updatedAt"`
}

type GetInferenceAvailableModelResponse struct {
	ContainerID                   string                                `json:"containerId"`
	ContainerName                 string                                `json:"containerName"`
	RegistrationID                string                                `json:"registrationId"`
	ModelID                       string                                `json:"modelId"`
	ModelName                     string                                `json:"modelName"`
	ModelFacts                    ModelFacts                            `json:"modelFacts"`
	Version                       string                                `json:"version"`
	Provenance                    *dockerInferenceTypes.ModelProvenance `json:"provenance,omitempty"`
	DicomTargetLevel              string                                `json:"dicomTargetLevel"`
	DicomUploadMin                int                                   `json:"dicomUploadMin"`
	DicomUploadMax                int                                   `json:"dicomUploadMax"`
	SupportedDicomModalities      []string                              `json:"supportedDicomModalities"`
	SupportedDicomTags            []string                              `json:"supportedDicomTags"`
	SupportedAdditionalMetadata   []interface{}                         `json:"supportedAdditionalMetadata"`
	UpstreamInputs                *dockerInferenceTypes.UpstreamInputs  `json:"upstreamInputs,omitempty"`
	ApproveFeedbackQuestionnaires []interface{}                         `json:"approveFeedbackQuestionnaires"`
	RejectFeedbackQuestionnaires  []interface{}                         `json:"rejectFeedbackQuestionnaires"`
	OnboardingModelQuestionnaires []interface{}                         `json:"onboardingModelQuestionnaires"`
	OutputMode                    entity.OutputMode                     `json:"outputMode"`
	// State: "running", "sleeping" or "waking"; only with includeSleeping=true.
	// Kept for deployed viewers; Power is the full state.
	State string `json:"state,omitempty"`
	// Power: "sleeping", "waking", "running", "idle_stopping" or "unavailable";
	// only with includeSleeping=true.
	Power entity.ModelPower `json:"power,omitempty"`
	// Retired: only with includeRetired=true, for a model of RETIRED_MODELS:
	// its stored results can be read, nothing can be run. ReplacedBy names the
	// model to use instead.
	Retired    bool   `json:"retired,omitempty"`
	ReplacedBy string `json:"replacedBy,omitempty"`
}

type GetInferenceIngestionJobResponse struct {
	ID                     string   `json:"id"`
	TenantID               string   `json:"tenantId"`
	DICOMModality          string   `json:"dicomModality"`
	ContainerID            string   `json:"containerId"`
	ModelID                string   `json:"modelId"`
	ModelName              string   `json:"modelName"`
	ModelVersion           string   `json:"modelVersion"`
	Modalities             []string `json:"modalities"`
	StabilityMinutes       uint     `json:"stabilityMinutes"`
	RecentWindowMinutes    uint     `json:"recentWindowMinutes"`
	MissingPollsThreshold  uint     `json:"missingPollsThreshold"`
	StudyTimeStart         string   `json:"studyTimeStart"`
	StudyTimeEnd           string   `json:"studyTimeEnd"`
	ScheduleStartTimestamp uint64   `json:"scheduleStartTimestamp"`
	ScheduleEndTimestamp   uint64   `json:"scheduleEndTimestamp"`
	Status                 string   `json:"status"`
	LastExecutedAt         uint64   `json:"lastExecutedAt"`
	CreatedAt              uint64   `json:"createdAt"`
	UpdatedAt              uint64   `json:"updatedAt"`
	// CreatedByUserID is null for jobs created before the creator was recorded.
	CreatedByUserID      *string `json:"createdByUserId"`
	NotificationsEnabled bool    `json:"notificationsEnabled"`
	// PausedForDeploy: a model deployment paused the job (status STOPPED here)
	// and resumes it; start and stop answer 409 meanwhile.
	PausedForDeploy bool `json:"pausedForDeploy,omitempty"`
}

type GetInferenceIngestionCandidateResponse struct {
	ID                        string   `json:"id"`
	TenantID                  string   `json:"tenantId"`
	IngestionJobID            string   `json:"ingestionJobId"`
	StudyInstanceUID          string   `json:"studyInstanceUID"`
	StudyDate                 string   `json:"studyDate"`
	StudyTime                 string   `json:"studyTime"`
	ModalitiesInStudy         string   `json:"modalitiesInStudy"`
	PatientID                 string   `json:"patientId"`
	AccessionNumber           string   `json:"accessionNumber"`
	SeriesCount               int      `json:"seriesCount"`
	InstanceCount             int      `json:"instanceCount"`
	FirstSeenAt               uint64   `json:"firstSeenAt"`
	LastSeenAt                uint64   `json:"lastSeenAt"`
	LastChangedAt             uint64   `json:"lastChangedAt"`
	MissingPolls              int      `json:"missingPolls"`
	Status                    string   `json:"status"`
	RetrievalQueuedAt         uint64   `json:"retrievalQueuedAt"`
	RetrievedAt               uint64   `json:"retrievedAt"`
	OrthancJobIDs             []string `json:"orthancJobIds"`
	LastRetrievalState        string   `json:"lastRetrievalState"`
	LastRetrievalError        string   `json:"lastRetrievalError"`
	LastRetrievalErrorDetails string   `json:"lastRetrievalErrorDetails"`
	LastRetrievalCheckedAt    uint64   `json:"lastRetrievalCheckedAt"`
	ProcessingStatus          string   `json:"processingStatus"`
	ProcessingStatusAt        uint64   `json:"processingStatusAt"`
	// Outcome and OutcomeRank are those of the run ProcessingStatus stands
	// for; both are null without one.
	Outcome                 *entity.InferenceIngestionProcessingRunOutcome `json:"outcome"`
	OutcomeRank             *int                                           `json:"outcomeRank"`
	LastDispatchError       string                                         `json:"lastDispatchError"`
	LastDispatchAttemptedAt uint64                                         `json:"lastDispatchAttemptedAt"`
	CreatedAt               uint64                                         `json:"createdAt"`
	UpdatedAt               uint64                                         `json:"updatedAt"`
}

type GetModelFeedbackResponse struct {
	ID                   string                      `json:"id"`
	TenantID             string                      `json:"tenantId"`
	UserID               string                      `json:"userId"`
	InferenceModelID     string                      `json:"inferenceModelId"`
	ModelID              string                      `json:"modelId"`
	FeedbackType         entity.FeedbackType         `json:"feedbackType"`
	ModelFeedbackAnswers []ModelFeedbackAnswerResult `json:"modelFeedbackAnswers"`
}

type GetOnboardingModelQuestionnaireAnswerResponse struct {
	ID                     string   `json:"id"`
	TenantID               string   `json:"tenantId"`
	UserID                 string   `json:"userId"`
	ModelID                string   `json:"modelId"`
	QuestionnaireID        string   `json:"questionnaireId"`
	QuestionnaireQuestion  string   `json:"questionnaireQuestion"`
	QuestionnaireAnswerIDs []string `json:"questionnaireAnswerIds"`
	QuestionnaireAnswers   []string `json:"questionnaireAnswers"`
	CreatedAt              uint64   `json:"createdAt"`
	UpdatedAt              uint64   `json:"updatedAt"`
}

type ModelFacts struct {
	En map[string]interface{} `json:"en"`
}

type ModelFeedbackAnswer struct {
	QuestionnaireID        string   `json:"questionnaireId"`
	QuestionnaireQuestion  string   `json:"questionnaireQuestion"`
	QuestionnaireAnswerIDs []string `json:"questionnaireAnswerIds"`
	QuestionnaireAnswers   []string `json:"questionnaireAnswers"`
}

type ModelFeedbackAnswerResult struct {
	ID                     string   `json:"id"`
	ModelFeedbackID        string   `json:"modelFeedbackId"`
	QuestionnaireID        string   `json:"questionnaireId"`
	QuestionnaireQuestion  string   `json:"questionnaireQuestion"`
	QuestionnaireAnswerIDs []string `json:"questionnaireAnswerIds"`
	QuestionnaireAnswers   []string `json:"questionnaireAnswers"`
}

type OnboardingModelQuestionnaireAnswer struct {
	QuestionnaireID        string   `json:"questionnaireId" validate:"required"`
	QuestionnaireQuestion  string   `json:"questionnaireQuestion" validate:"required"`
	QuestionnaireAnswerIDs []string `json:"questionnaireAnswerIds"`
	QuestionnaireAnswers   []string `json:"questionnaireAnswers"`
}

type ImportInferenceIngestionJob struct {
	DICOMModality          string `csv:"dicom_modality" validate:"required"`
	ContainerID            string `csv:"container_id" validate:"required"`
	ModelID                string `csv:"model_id" validate:"required"`
	ModelName              string `csv:"model_name" validate:"required"`
	ModelVersion           string `csv:"model_version" validate:"required"`
	Modalities             string `csv:"modalities" validate:"required"`
	StabilityMinutes       uint   `csv:"stability_minutes" validate:"required"`
	RecentWindowMinutes    uint   `csv:"recent_window_minutes"`
	MissingPollsThreshold  uint   `csv:"missing_polls_threshold"`
	StudyTimeStart         string `csv:"study_time_start"`
	StudyTimeEnd           string `csv:"study_time_end"`
	ScheduleStartTimestamp string `csv:"schedule_start_timestamp"`
	ScheduleEndTimestamp   string `csv:"schedule_end_timestamp"`
	// NotificationsEnabled is an optional column: absent or empty means on.
	NotificationsEnabled string `csv:"notifications_enabled"`
}

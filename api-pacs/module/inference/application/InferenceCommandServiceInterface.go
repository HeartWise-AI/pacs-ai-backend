package application

import (
	"context"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// InferenceCommandServiceInterface holds the implementable methods for the user command service
type InferenceCommandServiceInterface interface {
	// AddInferenceModel adds an inference model
	AddInferenceModel(ctx context.Context, data types.AddInferenceModel) error
	// PublishInferenceModelVersion adds an immutable artifact to the global catalog.
	PublishInferenceModelVersion(ctx context.Context, version entity.InferenceModelVersion) (entity.InferenceModelVersion, error)
	// DeployInferenceModelVersion activates an explicitly selected catalog version.
	DeployInferenceModelVersion(ctx context.Context, data types.DeployInferenceModelVersion) (types.DeployInferenceModelVersionResult, error)
	// GetInferenceModelDeploymentOperation returns one tenant-scoped durable deployment operation.
	GetInferenceModelDeploymentOperation(ctx context.Context, data types.GetInferenceModelDeploymentOperation) (entity.InferenceModelDeploymentOperation, error)
	// AddOnboardingModelQuestionnaireAnswers adds onboarding model questionnaire answers
	AddOnboardingModelQuestionnaireAnswers(ctx context.Context, data types.AddOnboardingModelQuestionnaireAnswer) error
	// CreateInferenceIngestionJob creates an inference ingestion job
	CreateInferenceIngestionJob(ctx context.Context, data types.CreateInferenceIngestionJob) error
	// CreateAutomaticStudyProcessingRun creates or reuses an automatic study-processing plan.
	CreateAutomaticStudyProcessingRun(ctx context.Context, data types.CreateStudyProcessingRun) (types.CreateStudyProcessingRunResult, error)
	// CreateManualStudyProcessingRun creates a new manual study-processing plan when no run is active.
	CreateManualStudyProcessingRun(ctx context.Context, data types.CreateStudyProcessingRun) (types.CreateStudyProcessingRunResult, error)
	// CreateViewerModelRun creates a single-model VIEWER_REQUEST run requested from the viewer.
	CreateViewerModelRun(ctx context.Context, data types.CreateViewerModelRun) (types.CreateViewerModelRunResult, error)
	// CancelProcessingRun cancels the models of a run that have not started computing.
	CancelProcessingRun(ctx context.Context, data types.CancelProcessingRun) (types.ProcessingRunDetail, error)
	// RecalculateStudyProcessingRun calculates and persists one authoritative run aggregate.
	RecalculateStudyProcessingRun(ctx context.Context, data types.RecalculateStudyProcessingRun) (types.RecalculateStudyProcessingRunResult, error)
	// ExecuteInferenceIngestionRunner execute inference ingestion runner
	ExecuteInferenceIngestionRunner(ctx context.Context) error
	// ExecuteInferenceIngestionRetrievalWorker executes queued ingestion retrievals
	ExecuteInferenceIngestionRetrievalWorker(ctx context.Context) error
	// BuildStudyServiceDispatchRequest resolves a study-service ingest request for one candidate/job pair
	BuildStudyServiceDispatchRequest(ctx context.Context, data types.BuildStudyServiceDispatchRequestInput) (types.DispatchStudyRequest, error)
	// DispatchStudy sends a POST /ingest/study request to study-service
	DispatchStudy(ctx context.Context, data types.DispatchStudyRequest) (types.DispatchStudyResponse, error)
	// HandleStudyServiceProcessingCallback persists a study-service processing callback
	HandleStudyServiceProcessingCallback(ctx context.Context, data types.HandleStudyServiceProcessingCallback) (types.HandleStudyServiceProcessingCallbackResult, error)
	// GenerateInferenceModelPredictRequest generates the prediction request payload
	GenerateInferenceModelPredictRequest(ctx context.Context, tenantID, containerID string, data types.PredictInferenceModel) (dockerInferenceTypes.PredictRequest, string, error)
	// ImportInferenceIngestionJobs imports inference ingestion jobs
	ImportInferenceIngestionJobs(ctx context.Context, data []types.CreateInferenceIngestionJob) error
	// PredictInferenceModel predicts an inference model
	PredictInferenceModel(ctx context.Context, tenantID, containerID string, userID *string, data types.PredictInferenceModel) (dockerInferenceTypes.PredictResponse, error)
	// PredictPreparedInferenceModel authorizes and executes a prepared internal prediction request.
	PredictPreparedInferenceModel(ctx context.Context, tenantID, containerRef string, request dockerInferenceTypes.PredictRequest) (dockerInferenceTypes.PredictResponse, error)
	// RemoveInferenceModel rejects legacy delete/re-add; use decommission.
	RemoveInferenceModel(ctx context.Context, tenantID, ID string) error
	// PreviewInferenceModelDecommission returns removal impact without deleting.
	PreviewInferenceModelDecommission(ctx context.Context, data types.PreviewInferenceModelDecommission) (types.InferenceModelDecommissionImpact, error)
	// DecommissionInferenceModel performs explicit removal when policy allows.
	DecommissionInferenceModel(ctx context.Context, data types.DecommissionInferenceModel) error
	// RemoveInferenceIngestionJob removes an inference ingestion job
	RemoveInferenceIngestionJob(ctx context.Context, ID string) error
	// RemoveModelFeedback removes model feedback
	RemoveModelFeedback(ctx context.Context, data types.RemoveModelFeedback) error
	// RemoveOnboardingModelQuestionnaireAnswer removes an onboarding model questionnaire answer
	RemoveOnboardingModelQuestionnaireAnswer(ctx context.Context, ID string) error
	// RestartInferenceModelContainer restarts an inference model container
	RestartInferenceModelContainer(ctx context.Context, tenantID, containerID string) error
	// StartInferenceModelContainer starts an inference model container
	StartInferenceModelContainer(ctx context.Context, tenantID, containerID string) error
	// StartInferenceIngestionJob starts an inference ingestion job
	StartInferenceIngestionJob(ctx context.Context, jobID string) error
	// StopInferenceModelContainer stops an inference model container
	StopInferenceModelContainer(ctx context.Context, tenantID, containerID string) error
	// StopInferenceIngestionJob stops an inference ingestion job
	StopInferenceIngestionJob(ctx context.Context, jobID string) error
	// UpdateInferenceModel updates an inference model
	UpdateInferenceModel(ctx context.Context, data types.UpdateInferenceModel) error
	// UpdateInferenceIngestionJob updates an inference ingestion job
	UpdateInferenceIngestionJob(ctx context.Context, data types.UpdateInferenceIngestionJob) error
	// UpgradeInferenceIngestionJob retargets a stopped job to its current managed model deployment.
	UpgradeInferenceIngestionJob(ctx context.Context, data types.UpgradeInferenceIngestionJob) error
	// UpdateModelFeedback updates model feedback
	UpdateModelFeedback(ctx context.Context, data types.UpdateModelFeedback) error
}

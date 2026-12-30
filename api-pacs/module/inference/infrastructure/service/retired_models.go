package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

// Models the site retired: RETIRED_MODELS, a comma-separated list of model
// names (model-info modelName), each with its replacement when it has one:
//
//	RETIRED_MODELS=CardioSyntax=DeepCORO-SYNTAX,DeepCoro_CLIP_generic=DeepCORO-JEPA
//
// Empty, the default, retires nothing. It is read on every call. A retired
// model is not offered (available-models list), not woken, and gets no new
// run by any road; its stored results stay readable. study-service and the
// chat read the same setting. A run study-service already accepted ends as it
// would have (PredictPreparedInferenceModel is not concerned).
const retiredModelsVariable = "RETIRED_MODELS"

const retiredModelSkipMessage = "The model has been retired at this site"

// ModelRetiredError refuses a run or a wake of a retired model.
type ModelRetiredError struct {
	// Replacement is the model to use instead; empty when none is set.
	Replacement string
}

func (err *ModelRetiredError) Error() string { return apiError.ModelRetired }

// Message is what the user reads, in French and in English.
func (err *ModelRetiredError) Message() string {
	if err.Replacement == "" {
		return "Ce modèle a été retiré. / This model has been retired."
	}
	return fmt.Sprintf("Ce modèle a été retiré. Utilisez %[1]s. / This model has been retired. Use %[1]s.", err.Replacement)
}

// RetiredModel returns the refusal of a retired model, nil for any other. The
// whole name is compared, whatever its case.
func RetiredModel(modelName string) *ModelRetiredError {
	setting := os.Getenv(retiredModelsVariable)
	if strings.TrimSpace(setting) == "" || strings.TrimSpace(modelName) == "" {
		return nil
	}
	for _, item := range strings.Split(setting, ",") {
		name, replacement, _ := strings.Cut(item, "=")
		if strings.TrimSpace(name) != "" && sameModelName(name, modelName) {
			return &ModelRetiredError{Replacement: strings.TrimSpace(replacement)}
		}
	}
	return nil
}

func modelIsRetired(modelName string) bool { return RetiredModel(modelName) != nil }

// refuseRetiredRegistration refuses a registration that holds a retired model,
// without starting its container. The name is the deployed one, else what the
// running container says, else its image's metadata file. The name an
// administrator gave the registration is not used: "CardioSyntax" may hold
// DeepCORO-SYNTAX.
func (service *InferenceCommandService) refuseRetiredRegistration(ctx context.Context, model entity.InferenceModel) error {
	if strings.TrimSpace(os.Getenv(retiredModelsVariable)) == "" {
		return nil
	}
	name := ""
	if deployment := currentIngestionDeployment(model); deployment != nil {
		name = strings.TrimSpace(deployment.ModelName)
	}
	if name == "" {
		name = service.modelNameWithoutStart(ctx, strings.TrimSpace(model.ContainerID))
	}
	if retired := RetiredModel(name); retired != nil {
		return retired
	}
	return nil
}

// refuseRetiredContainer is refuseRetiredRegistration for a direct prediction.
func (service *InferenceCommandService) refuseRetiredContainer(ctx context.Context, tenantID, containerID string) error {
	if strings.TrimSpace(os.Getenv(retiredModelsVariable)) == "" {
		return nil
	}
	model, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByContainer(ctx, tenantID, containerID)
	if err != nil {
		return nil // refused below as before: not a model of the tenant
	}
	return service.refuseRetiredRegistration(ctx, model)
}

func (service *InferenceCommandService) modelNameWithoutStart(ctx context.Context, containerID string) string {
	if containerID == "" || service.DockerSDKInterface == nil {
		return ""
	}
	container, err := service.DockerSDKInterface.GetContainerInfo(ctx, containerID)
	if err != nil {
		return ""
	}
	if container.Lifecycle == dockerTypes.LifecycleRunning && service.DockerInferenceAPIInterface != nil {
		if info, infoErr := service.DockerInferenceAPIInterface.GetModelInfo(ctx, strings.TrimPrefix(container.Name, "/")); infoErr == nil {
			return strings.TrimSpace(info.Data.ModelName)
		}
	}
	reader, ok := service.DockerSDKInterface.(containerFileReader)
	if !ok {
		return ""
	}
	raw, err := readFirstContainerFile(ctx, reader, containerID, sleepingModelInfoPaths)
	if err != nil {
		return ""
	}
	var info dockerInferenceTypes.ModelInfo
	if json.Unmarshal(raw, &info) != nil {
		return ""
	}
	return strings.TrimSpace(info.ModelName)
}

// settleRetiredCandidate ends the ingestion of an exam for a retired model:
// its images are here, for the exam's other models, and no run is created or
// waited for. The candidate is retrieved, not failed, so nothing is retried.
// An execution planned before the model was retired is closed by the
// reconciliation (closeRetiredExecution).
func (service *InferenceCommandService) settleRetiredCandidate(job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, retrievalResult candidateRetrievalResult) error {
	log.Printf("[Ingestion retrieval worker] model retired, nothing dispatched candidate_id=%s model_name=%s", candidate.ID, job.ModelName)
	return service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
		ID:                        candidate.ID,
		OrthancJobIDs:             retrievalResult.OrthancJobIDs,
		LastRetrievalState:        coalesceStringPointer(retrievalResult.LastRetrievalState, stringPointer(string(retrievalResult.Outcome))),
		LastRetrievalError:        retrievalResult.LastRetrievalError,
		LastRetrievalErrorDetails: retrievalResult.LastRetrievalErrorDetails,
	})
}

// closeRetiredExecution closes an execution of a retired model that was never
// sent, so the run ends with the exam's other models.
func (service *InferenceCommandService) closeRetiredExecution(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
) (bool, error) {
	return service.closeUnrecoverableOrphanedExecution(ctx, run, execution, now, orphanedExecutionRecoveryResult{
		ShouldClose: true,
		SkipReason:  entity.InferenceIngestionProcessingJobSkipReasonModelDisabled,
		Reason:      retiredModelSkipMessage,
	})
}

// AsModelRetired returns the refusal of a retired model in the chain of err.
func AsModelRetired(err error) (*ModelRetiredError, bool) {
	var retired *ModelRetiredError
	ok := errors.As(err, &retired)
	return retired, ok
}

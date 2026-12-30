package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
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
// run by any road; its ingestion job, even running, does nothing; its stored
// results stay readable. study-service and the chat read the same setting and
// are switched with this service. A job study-service accepted before ends as
// it would have (refuseRetiredPreparedRun).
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
// name is compared as it is written, whatever its case: a former name on the
// list does not retire the model that was renamed.
func RetiredModel(modelName string) *ModelRetiredError {
	setting := os.Getenv(retiredModelsVariable)
	if strings.TrimSpace(setting) == "" || strings.TrimSpace(modelName) == "" {
		return nil
	}
	for _, item := range strings.Split(setting, ",") {
		name, replacement, _ := strings.Cut(item, "=")
		if strings.TrimSpace(name) != "" && strings.EqualFold(strings.TrimSpace(name), strings.TrimSpace(modelName)) {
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
		if info, infoErr := service.DockerInferenceAPIInterface.GetModelInfo(ctx, strings.TrimPrefix(container.Name, "/")); infoErr == nil &&
			info.Success && strings.TrimSpace(info.Data.ModelName) != "" {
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

// refuseRetiredPreparedRun refuses a prepared run of a retired model, unless it
// serves a job study-service has: that job was accepted before the model was
// retired, and it finishes. When study-service cannot say, the job it named is
// not failed.
func (service *InferenceCommandService) refuseRetiredPreparedRun(ctx context.Context, tenantID, containerID string) error {
	if strings.TrimSpace(os.Getenv(retiredModelsVariable)) == "" {
		return nil
	}
	var refusal error
	if deployment, pinned := entity.ExpectedDeployment(ctx); pinned && strings.TrimSpace(deployment.ModelName) != "" {
		if retired := RetiredModel(deployment.ModelName); retired != nil {
			refusal = retired
		}
	} else {
		refusal = service.refuseRetiredContainer(ctx, tenantID, containerID)
	}
	if refusal == nil {
		return nil
	}
	jobID, named := entity.StudyServiceJobFromContext(ctx)
	if !named || service.ProcessingDispatcherInterface == nil {
		return refusal
	}
	job, found, err := service.ProcessingDispatcherInterface.GetJobByID(ctx, tenantID, jobID)
	if err != nil {
		log.Printf("[Retired models] job of a prepared run not read, run accepted study_service_job_id=%s err=%v", jobID, err)
		return nil
	}
	if found && strings.TrimSpace(job.JobID) == jobID && modelIsRetired(job.ModelName) {
		return nil
	}
	return refusal
}

// studyServiceModelRetiredCode is the code of study-service's 409 for a model
// on its own RETIRED_MODELS list.
const studyServiceModelRetiredCode = "MODEL_RETIRED"

func isModelRetiredDispatchError(err DispatchStudyHTTPError) bool {
	var body struct {
		Code string `json:"code"`
	}
	return err.StatusCode == http.StatusConflict &&
		json.Unmarshal([]byte(err.Body), &body) == nil && body.Code == studyServiceModelRetiredCode
}

// candidateRetrievalStateModelRetired is the retrieval state of a candidate
// that left the queue because its model was retired.
const candidateRetrievalStateModelRetired = "model_retired"

// settleRetiredCandidate takes a queued candidate of a retired model out of the
// queue, with no retrieval and no failure: the exam's other models retrieve
// it under their own jobs. An execution planned before the model was retired
// is closed first. The candidate is stable again, not retrieved: should the
// model come back, its job queues it as any other.
func (service *InferenceCommandService) settleRetiredCandidate(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) error {
	run, err := service.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(ctx, candidate.TenantID, candidate.StudyInstanceUID)
	if err == nil {
		var execution entity.InferenceIngestionProcessingJob
		execution, err = service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(ctx, candidate.TenantID, run.ID, candidate.ID, job.ModelName)
		if err == nil && execution.Status == entity.InferenceIngestionProcessingJobStatusPending {
			_, err = service.closeRetiredExecution(ctx, run, execution, time.Now())
		}
	}
	if err != nil && err.Error() != apiError.MissingRecord {
		return err
	}
	if err := service.InferenceCommandRepositoryInterface.UpdateCandidateRetrievalState(repositoryTypes.UpdateCandidateRetrievalState{
		ID: candidate.ID, LastRetrievalState: stringPointer(candidateRetrievalStateModelRetired),
	}); err != nil {
		return err
	}
	log.Printf("[Ingestion retrieval worker] model retired, candidate left the queue candidate_id=%s model_name=%s", candidate.ID, job.ModelName)
	return service.InferenceCommandRepositoryInterface.UpdateCandidateStatus(candidate.ID, entity.InferenceIngestionCandidateStatusStable)
}

// closeRetiredExecution closes an execution of a retired model that was never
// sent, so the run ends with the exam's other models. The quota of a run that
// ends with nothing sent is given back.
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

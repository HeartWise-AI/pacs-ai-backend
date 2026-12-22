package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"strings"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// Legacy "state" of the available-models list. Deployed viewers know only
// these three values and treat any other as running, so the field keeps its
// meaning (what Docker says) and "power" carries the five ModelPower states.
const (
	ModelStateRunning  = string(entity.ModelPowerRunning)
	ModelStateSleeping = string(entity.ModelPowerSleeping)
	ModelStateWaking   = string(entity.ModelPowerWaking)
)

// legacyModelState is the "state" of a listed container. A container that is
// neither running nor starting was not listed before; it reads "sleeping",
// which a deployed viewer never runs a model on.
func legacyModelState(lifecycle dockerTypes.Lifecycle) string {
	switch power := modelPowerFrom(lifecycle, ""); power {
	case entity.ModelPowerRunning, entity.ModelPowerWaking:
		return string(power)
	default:
		return ModelStateSleeping
	}
}

func (service *InferenceQueryService) powerOf(containerID string, lifecycle dockerTypes.Lifecycle) entity.ModelPower {
	if service.ModelPower == nil {
		return modelPowerFrom(lifecycle, "")
	}
	return service.ModelPower.PowerOf(containerID, lifecycle)
}

// containerFileReader reads a file from a (possibly stopped) container.
type containerFileReader interface {
	ReadContainerFile(ctx context.Context, containerID, filePath string) ([]byte, error)
}

// Paths of the model metadata the model template serves at /inference/model-info
// and /inference/model-facts. Read from the stopped container's filesystem, they
// describe a sleeping model without starting it.
var (
	sleepingModelInfoPaths  = []string{"/app/data/model_info.json", "/app/model_info.json"}
	sleepingModelFactsPaths = []string{"/app/data/model_facts.json", "/app/model_facts.json"}
)

// GetInferenceSleepingModels returns the tenant's registered models whose
// container exists but whose power state is not "running", described by their
// last good model-info or, when none is stored, by the metadata files inside
// the container image. A model whose container runs but that is waking, going
// to sleep or unavailable can also be in GetInferenceAvailableModels.
func (service *InferenceQueryService) GetInferenceSleepingModels(ctx context.Context, tenantID string) ([]types.GetInferenceAvailableModelResult, error) {
	inferenceModels, err := service.InferenceQueryRepositoryInterface.SelectInferenceModels(ctx, tenantID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return nil, nil
		}
		return nil, err
	}
	sleeping := make([]types.GetInferenceAvailableModelResult, 0)
	for _, model := range inferenceModels {
		if model.TenantID != "" && model.TenantID != tenantID {
			continue
		}
		if strings.TrimSpace(model.ContainerID) == "" {
			continue
		}
		info, err := service.DockerSDKInterface.GetContainerInfo(ctx, model.ContainerID)
		if err != nil || info.ID != model.ContainerID {
			continue
		}
		power := service.powerOf(info.ID, info.Lifecycle)
		if power == entity.ModelPowerRunning {
			continue
		}
		result, ok := service.lastModelInfo(ctx, model.ContainerID)
		if !ok {
			// The files of a stopped container can be read at any time; those of
			// a paused, dead or stopping one are tried once, not on every list.
			if power != entity.ModelPowerSleeping && power != entity.ModelPowerWaking {
				if _, tried := service.imageInfoTried.LoadOrStore(model.ContainerID, true); tried {
					continue
				}
			}
			result, ok = service.modelInfoFromImage(ctx, model.ContainerID)
			if !ok {
				continue
			}
			result.RegistrationID = model.ID
			result.OutputMode = model.OutputMode
			result.ContainerName = strings.TrimPrefix(info.Name, "/")
			// Kept like an answer of the running container, so the list does not
			// read the image again and a later start has metadata at once.
			service.rememberModelInfo(ctx, result)
		}
		result.ContainerName = strings.TrimPrefix(info.Name, "/")
		result.RegistrationID = model.ID
		result.OutputMode = model.OutputMode
		result.State = legacyModelState(info.Lifecycle)
		result.Power = power
		sleeping = append(sleeping, result)
	}
	return sleeping, nil
}

// modelInfoFromImage reads model_info.json and model_facts.json from the
// stopped container. It never starts the container.
func (service *InferenceQueryService) modelInfoFromImage(ctx context.Context, containerID string) (types.GetInferenceAvailableModelResult, bool) {
	reader, ok := service.DockerSDKInterface.(containerFileReader)
	if !ok {
		return types.GetInferenceAvailableModelResult{}, false
	}
	raw, err := readFirstContainerFile(ctx, reader, containerID, sleepingModelInfoPaths)
	if err != nil {
		log.Printf("sleeping model %.12s: model info unavailable: %v", containerID, err)
		return types.GetInferenceAvailableModelResult{}, false
	}
	var info dockerInferenceTypes.ModelInfo
	if err := json.Unmarshal(raw, &info); err != nil || strings.TrimSpace(info.ModelID) == "" || len(info.SupportedDicomModalities) == 0 {
		log.Printf("sleeping model %.12s: model info unreadable", containerID)
		return types.GetInferenceAvailableModelResult{}, false
	}
	result := types.GetInferenceAvailableModelResult{
		ContainerID:                   containerID,
		ModelID:                       info.ModelID,
		ModelName:                     info.ModelName,
		Version:                       info.Version,
		Provenance:                    info.Provenance,
		GPUMemoryMiB:                  info.Resources.PeakMemoryMiB,
		Capabilities:                  info.Capabilities,
		DicomTargetLevel:              info.DicomTargetLevel,
		DicomUploadMin:                info.DicomUploadMin,
		DicomUploadMax:                info.DicomUploadMax,
		SupportedDicomModalities:      info.SupportedDicomModalities,
		SupportedDicomTags:            info.SupportedDicomTags,
		SupportedAdditionalMetadata:   info.SupportedAdditionalMetadata,
		ApproveFeedbackQuestionnaires: info.ApproveFeedbackQuestionnaires,
		RejectFeedbackQuestionnaires:  info.RejectFeedbackQuestionnaires,
		OnboardingModelQuestionnaires: info.OnboardingModelQuestionnaires,
		UpstreamInputs:                info.UpstreamInputs,
	}
	if facts, err := readFirstContainerFile(ctx, reader, containerID, sleepingModelFactsPaths); err == nil {
		var parsed struct {
			En map[string]interface{} `json:"en"`
		}
		if json.Unmarshal(facts, &parsed) == nil {
			result.ModelFacts = types.ModelFacts{En: parsed.En}
		}
	}
	return result, true
}

func readFirstContainerFile(ctx context.Context, reader containerFileReader, containerID string, paths []string) ([]byte, error) {
	var lastErr error = errors.New("no metadata path")
	for _, filePath := range paths {
		data, err := reader.ReadContainerFile(ctx, containerID, filePath)
		if err == nil {
			return data, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

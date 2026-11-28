package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type modelMetadataReader interface {
	ReadModelMetadata(context.Context, string, string) (json.RawMessage, error)
}

// DeploymentMetadata reads only from the tenant's pinned runtime. Revalidate
// after reading so an upgrade/removal cannot return metadata for an obsolete pin.
// It never loads weights, admits GPU work, or calls prediction endpoints.
func (service *InferenceCommandService) DeploymentMetadata(ctx context.Context, tenantID string, expected entity.ActiveDeployment) (entity.DeploymentMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	result := entity.DeploymentMetadata{Deployment: expected}
	id, err := service.PinPreparedDeployment(ctx, tenantID, expected)
	if err != nil {
		return result, err
	}
	reader, ok := service.DockerInferenceAPIInterface.(modelMetadataReader)
	if !ok {
		return result, errors.New(apiError.DockerInferenceError)
	}
	container, err := service.DockerSDKInterface.GetContainerInfo(ctx, id)
	if err != nil || container.ID != id || container.ImageID != expected.LocalImageID || !validPreparedContainer(container) {
		return result, errors.New(apiError.InferenceUpgradeConflict)
	}
	name := strings.TrimPrefix(container.Name, "/")
	readInfo := func() (json.RawMessage, error) {
		body, err := reader.ReadModelMetadata(ctx, name, "model-info")
		if err != nil {
			return nil, errors.New(apiError.DockerInferenceError)
		}
		var info struct {
			Data struct {
				ModelName string `json:"modelName"`
				Version   string `json:"version"`
			} `json:"data"`
		}
		if json.Unmarshal(body, &info) != nil || info.Data.ModelName != expected.ModelName || info.Data.Version != expected.ModelVersion {
			return nil, errors.New(apiError.InferenceUpgradeConflict)
		}
		return body, nil
	}
	if result.ModelInfo, err = readInfo(); err != nil {
		return result, err
	}
	if result.ModelFacts, err = reader.ReadModelMetadata(ctx, name, "model-facts"); err != nil {
		return result, errors.New(apiError.DockerInferenceError)
	}
	if _, err = readInfo(); err != nil {
		return result, err
	}
	if _, err = service.PinPreparedDeployment(ctx, tenantID, expected); err != nil {
		return result, err
	}
	// A Docker name can be handed over independently of the image identity.
	after, err := service.DockerSDKInterface.GetContainerInfo(ctx, id)
	if err != nil || after.ID != id || after.ImageID != expected.LocalImageID || after.Name != container.Name {
		return result, errors.New(apiError.InferenceUpgradeConflict)
	}
	return result, nil
}

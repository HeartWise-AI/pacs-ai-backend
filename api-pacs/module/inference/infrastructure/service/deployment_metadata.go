package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"time"

	dockerAPI "api-pacs/infrastructures/providers/api/dockerinference/types"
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
	// Docker's generated short-ID hostname survives renames and cannot be
	// handed to a replacement by the upgrade name-handover path. Full 64-byte
	// IDs exceed DNS's 63-byte label limit. Inspect the prefix to reject ambiguity.
	name := id[:12]
	routing, err := service.DockerSDKInterface.GetContainerInfo(ctx, name)
	if err != nil || routing.ID != id || routing.ImageID != expected.LocalImageID {
		return result, errors.New(apiError.InferenceUpgradeConflict)
	}
	readInfo := func() (json.RawMessage, error) {
		body, err := reader.ReadModelMetadata(ctx, name, "model-info")
		if err != nil {
			log.Printf("[deployment-metadata] event=read_failed container=%.12s endpoint=model-info err=%v", id, err)
			return nil, errors.New(apiError.DockerInferenceError)
		}
		var info dockerAPI.GetModelInfoResponse
		if err := json.Unmarshal(body, &info); err != nil {
			log.Printf("[deployment-metadata] event=invalid_model_info container=%.12s err=%v", id, err)
			return nil, errors.New(apiError.DockerInferenceError)
		}
		if info.Data.ModelName != expected.ModelName || info.Data.Version != expected.ModelVersion {
			return nil, errors.New(apiError.InferenceUpgradeConflict)
		}
		if info.Data.Resources.Validate() != nil || (info.Data.Provenance != nil && info.Data.Provenance.Validate() != nil) {
			return nil, errors.New(apiError.DockerInferenceError)
		}
		return body, nil
	}
	if result.ModelInfo, err = readInfo(); err != nil {
		return result, err
	}
	if result.ModelFacts, err = reader.ReadModelMetadata(ctx, name, "model-facts"); err != nil {
		log.Printf("[deployment-metadata] event=read_failed container=%.12s endpoint=model-facts err=%v", id, err)
		return result, errors.New(apiError.DockerInferenceError)
	}
	if _, err = readInfo(); err != nil {
		return result, err
	}
	if _, err = service.PinPreparedDeployment(ctx, tenantID, expected); err != nil {
		return result, err
	}
	// Renames do not retarget ID-addressed reads; still reject image/ID drift.
	after, err := service.DockerSDKInterface.GetContainerInfo(ctx, id)
	if err != nil || after.ID != id || after.ImageID != expected.LocalImageID {
		return result, errors.New(apiError.InferenceUpgradeConflict)
	}
	return result, nil
}

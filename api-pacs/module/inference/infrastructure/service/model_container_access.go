package service

import (
	"context"
	"errors"
	"strings"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
)

// tenantModelRegistration returns the tenant-owned registration whose
// canonical container ID equals ref. Docker also resolves container names and
// ID prefixes, so any other reference is refused before it reaches the engine.
func tenantModelRegistration(ctx context.Context, models repository.InferenceQueryRepositoryInterface, tenantID, ref string) (entity.InferenceModel, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" || !preparedCanonicalContainerID.MatchString(ref) {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	model, err := models.SelectInferenceModelByContainer(ctx, tenantID, ref)
	if err != nil {
		return entity.InferenceModel{}, err
	}
	containerID := strings.TrimSpace(model.ContainerID)
	if model.TenantID != tenantID || containerID != ref {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	return model, nil
}

// tenantModelContainerID returns the container ID registered for one of the
// tenant's models when ref is exactly that canonical ID.
func tenantModelContainerID(ctx context.Context, models repository.InferenceQueryRepositoryInterface, tenantID, ref string) (string, error) {
	model, err := tenantModelRegistration(ctx, models, tenantID, ref)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(model.ContainerID), nil
}

// authorizeContainerLifecycle resolves the registration that owns containerID
// and requires models.lifecycle for that registration before Docker is called.
func (service *InferenceCommandService) authorizeContainerLifecycle(ctx context.Context, tenantID, containerID string) (entity.InferenceModel, error) {
	// Permission check first so missing principals fail closed without a repo.
	if err := authorizeModelAction(ctx, identity.ActionLifecycle, tenantID, "", ""); err != nil {
		return entity.InferenceModel{}, err
	}
	model, err := tenantModelRegistration(ctx, service.InferenceQueryRepositoryInterface, tenantID, containerID)
	if err != nil {
		return entity.InferenceModel{}, err
	}
	if err := authorizeModelAction(ctx, identity.ActionLifecycle, tenantID, model.ID, ""); err != nil {
		return entity.InferenceModel{}, err
	}
	return model, nil
}

// tenantModelContainerInfo inspects the tenant's registered container named
// by ref and refuses an answer about any other container.
func (service *InferenceQueryService) tenantModelContainerInfo(ctx context.Context, tenantID, ref string) (dockerTypes.GetContainerInfoResult, error) {
	model, err := tenantModelRegistration(ctx, service.InferenceQueryRepositoryInterface, tenantID, ref)
	if err != nil {
		return dockerTypes.GetContainerInfoResult{}, err
	}
	if err := authorizeReadRegistration(ctx, tenantID, model.ID); err != nil {
		return dockerTypes.GetContainerInfoResult{}, err
	}
	info, err := service.DockerSDKInterface.GetContainerInfo(ctx, model.ContainerID)
	if err != nil || info.ID != model.ContainerID {
		return dockerTypes.GetContainerInfoResult{}, errors.New(apiError.DockerError)
	}
	return info, nil
}

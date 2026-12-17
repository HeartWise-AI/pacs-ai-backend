package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/modelupgrade"
	"api-pacs/module/inference/infrastructure/service/types"
)

const (
	scopedContainerA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	scopedContainerB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type scopedModels struct {
	repository.InferenceQueryRepositoryInterface
	byID        map[string]entity.InferenceModel
	byContainer map[string]entity.InferenceModel
}

func (models scopedModels) SelectInferenceModelByID(_ context.Context, id string) (entity.InferenceModel, error) {
	model, ok := models.byID[id]
	if !ok {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	return model, nil
}

func (models scopedModels) SelectInferenceModelByContainer(_ context.Context, tenantID, containerID string) (entity.InferenceModel, error) {
	model, ok := models.byContainer[containerID]
	if !ok || model.TenantID != tenantID {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	return model, nil
}

func (models scopedModels) SelectInferenceModels(_ context.Context, tenantID string) ([]entity.InferenceModel, error) {
	out := make([]entity.InferenceModel, 0, len(models.byID))
	for _, model := range models.byID {
		if model.TenantID == tenantID {
			out = append(out, model)
		}
	}
	return out, nil
}

type scopedDocker struct {
	dockerTypes.DockerSDKInterface
	calls []string
}

func (docker *scopedDocker) StartContainer(_ context.Context, id string) error {
	docker.calls = append(docker.calls, "start:"+id)
	return nil
}

func (docker *scopedDocker) StopContainer(_ context.Context, id string) error {
	docker.calls = append(docker.calls, "stop:"+id)
	return nil
}

func (docker *scopedDocker) RestartContainer(_ context.Context, id string) error {
	docker.calls = append(docker.calls, "restart:"+id)
	return nil
}

func (docker *scopedDocker) GetContainerInfo(_ context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	return dockerTypes.GetContainerInfoResult{ID: id, Name: "/" + id, Lifecycle: dockerTypes.LifecycleRunning}, nil
}

type scopedDeployments struct {
	ops map[string]entity.InferenceModelDeploymentOperation
}

func (d *scopedDeployments) Start(context.Context, modelupgrade.StartDeploymentOperation) (entity.InferenceModelDeploymentOperation, error) {
	return entity.InferenceModelDeploymentOperation{}, nil
}

func (d *scopedDeployments) Get(_ context.Context, tenantID, modelID, deploymentID string) (entity.InferenceModelDeploymentOperation, error) {
	op, ok := d.ops[deploymentID]
	if !ok || op.TenantID != tenantID || op.ModelID != modelID {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.MissingRecord)
	}
	return op, nil
}

func (d *scopedDeployments) HasActiveDeployment(context.Context) (bool, error) { return false, nil }

func (d *scopedDeployments) RecordDenied(context.Context, string, string, string) error { return nil }

func scopedPrincipal(scopes []string, regs ...string) context.Context {
	return identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: scopes, RegistrationIDs: regs,
	})
}

func TestRegistrationScopedTokenCannotTouchOtherContainerLifecycle(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	models := scopedModels{
		byID: map[string]entity.InferenceModel{
			"reg-a": {ID: "reg-a", TenantID: "tenant-a", ContainerID: scopedContainerA},
			"reg-b": {ID: "reg-b", TenantID: "tenant-a", ContainerID: scopedContainerB},
		},
		byContainer: map[string]entity.InferenceModel{
			scopedContainerA: {ID: "reg-a", TenantID: "tenant-a", ContainerID: scopedContainerA},
			scopedContainerB: {ID: "reg-b", TenantID: "tenant-a", ContainerID: scopedContainerB},
		},
	}
	docker := &scopedDocker{}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: models,
		DockerSDKInterface:                docker,
		ModelDeploymentOperations:         &scopedDeployments{},
	}
	ctx := scopedPrincipal([]string{accessEntity.PermModelsLifecycle}, "reg-a")

	require.NoError(t, service.StopInferenceModelContainer(ctx, "tenant-a", scopedContainerA))
	require.Equal(t, []string{"stop:" + scopedContainerA}, docker.calls)

	docker.calls = nil
	require.EqualError(t, service.StopInferenceModelContainer(ctx, "tenant-a", scopedContainerB), apiError.MissingRecord)
	require.EqualError(t, service.StartInferenceModelContainer(ctx, "tenant-a", scopedContainerB), apiError.MissingRecord)
	require.EqualError(t, service.RestartInferenceModelContainer(ctx, "tenant-a", scopedContainerB), apiError.MissingRecord)
	require.Empty(t, docker.calls)
}

func TestRegistrationScopedTokenFiltersListAndDeniesOtherVersions(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	models := scopedModels{
		byID: map[string]entity.InferenceModel{
			"reg-a": {ID: "reg-a", TenantID: "tenant-a", ContainerID: scopedContainerA, Name: "A"},
			"reg-b": {ID: "reg-b", TenantID: "tenant-a", ContainerID: scopedContainerB, Name: "B"},
		},
		byContainer: map[string]entity.InferenceModel{
			scopedContainerA: {ID: "reg-a", TenantID: "tenant-a", ContainerID: scopedContainerA},
			scopedContainerB: {ID: "reg-b", TenantID: "tenant-a", ContainerID: scopedContainerB},
		},
	}
	query := &InferenceQueryService{
		InferenceQueryRepositoryInterface: models,
		DockerSDKInterface:                &scopedDocker{},
	}
	ctx := scopedPrincipal([]string{accessEntity.PermModelsRead}, "reg-a")

	listed, err := query.GetInferenceModels(ctx, "tenant-a")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.Equal(t, "reg-a", listed[0].ID)

	_, err = query.GetInferenceModelVersions(ctx, types.GetInferenceModelVersions{TenantID: "tenant-a", ModelID: "reg-b"})
	require.EqualError(t, err, apiError.MissingRecord)

	_, err = query.GetContainerInfo(ctx, "tenant-a", scopedContainerB)
	require.EqualError(t, err, apiError.MissingRecord)

	info, err := query.GetContainerInfo(ctx, "tenant-a", scopedContainerA)
	require.NoError(t, err)
	require.Equal(t, scopedContainerA, info.ID)
}

func TestRegistrationScopedTokenCannotReadOtherDeploymentStatus(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	ops := &scopedDeployments{ops: map[string]entity.InferenceModelDeploymentOperation{
		"dep-b": {ID: "dep-b", TenantID: "tenant-a", ModelID: "reg-b", ActorUserID: "user-1", Status: entity.InferenceModelDeploymentOperationPending},
	}}
	service := &InferenceCommandService{ModelDeploymentOperations: ops}
	ctx := scopedPrincipal([]string{accessEntity.PermModelsRead}, "reg-a")

	_, err := service.GetInferenceModelDeploymentOperation(ctx, types.GetInferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-b", DeploymentID: "dep-b",
	})
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestServiceBoundaryRejectsMissingPrincipal(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	service := &InferenceCommandService{}
	_, err := service.DeployInferenceModelVersion(context.Background(), types.DeployInferenceModelVersion{
		TenantID: "tenant-a", ModelID: "model-1", VersionID: "v1", ActorUserID: "user-a",
	})
	require.EqualError(t, err, apiError.UnauthorizedAccess)

	err = service.StopInferenceModelContainer(context.Background(), "tenant-a", scopedContainerA)
	require.EqualError(t, err, apiError.UnauthorizedAccess)

	actor, err := rejectForgedActor(context.Background(), "user-a")
	require.EqualError(t, err, apiError.UnauthorizedAccess)
	require.Empty(t, actor)
}

func TestScopedRegisterCannotCreateUnrestrictedRegistration(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	service := &InferenceCommandService{}
	ctx := scopedPrincipal([]string{accessEntity.PermModelsRegister}, "reg-a")
	err := service.AddInferenceModel(ctx, types.AddInferenceModel{TenantID: "tenant-a", Name: "model-a", DockerImage: "heartwisehub/model:2.0.0"})
	require.EqualError(t, err, apiError.ForbiddenAccess)
}

func TestUpdateInferenceModelRejectsOtherTenantRegistration(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	models := scopedModels{
		byID: map[string]entity.InferenceModel{
			"reg-foreign": {ID: "reg-foreign", TenantID: "tenant-b", ContainerID: scopedContainerA},
			"reg-a":       {ID: "reg-a", TenantID: "tenant-a", ContainerID: scopedContainerB},
		},
	}
	service := &InferenceCommandService{InferenceQueryRepositoryInterface: models}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "user-a", Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "site-a",
		Scopes: []string{accessEntity.PermModelsRegister},
	})
	err := service.UpdateInferenceModel(ctx, types.UpdateInferenceModel{ID: "reg-foreign", OutputMode: "JSON"})
	require.EqualError(t, err, apiError.MissingRecord)
}

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

func TestRejectForgedActor(t *testing.T) {
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "user-a", Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "site-a",
		Scopes: []string{accessEntity.PermModelsDeploy},
	})
	actor, err := rejectForgedActor(ctx, "attacker")
	require.EqualError(t, err, apiError.ForbiddenAccess)
	require.Empty(t, actor)

	actor, err = rejectForgedActor(ctx, "user-a")
	require.NoError(t, err)
	require.Equal(t, "user-a", actor)

	actor, err = rejectForgedActor(ctx, "")
	require.NoError(t, err)
	require.Equal(t, "user-a", actor)

	actor, err = rejectForgedActor(context.Background(), "user-a")
	require.EqualError(t, err, apiError.UnauthorizedAccess)
	require.Empty(t, actor)
}

func TestDeployServiceBoundaryRequiresPrincipalScope(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	models := scopedModels{
		byID: map[string]entity.InferenceModel{
			"model-1": {ID: "model-1", TenantID: "tenant-a", ContainerID: scopedContainerA},
		},
		byContainer: map[string]entity.InferenceModel{
			scopedContainerA: {ID: "model-1", TenantID: "tenant-a", ContainerID: scopedContainerA},
		},
	}
	service := &InferenceCommandService{InferenceQueryRepositoryInterface: models}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsDeploy},
	})
	_, err := service.DeployInferenceModelVersion(ctx, types.DeployInferenceModelVersion{
		TenantID: "tenant-a", ModelID: "model-1", VersionID: "v1", ActorUserID: "agent-1",
	})
	// Deploy access passes authz; missing repositories surface as unavailable.
	require.EqualError(t, err, apiError.InferenceUpgradeUnavailable)

	err = service.RemoveInferenceModel(ctx, "tenant-a", "model-1")
	require.EqualError(t, err, apiError.ForbiddenAccess)

	err = service.StopInferenceModelContainer(ctx, "tenant-a", scopedContainerA)
	require.EqualError(t, err, apiError.ForbiddenAccess)
}

func TestPublishServiceBoundaryRejectsDeployScope(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	service := &InferenceCommandService{}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsDeploy},
	})
	_, err := service.PublishInferenceModelVersion(ctx, entity.InferenceModelVersion{
		ModelID: "PanEcho", Version: "1.0.0",
	})
	require.EqualError(t, err, apiError.ForbiddenAccess)
}

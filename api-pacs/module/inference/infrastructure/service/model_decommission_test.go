package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

func TestPreviewInferenceModelDecommissionTreatsMissingJobsAsEmpty(t *testing.T) {
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{
			ID: "model-a", TenantID: "tenant-a", Name: "CathEF-CLIP", ContainerID: "container-a",
		},
		failJobs: errors.New(apiError.MissingRecord),
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: &createOnlyCommandRepository{},
		InferenceQueryRepositoryInterface:   queries,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRead)

	impact, err := service.PreviewInferenceModelDecommission(ctx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.NoError(t, err)
	require.Empty(t, impact.IngestionJobIDs)
	require.Equal(t, 0, impact.IngestionJobCount)
	require.NotEmpty(t, impact.PreviewFingerprint)
}

func TestPreviewInferenceModelDecommissionDoesNotMutate(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{
			ID: "model-a", TenantID: "tenant-a", Name: "CathEF-CLIP", ContainerID: "container-a",
		},
		jobs: []entity.InferenceIngestionJob{
			{ID: "job-2", TenantID: "tenant-a", ContainerID: "container-a", ModelID: "model-a"},
			{ID: "job-1", TenantID: "tenant-a", ContainerID: "container-a", ModelID: "model-a"},
			{ID: "job-other", TenantID: "tenant-a", ContainerID: "other", ModelID: "other"},
		},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRead)

	impact, err := service.PreviewInferenceModelDecommission(ctx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.NoError(t, err)
	require.Equal(t, []string{"job-1", "job-2"}, impact.IngestionJobIDs)
	require.Equal(t, 2, impact.IngestionJobCount)
	require.False(t, impact.RemovalAuthorized)
	require.NotEmpty(t, impact.PreviewFingerprint)
	require.Zero(t, commands.deleteCalls)
	require.Zero(t, commands.deleteJobCalls)
}

func TestDeployOnlyActorCannotDecommission(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{ID: "model-a", TenantID: "tenant-a", Name: "Model", ContainerID: "container-a"},
	}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface:   queries,
		InferenceCommandRepositoryInterface: &createOnlyCommandRepository{},
		ModelDecommissionPolicy: &ModelDecommissionPolicy{
			RetentionResolved: true, AllowDestructive: true, AuditConfigured: true, Now: func() time.Time { return now },
		},
	}
	previewCtx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRead)
	impact, err := service.PreviewInferenceModelDecommission(previewCtx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.NoError(t, err)

	deployCtx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsDeploy)
	err = service.DecommissionInferenceModel(deployCtx, types.DecommissionInferenceModel{
		TenantID: "tenant-a", ModelID: "model-a", ActorUserID: "test-user",
		PreviewFingerprint: impact.PreviewFingerprint, PreviewExpiresAt: impact.PreviewExpiresAt,
		ActorCanDecommission: true,
	})
	require.EqualError(t, err, apiError.ForbiddenAccess)
}

func TestStaleDecommissionPreviewCannotAuthorizeRemoval(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	commands := &createOnlyCommandRepository{}
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{ID: "model-a", TenantID: "tenant-a", Name: "Model", ContainerID: "container-a"},
		jobs:  []entity.InferenceIngestionJob{{ID: "job-1", TenantID: "tenant-a", ContainerID: "container-a", ModelID: "model-a"}},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
		ModelDecommissionPolicy: &ModelDecommissionPolicy{
			RetentionResolved: true, AllowDestructive: true, AuditConfigured: true, Now: func() time.Time { return now },
		},
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRead, accessEntity.PermModelsDecommission)
	impact, err := service.PreviewInferenceModelDecommission(ctx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.NoError(t, err)

	queries.jobs = append(queries.jobs, entity.InferenceIngestionJob{
		ID: "job-2", TenantID: "tenant-a", ContainerID: "container-a", ModelID: "model-a",
	})
	err = service.DecommissionInferenceModel(ctx, types.DecommissionInferenceModel{
		TenantID: "tenant-a", ModelID: "model-a", ActorUserID: "test-user",
		PreviewFingerprint: impact.PreviewFingerprint, PreviewExpiresAt: impact.PreviewExpiresAt,
		ActorCanDecommission: true,
	})
	require.EqualError(t, err, apiError.InferenceModelDecommissionConflict)
	require.Zero(t, commands.deleteCalls)
	require.Zero(t, commands.deleteJobCalls)
}

func TestDecommissionFailsClosedWhileRetentionUnresolved(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	commands := &createOnlyCommandRepository{}
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{ID: "model-a", TenantID: "tenant-a", Name: "Model", ContainerID: "container-a"},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
		ModelDecommissionPolicy:             &ModelDecommissionPolicy{Now: func() time.Time { return now }},
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRead, accessEntity.PermModelsDecommission)
	impact, err := service.PreviewInferenceModelDecommission(ctx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.NoError(t, err)
	require.False(t, impact.RemovalAuthorized)
	require.Contains(t, impact.BlockReason, "retention")

	err = service.DecommissionInferenceModel(ctx, types.DecommissionInferenceModel{
		TenantID: "tenant-a", ModelID: "model-a", ActorUserID: "test-user",
		PreviewFingerprint: impact.PreviewFingerprint, PreviewExpiresAt: impact.PreviewExpiresAt,
		ActorCanDecommission: true,
	})
	require.EqualError(t, err, apiError.InferenceModelDecommissionUnavailable)
	require.Zero(t, commands.deleteCalls)
	require.Zero(t, commands.deleteJobCalls)
}

func TestDecommissionPreviewFingerprintStableForSameImpact(t *testing.T) {
	key := []byte("test-preview-hmac-key")
	model := entity.InferenceModel{ID: "model-a", TenantID: "tenant-a", ContainerID: "container-a"}
	jobs := []string{"job-1", "job-2"}
	first := decommissionPreviewFingerprint(key, model, jobs, 100)
	second := decommissionPreviewFingerprint(key, model, jobs, 100)
	require.Equal(t, first, second)
	require.NotEqual(t, first, decommissionPreviewFingerprint(key, model, []string{"job-1", "job-3"}, 100))
	require.NotEqual(t, first, decommissionPreviewFingerprint([]byte("other-key"), model, jobs, 100))
	require.NotEqual(t, first, decommissionPreviewFingerprint(key, model, jobs, 101))
	require.True(t, strings.EqualFold(first, first))
}

func TestDecommissionPreviewAcceptsDecommissionScopeWithoutRead(t *testing.T) {
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{ID: "model-a", TenantID: "tenant-a", Name: "Model", ContainerID: "container-a"},
	}
	service := &InferenceCommandService{InferenceQueryRepositoryInterface: queries}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsDecommission)
	impact, err := service.PreviewInferenceModelDecommission(ctx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.NoError(t, err)
	require.Equal(t, "model-a", impact.ModelID)
}

func TestDecommissionPreviewRejectsOutOfRegistrationScope(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{ID: "model-a", TenantID: "tenant-a", Name: "Model", ContainerID: "container-a"},
	}
	service := &InferenceCommandService{InferenceQueryRepositoryInterface: queries}
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "test-user", Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "site-a",
		Scopes: []string{accessEntity.PermModelsRead}, RegistrationIDs: []string{"other-model"},
	})

	_, err := service.PreviewInferenceModelDecommission(ctx, types.PreviewInferenceModelDecommission{
		TenantID: "tenant-a", ModelID: "model-a",
	})
	require.EqualError(t, err, apiError.MissingRecord)
}

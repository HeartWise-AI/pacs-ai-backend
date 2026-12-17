package modelupgrade

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/domain/entity"
)

type staticUserAccess struct {
	access accessEntity.Access
	err    error
}

func (resolver staticUserAccess) Resolve(context.Context, string, string, string) (accessEntity.Access, error) {
	return resolver.access, resolver.err
}

func TestAuthorizeQueuedActorMachinePassesWithPersistedScopes(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "agent-1",
		ActorKind: identity.KindMachine, ActorSubject: "agent-1", ActorSiteID: "site-a",
		ActorServiceID: "svc", ActorScopes: []string{accessEntity.PermModelsDeploy},
		ActorExpiresAt: now.Add(10 * time.Minute).Unix(),
	}
	require.NoError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, now))
}

func TestAuthorizeQueuedActorMachineFailsWhenPermissionRemoved(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "agent-1",
		ActorKind: identity.KindMachine, ActorSubject: "agent-1", ActorSiteID: "site-a",
		ActorServiceID: "svc", ActorScopes: []string{accessEntity.PermModelsDeploy},
		ActorExpiresAt: now.Add(10 * time.Minute).Unix(),
	}
	live := map[string]identity.Principal{
		"agent-1": {
			Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
			ServiceID: "svc", Scopes: []string{accessEntity.PermModelsDeploy},
			ExpiresAt: now.Add(10 * time.Minute),
		},
	}
	lookup := MachineActorLookup(func(_ context.Context, _, subject string) (identity.Principal, error) {
		principal, ok := live[subject]
		if !ok {
			return identity.Principal{}, errors.New(apiError.UnauthorizedAccess)
		}
		return principal, nil
	})
	require.NoError(t, AuthorizeQueuedActor(context.Background(), operation, nil, lookup, now))

	live["agent-1"] = identity.Principal{
		Subject: "agent-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsRead},
		ExpiresAt: now.Add(10 * time.Minute),
	}
	require.EqualError(t, AuthorizeQueuedActor(context.Background(), operation, nil, lookup, now), apiError.ForbiddenAccess)
}

func TestAuthorizeQueuedActorMachineFailsWhenExpired(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "agent-1",
		ActorKind: identity.KindMachine, ActorSubject: "agent-1", ActorSiteID: "site-a",
		ActorServiceID: "svc", ActorScopes: []string{accessEntity.PermModelsDeploy},
		ActorExpiresAt: now.Add(-time.Minute).Unix(),
	}
	require.EqualError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, now), apiError.UnauthorizedAccess)
}

func TestAuthorizeQueuedActorUserStillResolvesAssignment(t *testing.T) {
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "user-1",
	}
	require.NoError(t, AuthorizeQueuedActor(context.Background(), operation, staticUserAccess{
		access: accessEntity.ForRole(iamEntity.UserRole, &accessEntity.CustomRole{Permissions: []string{accessEntity.PermModelsDeploy}}),
	}, nil, time.Now().UTC()))
	require.EqualError(t, AuthorizeQueuedActor(context.Background(), operation, staticUserAccess{
		access: accessEntity.ForRole(iamEntity.UserRole, &accessEntity.CustomRole{Permissions: []string{accessEntity.PermModelsRead}}),
	}, nil, time.Now().UTC()), apiError.ForbiddenAccess)
}

func TestAuthorizeQueuedActorSystemAutomaticSkipped(t *testing.T) {
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "system:gpu-auto-placement",
		Automatic: true, KeepRunningImage: true, TargetGPUUUID: "gpu-1",
	}
	require.NoError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, time.Now().UTC()))
}

func TestAuthorizeQueuedActorUsesHostSiteNotTokenSite(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-b")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "agent-1",
		ActorKind: identity.KindMachine, ActorSubject: "agent-1", ActorSiteID: "site-a",
		ActorServiceID: "svc", ActorScopes: []string{accessEntity.PermModelsDeploy},
		ActorExpiresAt: now.Add(10 * time.Minute).Unix(),
	}
	require.EqualError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, now), apiError.ForbiddenAccess)

	t.Setenv("PACS_SITE_ID", "site-a")
	require.NoError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, now))
}

func TestAuthorizeQueuedActorHonorsRollbackAction(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	operation := entity.InferenceModelDeploymentOperation{
		TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "agent-1",
		ActorKind: identity.KindMachine, ActorSubject: "agent-1", ActorSiteID: "site-a",
		ActorServiceID: "svc", ActorScopes: []string{accessEntity.PermModelsRollback},
		ActorExpiresAt:   now.Add(10 * time.Minute).Unix(),
		AuthorizedAction: string(identity.ActionRollback),
	}
	require.NoError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, now))

	operation.ActorScopes = []string{accessEntity.PermModelsDeploy}
	require.EqualError(t, AuthorizeQueuedActor(context.Background(), operation, nil, nil, now), apiError.ForbiddenAccess)
}

func TestOperationManagerMachineReauthPassAndFail(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	repository := newOperationTestRepository()
	upgraded := false
	manager, queued := newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		upgraded = true
		return UpgradeResult{}, nil
	}))
	live := map[string][]string{"agent-1": {accessEntity.PermModelsDeploy}}
	manager.config.AuthorizeActor = func(ctx context.Context, operation entity.InferenceModelDeploymentOperation) error {
		return AuthorizeQueuedActor(ctx, operation, nil, func(_ context.Context, _, subject string) (identity.Principal, error) {
			scopes, ok := live[subject]
			if !ok {
				return identity.Principal{}, errors.New(apiError.UnauthorizedAccess)
			}
			return identity.Principal{
				Subject: subject, Kind: identity.KindMachine, TenantID: operation.TenantID, SiteID: "site-a",
				ServiceID: "svc", Scopes: scopes, ExpiresAt: now.Add(10 * time.Minute),
			}, nil
		}, now)
	}

	request := operationTestRequest()
	request.ActorUserID = "agent-1"
	request.ActorKind = identity.KindMachine
	request.ActorSubject = "agent-1"
	request.ActorSiteID = "site-a"
	request.ActorServiceID = "svc"
	request.ActorScopes = []string{accessEntity.PermModelsDeploy}
	request.ActorExpiresAt = now.Add(10 * time.Minute).Unix()
	if _, err := manager.Start(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if queued == nil || *queued == nil {
		t.Fatal("expected queued run")
	}
	(*queued)()
	if !upgraded {
		t.Fatal("machine deploy should have executed")
	}

	upgraded = false
	repository = newOperationTestRepository()
	manager, queued = newControlledOperationManager(t, repository, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		upgraded = true
		return UpgradeResult{}, nil
	}))
	live = map[string][]string{"agent-1": {accessEntity.PermModelsDeploy}}
	manager.config.AuthorizeActor = func(ctx context.Context, operation entity.InferenceModelDeploymentOperation) error {
		return AuthorizeQueuedActor(ctx, operation, nil, func(_ context.Context, _, subject string) (identity.Principal, error) {
			scopes, ok := live[subject]
			if !ok {
				return identity.Principal{}, errors.New(apiError.UnauthorizedAccess)
			}
			return identity.Principal{
				Subject: subject, Kind: identity.KindMachine, TenantID: operation.TenantID, SiteID: "site-a",
				ServiceID: "svc", Scopes: scopes, ExpiresAt: now.Add(10 * time.Minute),
			}, nil
		}, now)
	}
	if _, err := manager.Start(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	delete(live, "agent-1")
	(*queued)()
	if upgraded {
		t.Fatal("machine deploy ran after permission removal")
	}
}

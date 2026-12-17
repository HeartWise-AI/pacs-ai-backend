package identity

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
)

func TestAuthorizeDeployAloneCannotPublishDeleteMoveOrStop(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	principal := Principal{
		Subject:   "agent-1",
		Kind:      KindMachine,
		TenantID:  "tenant-a",
		SiteID:    "site-a",
		ServiceID: "svc-deploy",
		Scopes:    []string{accessEntity.PermModelsDeploy},
	}
	for _, action := range []Action{ActionPublish, ActionDecommission, ActionMove, ActionLifecycle, ActionApprove, ActionRevoke} {
		err := Authorize(principal, Request{Action: action, TenantID: "tenant-a", SiteID: "site-a", RequesterID: "human-1"})
		require.EqualError(t, err, apiError.ForbiddenAccess, string(action))
	}
	require.NoError(t, Authorize(principal, Request{Action: ActionDeploy, TenantID: "tenant-a", SiteID: "site-a"}))
}

func TestAuthorizeRejectsCrossTenantAndCrossSite(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	principal := Principal{
		Subject: "agent-1", Kind: KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsRead},
	}
	require.EqualError(t, Authorize(principal, Request{Action: ActionRead, TenantID: "tenant-b", SiteID: "site-a"}), apiError.ForbiddenAccess)
	require.EqualError(t, Authorize(principal, Request{Action: ActionRead, TenantID: "tenant-a", SiteID: "site-b"}), apiError.ForbiddenAccess)
}

func TestAuthorizeRegistrationScopeIsNonDisclosing(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	principal := Principal{
		Subject: "agent-1", Kind: KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsRead},
		RegistrationIDs: []string{"reg-1"},
	}
	require.NoError(t, Authorize(principal, Request{Action: ActionRead, TenantID: "tenant-a", SiteID: "site-a", RegistrationID: "reg-1"}))
	require.EqualError(t, Authorize(principal, Request{Action: ActionRead, TenantID: "tenant-a", SiteID: "site-a", RegistrationID: "reg-2"}), apiError.MissingRecord)
}

func TestDenySelfApprovalDirectAndDelegated(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	human := Principal{
		Subject: "human-1", Kind: KindUser, TenantID: "tenant-a", SiteID: "site-a",
		Scopes: []string{accessEntity.PermModelsApprove},
	}
	require.EqualError(t, DenySelfApproval(human, "human-1"), apiError.ForbiddenAccess)

	delegated := Principal{
		Subject: "agent-1", Kind: KindDelegated, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", OnBehalfOf: "human-1",
		Scopes: []string{accessEntity.PermModelsApprove},
	}
	require.EqualError(t, DenySelfApproval(delegated, "human-1"), apiError.ForbiddenAccess)
	require.NoError(t, DenySelfApproval(delegated, "human-2"))

	require.EqualError(t, AuthorizeApproval(human, ApprovalDecision{
		PlanID: "plan-1", PlanHash: "hash", RequesterID: "human-1", Approved: true,
	}), apiError.ForbiddenAccess)
	require.EqualError(t, AuthorizeApproval(delegated, ApprovalDecision{
		PlanID: "plan-1", PlanHash: "hash", RequesterID: "human-1", Approved: true,
	}), apiError.ForbiddenAccess)

	require.NoError(t, AuthorizeApproval(Principal{
		Subject: "approver", Kind: KindUser, TenantID: "tenant-a", SiteID: "site-a",
		Scopes: []string{accessEntity.PermModelsApprove},
	}, ApprovalDecision{PlanID: "plan-1", PlanHash: "hash", RequesterID: "human-1", Approved: true}))
}

func TestFromAccessPreservesCustomRoleModelAllowlist(t *testing.T) {
	access := accessEntity.ForRole(iamEntity.UserRole, &accessEntity.CustomRole{
		Permissions: []string{accessEntity.PermModelsRead},
		ModelIDs:    []string{"reg-1", "reg-2"},
	})
	principal := FromAccess("tenant-a", "user-a", "site-a", access)
	require.Equal(t, []string{"reg-1", "reg-2"}, principal.RegistrationIDs)
	require.True(t, principal.AllowsRegistration("reg-1"))
	require.False(t, principal.AllowsRegistration("reg-3"))
}

func TestRejectExpiredAndWrongAudienceCredentials(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	key := []byte("test-site-machine-key-32bytes!!")
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	claims := Claims{
		Subject: "agent-1", Kind: KindMachine, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", Scopes: []string{accessEntity.PermModelsDeploy},
		Audience: DefaultAudience(), IssuedAtUnix: now.Unix(), ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
	}
	token, err := MintToken(claims, key, now)
	require.NoError(t, err)

	_, err = VerifyToken(token, key, "site-a", "other-audience", now.Add(time.Minute))
	require.EqualError(t, err, apiError.UnauthorizedAccess)

	_, err = VerifyToken(token, key, "site-a", DefaultAudience(), now.Add(10*time.Minute))
	require.EqualError(t, err, apiError.UnauthorizedAccess)

	_, err = VerifyToken(token, key, "site-b", DefaultAudience(), now.Add(time.Minute))
	require.EqualError(t, err, apiError.ForbiddenAccess)

	principal, err := VerifyToken(token, key, "site-a", DefaultAudience(), now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, "agent-1", principal.Subject)
}

func TestDelegationLoopRejected(t *testing.T) {
	key := []byte("test-site-machine-key-32bytes!!")
	now := time.Now().UTC()
	_, err := MintToken(Claims{
		Subject: "agent-1", Kind: KindDelegated, TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "svc", OnBehalfOf: "human-1", ParentSubject: "agent-1",
		Scopes:        []string{accessEntity.PermModelsDeploy},
		ExpiresAtUnix: now.Add(5 * time.Minute).Unix(),
	}, key, now)
	require.EqualError(t, err, apiError.InvalidPayload)
}

func TestFromAccessExpandsModelsManageCompat(t *testing.T) {
	access := accessEntity.ForRole(iamEntity.UserRole, &accessEntity.CustomRole{
		Permissions: []string{accessEntity.PermModelsManage}, AllModels: true,
	})
	principal := FromAccess("tenant-a", "user-a", "site-a", access)
	require.Equal(t, KindUser, principal.Kind)
	require.True(t, principal.HasScope(accessEntity.PermModelsDeploy))
	require.False(t, principal.HasScope(accessEntity.PermModelsPublish))
}

func TestAuthorizeAccessMatrixSubjects(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	now := time.Now().UTC()
	cases := []struct {
		name    string
		scopes  []string
		action  Action
		wantErr string
	}{
		{name: "unauthenticated empty", scopes: nil, action: ActionDeploy, wantErr: apiError.ForbiddenAccess},
		{name: "read-only", scopes: []string{accessEntity.PermModelsRead}, action: ActionDeploy, wantErr: apiError.ForbiddenAccess},
		{name: "read-only can read", scopes: []string{accessEntity.PermModelsRead}, action: ActionRead},
		{name: "deployer", scopes: []string{accessEntity.PermModelsDeploy}, action: ActionDeploy},
		{name: "deployer cannot decommission", scopes: []string{accessEntity.PermModelsDeploy}, action: ActionDecommission, wantErr: apiError.ForbiddenAccess},
		{name: "decommissioner", scopes: []string{accessEntity.PermModelsDecommission}, action: ActionDecommission},
		{name: "publisher", scopes: []string{accessEntity.PermModelsPublish}, action: ActionPublish},
		{name: "approver", scopes: []string{accessEntity.PermModelsApprove}, action: ActionApprove},
		{name: "revoked subject", scopes: []string{}, action: ActionRead, wantErr: apiError.ForbiddenAccess},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			principal := Principal{
				Subject: "subject", Kind: KindMachine, TenantID: "tenant-a", SiteID: "site-a",
				ServiceID: "svc", Scopes: tc.scopes, ExpiresAt: now.Add(time.Minute),
			}
			err := Authorize(principal, Request{
				Action: tc.action, TenantID: "tenant-a", SiteID: "site-a", RequesterID: "other", Now: now,
			})
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

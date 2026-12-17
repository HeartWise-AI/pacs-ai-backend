package service

import (
	"context"
	"testing"

	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
)

// modelAdminTestPrincipal attaches a trusted user principal for service-boundary tests.
func modelAdminTestPrincipal(t *testing.T, tenantID string, scopes ...string) context.Context {
	t.Helper()
	t.Setenv("PACS_SITE_ID", "site-a")
	if len(scopes) == 0 {
		scopes = []string{
			accessEntity.PermModelsRead,
			accessEntity.PermModelsDeploy,
			accessEntity.PermModelsRollback,
			accessEntity.PermModelsRegister,
			accessEntity.PermModelsMove,
			accessEntity.PermModelsLifecycle,
			accessEntity.PermModelsDecommission,
			accessEntity.PermModelsPublish,
		}
	}
	return identity.WithPrincipal(context.Background(), identity.Principal{
		Subject: "test-user", Kind: identity.KindUser, TenantID: tenantID, SiteID: "site-a",
		Scopes: scopes,
	})
}

package iam

import (
	"testing"

	"github.com/stretchr/testify/require"

	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
)

func TestAccessFromPrincipalHonorsRegistrationAllowlist(t *testing.T) {
	access := accessFromPrincipal(identity.Principal{
		Scopes:          []string{accessEntity.PermModelsUse, accessEntity.PermModelsRead},
		RegistrationIDs: []string{"reg-1"},
	})
	require.False(t, access.AllModels)
	require.True(t, access.AllowsModel("reg-1"))
	require.False(t, access.AllowsModel("reg-2"))

	unrestricted := accessFromPrincipal(identity.Principal{
		Scopes: []string{accessEntity.PermModelsUse},
	})
	require.True(t, unrestricted.AllModels)
}

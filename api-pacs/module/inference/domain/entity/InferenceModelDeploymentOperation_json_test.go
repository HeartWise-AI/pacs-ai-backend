package entity

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeploymentOperationJSONOmitsGrantDetails(t *testing.T) {
	operation := InferenceModelDeploymentOperation{
		ID: "op-1", TenantID: "tenant-a", ModelID: "reg-1", ActorUserID: "agent-1",
		ActorKind: "machine", ActorSubject: "agent-1",
		ActorScopes:          []string{"models.deploy", "models.read"},
		ActorRegistrationIDs: []string{"reg-1", "reg-2"},
		AuthorizedAction:     "deploy",
		ActorSiteID:          "site-a",
		CatalogVersionID:     "catalog-1",
		RequestedVersion:     "2.0.0",
		RequestedImage:       "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:abc",
		Status:               InferenceModelDeploymentOperationPending,
		Stage:                InferenceModelDeploymentStageResolveActive,
		Sequence:             1,
		CreatedAt:            1000,
		UpdatedAt:            1000,
		Source: InferenceModelDeployment{
			ContainerID: "container", ImageReference: "heartwisehub/model:2.0.0",
		},
	}
	raw, err := json.Marshal(operation)
	require.NoError(t, err)
	var payload map[string]any
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.NotContains(t, payload, "actorScopes")
	require.NotContains(t, payload, "actorRegistrationIds")
	require.NotContains(t, payload, "authorizedAction")
	require.Equal(t, "machine", payload["actorKind"])
}

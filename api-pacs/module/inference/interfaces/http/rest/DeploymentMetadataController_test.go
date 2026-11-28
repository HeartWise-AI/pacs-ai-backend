package rest

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"api-pacs/module/inference/domain/entity"
	"github.com/stretchr/testify/require"
)

func TestDeploymentMetadataAuthenticationAndUpgradeSafety(t *testing.T) {
	for _, tc := range []struct {
		name, mutation string
		status         int
	}{
		{"active", "", 200}, {"upgrade-during-read", "upgrade", 409},
		{"removal-during-read", "removal", 404}, {"metadata-version-mismatch", "wrong-version", 409},
		{"unreachable", "unreachable", 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STUDY_SERVICE_CALLBACK_TOKEN", "fixture-token")
			f, mux := newDeploymentFixture()
			f.metadataMutation = tc.mutation
			model := f.model()
			pin := entity.ActiveDeployment{TenantID: model.TenantID, RegistrationID: model.ID, ModelName: model.Name,
				ModelVersion: f.version, ContainerID: model.ContainerID, LocalImageID: model.Deployment.LocalImageID,
				CatalogVersionID: model.Deployment.CatalogVersionID, ImageDigest: model.Deployment.ImageDigest, State: "READY"}
			request := func(token, tenant, raw string) *httptest.ResponseRecorder {
				req := httptest.NewRequest("GET", "/internal/v1/inference/metadata", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("X-Tenant-ID", tenant)
				req.Header.Set("X-PACS-Deployment", raw)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				return rec
			}
			body, err := json.Marshal(pin)
			require.NoError(t, err)
			raw := string(body)
			require.Equal(t, 401, request("wrong", "fixture-tenant", raw).Code)
			require.Equal(t, 400, request("fixture-token", "", raw).Code)
			require.Equal(t, 400, request("fixture-token", "other", raw).Code)
			require.Equal(t, 400, request("fixture-token", "fixture-tenant", "{}").Code)
			require.Equal(t, 400, request("fixture-token", "fixture-tenant", strings.Repeat("x", 8193)).Code)
			foreign := pin
			foreign.TenantID = "other"
			foreignBody, _ := json.Marshal(foreign)
			require.Equal(t, 404, request("fixture-token", "other", string(foreignBody)).Code)
			drifted := pin
			drifted.LocalImageID = "sha256:other"
			driftedBody, _ := json.Marshal(drifted)
			require.Equal(t, 409, request("fixture-token", "fixture-tenant", string(driftedBody)).Code)
			require.Empty(t, f.metadataCalls)
			response := request("fixture-token", "fixture-tenant", raw)
			require.Equal(t, tc.status, response.Code, response.Body.String())
			if tc.status == 200 {
				var result entity.DeploymentMetadata
				require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
				require.Equal(t, pin, result.Deployment)
				require.Contains(t, string(result.ModelFacts), `"fr"`)
				require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
				require.Equal(t, []string{"fixture-model/model-info", "fixture-model/model-facts", "fixture-model/model-info"}, f.metadataCalls)
			} else {
				require.NotContains(t, response.Body.String(), "requiredInferenceViewLabels")
			}
			require.Zero(t, f.calls, "metadata must not run inference")
		})
	}
}

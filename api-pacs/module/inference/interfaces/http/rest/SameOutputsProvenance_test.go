package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/modelupgrade"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const sameOutputsProvenance = `{
	"sourceRepository": "HeartWise-AI/pacs-ai-backend",
	"sourceRevision": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	"modelRepository": "heartwise/example-model",
	"modelRevision": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	"weightsPath": "release/model.pt",
	"weightsSha256": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
	"sameOutputsAs": {"version": "2.2.6", "checkedFor": "2.2.9"}
}`

type sameOutputsCommands struct {
	application.InferenceCommandServiceInterface
	published *entity.InferenceModelVersion
}

func (service *sameOutputsCommands) PublishInferenceModelVersion(_ context.Context, version entity.InferenceModelVersion) (entity.InferenceModelVersion, error) {
	version.Normalize()
	service.published = &version
	return version, version.Validate()
}

type sameOutputsQueries struct {
	application.InferenceQueryServiceInterface
	versions []serviceTypes.GetInferenceModelVersionResult
	info     dockerInferenceTypes.GetModelInfoResponse
}

func (service *sameOutputsQueries) GetInferenceModelVersions(context.Context, serviceTypes.GetInferenceModelVersions) ([]serviceTypes.GetInferenceModelVersionResult, error) {
	return service.versions, nil
}

func (service *sameOutputsQueries) GetInferenceModelInfo(context.Context, string, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	return service.info, nil
}

func publishSameOutputs(t *testing.T, provenance string) (*sameOutputsCommands, *httptest.ResponseRecorder) {
	t.Helper()
	service := &sameOutputsCommands{}
	body := `{"modelId":"Example","version":"2.2.9","imageReference":"heartwisehub/example:2.2.9","imageDigest":"sha256:` +
		strings.Repeat("d", 64) + `","channel":"RELEASE","baseVersion":"2.2.9","provenance":` + provenance + `}`
	recorder := httptest.NewRecorder()
	(&InferenceCommandController{InferenceCommandServiceInterface: service}).PublishInferenceModelVersion(
		recorder, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
	return service, recorder
}

func servedProvenance(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value struct {
		Provenance json.RawMessage `json:"provenance"`
	}
	require.NoError(t, json.Unmarshal(raw, &value))
	return string(value.Provenance)
}

func responseData(t *testing.T, recorder *httptest.ResponseRecorder) json.RawMessage {
	t.Helper()
	var response struct {
		Data json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response), recorder.Body.String())
	return response.Data
}

// cardio-agent reads sameOutputsAs from what api-pacs serves, so the block must
// come out of the catalog, the registration and model-info as it went in.
func TestSameOutputsAsPassesThroughCatalogRegistrationAndModelInfo(t *testing.T) {
	service, recorder := publishSameOutputs(t, sameOutputsProvenance)
	require.Equal(t, http.StatusCreated, recorder.Code, recorder.Body.String())
	require.JSONEq(t, sameOutputsProvenance, servedProvenance(t, responseData(t, recorder)))

	var info dockerInferenceTypes.GetModelInfoResponse
	require.NoError(t, json.Unmarshal([]byte(`{"success":true,"data":{"modelId":"Example","modelName":"Example","version":"2.2.9",
		"resources":{"gpuRequired":false,"residentMemoryMiB":0,"peakMemoryMiB":0,"maxConcurrentInferences":1,"idleTimeoutSeconds":600},
		"provenance":`+sameOutputsProvenance+`}}`), &info))
	queries := &InferenceQueryController{InferenceQueryServiceInterface: &sameOutputsQueries{
		versions: []serviceTypes.GetInferenceModelVersionResult{{Version: *service.published}}, info: info,
	}}

	recorder = httptest.NewRecorder()
	queries.GetInferenceModelVersions(recorder, deploymentControllerRequest(http.MethodGet, "/", map[string]string{"ID": "registration"}))
	var versions []json.RawMessage
	require.NoError(t, json.Unmarshal(responseData(t, recorder), &versions))
	require.Len(t, versions, 1)
	require.JSONEq(t, sameOutputsProvenance, servedProvenance(t, versions[0]))

	recorder = httptest.NewRecorder()
	queries.GetInferenceModelInfo(recorder, deploymentControllerRequest(http.MethodGet, "/", map[string]string{"containerID": "container"}))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.JSONEq(t, sameOutputsProvenance, servedProvenance(t, responseData(t, recorder)))

	deployment, err := modelupgrade.DeploymentFromCandidate(modelupgrade.ValidatedCandidate{
		ContainerID: "container", ImageReference: "heartwisehub/example:2.2.9", ImageDigest: "sha256:digest",
		LocalImageID: "sha256:image", ModelInfo: info.Data,
	}, "catalog", time.Unix(42, 0))
	require.NoError(t, err)
	registered, err := json.Marshal(deployment)
	require.NoError(t, err)
	require.JSONEq(t, sameOutputsProvenance, servedProvenance(t, registered))
}

func TestPublishRejectsMalformedSameOutputsAs(t *testing.T) {
	for name, block := range map[string]string{
		"not a version": `{"version": "latest", "checkedFor": "2.2.9"}`,
		"missing field": `{"version": "2.2.6"}`,
		"number":        `{"version": 2, "checkedFor": "2.2.9"}`,
		"null":          `null`,
		"extra field":   `{"version": "2.2.6", "checkedFor": "2.2.9", "by": "me"}`,
	} {
		t.Run(name, func(t *testing.T) {
			service, recorder := publishSameOutputs(t,
				strings.Replace(sameOutputsProvenance, `{"version": "2.2.6", "checkedFor": "2.2.9"}`, block, 1))
			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Nil(t, service.published)
		})
	}
}

func TestPublishRejectsMisspelledProvenanceField(t *testing.T) {
	service, recorder := publishSameOutputs(t, strings.Replace(sameOutputsProvenance, "sameOutputsAs", "sameOutputAs", 1))
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Nil(t, service.published)
}

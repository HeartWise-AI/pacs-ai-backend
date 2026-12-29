package service

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// catalogMetadataModelRepository is the registered model whose output mode the
// predict request copies. Output mode is a registration setting, not a field
// the caller sends.
type catalogMetadataModelRepository struct {
	repository.InferenceQueryRepositoryInterface
	outputMode entity.OutputMode
}

func (repository *catalogMetadataModelRepository) SelectInferenceModelByContainer(context.Context, string, string) (entity.InferenceModel, error) {
	return entity.InferenceModel{OutputMode: repository.outputMode}, nil
}

type catalogMetadataDockerSDK struct {
	dockerTypes.DockerSDKInterface
}

func (sdk *catalogMetadataDockerSDK) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	return dockerTypes.GetContainerInfoResult{Name: "/syntax-model"}, nil
}

// catalogMetadataDockerAPI is the model catalog. SupportedAdditionalMetadata
// is what data/model_info.json publishes; an empty list means the model
// accepts no caller metadata.
type catalogMetadataDockerAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	supported []interface{}
}

func (api *catalogMetadataDockerAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	response := dockerInferenceTypes.GetModelInfoResponse{}
	response.Data.DicomUploadMin = 1
	response.Data.DicomUploadMax = 10
	response.Data.SupportedDicomTags = []string{"*"}
	response.Data.SupportedAdditionalMetadata = api.supported
	return response, nil
}

func predictRequestWithCallerLabels(t *testing.T, outputMode entity.OutputMode, supported []interface{}) dockerInferenceTypes.PredictRequest {
	t.Helper()
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &catalogMetadataModelRepository{outputMode: outputMode},
		DockerSDKInterface:                &catalogMetadataDockerSDK{},
		DockerInferenceAPIInterface:       &catalogMetadataDockerAPI{supported: supported},
		OrthancAPIInterface:               &retrievedSeriesOrthancAPI{},
		OrthancCommandServiceInterface:    completeExamGate(),
		TenantStudies:                     retrievedTenantStudies{"tenant-a": {"1.2.3"}},
	}
	request, containerName, err := service.GenerateInferenceModelPredictRequest(
		context.Background(),
		"tenant-a",
		"container-syntax",
		serviceTypes.PredictInferenceModel{
			StudyInstanceUID:   "1.2.3",
			SeriesInstanceUIDs: []string{"1.2.3.1", "1.2.3.2"},
			AdditionalMetadata: map[string]interface{}{
				"1.2.3.1": map[string]interface{}{
					"main_structure": "Left Coronary",
					"status":         "diagnostic",
				},
			},
		},
	)
	require.NoError(t, err)
	require.Equal(t, "syntax-model", containerName)
	require.Equal(t, dockerInferenceTypes.OutputMode(outputMode), request.OutputMode)
	require.Len(t, request.SeriesInstanceImages, 2)
	return request
}

func encodedAdditionalMetadata(t *testing.T, request dockerInferenceTypes.PredictRequest) (bool, interface{}) {
	t.Helper()
	// Same encoder DockerInferenceAPI.Predict uses for the model body.
	buf := new(bytes.Buffer)
	require.NoError(t, json.NewEncoder(buf).Encode(request))
	var payload map[string]interface{}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &payload))
	value, present := payload["additionalMetadata"]
	return present, value
}

func TestPredictRequestOmitsCallerMetadataWhenCatalogAllowsNone(t *testing.T) {
	for _, outputMode := range []entity.OutputMode{entity.OutputModeHTML, entity.OutputModeJSON} {
		t.Run(string(outputMode), func(t *testing.T) {
			request := predictRequestWithCallerLabels(t, outputMode, []interface{}{})
			require.Empty(t, request.AdditionalMetadata)
			present, _ := encodedAdditionalMetadata(t, request)
			require.False(t, present)
		})
	}
}

func TestPredictRequestKeepsCallerMetadataWhenCatalogDeclaresIt(t *testing.T) {
	request := predictRequestWithCallerLabels(t, entity.OutputModeJSON, []interface{}{"main_structure", "status"})
	present, value := encodedAdditionalMetadata(t, request)
	require.True(t, present)
	labels, ok := value.(map[string]interface{})
	require.True(t, ok)
	series, ok := labels["1.2.3.1"].(map[string]interface{})
	require.True(t, ok)
	require.Equal(t, "Left Coronary", series["main_structure"])
	require.Equal(t, "diagnostic", series["status"])
}

// The tenant of this test has no ingestion job: the exam completeness gate
// compares its exam with no modality.
func (*catalogMetadataModelRepository) SelectInferenceIngestionJobs(*string) ([]entity.InferenceIngestionJob, error) {
	return nil, nil
}

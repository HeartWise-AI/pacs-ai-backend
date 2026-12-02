package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// metadataPolicyDockerInferenceAPI reports the model's declared additional-metadata
// contract. An empty list is what DeepCORO-SCAD and the other angiogram models publish.
type metadataPolicyDockerInferenceAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	supported []interface{}
}

func (api *metadataPolicyDockerInferenceAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	response := dockerInferenceTypes.GetModelInfoResponse{}
	response.Data.DicomUploadMin = 1
	response.Data.DicomUploadMax = 4
	response.Data.SupportedDicomTags = []string{"*"}
	response.Data.SupportedAdditionalMetadata = api.supported
	return response, nil
}

func TestGeneratePredictRequestDropsCallerSeriesLabelsWhenModelDeclaresNone(t *testing.T) {
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &retrievedSeriesQueryRepository{},
		DockerSDKInterface:                &retrievedSeriesDockerSDK{},
		DockerInferenceAPIInterface:       &metadataPolicyDockerInferenceAPI{supported: []interface{}{}},
		OrthancAPIInterface:               &retrievedSeriesOrthancAPI{},
		TenantStudies:                     retrievedTenantStudies{"tenant-a": {"1.2.3"}},
	}

	request, containerName, err := service.GenerateInferenceModelPredictRequest(
		context.Background(),
		"tenant-a",
		"container-a",
		serviceTypes.PredictInferenceModel{
			StudyInstanceUID:   "1.2.3",
			SeriesInstanceUIDs: []string{"1.2.3.1"},
			AdditionalMetadata: map[string]interface{}{
				"note": "present",
				"1.2.3.1": map[string]interface{}{
					"status":         "non-diagnostic",
					"main_structure": "Aorta",
				},
			},
		},
	)

	require.NoError(t, err)
	require.Equal(t, "model-container", containerName)
	require.Len(t, request.SeriesInstanceImages, 1)
	require.Empty(t, request.AdditionalMetadata)
}

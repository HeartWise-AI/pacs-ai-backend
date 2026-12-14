package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func upstreamInputsFixture() *dockerInferenceTypes.UpstreamInputs {
	return &dockerInferenceTypes.UpstreamInputs{Modality: "XA", Roles: []dockerInferenceTypes.UpstreamRole{
		{Role: "jepa", ModelIDs: []string{"deepcoro-jepa"}, Label: "DeepCORO-JEPA", Fields: []string{"ai_stenosis_burden"}},
		{Role: "cathef", ModelIDs: []string{"CathEF_CLIP"}, Label: "CathEF-CLIP", Fields: []string{"ai_lvef_pct"}},
	}}
}

func TestUpstreamRunsFromMetadataKeepsOnlyJobIDStrings(t *testing.T) {
	runs := UpstreamRunsFromMetadata(map[string]interface{}{
		"upstreamRuns": map[string]interface{}{"jepa": " job-1 ", "cathef": 7, "deeprv": "", "x": map[string]interface{}{}},
	})
	require.Equal(t, map[string]string{"jepa": "job-1"}, runs)
	require.Nil(t, UpstreamRunsFromMetadata(map[string]interface{}{"upstreamRuns": "job-1"}))
	require.Nil(t, UpstreamRunsFromMetadata(nil))
}

func TestResolveUpstreamResultsReturnsWhitelistedResultOfTheSameStudy(t *testing.T) {
	service, _, _ := viewerResultsService()
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")

	got := service.ResolveUpstreamResults(context.Background(), "tenant-a", "1.2.3", upstreamInputsFixture(),
		map[string]string{"jepa": "job-1", "undeclared": "job-1"}, nil)

	require.Len(t, got, 1)
	require.Equal(t, "deepcoro-jepa", got["jepa"].ModelID)
	require.Equal(t, "1.0.0", got["jepa"].ModelVersion)
	require.Equal(t, "job-1", got["jepa"].JobID)
	require.Equal(t, "2026-01-02T03:04:05Z", got["jepa"].CompletedAt)
	require.JSONEq(t, `{"summary":{"avVmax":{"value":4.2,"unit":"m/s"}}}`, string(got["jepa"].Result))
}

func TestResolveUpstreamResultsRefusesOtherModelsStudiesAndAccess(t *testing.T) {
	service, _, _ := viewerResultsService()
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
	inputs := upstreamInputsFixture()

	// JEPA's run named for the CathEF role: its model is not on that whitelist.
	require.Empty(t, service.ResolveUpstreamResults(context.Background(), "tenant-a", "1.2.3", inputs, map[string]string{"cathef": "job-1"}, nil))
	// Another study, another tenant.
	require.Empty(t, service.ResolveUpstreamResults(context.Background(), "tenant-a", "9.9.9", inputs, map[string]string{"jepa": "job-1"}, nil))
	require.Empty(t, service.ResolveUpstreamResults(context.Background(), "tenant-b", "1.2.3", inputs, map[string]string{"jepa": "job-1"}, nil))
	// The caller may not read that model's results.
	require.Empty(t, service.ResolveUpstreamResults(context.Background(), "tenant-a", "1.2.3", inputs, map[string]string{"jepa": "job-1"},
		func(string) bool { return false }))
	// Not completed.
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "running", "tenant-a")
	require.Empty(t, service.ResolveUpstreamResults(context.Background(), "tenant-a", "1.2.3", inputs, map[string]string{"jepa": "job-1"}, nil))
	// A model without upstreamInputs reads nothing.
	require.Empty(t, service.ResolveUpstreamResults(context.Background(), "tenant-a", "1.2.3", nil, map[string]string{"jepa": "job-1"}, nil))
}

type fakeUpstreamDeriver struct {
	container string
	request   dockerInferenceTypes.DeriveInputsRequest
}

func (fake *fakeUpstreamDeriver) DeriveInputs(_ context.Context, containerName string, request dockerInferenceTypes.DeriveInputsRequest, _ int64) (dockerInferenceTypes.DeriveInputsResponse, error) {
	fake.container, fake.request = containerName, request
	return dockerInferenceTypes.DeriveInputsResponse{Success: true, Data: []byte(`{"fields":{}}`)}, nil
}

func TestDeriveUpstreamInputsFindsTheModelByModelInfoID(t *testing.T) {
	service, _, _ := viewerResultsService()
	info := renderingModelInfo(true)
	info.UpstreamInputs = upstreamInputsFixture()
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
	deriver := &fakeUpstreamDeriver{}
	service.UpstreamInputsDeriver = deriver

	for _, ref := range []string{"deepcoro-jepa", "registration-1", "container-1"} {
		data, err := service.DeriveUpstreamInputs(context.Background(), serviceTypes.DeriveUpstreamInputs{
			TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: ref, UpstreamRuns: map[string]string{"jepa": "job-1"},
		})
		require.NoError(t, err, ref)
		require.JSONEq(t, `{"fields":{}}`, string(data))
		require.Contains(t, deriver.request.UpstreamResults, "jepa")
	}
	_, err := service.DeriveUpstreamInputs(context.Background(), serviceTypes.DeriveUpstreamInputs{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "other-model",
	})
	require.Error(t, err)
}

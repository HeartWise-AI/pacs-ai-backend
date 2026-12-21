package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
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

func requireRefused(t *testing.T, got map[string]dockerInferenceTypes.UpstreamResult, role, code string) {
	t.Helper()
	require.Len(t, got, 1)
	require.Equal(t, code, got[role].Error)
	require.Empty(t, got[role].Result, "a refused run carries no result")
	require.Empty(t, got[role].ModelID)
}

func TestResolveUpstreamResultsRefusesOtherModelsStudiesAndAccess(t *testing.T) {
	service, _, _ := viewerResultsService()
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
	inputs := upstreamInputsFixture()
	ctx := context.Background()

	// JEPA's run named for the CathEF role: its model is not on that whitelist.
	requireRefused(t, service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", inputs, map[string]string{"cathef": "job-1"}, nil), "cathef", "not_allowed")
	// Another study, another tenant.
	requireRefused(t, service.ResolveUpstreamResults(ctx, "tenant-a", "9.9.9", inputs, map[string]string{"jepa": "job-1"}, nil), "jepa", "not_found")
	requireRefused(t, service.ResolveUpstreamResults(ctx, "tenant-b", "1.2.3", inputs, map[string]string{"jepa": "job-1"}, nil), "jepa", "not_found")
	// The caller may not read that model's results.
	requireRefused(t, service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", inputs, map[string]string{"jepa": "job-1"},
		func(string) bool { return false }), "jepa", "not_allowed")
	// Not completed.
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "running", "tenant-a")
	requireRefused(t, service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", inputs, map[string]string{"jepa": "job-1"}, nil), "jepa", "not_completed")
	// A model without upstreamInputs reads nothing; an undeclared role is ignored.
	require.Empty(t, service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", nil, map[string]string{"jepa": "job-1"}, nil))
	require.Empty(t, service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", inputs, map[string]string{"undeclared": "job-1"}, nil))
}

// fakeResultVisibility lets the signed-in user read only the listed studies.
type fakeResultVisibility struct{ visible map[string]bool }

func (fake *fakeResultVisibility) ResultsVisible(_ context.Context, _ string, uid string) (bool, error) {
	return fake.visible[uid], nil
}

func TestAStudyTheUserMayNotSeeGivesNoResultsAndNoUpstreamInputs(t *testing.T) {
	// a private gateway upload of another user of the same tenant
	service, _, _ := viewerResultsService()
	service.ProcessingResultProviderInterface = jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
	service.ResultVisibility = &fakeResultVisibility{visible: map[string]bool{}}
	info := renderingModelInfo(true)
	info.UpstreamInputs = upstreamInputsFixture()
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	deriver := &fakeUpstreamDeriver{}
	service.UpstreamInputsDeriver = deriver
	ctx := context.Background()

	_, err := service.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"})
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = service.GetStudyJobReport(ctx, serviceTypes.GetStudyJobReport{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"})
	require.EqualError(t, err, apiError.MissingRecord)
	latest, err := service.GetStudyLatestModelResults(ctx, serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})
	require.NoError(t, err)
	require.Empty(t, latest.Results)
	requireRefused(t, service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", upstreamInputsFixture(), map[string]string{"jepa": "job-1"}, nil), "jepa", "not_found")
	_, err = service.DeriveUpstreamInputs(ctx, serviceTypes.DeriveUpstreamInputs{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "deepcoro-jepa", UpstreamRuns: map[string]string{"jepa": "job-1"},
	})
	require.EqualError(t, err, apiError.MissingRecord)
	require.Empty(t, deriver.container, "nothing is sent to the model")

	// once visible, the same calls answer
	service.ResultVisibility = &fakeResultVisibility{visible: map[string]bool{"1.2.3": true}}
	_, err = service.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"})
	require.NoError(t, err)
}

func TestDeriveUpstreamInputsNeverStartsAContainer(t *testing.T) {
	service, _, _ := viewerResultsService()
	docker := &viewerResultsDocker{lifecycle: dockerTypes.LifecycleStopped}
	service.DockerSDKInterface = docker
	info := renderingModelInfo(true)
	info.UpstreamInputs = upstreamInputsFixture()
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	deriver := &fakeUpstreamDeriver{}
	service.UpstreamInputsDeriver = deriver

	for _, ref := range []string{"registration-1", "container-1"} {
		_, err := service.DeriveUpstreamInputs(context.Background(), serviceTypes.DeriveUpstreamInputs{
			TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: ref,
		})
		require.EqualError(t, err, apiError.InferenceModelUnavailable, ref)
	}
	require.Zero(t, docker.starts)
	require.Empty(t, deriver.container)
}

func TestDeriveUpstreamInputsRefusesAModelWithoutUpstreamInputsOrNotAllowed(t *testing.T) {
	service, _, _ := viewerResultsService()
	deriver := &fakeUpstreamDeriver{}
	service.UpstreamInputsDeriver = deriver
	_, err := service.DeriveUpstreamInputs(context.Background(), serviceTypes.DeriveUpstreamInputs{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1",
	})
	require.EqualError(t, err, apiError.InvalidPayload)

	info := renderingModelInfo(true)
	info.UpstreamInputs = upstreamInputsFixture()
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	_, err = service.DeriveUpstreamInputs(context.Background(), serviceTypes.DeriveUpstreamInputs{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1",
		AllowModel: func(string) bool { return false },
	})
	require.EqualError(t, err, apiError.ForbiddenAccess)
	require.Empty(t, deriver.container)
}

func TestUpstreamRunsFromMetadataKeepsTheSameRolesEveryTime(t *testing.T) {
	raw := map[string]interface{}{}
	for _, role := range []string{"r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "jepa", " ", " jepa "} {
		raw[role] = "job-" + role
	}
	first := UpstreamRunsFromMetadata(map[string]interface{}{"upstreamRuns": raw})
	require.Len(t, first, maxUpstreamRoles)
	require.Equal(t, "job- jepa", first["jepa"], "sorted: \" jepa \" comes first and wins the trimmed name")
	require.NotContains(t, first, "")
	for i := 0; i < 50; i++ {
		require.Equal(t, first, UpstreamRunsFromMetadata(map[string]interface{}{"upstreamRuns": raw}))
	}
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

func TestARefusedRunIsSentToTheModelAsJobIDAndCodeOnly(t *testing.T) {
	encoded, err := json.Marshal(dockerInferenceTypes.UpstreamResult{JobID: "job-1", Error: upstreamRefusalNotFound})
	require.NoError(t, err)
	require.JSONEq(t, `{"jobId":"job-1","error":"not_found"}`, string(encoded))
	require.Equal(t, upstreamRefusalUnavailable, upstreamRefusal(errors.New(apiError.InferenceResultServiceUnavailable)))
	require.Equal(t, upstreamRefusalUnavailable, upstreamRefusal(errors.New(apiError.DatabaseError)))
}

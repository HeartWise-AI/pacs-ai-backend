package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// phaseJobs answers study-service's GET /jobs/{id} for the two jobs of one
// model on one exam: the diagnostic one and the post-PCI one. Invented data.
type phaseJobs struct {
	application.ProcessingResultProviderInterface
	asked []string
}

func (jobs *phaseJobs) GetJobResultByID(_ context.Context, _ string, jobID string) (serviceTypes.StudyServiceJobResult, bool, error) {
	jobs.asked = append(jobs.asked, jobID)
	tenantID, version := "tenant-a", "1.3.0"
	job := serviceTypes.StudyServiceJob{
		JobID: jobID, StudyInstanceUID: "1.2.3", TenantID: &tenantID,
		ModelName: "DeepCORO-JEPA", ModelVersion: &version, Status: "completed",
	}
	switch jobID {
	case "job-1":
		job.RunPhase = "diagnostic"
		return serviceTypes.StudyServiceJobResult{StudyServiceJob: job, ResultJSON: json.RawMessage(`{"reading":"diagnostic"}`)}, true, nil
	case "job-pci-2":
		job.RunPhase = "post_pci"
		return serviceTypes.StudyServiceJobResult{StudyServiceJob: job, ResultJSON: json.RawMessage(`{"reading":"post_pci"}`)}, true, nil
	}
	return serviceTypes.StudyServiceJobResult{}, false, nil
}

// The report and the stored result of a post-PCI job are those of its own job
// id: the diagnostic job of the same model and exam is never read in its place.
func TestPostPCIReportAndResultAreReadByTheirOwnJob(t *testing.T) {
	service, _, _ := viewerResultsService()
	jobs := &phaseJobs{}
	service.ProcessingResultProviderInterface = jobs
	renderer := &viewerReportRenderer{}
	renderer.response.Success = true
	renderer.response.Data.HTMLBase64 = "PGh0bWw+PC9odG1sPg=="
	service.ModelReportRenderer = renderer
	ctx := context.Background()

	for jobID, reading := range map[string]string{"job-pci-2": `{"reading":"post_pci"}`, "job-1": `{"reading":"diagnostic"}`} {
		jobs.asked = nil
		_, err := service.GetStudyJobReport(ctx, serviceTypes.GetStudyJobReport{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: jobID})
		require.NoError(t, err, jobID)
		require.Equal(t, []string{jobID}, jobs.asked, "only the named job is read")
		require.JSONEq(t, reading, string(renderer.request.Result), jobID)

		jobs.asked = nil
		stored, err := service.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: jobID})
		require.NoError(t, err, jobID)
		require.Equal(t, []string{jobID}, jobs.asked)
		require.Equal(t, jobID, stored.StudyServiceJobID)
		require.JSONEq(t, reading, string(stored.Result), jobID)
	}

	// A post-PCI job that is not there is missing: no other job answers for it.
	jobs.asked = nil
	calls := renderer.calls
	_, err := service.GetStudyJobReport(ctx, serviceTypes.GetStudyJobReport{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-pci-9"})
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = service.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-pci-9"})
	require.EqualError(t, err, apiError.MissingRecord)
	require.Equal(t, []string{"job-pci-9", "job-pci-9"}, jobs.asked)
	require.Equal(t, calls, renderer.calls, "nothing is rendered")
}

type upstreamModelInfoAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
}

func (api *upstreamModelInfoAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	response := dockerInferenceTypes.GetModelInfoResponse{}
	response.Data.DicomUploadMin = 1
	response.Data.DicomUploadMax = 3
	response.Data.SupportedDicomTags = []string{"*"}
	response.Data.UpstreamInputs = upstreamInputsFixture()
	return response, nil
}

// Predict with upstreamRuns naming a post-PCI run: no request for the model
// is built; with the diagnostic run of the same exam it is, with its result.
func TestPredictRequestRefusesAnUpstreamRunOfAnotherPhase(t *testing.T) {
	query, _, _ := viewerResultsService()
	query.ProcessingResultProviderInterface = &phaseJobs{}
	command := &InferenceCommandService{
		InferenceQueryRepositoryInterface: &retrievedSeriesQueryRepository{},
		DockerSDKInterface:                &retrievedSeriesDockerSDK{},
		DockerInferenceAPIInterface:       &upstreamModelInfoAPI{},
		OrthancAPIInterface:               &retrievedSeriesOrthancAPI{},
		OrthancCommandServiceInterface:    completeExamGate(),
		TenantStudies:                     retrievedTenantStudies{"tenant-a": {"1.2.3"}},
		UpstreamResults:                   query,
	}
	predict := func(jobID string) (dockerInferenceTypes.PredictRequest, error) {
		request, _, err := command.GenerateInferenceModelPredictRequest(context.Background(), "tenant-a", "container-a", serviceTypes.PredictInferenceModel{
			StudyInstanceUID: "1.2.3", SeriesInstanceUIDs: []string{"1.2.3.1"},
			AdditionalMetadata: map[string]interface{}{UpstreamRunsMetadataKey: map[string]interface{}{"jepa": jobID}},
		})
		return request, err
	}

	request, err := predict("job-pci-2")
	require.EqualError(t, err, apiError.InferenceInputInvalid)
	require.Empty(t, request.AdditionalMetadata)
	require.Empty(t, request.SeriesInstanceImages)

	request, err = predict("job-1")
	require.NoError(t, err)
	results, ok := request.AdditionalMetadata[UpstreamResultsMetadataKey].(map[string]dockerInferenceTypes.UpstreamResult)
	require.True(t, ok)
	require.Empty(t, results["jepa"].Error)
	require.JSONEq(t, `{"reading":"diagnostic"}`, string(results["jepa"].Result))
}

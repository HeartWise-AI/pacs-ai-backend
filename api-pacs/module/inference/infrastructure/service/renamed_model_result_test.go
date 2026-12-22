package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const (
	oldEchoAlignName = "EchoAlign (research use only)"
	newEchoAlignName = "EchoAlign"
)

// renamedResultService holds a completed execution recorded as executionName
// whose study-service job is now named jobName, and one registration whose
// container reports jobName.
func renamedResultService(executionName, jobName string, ingestionNames ...string) (*InferenceQueryService, *executionResultRepository, *executionResultDispatcher, *viewerReportRenderer, serviceTypes.GetProcessingRunExecutionResult) {
	service, _, _ := viewerResultsService()
	repository, dispatcher, input := validExecutionResultFixture()
	repository.execution.ModelName = executionName
	dispatcher.job.ModelName = jobName
	service.InferenceProcessingRunRepositoryInterface = repository
	service.ProcessingResultProviderInterface = dispatcher
	jobs := []entity.InferenceIngestionJob{}
	for _, name := range ingestionNames {
		jobs = append(jobs, entity.InferenceIngestionJob{ID: "ingestion-" + name, TenantID: "tenant-a", ModelID: "registration-1", ModelName: name})
	}
	service.InferenceQueryRepositoryInterface = &viewerRunQueryRepository{jobs: jobs, models: []entity.InferenceModel{{
		ID: "registration-1", TenantID: "tenant-a", ContainerID: "container-1", Name: "Echo registration",
	}}}
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: dockerInferenceTypes.ModelInfo{
		ModelID: "echo-model", ModelName: jobName, Version: "1.0.0",
		Capabilities: &dockerInferenceTypes.ModelCapabilities{RenderReport: true},
	}}
	renderer := &viewerReportRenderer{}
	renderer.response.Success = true
	renderer.response.Data.HTMLBase64 = "PGh0bWw+PC9odG1sPg=="
	service.ModelReportRenderer = renderer
	return service, repository, dispatcher, renderer, input
}

// Live case (2026-12-21): study-service renamed its stored EchoAlign jobs, the
// executions kept the old name, and every such result was refused with 422.
func TestRenamedModelResultIsReadUnderItsRecordedName(t *testing.T) {
	service, _, _, _, input := renamedResultService(oldEchoAlignName, newEchoAlignName)

	result, err := service.GetProcessingRunExecutionResult(context.Background(), input)

	require.NoError(t, err)
	require.JSONEq(t, `{"syntax_score":24.5}`, string(result.Result))
	require.Equal(t, oldEchoAlignName, result.ModelName, "the viewer compares it with the execution it opened")
	payload, err := json.Marshal(result)
	require.NoError(t, err)
	require.NotContains(t, string(payload), "urrentModelName", "the HTTP contract is unchanged")
}

func TestRenamedModelReportRendersWithTheCurrentModel(t *testing.T) {
	service, _, _, renderer, input := renamedResultService(oldEchoAlignName, newEchoAlignName)

	report, err := service.GetProcessingRunExecutionReport(context.Background(), serviceTypes.GetProcessingRunExecutionReport{
		TenantID: input.TenantID, RunID: input.RunID, ExecutionID: input.ExecutionID,
	})

	require.NoError(t, err)
	require.Equal(t, "PGh0bWw+PC9odG1sPg==", report.HTMLBase64)
	require.Equal(t, 1, renderer.calls)
}

// A rename nobody listed: both names have ingestion jobs of one registration.
func TestUnlistedRenameResolvesThroughTheRegistration(t *testing.T) {
	service, _, _, renderer, input := renamedResultService("Echo Old", "Echo New", "Echo Old", "Echo New")

	_, err := service.GetProcessingRunExecutionReport(context.Background(), serviceTypes.GetProcessingRunExecutionReport{
		TenantID: input.TenantID, RunID: input.RunID, ExecutionID: input.ExecutionID,
	})

	require.NoError(t, err)
	require.Equal(t, 1, renderer.calls)
}

func TestRenamedModelResultIsRefusedWhenNotTheSameModel(t *testing.T) {
	other := "2.0.0"
	for name, test := range map[string]struct {
		executionName, jobName string
		mutate                 func(*executionResultRepository, *executionResultDispatcher)
	}{
		"unknown old name": {"Echo Old", "Echo New", nil},
		"similar name":     {"EchoAlignment", newEchoAlignName, nil},
		"other model":      {oldEchoAlignName, "PanEcho", nil},
		"version differs": {oldEchoAlignName, newEchoAlignName, func(_ *executionResultRepository, dispatcher *executionResultDispatcher) {
			dispatcher.job.ModelVersion = &other
		}},
		"version not recorded": {oldEchoAlignName, newEchoAlignName, func(repository *executionResultRepository, _ *executionResultDispatcher) {
			repository.execution.ModelVersion = nil
		}},
		"candidate differs": {oldEchoAlignName, newEchoAlignName, func(_ *executionResultRepository, dispatcher *executionResultDispatcher) {
			dispatcher.job.CandidateID = &other
		}},
	} {
		t.Run(name, func(t *testing.T) {
			service, repository, dispatcher, _, input := renamedResultService(test.executionName, test.jobName)
			if test.mutate != nil {
				test.mutate(repository, dispatcher)
			}

			_, err := service.GetProcessingRunExecutionResult(context.Background(), input)

			require.EqualError(t, err, apiError.InferenceExecutionResultInvalid)
		})
	}
}

func TestRenamedModelResultKeepsModelAccess(t *testing.T) {
	service, _, _, _, input := renamedResultService(oldEchoAlignName, newEchoAlignName)

	input.AllowModel = func(modelID string) bool { return modelID == "echo-model" }
	_, err := service.GetProcessingRunExecutionResult(context.Background(), input)
	require.NoError(t, err, "the old name resolves to the current registration")

	input.AllowModel = func(modelID string) bool { return modelID == "other-model" }
	_, err = service.GetProcessingRunExecutionResult(context.Background(), input)
	require.EqualError(t, err, apiError.ForbiddenAccess)
}

// The old name belongs to a registration of its own that the caller may see;
// the current name is a model the caller may not see. Only the check under the
// current name refuses it.
func TestRenamedModelResultChecksAccessUnderTheCurrentName(t *testing.T) {
	service, _, dispatcher, _, input := renamedResultService(oldEchoAlignName, newEchoAlignName)
	service.InferenceQueryRepositoryInterface = &viewerRunQueryRepository{models: []entity.InferenceModel{
		{ID: "registration-1", TenantID: "tenant-a", ContainerID: "container-1", Name: newEchoAlignName},
		{ID: "registration-old", TenantID: "tenant-a", ContainerID: "container-old", Name: oldEchoAlignName},
	}}
	service.DockerSDKInterface, service.DockerInferenceAPIInterface = nil, nil
	for containerID, modelID := range map[string]string{"container-1": "echo-model", "container-old": "echo-model-old"} {
		service.rememberModelInfo(context.Background(), serviceTypes.GetInferenceAvailableModelResult{
			ContainerID: containerID, ModelID: modelID, Version: "1.0.0",
		})
	}
	asked := []string{}
	input.AllowModel = func(modelID string) bool {
		asked = append(asked, modelID)
		return modelID == "echo-model-old"
	}

	_, err := service.GetProcessingRunExecutionResult(context.Background(), input)

	require.EqualError(t, err, apiError.ForbiddenAccess)
	require.Equal(t, []string{"echo-model-old", "echo-model"}, asked)
	require.Equal(t, 1, dispatcher.calls, "the first check passed")
}

// directoryLoads counts what one request costs: registration lists and
// container probes.
type directoryLoads struct {
	*viewerRunQueryRepository
	dockerTypes.DockerSDKInterface
	loads, probes atomic.Int32
}

func (counter *directoryLoads) SelectInferenceModels(ctx context.Context, tenantID string) ([]entity.InferenceModel, error) {
	counter.loads.Add(1)
	return counter.viewerRunQueryRepository.SelectInferenceModels(ctx, tenantID)
}

func (counter *directoryLoads) GetContainerInfo(ctx context.Context, containerID string) (dockerTypes.GetContainerInfoResult, error) {
	counter.probes.Add(1)
	return counter.DockerSDKInterface.GetContainerInfo(ctx, containerID)
}

func TestExecutionResultLoadsTheModelDirectoryAtMostOnce(t *testing.T) {
	other := "9.9.9"
	allow := func(modelID string) bool { return modelID == "echo-model" }
	for name, test := range map[string]struct {
		executionName, jobName string
		allow                  func(string) bool
		jobVersion             *string
		report                 bool
		loads                  int32
		noProbe                bool
	}{
		"same name":                       {executionName: newEchoAlignName, jobName: newEchoAlignName, noProbe: true},
		"listed rename":                   {executionName: oldEchoAlignName, jobName: newEchoAlignName, noProbe: true},
		"unlisted rename, other version":  {executionName: "Echo Old", jobName: "Echo New", jobVersion: &other, noProbe: true},
		"unlisted rename":                 {executionName: "Echo Old", jobName: "Echo New", loads: 1, noProbe: true},
		"same name, restricted":           {executionName: newEchoAlignName, jobName: newEchoAlignName, allow: allow, loads: 1},
		"listed rename, restricted":       {executionName: oldEchoAlignName, jobName: newEchoAlignName, allow: allow, loads: 1},
		"unlisted rename, restricted":     {executionName: "Echo Old", jobName: "Echo New", allow: allow, loads: 1},
		"report, same name":               {executionName: newEchoAlignName, jobName: newEchoAlignName, report: true, loads: 1},
		"report, listed rename":           {executionName: oldEchoAlignName, jobName: newEchoAlignName, report: true, loads: 1},
		"report, unlisted rename":         {executionName: "Echo Old", jobName: "Echo New", report: true, loads: 1},
		"report, listed and restricted":   {executionName: oldEchoAlignName, jobName: newEchoAlignName, allow: allow, report: true, loads: 1},
		"report, unlisted and restricted": {executionName: "Echo Old", jobName: "Echo New", allow: allow, report: true, loads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			service, _, dispatcher, renderer, input := renamedResultService(test.executionName, test.jobName, "Echo Old", "Echo New")
			if test.jobVersion != nil {
				dispatcher.job.ModelVersion = test.jobVersion
			}
			counter := &directoryLoads{
				viewerRunQueryRepository: service.InferenceQueryRepositoryInterface.(*viewerRunQueryRepository),
				DockerSDKInterface:       service.DockerSDKInterface,
			}
			service.InferenceQueryRepositoryInterface, service.DockerSDKInterface = counter, counter
			var err error
			if test.report {
				_, err = service.GetProcessingRunExecutionReport(context.Background(), serviceTypes.GetProcessingRunExecutionReport{
					TenantID: input.TenantID, RunID: input.RunID, ExecutionID: input.ExecutionID, AllowModel: test.allow,
				})
				require.Equal(t, 1, renderer.calls)
			} else {
				input.AllowModel = test.allow
				_, err = service.GetProcessingRunExecutionResult(context.Background(), input)
			}

			if test.jobVersion != nil {
				require.EqualError(t, err, apiError.InferenceExecutionResultInvalid)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.loads, counter.loads.Load(), "directory loads")
			if test.noProbe {
				require.Zero(t, counter.probes.Load(), "a name comparison probes no container")
			}
		})
	}
}

// A job still stored under the former name, or a container rolled back to an
// image reporting it, renders with the matched container.
func TestStoredJobUnderAFormerNameRenders(t *testing.T) {
	for name, names := range map[string][2]string{
		"job has the former name":       {oldEchoAlignName, newEchoAlignName},
		"container has the former name": {newEchoAlignName, oldEchoAlignName},
	} {
		t.Run(name, func(t *testing.T) {
			jobName, containerModelName := names[0], names[1]
			service, _, dispatcher, renderer, input := renamedResultService(containerModelName, containerModelName)
			dispatcher.job.ModelName = jobName

			_, err := service.GetStudyJobReport(context.Background(), serviceTypes.GetStudyJobReport{
				TenantID: input.TenantID, StudyInstanceUID: "1.2.3", StudyServiceJobID: dispatcher.job.JobID,
			})
			require.NoError(t, err)
			require.Equal(t, 1, renderer.calls)

			version := "1.0.0"
			service.StudyResultsProvider = &viewerStudyResultsProvider{found: true, results: serviceTypes.StudyServiceLatestResults{
				StudyInstanceUID: "1.2.3", Results: []serviceTypes.StudyServiceLatestResult{{
					JobID: "job-1", ModelName: jobName, ModelVersion: &version, Status: "completed",
				}},
			}}
			latest, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
				TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
			})
			require.NoError(t, err)
			require.Len(t, latest.Results, 1)
			require.True(t, latest.Results[0].ReportAvailable)
		})
	}
}

// A container known to serve another model name is not started for a report it
// would refuse.
func TestReportDoesNotWakeAContainerKnownToServeAnotherName(t *testing.T) {
	service, _, dispatcher, renderer, input := renamedResultService("Echo Old", "Echo Old", "Echo Old")
	docker := &viewerResultsDocker{lifecycle: dockerTypes.LifecycleStopped}
	service.DockerSDKInterface = docker
	service.rememberModelInfo(context.Background(), serviceTypes.GetInferenceAvailableModelResult{
		ContainerID: "container-1", ModelID: "echo-model", ModelName: "Echo New", Version: "1.0.0",
	})

	_, err := service.GetStudyJobReport(context.Background(), serviceTypes.GetStudyJobReport{
		TenantID: input.TenantID, StudyInstanceUID: "1.2.3", StudyServiceJobID: dispatcher.job.JobID,
	})

	require.EqualError(t, err, apiError.ReportNotAvailable)
	require.Zero(t, docker.starts)
	require.Zero(t, renderer.calls)
}

type storeBackStudiesFake struct{}

func (storeBackStudiesFake) FindLocalResources(context.Context, orthancAPITypes.QueryLocalResourceRequest) ([]orthancAPITypes.GetLocalResourceResponse, error) {
	return []orthancAPITypes.GetLocalResourceResponse{{RequestedTags: map[string]string{"PatientID": "SYNTH", "PatientName": "SYNTH"}}}, nil
}

func TestStoreBackSendsTheReportOfARenamedModel(t *testing.T) {
	service, _, _, renderer, input := renamedResultService(oldEchoAlignName, newEchoAlignName)
	renderer.response.Data.HTMLBase64 = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 synthetic"))
	reports := &StoreBackReports{Results: service, Studies: storeBackStudiesFake{}}

	_, _, studyUID, modelName, _, pdf, _, err := reports.RegisteredStoreBackReport(context.Background(), input.TenantID, input.RunID+":"+input.ExecutionID)

	require.NoError(t, err)
	require.Equal(t, "1.2.3", studyUID)
	require.Equal(t, oldEchoAlignName, modelName, "the recorded name")
	require.Equal(t, "%PDF-1.7 synthetic", string(pdf))
}

func TestLatestResultsMatchAnExecutionOfARenamedModel(t *testing.T) {
	runID, jobID, version := "run-1", "job-1", "0.1.6"
	service, provider, runs := viewerResultsService()
	runs.executions[runID][0].ModelName = oldEchoAlignName
	runs.executions[runID][0].ModelVersion = &version
	provider.results = serviceTypes.StudyServiceLatestResults{StudyInstanceUID: "1.2.3", Results: []serviceTypes.StudyServiceLatestResult{{
		JobID: jobID, ModelName: newEchoAlignName, ModelVersion: &version, Status: "completed", ProcessingRunID: &runID,
	}}}

	response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3",
	})

	require.NoError(t, err)
	require.Len(t, response.Results, 1)
	require.NotNil(t, response.Results[0].ExecutionID)
	require.Equal(t, "execution-1", *response.Results[0].ExecutionID)
}

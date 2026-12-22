package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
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

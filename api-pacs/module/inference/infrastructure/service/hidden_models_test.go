package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const siteHiddenModels = "CardioSyntax=DeepCORO-SYNTAX:hidden,DeepCoro_CLIP_generic=DeepCORO-JEPA"

func TestTheResultsOfAHiddenModelAreNotListed(t *testing.T) {
	for setting, expected := range map[string][]string{
		"":                {"CardioSyntax", "DeepCoro_CLIP_generic"},
		siteRetiredModels: {"CardioSyntax", "DeepCoro_CLIP_generic"},
		siteHiddenModels:  {"DeepCoro_CLIP_generic"},
	} {
		t.Setenv(retiredModelsVariable, setting)
		service, provider, _ := viewerResultsService()
		provider.results = serviceTypes.StudyServiceLatestResults{StudyInstanceUID: "1.2.3", Results: []serviceTypes.StudyServiceLatestResult{
			{JobID: "job-a", ModelName: "CardioSyntax", Modality: "angiogram", Status: "completed"},
			{JobID: "job-b", ModelName: "DeepCoro_CLIP_generic", Modality: "angiogram", Status: "completed"},
		}}
		response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})
		require.NoError(t, err)
		names := []string{}
		for _, result := range response.Results {
			names = append(names, result.ModelName)
		}
		require.Equal(t, expected, names, setting)
	}
}

func TestTheRunHistoryIsWithoutHiddenModels(t *testing.T) {
	mixed, only := "run-2", "run-1"
	partial, failed := entity.InferenceIngestionProcessingRunOutcomePartialSuccess, entity.InferenceIngestionProcessingRunOutcomeFailed
	repository := &worklistHistoryRunRepository{
		historyPage: repositoryTypes.InferenceIngestionProcessingRunHistoryPage{Runs: []entity.InferenceIngestionProcessingRun{
			{ID: mixed, TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 2, Phase: entity.InferenceIngestionProcessingRunPhaseTerminal, Outcome: &partial},
			{ID: only, TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 1, Phase: entity.InferenceIngestionProcessingRunPhaseTerminal, Outcome: &failed},
		}},
		executions: []entity.InferenceIngestionProcessingJob{
			{ID: "e1", ProcessingRunID: &mixed, ModelName: "CardioSyntax", Status: entity.InferenceIngestionProcessingJobStatusFailed},
			{ID: "e2", ProcessingRunID: &mixed, ModelName: "DeepCoro_CLIP_generic", Status: entity.InferenceIngestionProcessingJobStatusCompleted},
			{ID: "e3", ProcessingRunID: &only, ModelName: "CardioSyntax", Status: entity.InferenceIngestionProcessingJobStatusFailed},
		},
	}
	service := InferenceQueryService{InferenceProcessingRunRepositoryInterface: repository}
	history := func() []serviceTypes.ProcessingRunDetail {
		page, err := service.GetStudyProcessingRunHistory(context.Background(), serviceTypes.GetStudyProcessingRunHistory{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})
		require.NoError(t, err)
		return page.Runs
	}
	t.Setenv(retiredModelsVariable, siteRetiredModels)
	require.Len(t, history(), 2, "retired and not hidden: as before")
	t.Setenv(retiredModelsVariable, siteHiddenModels)
	runs := history()
	require.Len(t, runs, 1)
	require.Equal(t, serviceTypes.ProcessingRunCounts{Expected: 1, Completed: 1}, runs[0].ProcessingRunCounts)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomeSuccess, *runs[0].Outcome)
	require.Equal(t, "e2", runs[0].Executions[0].ExecutionID)

	repository.run, repository.executions = repository.historyPage.Runs[1], repository.executions[2:]
	_, err := service.GetProcessingRunDetail(context.Background(), serviceTypes.GetProcessingRunDetail{TenantID: "tenant-a", RunID: only})
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestAStudyIsNotUnfinishedForAHiddenModel(t *testing.T) {
	runID, phase := "run-1", entity.InferenceIngestionProcessingRunPhaseProcessing
	service := InferenceQueryService{InferenceQueryRepositoryInterface: &worklistStatusQueryRepository{page: repositoryTypes.WorklistStudyStatusPage{
		Studies: []repositoryTypes.WorklistStudyStatus{{
			StudyInstanceUID: "1.2.3", RunID: &runID, Phase: &phase, ExpectedModels: 2, CompletedModels: 2, HiddenModels: 1,
			AttentionRequired: true, AttentionReasons: entity.InferenceIngestionProcessingRunAttentionReasons{{Code: entity.InferenceIngestionProcessingRunAttentionQueueStale}},
		}},
	}}}
	page, err := service.GetWorklistStudyStatuses(context.Background(), serviceTypes.GetWorklistStudyStatuses{TenantID: "tenant-a"})
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, *page.Studies[0].Phase)
	require.Equal(t, entity.InferenceIngestionProcessingRunOutcomeSuccess, *page.Studies[0].Outcome)
	require.False(t, page.Studies[0].AttentionRequired)
}

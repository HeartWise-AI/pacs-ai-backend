package service

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const siteRetiredModels = "CardioSyntax=DeepCORO-SYNTAX, DeepCoro_CLIP_generic = DeepCORO-JEPA"

func TestRetiredModelComparesTheWholeName(t *testing.T) {
	for _, setting := range []string{"", " ", ","} {
		t.Setenv(retiredModelsVariable, setting)
		require.Nil(t, RetiredModel("CardioSyntax"), "nothing is retired by %q", setting)
	}
	t.Setenv(retiredModelsVariable, siteRetiredModels+",OldModel")
	require.Equal(t, "DeepCORO-SYNTAX", RetiredModel("cardiosyntax").Replacement)
	require.Equal(t, "DeepCORO-JEPA", RetiredModel(" DeepCoro_CLIP_generic ").Replacement)
	require.Equal(t, "Ce modèle a été retiré. Utilisez DeepCORO-JEPA. / This model has been retired. Use DeepCORO-JEPA.",
		RetiredModel("DeepCoro_CLIP_generic").Message())
	require.Equal(t, "Ce modèle a été retiré. / This model has been retired.", RetiredModel("OldModel").Message())
	for _, kept := range []string{"", "DeepCORO-SYNTAX", "DeepCORO-JEPA", "CathEF-CLIP", "DeepRV-CLIP", "DeepECG-CLIP-DINOv3", "DeepCoro_CLIP_ProcedureViewClassifier"} {
		require.Nil(t, RetiredModel(kept), kept)
	}
}

func retiredPlannerFixture() (*InferenceCommandService, *concurrentProcessingRunPlannerRepository) {
	repository := &concurrentProcessingRunPlannerRepository{}
	return &InferenceCommandService{
		InferenceQueryRepositoryInterface: &processingRunPlannerQueryRepository{
			candidates: []entity.InferenceIngestionCandidate{
				{ID: "candidate-old", TenantID: "tenant-a", IngestionJobID: "job-old", StudyInstanceUID: "1.2.3", ModalitiesInStudy: stringPointer("XA"), Status: entity.InferenceIngestionCandidateStatusRetrieved},
				{ID: "candidate-new", TenantID: "tenant-a", IngestionJobID: "job-new", StudyInstanceUID: "1.2.3", ModalitiesInStudy: stringPointer("XA"), Status: entity.InferenceIngestionCandidateStatusRetrieved},
			},
			jobs: map[string]entity.InferenceIngestionJob{
				"job-old": {ID: "job-old", TenantID: "tenant-a", ModelName: "DeepCoro_CLIP_generic", ModelVersion: "1.2.4", DICOMModality: "XA", Status: entity.InferenceIngestionJobStatusRunning},
				"job-new": {ID: "job-new", TenantID: "tenant-a", ModelName: "DeepCORO-JEPA", ModelVersion: "2.3.1", DICOMModality: "XA", Status: entity.InferenceIngestionJobStatusRunning},
			},
		},
		InferenceProcessingRunRepositoryInterface: repository,
		InferenceQuotaManagerInterface:            &recordingInferenceQuotaManager{},
		OrthancCommandServiceInterface:            completeExamGate(),
	}, repository
}

func TestARunIsMadeWithoutTheRetiredModel(t *testing.T) {
	for setting, expected := range map[string][]string{
		"":                {"DeepCORO-JEPA", "DeepCoro_CLIP_generic"},
		siteRetiredModels: {"DeepCORO-JEPA"},
	} {
		t.Setenv(retiredModelsVariable, setting)
		service, _ := retiredPlannerFixture()
		result, err := service.CreateAutomaticStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})
		require.NoError(t, err)
		names := []string{}
		for _, execution := range result.Executions {
			names = append(names, execution.ModelName)
		}
		require.Equal(t, expected, names)
	}
}

func TestReprocessingRefusesOnlyWhenNothingButRetiredModelsIsLeft(t *testing.T) {
	t.Setenv(retiredModelsVariable, siteRetiredModels)
	service, repository := retiredPlannerFixture()
	queries := service.InferenceQueryRepositoryInterface.(*processingRunPlannerQueryRepository)
	queries.candidates = queries.candidates[:1]
	delete(queries.jobs, "job-new")
	userID := "user-a"
	_, err := service.createStudyProcessingRun(context.Background(), serviceTypes.CreateStudyProcessingRun{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", UserID: &userID,
	}, entity.InferenceIngestionProcessingRunTriggerAuto)
	retired, ok := AsModelRetired(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, "DeepCORO-JEPA", retired.Replacement)
	require.EqualError(t, err, apiError.ModelRetired)
	require.Zero(t, repository.created)
}

// The running ingestion job of a retired model: its exam is retrieved, for
// the other models, and that is all. No run, no error, nothing to retry.
func TestARetrievedExamOfARetiredModelDispatchesNothing(t *testing.T) {
	for _, gate := range []string{"true", "false"} {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", gate)
		t.Setenv(retiredModelsVariable, "EchoModel")
		state, job, candidate := manualReprocessRetrievalFixture()
		candidate.Status = entity.InferenceIngestionCandidateStatusRetrievalQueued
		state.candidates[candidate.ID] = candidate
		dispatcher := &guardedProcessingDispatcher{}
		service := &InferenceCommandService{
			InferenceQueryRepositoryInterface: state, InferenceCommandRepositoryInterface: state,
			InferenceProcessingRunRepositoryInterface: state, ProcessingDispatcherInterface: dispatcher,
		}
		require.NoError(t, service.persistCandidateRetrievalResult(context.Background(), job, candidate, candidateRetrievalResult{
			Outcome: candidateRetrievalOutcomeSuccess, OrthancJobIDs: []string{"move-1"},
		}))
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrieved, state.candidates[candidate.ID].Status)
		require.Empty(t, state.runs)
		require.Zero(t, dispatcher.dispatchCalls)
	}
}

func TestADispatchPlannedBeforeTheModelWasRetiredIsSkipped(t *testing.T) {
	runID := "run-1"
	runs := &committedExecutionRepository{execution: entity.InferenceIngestionProcessingJob{
		ID: "execution-1", ProcessingRunID: &runID, Status: entity.InferenceIngestionProcessingJobStatusPending,
	}}
	dispatcher, sdk, commands := &guardedProcessingDispatcher{}, &guardedDispatchDockerSDK{}, &guardedDispatchCommandRepository{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands, InferenceProcessingRunRepositoryInterface: runs, ProcessingDispatcherInterface: dispatcher,
	}
	configureReadyInferenceContainer(service)
	service.DockerSDKInterface = sdk
	t.Setenv(retiredModelsVariable, "model-one=model-two")
	err := service.dispatchCandidateToStudyService(context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"}, runID, "request-1", "", "")
	require.ErrorIs(t, err, errExecutionNoLongerPending, "neither a failure nor a sending")
	require.Zero(t, sdk.inspectCalls+sdk.startCalls, "the container is not touched")
	require.Zero(t, dispatcher.buildCalls+dispatcher.dispatchCalls)
	require.Len(t, runs.transitions, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusSkipped, runs.transitions[0].Status)
	require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonModelDisabled, runs.transitions[0].SkipReason.Code)
	for _, update := range commands.dispatchStateUpdates {
		require.Nil(t, update.LastDispatchError)
	}
}

func TestReconciliationClosesAPendingExecutionOfARetiredModel(t *testing.T) {
	t.Setenv(retiredModelsVariable, "EchoPrime")
	fixture := newRecoveryFixture(t)
	require.Zero(t, fixture.cycle(t))
	execution := fixture.runs.execution(fixture.runID)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusSkipped, execution.Status)
	require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonModelDisabled, *execution.SkipReasonCode)
	require.Zero(t, fixture.dispatcher.dispatchCalls)
}

func TestAViewerRunOfARetiredModelIsRefusedBeforeItsContainerStarts(t *testing.T) {
	t.Setenv(retiredModelsVariable, "DeepCORO-JEPA=Next")
	deployed := &entity.InferenceModelDeployment{ContainerID: "container-1", ModelName: "DeepCORO-JEPA", ModelVersion: "1.3.0"}
	for name, fixtureModel := range map[string]func(*viewerRunFixture) *guardedDispatchDockerSDK{
		"known from its deployment": func(fixture *viewerRunFixture) *guardedDispatchDockerSDK {
			fixture.query.models[0].Deployment = deployed
			return &guardedDispatchDockerSDK{containerInfos: []dockerTypes.GetContainerInfoResult{{Name: "/m", Lifecycle: dockerTypes.LifecycleStopped}}}
		},
		"known from its running container": func(*viewerRunFixture) *guardedDispatchDockerSDK { return &guardedDispatchDockerSDK{} },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newViewerRunFixture(t)
			sdk := fixtureModel(fixture)
			fixture.service.DockerSDKInterface = sdk
			_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())
			_, ok := AsModelRetired(err)
			require.True(t, ok, "%v", err)
			require.Zero(t, sdk.startCalls)
			require.Empty(t, fixture.plans)
			require.Empty(t, fixture.quota.reserved)
		})
	}
}

// The name an administrator gave the registration is not the model.
func TestARegistrationNamedLikeARetiredModelStillRunsTheModelItHolds(t *testing.T) {
	t.Setenv(retiredModelsVariable, siteRetiredModels)
	fixture := newViewerRunFixture(t)
	fixture.query.models[0].Name = "CardioSyntax"
	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())
	require.NoError(t, err)
	select {
	case <-fixture.dispatchCalls:
	case <-time.After(5 * time.Second):
		t.Fatal("not dispatched")
	}
}

type containerModelRepository struct {
	domainRepository.InferenceQueryRepositoryInterface
	model entity.InferenceModel
}

func (repository containerModelRepository) SelectInferenceModelByContainer(context.Context, string, string) (entity.InferenceModel, error) {
	return repository.model, nil
}

func TestADirectPredictionOfARetiredModelIsRefused(t *testing.T) {
	t.Setenv(retiredModelsVariable, siteRetiredModels)
	service := &InferenceCommandService{InferenceQueryRepositoryInterface: containerModelRepository{model: entity.InferenceModel{
		TenantID: "t1", ContainerID: "c1", Deployment: &entity.InferenceModelDeployment{ContainerID: "c1", ModelName: "CardioSyntax"},
	}}}
	_, err := service.PredictInferenceModel(context.Background(), "t1", "c1", nil, serviceTypes.PredictInferenceModel{})
	require.EqualError(t, err, apiError.ModelRetired)
}

func TestARetiredModelIsNotWoken(t *testing.T) {
	for setting, started := range map[string]int{"": 1, siteRetiredModels: 0} {
		t.Setenv(retiredModelsVariable, setting)
		service, docker, _ := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 20000))
		_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1", ModelName: "CardioSyntax"})
		require.Equal(t, setting != "", err != nil)
		require.Len(t, docker.started, started)
	}
}

// A stored result of a retired model is still rendered while the container
// runs; a stopped container is not started for it.
func TestAStoredReportOfARetiredModelNeverStartsItsContainer(t *testing.T) {
	for _, test := range []struct {
		lifecycle dockerTypes.Lifecycle
		renders   int
	}{{dockerTypes.LifecycleRunning, 1}, {dockerTypes.LifecycleStopped, 0}} {
		service, _, _ := viewerResultsService()
		sdk := &guardedDispatchDockerSDK{containerInfos: []dockerTypes.GetContainerInfoResult{{Name: "/model-one", Lifecycle: test.lifecycle}}}
		service.DockerSDKInterface = sdk
		service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: renderingModelInfo(true)}
		renderer := &viewerReportRenderer{response: dockerInferenceTypes.RenderReportResponse{Success: true}}
		renderer.response.Data.HTMLBase64 = "PGh0bWw+"
		service.ModelReportRenderer = renderer
		t.Setenv(retiredModelsVariable, "DeepCORO-JEPA")
		_, err := service.renderStoredResult(context.Background(), "tenant-a", "DeepCORO-JEPA", "1.3.0", []byte(`{}`))
		require.Equal(t, test.renders, renderer.calls, "%v", err)
		require.Zero(t, sdk.startCalls)
		if test.renders == 0 {
			require.EqualError(t, err, apiError.ReportNotAvailable)
		}
	}
}

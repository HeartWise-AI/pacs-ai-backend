package service

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
	orthancApplication "api-pacs/module/orthanc/application"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

const siteRetiredModels = "CardioSyntax=DeepCORO-SYNTAX, DeepCoro_CLIP_generic = DeepCORO-JEPA"

func TestRetiredModelComparesTheWholeName(t *testing.T) {
	for _, setting := range []string{"", " ", ","} {
		t.Setenv(retiredModelsVariable, setting)
		require.Nil(t, RetiredModel("CardioSyntax"), "nothing is retired by %q", setting)
	}
	t.Setenv(retiredModelsVariable, siteRetiredModels+",OldModel,echoalign (Research use only)=EchoAlign")
	require.Equal(t, "EchoAlign", RetiredModel("EchoAlign (research use only)").Replacement)
	require.Nil(t, RetiredModel("EchoAlign"), "the model that was renamed stays")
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
				"job-old": {ID: "job-old", TenantID: "tenant-a", ModelName: "DeepCoro_CLIP_generic", ModelVersion: "1.2.4", DICOMModality: "XA", Modalities: []string{"XA"}, Status: entity.InferenceIngestionJobStatusRunning},
				"job-new": {ID: "job-new", TenantID: "tenant-a", ModelName: "DeepCORO-JEPA", ModelVersion: "2.3.1", DICOMModality: "XA", Modalities: []string{"XA"}, Status: entity.InferenceIngestionJobStatusRunning},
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
	}, entity.InferenceIngestionProcessingRunTriggerManualReprocess)
	retired, ok := AsModelRetired(err)
	require.True(t, ok, "%v", err)
	require.Equal(t, "DeepCORO-JEPA", retired.Replacement)
	require.EqualError(t, err, apiError.ModelRetired)
	require.Zero(t, repository.created)
}

func (state *realtimeWorklistE2EState) UpdateCandidateStatus(id string, status entity.InferenceIngestionCandidateStatus) error {
	candidate := state.candidates[id]
	candidate.Status = status
	state.candidates[id] = candidate
	return nil
}

// twoModelExam is one exam queued under the running jobs of two models,
// EchoModel and OtherModel, with nothing of it in the local store yet.
func twoModelExam(t *testing.T) (*gateFixture, entity.InferenceIngestionCandidate) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, nothingStored)
	fixture.orthanc.afterRetrieve = &wholeExam
	job, other := fixture.job, fixture.candidate
	job.ID, job.ModelName = "job-b", "OtherModel"
	other.ID, other.IngestionJobID = "candidate-b", job.ID
	fixture.state.jobs[job.ID], fixture.state.candidates[other.ID] = job, other
	return fixture, other
}

// The queued candidate of a retired model leaves the queue: no retrieval, no
// failure. The exam's other model retrieves it under its own job and runs.
func TestTheOtherModelsOfAnExamGetTheirImagesWithoutTheRetiredOne(t *testing.T) {
	t.Setenv(retiredModelsVariable, "EchoModel")
	fixture, other := twoModelExam(t)
	fixture.state.dispatchUpdates = make(chan string, 1)
	fixture.service.retrieveQueuedCandidateOfRunningJob(context.Background(), fixture.candidate)
	require.Zero(t, fixture.orthanc.retrieved())
	require.Empty(t, fixture.orthanc.queries, "the PACS is not asked")
	settled := fixture.stored()
	require.Equal(t, entity.InferenceIngestionCandidateStatusStable, settled.Status)
	require.Equal(t, candidateRetrievalStateModelRetired, *settled.LastRetrievalState)
	require.Nil(t, settled.LastRetrievalError)
	require.Empty(t, fixture.state.runs)

	fixture.service.retrieveQueuedCandidateOfRunningJob(context.Background(), other)
	require.Equal(t, 1, fixture.orthanc.retrieved())
	fixture.requireModelsStarted()
	// The dispatch records its result after the model is started: read the
	// executions only when that is done.
	select {
	case <-fixture.state.dispatchUpdates:
	case <-time.After(2 * time.Second):
		t.Fatal("the dispatch was not recorded")
	}
	require.Len(t, fixture.state.executions, 1)
	for _, execution := range fixture.state.executions {
		require.Equal(t, "OtherModel", execution.ModelName)
	}
}

func TestAQueuedCandidateIsRetrievedAsBeforeWhenNothingIsRetired(t *testing.T) {
	t.Setenv(retiredModelsVariable, "")
	fixture, _ := twoModelExam(t)
	fixture.service.retrieveQueuedCandidateOfRunningJob(context.Background(), fixture.candidate)
	require.Equal(t, 1, fixture.orthanc.retrieved())
	fixture.requireModelsStarted()
}

type countingModalityQuery struct {
	orthancApplication.OrthancQueryServiceInterface
	calls int
}

func (query *countingModalityQuery) FindModalityStudies(context.Context, orthancServiceTypes.FindModalityStudies) ([]orthancAPITypes.QueryModalityStudyAnswersResponse, string, error) {
	query.calls++
	return nil, "", errors.New("unreachable")
}

type noCandidateQueries struct {
	domainRepository.InferenceQueryRepositoryInterface
}

func (noCandidateQueries) ListCandidatesByJob(string) ([]entity.InferenceIngestionCandidate, error) {
	return nil, errors.New(apiError.MissingRecord)
}

func TestTheRunningJobOfARetiredModelQueriesNoPACS(t *testing.T) {
	for setting, asked := range map[string]int{"": 2, "EchoModel=OtherModel": 1} {
		t.Setenv(retiredModelsVariable, setting)
		query := &countingModalityQuery{}
		service := &InferenceCommandService{InferenceQueryRepositoryInterface: noCandidateQueries{}, OrthancQueryServiceInterface: query}
		noon := time.Date(2026, 1, 2, 17, 0, 0, 0, time.UTC)
		for _, model := range []string{"EchoModel", "OtherModel"} {
			require.NoError(t, service.executeInferenceIngestionJob(context.Background(), entity.InferenceIngestionJob{
				ID: "job-" + model, TenantID: "tenant-a", ModelName: model, DICOMModality: "PACS", Status: entity.InferenceIngestionJobStatusRunning,
			}, noon, map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{}, nil))
		}
		require.Equal(t, asked, query.calls, "setting %q", setting)
	}
}

// A run asked for before the model was retired ends at once, and gives the
// quota back since nothing of it was sent.
func TestAPendingExecutionIsClosedAndItsQuotaGivenBackWhenTheCandidateIsSettled(t *testing.T) {
	fixture := newGateFixture(t, entity.InferenceIngestionCandidateStatusRetrieved, nothingStored)
	t.Setenv(retiredModelsVariable, "")
	result, err := fixture.reprocess()
	require.NoError(t, err)
	require.Len(t, result.Executions, 1)
	quota := fixture.service.InferenceQuotaManagerInterface.(*recordingInferenceQuotaManager)
	require.Empty(t, quota.refunded)

	t.Setenv(retiredModelsVariable, "EchoModel")
	fixture.service.retrieveQueuedCandidateOfRunningJob(context.Background(), fixture.stored())
	execution := fixture.state.executions[result.Executions[0].ID]
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusSkipped, execution.Status)
	require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonModelDisabled, *execution.SkipReasonCode)
	require.Equal(t, entity.InferenceIngestionProcessingRunPhaseTerminal, fixture.state.runs[result.Run.ID].Phase)
	require.Len(t, quota.refunded, 1)
	require.Equal(t, result.Run.ID, quota.refunded[0].ReservationID)
	require.Equal(t, entity.InferenceIngestionCandidateStatusStable, fixture.stored().Status)
	require.Zero(t, fixture.orthanc.retrieved())
	fixture.requireNoModelStarted()
}

// study-service was switched on first: its refusal ends the execution as
// skipped, once, with no failure on the exam.
func TestTheRefusalOfStudyServiceIsASkipNotAFailure(t *testing.T) {
	for body, skipped := range map[string]bool{
		`{"detail":"Model retired","code":"MODEL_RETIRED","replacedBy":"model-two"}`: true,
		`{"detail":"Upgrade in progress"}`:                                           false,
	} {
		runID := "run-1"
		runs := &committedExecutionRepository{execution: entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &runID, Status: entity.InferenceIngestionProcessingJobStatusPending,
		}}
		commands := &guardedDispatchCommandRepository{}
		dispatcher := &guardedProcessingDispatcher{dispatchErrors: []error{&DispatchStudyHTTPError{StatusCode: http.StatusConflict, Body: body}}}
		service := &InferenceCommandService{
			InferenceCommandRepositoryInterface: commands, InferenceProcessingRunRepositoryInterface: runs, ProcessingDispatcherInterface: dispatcher,
		}
		configureReadyInferenceContainer(service)
		err := service.dispatchCandidateToStudyService(context.Background(),
			entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
			entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"}, runID, "request-1", "", "")
		require.Equal(t, skipped, err == nil, "%v", err)
		require.Equal(t, 1, dispatcher.dispatchCalls)
		if !skipped {
			continue
		}
		require.Len(t, runs.transitions, 1)
		require.Equal(t, entity.InferenceIngestionProcessingJobStatusSkipped, runs.transitions[0].Status)
		require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonModelDisabled, runs.transitions[0].SkipReason.Code)
		for _, update := range commands.dispatchStateUpdates {
			require.Nil(t, update.LastDispatchError)
		}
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

// lateModelInfoAPI answers from the second question on.
type lateModelInfoAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	calls int
}

func (api *lateModelInfoAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	api.calls++
	if api.calls == 1 {
		return dockerInferenceTypes.GetModelInfoResponse{}, nil // an answer that names no model
	}
	return dockerInferenceTypes.GetModelInfoResponse{Success: true, Data: dockerInferenceTypes.ModelInfo{ModelName: "CardioSyntax"}}, nil
}

// The model could not be named at the first check: it is refused when its
// container names it, before any image is read.
func TestADirectPredictionIsRefusedAsSoonAsTheModelIsNamed(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	t.Setenv(retiredModelsVariable, siteRetiredModels)
	api := &lateModelInfoAPI{}
	service := &InferenceCommandService{
		InferenceQueryRepositoryInterface: containerModelRepository{model: entity.InferenceModel{TenantID: "t1", ContainerID: "c1"}},
		TenantStudies:                     retrievedTenantStudies{"t1": {"1.2.3"}},
		DockerSDKInterface: &guardedDispatchDockerSDK{containerInfos: []dockerTypes.GetContainerInfoResult{
			{Name: "/m", Lifecycle: dockerTypes.LifecycleRunning}, {Name: "/m", Lifecycle: dockerTypes.LifecycleRunning},
		}},
		DockerInferenceAPIInterface: api,
	}
	_, err := service.PredictInferenceModel(context.Background(), "t1", "c1", nil, serviceTypes.PredictInferenceModel{
		StudyInstanceUID: "1.2.3", SeriesInstanceUIDs: []string{"1.2.3.4"},
	})
	require.EqualError(t, err, apiError.ModelRetired)
	require.Equal(t, 2, api.calls)
}

type knownJobDispatcher struct {
	*guardedProcessingDispatcher
	job serviceTypes.StudyServiceJob
	err error
}

func (dispatcher *knownJobDispatcher) GetJobByID(_ context.Context, _, jobID string) (serviceTypes.StudyServiceJob, bool, error) {
	return dispatcher.job, dispatcher.err == nil && dispatcher.job.JobID == jobID, dispatcher.err
}

func TestAPreparedRunOfARetiredModelNeedsAnAcceptedJob(t *testing.T) {
	containerID := strings.Repeat("a", 64)
	for name, test := range map[string]struct {
		setting, jobID string
		job            serviceTypes.StudyServiceJob
		lookup         error
		runs           bool
	}{
		"nothing retired":               {runs: true},
		"no job":                        {setting: siteRetiredModels},
		"a job nobody knows":            {setting: siteRetiredModels, jobID: "job-1"},
		"the job of another model":      {setting: siteRetiredModels, jobID: "job-1", job: serviceTypes.StudyServiceJob{JobID: "job-1", ModelName: "DeepCORO-SYNTAX"}},
		"its accepted job":              {setting: siteRetiredModels, jobID: "job-1", job: serviceTypes.StudyServiceJob{JobID: "job-1", ModelName: "CardioSyntax"}, runs: true},
		"study-service does not answer": {setting: siteRetiredModels, jobID: "job-1", lookup: errors.New("timeout"), runs: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(retiredModelsVariable, test.setting)
			predictor := &recordingManagedPredictor{response: dockerInferenceTypes.PredictResponse{Success: true}}
			service := &InferenceCommandService{
				DockerSDKInterface: &managedGatewayDockerSDK{info: dockerTypes.GetContainerInfoResult{ID: containerID, Name: "/m"}},
				InferenceQueryRepositoryInterface: &managedGatewayRepository{model: entity.InferenceModel{
					TenantID: "tenant-a", ContainerID: containerID,
					Deployment: &entity.InferenceModelDeployment{ContainerID: containerID, ModelName: "CardioSyntax"},
				}},
				ModelManager:                  predictor,
				ProcessingDispatcherInterface: &knownJobDispatcher{job: test.job, err: test.lookup},
			}
			ctx := context.Background()
			if test.jobID != "" {
				ctx = entity.WithStudyServiceJob(ctx, test.jobID)
			}
			_, err := service.PredictPreparedInferenceModel(ctx, "tenant-a", "m", dockerInferenceTypes.PredictRequest{})
			if test.runs {
				require.NoError(t, err)
				require.Equal(t, 1, predictor.calls)
				return
			}
			require.EqualError(t, err, apiError.ModelRetired)
			require.Zero(t, predictor.calls)
		})
	}
}

// The registration and the ingestion job named "CardioSyntax" now hold
// DeepCORO-SYNTAX: an old CardioSyntax result is not given its identity.
func TestAStoredResultOfARetiredModelKeepsItsIdentity(t *testing.T) {
	registration := func(info *dockerInferenceTypes.ModelInfo, deployed string) viewerModelDirectory {
		return viewerModelDirectory{
			entries: []viewerModelEntry{{info: info, model: entity.InferenceModel{ID: "m1", Name: "CardioSyntax", ContainerID: "c1",
				Deployment: &entity.InferenceModelDeployment{ContainerID: "c1", ModelName: deployed, ArtifactModelID: "artifact"}}}},
			jobs: []entity.InferenceIngestionJob{{ModelName: "CardioSyntax", ModelID: "m1", ContainerID: "c1"}},
		}
	}
	replacement := &dockerInferenceTypes.ModelInfo{ModelID: "deepcoro-syntax", ModelName: "DeepCORO-SYNTAX"}
	t.Setenv(retiredModelsVariable, siteRetiredModels)
	require.Nil(t, registration(replacement, "").match("CardioSyntax", "1.1.2"))
	require.Nil(t, registration(nil, "DeepCORO-SYNTAX").match("CardioSyntax", "1.1.2"))
	require.NotNil(t, registration(nil, "CardioSyntax").match("CardioSyntax", "1.1.2"))
	require.NotNil(t, registration(nil, "").match("CardioSyntax", "1.1.2"), "nothing says that it holds another model")
	require.NotNil(t, registration(replacement, "").match("DeepCORO-SYNTAX", "6.2.0"))
	t.Setenv(retiredModelsVariable, "")
	require.NotNil(t, registration(replacement, "").match("CardioSyntax", "1.1.2"), "as before")
}

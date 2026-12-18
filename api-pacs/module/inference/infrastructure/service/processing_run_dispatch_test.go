package service

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type committedExecutionRepository struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	execution entity.InferenceIngestionProcessingJob
	err       error
	calls     int
}

func (repository *committedExecutionRepository) SelectProcessingRunExecution(context.Context, string, string, string, string) (entity.InferenceIngestionProcessingJob, error) {
	repository.calls++
	return repository.execution, repository.err
}

type guardedDispatchCommandRepository struct {
	domainRepository.InferenceCommandRepositoryInterface
	processingJobDispatchPersistTracker
	dispatchStateUpdates []repositoryTypes.UpdateCandidateDispatchState
	executionUpdates     []repositoryTypes.UpdateInferenceIngestionProcessingJob
	executionUpdateErr   error
	executionInserts     []repositoryTypes.AddInferenceIngestionProcessingJob
	executionInsertErr   error
	beforeQueuedUpdate   func()
}

func (repository *guardedDispatchCommandRepository) UpdateCandidateDispatchState(data repositoryTypes.UpdateCandidateDispatchState) error {
	repository.dispatchStateUpdates = append(repository.dispatchStateUpdates, data)
	return nil
}

func (repository *guardedDispatchCommandRepository) UpdateInferenceIngestionProcessingJob(data repositoryTypes.UpdateInferenceIngestionProcessingJob) error {
	repository.executionUpdates = append(repository.executionUpdates, data)
	return repository.executionUpdateErr
}

func (repository *guardedDispatchCommandRepository) InsertInferenceIngestionProcessingJob(data repositoryTypes.AddInferenceIngestionProcessingJob) error {
	repository.executionInserts = append(repository.executionInserts, data)
	return repository.executionInsertErr
}

func (repository *guardedDispatchCommandRepository) MarkInferenceIngestionProcessingJobQueuedIfPending(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	if repository.beforeQueuedUpdate != nil {
		repository.beforeQueuedUpdate()
	}
	if repository.executionUpdateErr != nil {
		return false, repository.executionUpdateErr
	}
	updated, err := repository.processingJobDispatchPersistTracker.MarkInferenceIngestionProcessingJobQueuedIfPending(data)
	if err != nil {
		return false, err
	}
	if updated {
		repository.executionUpdates = append(repository.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
			ModelVersion: data.ModelVersion, Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID,
		})
	}
	return updated, nil
}

func (repository *guardedDispatchCommandRepository) MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	if repository.beforeQueuedUpdate != nil {
		repository.beforeQueuedUpdate()
	}
	if repository.executionUpdateErr != nil {
		return false, repository.executionUpdateErr
	}
	updated, err := repository.processingJobDispatchPersistTracker.MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(data)
	if err != nil {
		return false, err
	}
	if updated {
		repository.executionUpdates = append(repository.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
			ModelVersion: data.ModelVersion, Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID,
		})
	}
	return updated, nil
}

func (repository *guardedDispatchCommandRepository) CorrelateInferenceIngestionProcessingStudyServiceJob(jobID, studyServiceJobID string) error {
	return repository.processingJobDispatchPersistTracker.CorrelateInferenceIngestionProcessingStudyServiceJob(jobID, studyServiceJobID)
}

func (repository *guardedDispatchCommandRepository) MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	if repository.beforeQueuedUpdate != nil {
		repository.beforeQueuedUpdate()
	}
	if repository.executionUpdateErr != nil {
		return false, repository.executionUpdateErr
	}
	updated, err := repository.processingJobDispatchPersistTracker.MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(data)
	if err != nil {
		return false, err
	}
	if updated {
		repository.executionUpdates = append(repository.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
			Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID, ModelVersion: nil,
		})
	}
	return updated, nil
}

type guardedProcessingDispatcher struct {
	buildCalls            int
	buildErr              error
	dispatchCalls         int
	dispatchCall          chan serviceTypes.DispatchStudyRequest
	response              serviceTypes.DispatchStudyResponse
	dispatchResponses     []serviceTypes.DispatchStudyResponse
	dispatchErrors        []error
	echoManualCorrelation bool
	dispatchRelease       <-chan struct{}
}

type guardedDispatchDockerSDK struct {
	dockerTypes.DockerSDKInterface
	containerInfos []dockerTypes.GetContainerInfoResult
	inspectErrors  []error
	inspectCalls   int
	startCalls     int
	startError     error
}

func (sdk *guardedDispatchDockerSDK) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	index := sdk.inspectCalls
	sdk.inspectCalls++
	if index < len(sdk.inspectErrors) && sdk.inspectErrors[index] != nil {
		return dockerTypes.GetContainerInfoResult{}, sdk.inspectErrors[index]
	}
	if len(sdk.containerInfos) == 0 {
		return dockerTypes.GetContainerInfoResult{Name: "/model-one", Lifecycle: dockerTypes.LifecycleRunning}, nil
	}
	if index >= len(sdk.containerInfos) {
		index = len(sdk.containerInfos) - 1
	}
	return sdk.containerInfos[index], nil
}

func (sdk *guardedDispatchDockerSDK) StartContainer(context.Context, string) error {
	sdk.startCalls++
	return sdk.startError
}

type guardedDispatchDockerInferenceAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	errors       []error
	defaultError error
	calls        int
	names        []string
}

func (api *guardedDispatchDockerInferenceAPI) GetModelInfo(_ context.Context, containerName string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	index := api.calls
	api.calls++
	api.names = append(api.names, containerName)
	if index < len(api.errors) {
		return dockerInferenceTypes.GetModelInfoResponse{Success: api.errors[index] == nil}, api.errors[index]
	}
	return dockerInferenceTypes.GetModelInfoResponse{Success: api.defaultError == nil}, api.defaultError
}

func configureReadyInferenceContainer(service *InferenceCommandService) {
	service.DockerSDKInterface = &guardedDispatchDockerSDK{}
	service.DockerInferenceAPIInterface = &guardedDispatchDockerInferenceAPI{}
}

func TestEnsureInferenceContainerReadyStartsStoppedContainerAndWaitsForReadiness(t *testing.T) {
	sdk := &guardedDispatchDockerSDK{containerInfos: []dockerTypes.GetContainerInfoResult{{
		Name: "/model-one", Lifecycle: dockerTypes.LifecycleStopped,
	}}}
	readinessAPI := &guardedDispatchDockerInferenceAPI{errors: []error{errors.New("starting"), nil}}
	service := &InferenceCommandService{
		DockerSDKInterface:                      sdk,
		DockerInferenceAPIInterface:             readinessAPI,
		inferenceContainerReadinessPollInterval: time.Millisecond,
	}

	err := service.ensureInferenceContainerReady(context.Background(), entity.InferenceIngestionJob{
		ContainerID: "container-1", ModelName: "model-one",
	})

	require.NoError(t, err)
	require.Equal(t, 1, sdk.inspectCalls)
	require.Equal(t, 1, sdk.startCalls)
	require.Equal(t, 2, readinessAPI.calls)
	require.Equal(t, []string{"model-one", "model-one"}, readinessAPI.names)
}

func TestEnsureInferenceContainerReadyDoesNotRestartReadyContainer(t *testing.T) {
	sdk := &guardedDispatchDockerSDK{containerInfos: []dockerTypes.GetContainerInfoResult{{
		Name: "/model-one", Lifecycle: dockerTypes.LifecycleRunning,
	}}}
	readinessAPI := &guardedDispatchDockerInferenceAPI{}
	service := &InferenceCommandService{
		DockerSDKInterface:          sdk,
		DockerInferenceAPIInterface: readinessAPI,
	}

	err := service.ensureInferenceContainerReady(context.Background(), entity.InferenceIngestionJob{
		ContainerID: "container-1", ModelName: "model-one",
	})

	require.NoError(t, err)
	require.Zero(t, sdk.startCalls)
	require.Equal(t, 1, readinessAPI.calls)
}

func TestEnsureInferenceContainerReadyToleratesConcurrentStart(t *testing.T) {
	sdk := &guardedDispatchDockerSDK{
		containerInfos: []dockerTypes.GetContainerInfoResult{
			{Name: "/model-one", Lifecycle: dockerTypes.LifecycleStopped},
			{Name: "/model-one", Lifecycle: dockerTypes.LifecycleRunning},
		},
		startError: errors.New("container already started"),
	}
	service := &InferenceCommandService{
		DockerSDKInterface:          sdk,
		DockerInferenceAPIInterface: &guardedDispatchDockerInferenceAPI{},
	}

	err := service.ensureInferenceContainerReady(context.Background(), entity.InferenceIngestionJob{
		ContainerID: "container-1", ModelName: "model-one",
	})

	require.NoError(t, err)
	require.Equal(t, 2, sdk.inspectCalls)
	require.Equal(t, 1, sdk.startCalls)
}

func TestEnsureInferenceContainerReadyReturnsReadinessTimeout(t *testing.T) {
	service := &InferenceCommandService{
		DockerSDKInterface: &guardedDispatchDockerSDK{containerInfos: []dockerTypes.GetContainerInfoResult{{
			Name: "/model-one", Lifecycle: dockerTypes.LifecycleRunning,
		}}},
		DockerInferenceAPIInterface:             &guardedDispatchDockerInferenceAPI{defaultError: errors.New("not ready")},
		inferenceContainerReadinessTimeout:      5 * time.Millisecond,
		inferenceContainerReadinessPollInterval: time.Millisecond,
	}

	err := service.ensureInferenceContainerReady(context.Background(), entity.InferenceIngestionJob{
		ContainerID: "container-1", ModelName: "model-one",
	})

	require.ErrorContains(t, err, "did not become ready")
}

func (dispatcher *guardedProcessingDispatcher) BuildDispatchStudyRequest(_ context.Context, data serviceTypes.BuildStudyServiceDispatchRequestInput) (serviceTypes.DispatchStudyRequest, error) {
	dispatcher.buildCalls++
	if dispatcher.buildErr != nil {
		return serviceTypes.DispatchStudyRequest{}, dispatcher.buildErr
	}
	return serviceTypes.DispatchStudyRequest{
		XRequestID:            trimmedPointerValue(data.RequestID),
		ProcessingRunID:       data.ProcessingRunID,
		ProcessingExecutionID: data.ProcessingExecutionID,
		DispatchIntent:        data.DispatchIntent,
		Modality:              "US",
		ModelName:             data.IngestionJob.ModelName,
		SeriesInstanceUIDs:    data.SeriesInstanceUIDs,
	}, nil
}

func (dispatcher *guardedProcessingDispatcher) DispatchStudy(_ context.Context, request serviceTypes.DispatchStudyRequest) (serviceTypes.DispatchStudyResponse, error) {
	index := dispatcher.dispatchCalls
	dispatcher.dispatchCalls++
	if dispatcher.dispatchCall != nil {
		dispatcher.dispatchCall <- request
	}
	if dispatcher.dispatchRelease != nil {
		<-dispatcher.dispatchRelease
	}
	if index < len(dispatcher.dispatchErrors) && dispatcher.dispatchErrors[index] != nil {
		return serviceTypes.DispatchStudyResponse{}, dispatcher.dispatchErrors[index]
	}
	response := dispatcher.response
	if index < len(dispatcher.dispatchResponses) {
		response = dispatcher.dispatchResponses[index]
	}
	if dispatcher.echoManualCorrelation && request.DispatchIntent == serviceTypes.DispatchStudyIntentManualReprocess {
		response.ProcessingRunID = request.ProcessingRunID
		response.ProcessingExecutionID = request.ProcessingExecutionID
	}
	return response, nil
}

func (dispatcher *guardedProcessingDispatcher) GetJobByID(context.Context, string, string) (serviceTypes.StudyServiceJob, bool, error) {
	return serviceTypes.StudyServiceJob{}, false, nil
}

func (dispatcher *guardedProcessingDispatcher) GetJobsByProcessingRun(context.Context, string, string) ([]serviceTypes.StudyServiceJob, error) {
	return nil, nil
}

func (dispatcher *guardedProcessingDispatcher) GetJobsByCandidate(context.Context, string, string) ([]serviceTypes.StudyServiceJob, error) {
	return nil, nil
}

func (dispatcher *guardedProcessingDispatcher) GetCallbackDeadLetters(context.Context, string) ([]serviceTypes.StudyServiceCallbackDeadLetter, error) {
	return nil, nil
}

func TestDispatchRejectsExecutionOutsideCommittedRunBeforeCallingStudyService(t *testing.T) {
	runRepository := &committedExecutionRepository{err: errors.New(apiError.MissingRecord)}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		"run-1",
		"request-1",
	)

	require.ErrorContains(t, err, "outside committed processing run")
	require.Equal(t, 1, runRepository.calls)
	require.Zero(t, dispatcher.buildCalls)
	require.Zero(t, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.dispatchStateUpdates, 1)
	require.NotNil(t, commandRepository.dispatchStateUpdates[0].LastDispatchError)
}

func TestDispatchSkipsExecutionThatAlreadyAdvancedBeyondPending(t *testing.T) {
	runRepository := &committedExecutionRepository{execution: entity.InferenceIngestionProcessingJob{
		ID: "execution-1", Status: entity.InferenceIngestionProcessingJobStatusQueued,
	}}
	dispatcher := &guardedProcessingDispatcher{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       &guardedDispatchCommandRepository{},
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		"run-1",
		"request-1",
	)

	require.NoError(t, err)
	require.Equal(t, 1, runRepository.calls)
	require.Zero(t, dispatcher.buildCalls)
	require.Zero(t, dispatcher.dispatchCalls)
}

func TestDispatchCallsStudyServiceForCommittedPendingExecution(t *testing.T) {
	runRepository := &committedExecutionRepository{execution: entity.InferenceIngestionProcessingJob{
		ID: "execution-1", Status: entity.InferenceIngestionProcessingJobStatusPending,
	}}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatchCall := make(chan serviceTypes.DispatchStudyRequest, 1)
	dispatcher := &guardedProcessingDispatcher{
		response:     serviceTypes.DispatchStudyResponse{JobID: "study-job-1"},
		dispatchCall: dispatchCall,
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one", ModelVersion: "1.0"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		"run-1",
		"request-1",
	)

	require.NoError(t, err)
	dispatched := <-dispatchCall
	require.Nil(t, dispatched.ProcessingExecutionID)
	require.Equal(t, 1, dispatcher.buildCalls)
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.executionUpdates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, commandRepository.executionUpdates[0].Status)
	require.Equal(t, "study-job-1", *commandRepository.executionUpdates[0].StudyServiceJobID)
}

func TestDispatchFailsCommittedExecutionWhenContainerCannotStart(t *testing.T) {
	processingRunID := "run-1"
	processingExecutionID := "execution-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: processingExecutionID, ProcessingRunID: &processingRunID,
			Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: processingExecutionID, ProcessingRunID: &processingRunID,
				Status: entity.InferenceIngestionProcessingJobStatusFailed,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{}
	sdk := &guardedDispatchDockerSDK{
		containerInfos: []dockerTypes.GetContainerInfoResult{
			{Name: "/model-one", Lifecycle: dockerTypes.LifecycleStopped},
			{Name: "/model-one", Lifecycle: dockerTypes.LifecycleStopped},
		},
		startError: errors.New("docker unavailable"),
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
		DockerSDKInterface:                        sdk,
		DockerInferenceAPIInterface:               &guardedDispatchDockerInferenceAPI{},
	}

	err := service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
		processingExecutionID,
		serviceTypes.DispatchStudyIntentManualReprocess,
	)

	require.ErrorContains(t, err, "cannot start inference container")
	require.Zero(t, dispatcher.buildCalls)
	require.Zero(t, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.executionUpdates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, commandRepository.executionUpdates[0].Status)
	require.Len(t, runRepository.updates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingRunAttentionDispatchFailed, runRepository.updates[0].AttentionReasons[0].Code)
}

func TestManualDispatchRejectsExecutionOutsideCommittedIdentity(t *testing.T) {
	processingRunID := "run-1"
	committedExecutionID := "execution-committed"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: committedExecutionID, ProcessingRunID: &processingRunID,
			Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: committedExecutionID, ProcessingRunID: &processingRunID,
				Status: entity.InferenceIngestionProcessingJobStatusFailed,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
		"execution-foreign",
		serviceTypes.DispatchStudyIntentManualReprocess,
	)

	require.ErrorIs(t, err, errManualDispatchExecutionOwnership)
	require.Zero(t, dispatcher.buildCalls)
	require.Zero(t, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.executionUpdates, 1)
	require.Equal(t, committedExecutionID, commandRepository.executionUpdates[0].ID)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, commandRepository.executionUpdates[0].Status)
	require.Len(t, runRepository.updates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingRunAttentionDispatchFailed, runRepository.updates[0].AttentionReasons[0].Code)
}

func TestValidateManualDispatchResponseCorrelationAcceptsOnlyExactExecutionOwnership(t *testing.T) {
	runID := "run-1"
	executionID := "execution-1"
	otherRunID := "run-2"
	otherExecutionID := "execution-2"
	request := serviceTypes.DispatchStudyRequest{
		DispatchIntent:        serviceTypes.DispatchStudyIntentManualReprocess,
		ProcessingRunID:       &runID,
		ProcessingExecutionID: &executionID,
	}

	tests := []struct {
		name     string
		response serviceTypes.DispatchStudyResponse
		wantErr  bool
	}{
		{
			name: "new job with exact correlation",
			response: serviceTypes.DispatchStudyResponse{
				JobID: "study-job-1", ProcessingRunID: &runID, ProcessingExecutionID: &executionID,
			},
		},
		{
			name: "same execution replay with exact correlation",
			response: serviceTypes.DispatchStudyResponse{
				JobID: "study-job-1", AlreadyPresent: true,
				ProcessingRunID: &runID, ProcessingExecutionID: &executionID,
			},
		},
		{name: "missing correlation", response: serviceTypes.DispatchStudyResponse{JobID: "study-job-1"}, wantErr: true},
		{
			name: "different run",
			response: serviceTypes.DispatchStudyResponse{
				JobID: "study-job-1", ProcessingRunID: &otherRunID, ProcessingExecutionID: &executionID,
			},
			wantErr: true,
		},
		{
			name: "different execution",
			response: serviceTypes.DispatchStudyResponse{
				JobID: "study-job-1", ProcessingRunID: &runID, ProcessingExecutionID: &otherExecutionID,
			},
			wantErr: true,
		},
		{
			name: "missing job ID",
			response: serviceTypes.DispatchStudyResponse{
				ProcessingRunID: &runID, ProcessingExecutionID: &executionID,
			},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateManualDispatchResponseCorrelation(request, test.response)
			if test.wantErr {
				require.ErrorIs(t, err, errManualDispatchCorrelation)
				return
			}
			require.NoError(t, err)
		})
	}

	require.NoError(t, validateManualDispatchResponseCorrelation(
		serviceTypes.DispatchStudyRequest{}, serviceTypes.DispatchStudyResponse{},
	))
}

func TestManualDispatchAcceptsSameExecutionReplay(t *testing.T) {
	originalRetrySchedule := studyServiceDispatchRetrySchedule
	studyServiceDispatchRetrySchedule = []time.Duration{0, 0}
	t.Cleanup(func() { studyServiceDispatchRetrySchedule = originalRetrySchedule })

	processingRunID := "run-1"
	processingExecutionID := "execution-1"
	modelVersion := "1.0.0"
	// Lost first response: local execution has no study_service_job_id yet.
	runRepository := &committedExecutionRepository{execution: entity.InferenceIngestionProcessingJob{
		ID: processingExecutionID, ProcessingRunID: &processingRunID,
		Status: entity.InferenceIngestionProcessingJobStatusPending, ModelVersion: &modelVersion,
	}}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatchCalls := make(chan serviceTypes.DispatchStudyRequest, 2)
	dispatcher := &guardedProcessingDispatcher{
		dispatchCall: dispatchCalls,
		dispatchErrors: []error{
			&DispatchStudyHTTPError{StatusCode: http.StatusServiceUnavailable}, nil,
		},
		dispatchResponses: []serviceTypes.DispatchStudyResponse{{}, {
			JobID: "study-job-1", AlreadyPresent: true,
			ProcessingRunID: &processingRunID, ProcessingExecutionID: &processingExecutionID,
		}},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one", ModelVersion: modelVersion},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
		processingExecutionID,
		serviceTypes.DispatchStudyIntentManualReprocess,
	)

	require.NoError(t, err)
	require.Equal(t, 2, dispatcher.dispatchCalls)
	firstRequest := <-dispatchCalls
	secondRequest := <-dispatchCalls
	require.Equal(t, firstRequest.XRequestID, secondRequest.XRequestID)
	require.Equal(t, processingRunID, trimmedPointerValue(firstRequest.ProcessingRunID))
	require.Equal(t, processingRunID, trimmedPointerValue(secondRequest.ProcessingRunID))
	require.Equal(t, processingExecutionID, trimmedPointerValue(firstRequest.ProcessingExecutionID))
	require.Equal(t, processingExecutionID, trimmedPointerValue(secondRequest.ProcessingExecutionID))
	require.Len(t, commandRepository.executionUpdates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, commandRepository.executionUpdates[0].Status)
	require.Equal(t, "study-job-1", *commandRepository.executionUpdates[0].StudyServiceJobID)
	require.Nil(t, commandRepository.executionUpdates[0].ModelVersion,
		"planned version is not trusted original evidence on AlreadyPresent replay")
}

func TestManualDispatchRejectsForeignCorrelationWithoutPersistingJob(t *testing.T) {
	processingRunID := "run-1"
	processingExecutionID := "execution-1"
	foreignRunID := "run-previous"
	foreignExecutionID := "execution-previous"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: processingExecutionID, ProcessingRunID: &processingRunID,
			Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: processingExecutionID, ProcessingRunID: &processingRunID,
				Status: entity.InferenceIngestionProcessingJobStatusFailed,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{response: serviceTypes.DispatchStudyResponse{
		JobID: "foreign-study-job", AlreadyPresent: true,
		ProcessingRunID: &foreignRunID, ProcessingExecutionID: &foreignExecutionID,
	}}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
		processingExecutionID,
		serviceTypes.DispatchStudyIntentManualReprocess,
	)

	require.ErrorIs(t, err, errManualDispatchCorrelation)
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.dispatchStateUpdates, 1)
	require.NotNil(t, commandRepository.dispatchStateUpdates[0].LastDispatchError)
	require.Len(t, runRepository.failPendingCalls, 1)
	require.Equal(t, processingExecutionID, runRepository.failPendingCalls[0].ID)
	require.Len(t, runRepository.updates, 1)
	require.True(t, runRepository.updates[0].AttentionRequired)
	require.Equal(t, entity.InferenceIngestionProcessingRunAttentionDispatchFailed, runRepository.updates[0].AttentionReasons[0].Code)
}

func TestAcceptedDispatchReturnsErrorWhenJobCorrelationCannotBePersisted(t *testing.T) {
	processingRunID := "run-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusPending,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{executionUpdateErr: errors.New("database unavailable")}
	dispatcher := &guardedProcessingDispatcher{response: serviceTypes.DispatchStudyResponse{JobID: "study-job-1"}}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
	)

	require.ErrorContains(t, err, "accepted job but Go could not persist dispatch state")
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.dispatchStateUpdates, 1)
	require.NotNil(t, commandRepository.dispatchStateUpdates[0].LastDispatchError)
	require.Len(t, runRepository.updates, 1)
	require.True(t, runRepository.updates[0].AttentionRequired)
	require.Equal(t, entity.InferenceIngestionProcessingRunAttentionDispatchFailed, runRepository.updates[0].AttentionReasons[0].Code)
}

func TestDispatchRetriesTransientResponseAndPersistsAcceptedJob(t *testing.T) {
	originalRetrySchedule := studyServiceDispatchRetrySchedule
	studyServiceDispatchRetrySchedule = []time.Duration{0, 0}
	t.Cleanup(func() { studyServiceDispatchRetrySchedule = originalRetrySchedule })

	runRepository := &committedExecutionRepository{execution: entity.InferenceIngestionProcessingJob{
		ID: "execution-1", Status: entity.InferenceIngestionProcessingJobStatusPending,
	}}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{
		dispatchResponses: []serviceTypes.DispatchStudyResponse{{}, {JobID: "study-job-1"}},
		dispatchErrors: []error{
			&DispatchStudyHTTPError{StatusCode: http.StatusServiceUnavailable},
			nil,
		},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		"run-1",
		"request-1",
	)

	require.NoError(t, err)
	require.Equal(t, 2, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.executionUpdates, 1)
	require.Equal(t, "study-job-1", *commandRepository.executionUpdates[0].StudyServiceJobID)
}

func TestFinalDispatchFailurePreservesExecutionAdvancedByCallback(t *testing.T) {
	originalRetrySchedule := studyServiceDispatchRetrySchedule
	studyServiceDispatchRetrySchedule = []time.Duration{0, 0}
	t.Cleanup(func() { studyServiceDispatchRetrySchedule = originalRetrySchedule })

	processingRunID := "run-1"
	processingExecutionID := "execution-1"
	downstreamJobID := "study-job-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: processingExecutionID, ProcessingRunID: &processingRunID,
			Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: processingExecutionID, ProcessingRunID: &processingRunID,
				Status: entity.InferenceIngestionProcessingJobStatusPending,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatchCalls := make(chan serviceTypes.DispatchStudyRequest, 2)
	dispatchRelease := make(chan struct{})
	dispatcher := &guardedProcessingDispatcher{
		dispatchCall:    dispatchCalls,
		dispatchRelease: dispatchRelease,
		dispatchErrors: []error{
			errors.New("accepted response lost"),
			errors.New("study-service unavailable"),
		},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)
	errCh := make(chan error, 1)

	go func() {
		errCh <- service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
			context.Background(),
			entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
			entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
			processingRunID,
			"request-1",
			processingExecutionID,
			serviceTypes.DispatchStudyIntentManualReprocess,
		)
	}()

	<-dispatchCalls
	runRepository.selectedExecution.Status = entity.InferenceIngestionProcessingJobStatusQueued
	runRepository.selectedExecution.StudyServiceJobID = &downstreamJobID
	runRepository.executions[0].Status = entity.InferenceIngestionProcessingJobStatusQueued
	runRepository.executions[0].StudyServiceJobID = &downstreamJobID
	dispatchRelease <- struct{}{}
	<-dispatchCalls
	dispatchRelease <- struct{}{}

	err := <-errCh
	require.ErrorContains(t, err, "study-service unavailable")
	require.Equal(t, 2, dispatcher.dispatchCalls)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, runRepository.selectedExecution.Status)
	require.Equal(t, downstreamJobID, trimmedPointerValue(runRepository.selectedExecution.StudyServiceJobID))
	require.Empty(t, commandRepository.executionUpdates)
	require.Empty(t, runRepository.failPendingCalls)
	require.Empty(t, runRepository.updates)
}

func TestFinalDispatchFailureIsAtomicWithConcurrentCallbackTransition(t *testing.T) {
	processingRunID := "run-1"
	processingExecutionID := "execution-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: processingExecutionID, ProcessingRunID: &processingRunID,
			Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{},
		failPendingBeforeApply: func(repository *processingRunCallbackRunRepository) {
			repository.selectedExecution.Status = entity.InferenceIngestionProcessingJobStatusRunning
		},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       &guardedDispatchCommandRepository{},
		InferenceProcessingRunRepositoryInterface: runRepository,
	}

	service.recordFailedProcessingDispatch(
		context.Background(),
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		entity.InferenceIngestionJob{ModelName: "model-one"},
		serviceTypes.DispatchStudyRequest{ProcessingRunID: &processingRunID},
		errors.New("study-service response was lost"),
	)

	require.Len(t, runRepository.failPendingCalls, 1)
	require.Equal(t, processingExecutionID, runRepository.failPendingCalls[0].ID)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusRunning, runRepository.selectedExecution.Status)
	require.Empty(t, runRepository.updates)
}

func TestDispatchDoesNotRetryPermanentResponse(t *testing.T) {
	processingRunID := "run-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
			executions: []entity.InferenceIngestionProcessingJob{{
				ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusFailed,
			}},
		},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{dispatchErrors: []error{
		&DispatchStudyHTTPError{StatusCode: http.StatusBadRequest, Body: "invalid model"},
	}}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
	)

	require.Error(t, err)
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Len(t, runRepository.failPendingCalls, 1)
	require.Equal(t, "execution-1", runRepository.failPendingCalls[0].ID)
	require.Len(t, runRepository.updates, 1)
	require.True(t, runRepository.updates[0].AttentionRequired)
}

func TestLegacyDispatchWithoutProcessingRunIDRemainsSupported(t *testing.T) {
	runRepository := &committedExecutionRepository{}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{response: serviceTypes.DispatchStudyResponse{JobID: "legacy-study-job-1"}}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "legacy-model", ModelVersion: "1.0"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		"",
		"request-1",
	)

	require.NoError(t, err)
	require.Zero(t, runRepository.calls)
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Len(t, commandRepository.executionInserts, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, commandRepository.executionInserts[0].Status)
	require.Equal(t, "legacy-study-job-1", *commandRepository.executionInserts[0].StudyServiceJobID)
}

func TestRunlessDispatchIsRejectedAfterCompatibilityCutoff(t *testing.T) {
	dispatcher := &guardedProcessingDispatcher{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: &guardedDispatchCommandRepository{},
		ProcessingDispatcherInterface:       dispatcher,
		RequireProcessingRunID:              true,
	}

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		"",
		"request-1",
	)

	require.EqualError(t, err, apiError.InvalidPayload)
	require.Zero(t, dispatcher.buildCalls)
	require.Zero(t, dispatcher.dispatchCalls)
}

// Live case (2026-11-26 08:51): a study whose only stored series was a
// secondary capture made study-service answer 400 "No series for modality
// angiogram in this study" to all seven models, and the run ended FAILED with
// DISPATCH_FAILED attention. Nothing failed: there was nothing to analyze.
func TestDispatchSkipsExecutionWhenStudyHasNoSeriesOfTheModality(t *testing.T) {
	processingRunID := "run-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		transitionResult:                   &repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{Outcome: "applied", Changed: true},
		processingRunAggregationRepository: &processingRunAggregationRepository{},
	}
	commandRepository := &guardedDispatchCommandRepository{}
	dispatcher := &guardedProcessingDispatcher{dispatchErrors: []error{
		&DispatchStudyHTTPError{StatusCode: http.StatusBadRequest, Body: `{"detail":"No series for modality angiogram in this study"}`},
	}}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       commandRepository,
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
	)

	require.NoError(t, err)
	require.Equal(t, 1, dispatcher.dispatchCalls, "nothing to retry")
	require.Empty(t, runRepository.failPendingCalls, "the execution is not failed")
	require.Len(t, runRepository.transitions, 1)
	transition := runRepository.transitions[0]
	require.Equal(t, "execution-1", transition.ExecutionID)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusSkipped, transition.Status)
	require.Equal(t, entity.InferenceIngestionProcessingJobSkipReasonNoUsableDICOM, transition.SkipReason.Code)
	require.NotEmpty(t, *transition.SkipReason.Message)
	require.True(t, transition.OnlyIfCancellableBeforeCompute)
	require.NotNil(t, transition.CompletedAt)
	require.Empty(t, runRepository.updates, "no attention is raised for a study with nothing to analyze")
}

func TestOtherBadRequestsStillFailTheDispatch(t *testing.T) {
	require.True(t, isNoSeriesForModalityDispatchError(DispatchStudyHTTPError{
		StatusCode: http.StatusBadRequest, Body: `{"detail":"No series for modality echocardiogram in this study"}`,
	}))
	for _, other := range []DispatchStudyHTTPError{
		{StatusCode: http.StatusBadRequest, Body: "invalid model"},
		{StatusCode: http.StatusBadGateway, Body: "No series for modality angiogram in this study"},
		{StatusCode: http.StatusNotFound, Body: "Study not found in PACS"},
	} {
		require.False(t, isNoSeriesForModalityDispatchError(other), other.Body)
	}
	require.Contains(t, noSeriesForModalitySkipMessage("angiogram"), "angiogram")
	require.NotEmpty(t, noSeriesForModalitySkipMessage(" "))
}

// A user who requested a run on a study with nothing to analyze gets the
// allowance back, as when the dispatch failed: no inference was accepted.
func TestSkippedDispatchRefundsQuotaOnlyWhenNothingWasDispatched(t *testing.T) {
	userID := "user-a"
	jobID := "study-job-1"
	tests := []struct {
		name       string
		executions []entity.InferenceIngestionProcessingJob
		refunded   int
	}{
		{
			name: "every execution skipped before dispatch",
			executions: []entity.InferenceIngestionProcessingJob{
				{ID: "execution-1", Status: entity.InferenceIngestionProcessingJobStatusSkipped},
			},
			refunded: 1,
		},
		{
			name: "another execution reached study-service",
			executions: []entity.InferenceIngestionProcessingJob{
				{ID: "execution-1", Status: entity.InferenceIngestionProcessingJobStatusSkipped},
				{ID: "execution-2", Status: entity.InferenceIngestionProcessingJobStatusSkipped, StudyServiceJobID: &jobID},
			},
		},
		{
			name: "another execution failed",
			executions: []entity.InferenceIngestionProcessingJob{
				{ID: "execution-1", Status: entity.InferenceIngestionProcessingJobStatusSkipped},
				{ID: "execution-2", Status: entity.InferenceIngestionProcessingJobStatusFailed},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			processingRunID := "run-1"
			runRepository := &processingRunCallbackRunRepository{
				selectedExecution: entity.InferenceIngestionProcessingJob{
					ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusPending,
				},
				transitionResult: &repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
					Outcome: "applied", Changed: true,
					Run: entity.InferenceIngestionProcessingRun{
						ID: processingRunID, TenantID: "tenant-a", RequestedByUserID: &userID,
						Phase: entity.InferenceIngestionProcessingRunPhaseTerminal,
					},
				},
				processingRunAggregationRepository: &processingRunAggregationRepository{executions: test.executions},
			}
			quotaManager := &recordingInferenceQuotaManager{}
			service := &InferenceCommandService{
				InferenceCommandRepositoryInterface:       &guardedDispatchCommandRepository{},
				InferenceProcessingRunRepositoryInterface: runRepository,
				InferenceQuotaManagerInterface:            quotaManager,
			}

			skipped := service.recordSkippedProcessingDispatch(
				context.Background(),
				entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
				entity.InferenceIngestionJob{ModelName: "model-one"},
				serviceTypes.DispatchStudyRequest{ProcessingRunID: &processingRunID, Modality: "angiogram"},
				noSeriesForModalitySkipMessage("angiogram"),
			)

			require.True(t, skipped)
			require.Len(t, quotaManager.refunded, test.refunded)
			if test.refunded > 0 {
				require.Equal(t, processingRunID, quotaManager.refunded[0].ReservationID)
				require.Equal(t, userID, quotaManager.refunded[0].UserID)
			}
			// The usual finalization still releases the reservation; after a
			// refund the quota manager finds nothing left to release.
			require.Len(t, quotaManager.released, 1)
		})
	}

	// An automatic run has no requester and no reservation.
	quotaManager := &recordingInferenceQuotaManager{}
	service := &InferenceCommandService{InferenceQuotaManagerInterface: quotaManager}
	service.refundQuotaWhenNothingWasDispatched(context.Background(), entity.InferenceIngestionProcessingRun{
		ID: "run-auto", TenantID: "tenant-a", Phase: entity.InferenceIngestionProcessingRunPhaseTerminal,
	})
	require.Empty(t, quotaManager.refunded)
}

// Live case (2026-11-26 10:05): study-service was restarted for 33 s and the
// two studies retrieved in that window had every model fail at dispatch.
func TestDispatchRetryScheduleOutlastsAStudyServiceRestart(t *testing.T) {
	require.Zero(t, studyServiceDispatchRetrySchedule[0], "the first attempt is immediate")
	var total time.Duration
	for index, wait := range studyServiceDispatchRetrySchedule {
		if index > 0 {
			require.Greater(t, wait, studyServiceDispatchRetrySchedule[index-1], "waits grow")
		}
		total += wait
	}
	require.GreaterOrEqual(t, total, 45*time.Second)
	require.LessOrEqual(t, total, 2*time.Minute, "a study-service that is really down still fails the run in reasonable time")
}

func TestDispatchSucceedsOnceStudyServiceIsBackAfterNetworkErrors(t *testing.T) {
	originalRetrySchedule := studyServiceDispatchRetrySchedule
	studyServiceDispatchRetrySchedule = []time.Duration{0, 0, 0, 0, 0}
	t.Cleanup(func() { studyServiceDispatchRetrySchedule = originalRetrySchedule })
	processingRunID := "run-1"
	runRepository := &processingRunCallbackRunRepository{
		selectedExecution: entity.InferenceIngestionProcessingJob{
			ID: "execution-1", ProcessingRunID: &processingRunID, Status: entity.InferenceIngestionProcessingJobStatusPending,
		},
		processingRunAggregationRepository: &processingRunAggregationRepository{
			runs: []entity.InferenceIngestionProcessingRun{{ID: processingRunID, TenantID: "tenant-a", Version: 1}},
		},
	}
	refused := errors.New(`Post "http://study-service:8600/ingest/study": dial tcp: connect: connection refused`)
	dispatcher := &guardedProcessingDispatcher{
		dispatchErrors: []error{refused, refused, refused, refused, nil},
		response:       serviceTypes.DispatchStudyResponse{JobID: "study-job-1"},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface:       &guardedDispatchCommandRepository{},
		InferenceProcessingRunRepositoryInterface: runRepository,
		ProcessingDispatcherInterface:             dispatcher,
	}
	configureReadyInferenceContainer(service)

	err := service.dispatchRetrievedCandidateToStudyService(
		context.Background(),
		entity.InferenceIngestionJob{ID: "ingestion-1", ContainerID: "container-1", ModelName: "model-one"},
		entity.InferenceIngestionCandidate{ID: "candidate-1", TenantID: "tenant-a"},
		processingRunID,
		"request-1",
	)

	require.NoError(t, err)
	require.Equal(t, 5, dispatcher.dispatchCalls)
	require.Empty(t, runRepository.failPendingCalls, "the execution is not failed while study-service restarts")
}

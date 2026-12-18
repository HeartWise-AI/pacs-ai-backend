package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestAlreadyPresentPreservesModelVersionForCallbackAndReconcile(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	v1 := "1.0.0"
	v2 := "2.0.0"
	f.job.ModelVersion = v2
	f.runRepo.execution.ModelVersion = &v1
	f.request.Deployment.ModelVersion = v2

	ssJob := f.response.JobID
	f.runRepo.execution.StudyServiceJobID = &ssJob
	require.NoError(t, f.service.bindQueuedJobActivation(
		"exec-1", "tenant-a", ssJob, &entity.ActiveDeployment{
			TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-dispatch", ActivationSeq: 1,
			ImageDigest: "sha256:v1", ModelVersion: v1,
		},
	))
	f.sealUnknownTerminal(f.runRepo.execution)

	dispatcher := &legacyRetryDispatcher{
		guardedProcessingDispatcher: &guardedProcessingDispatcher{},
		deployment: &entity.ActiveDeployment{
			TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-b", ActivationSeq: 2,
			ImageDigest: "sha256:v2", ModelVersion: v2,
		},
		responses: []serviceTypes.DispatchStudyResponse{{JobID: ssJob, AlreadyPresent: true}},
	}
	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v2", ModelVersion: v2,
	})
	f.service.ProcessingDispatcherInterface = dispatcher
	configureReadyInferenceContainer(f.service)
	f.job.ContainerID = "container-1"
	f.job.DICOMModality = "XA"

	err := f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-version",
	)
	require.ErrorIs(t, err, errAlreadyPresentModelVersionConflict)
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion),
		"AlreadyPresent must not rewrite execution model_version from the new dispatch")

	callback := f.processingCallback("completed", ssJob)
	callback.ModelVersion = v1
	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, f.runRepo.execution.Status)
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion))

	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusQueued
	f.runRepo.execution.ModelVersion = &v1
	reconcile, err := f.service.handleReconciledStudyServiceJob(
		context.Background(),
		f.runRepo.run,
		f.runRepo.execution,
		serviceTypes.StudyServiceJob{
			JobID:            ssJob,
			StudyInstanceUID: f.candidate.StudyInstanceUID,
			TenantID:         &f.candidate.TenantID,
			CandidateID:      &f.candidate.ID,
			ProcessingRunID:  f.request.ProcessingRunID,
			ModelName:        f.job.ModelName,
			ModelVersion:     &v1,
			Modality:         f.request.Modality,
			Status:           "running",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "applied", reconcile.Outcome)
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion))
	require.Zero(t, f.docker.Calls())
}

func TestAlreadyPresentMatchingModelVersionPreservesWithoutConflict(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	v1 := "1.0.0"
	f.job.ModelVersion = v1
	f.runRepo.execution.ModelVersion = &v1
	ssJob := f.response.JobID
	f.runRepo.execution.StudyServiceJobID = &ssJob

	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: ssJob, AlreadyPresent: true},
	))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion))
	require.Empty(t, f.store.jobBindings, "AlreadyPresent must still skip lineage minting")
}

func TestStaleLegacyCallbackSequencedAndUnsequencedRejected(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
	legacySS := "ss-legacy"
	f.request.ProcessingRunID = nil
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: &legacySS, ModelVersion: stringPointer("1.0.0"),
	}
	f.store.terminalClinicalEvents = 1
	terminalsBefore := f.store.terminalClinicalEvents

	for _, tc := range []struct {
		name     string
		eventID  string
		sequence *int64
	}{
		{name: "higher_sequence", eventID: "evt-stale-seq", sequence: int64Ptr(99)},
		{name: "unsequenced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			callback := f.processingCallback("failed", "ss-legacy-stale")
			callback.ProcessingRunID = ""
			callback.EventID = tc.eventID
			callback.Sequence = tc.sequence
			result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
			require.NoError(t, err)
			require.Equal(t, "ignored", result.Outcome)
			require.Equal(t, legacySS, trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.job.Status)
			require.Equal(t, terminalsBefore, f.store.terminalClinicalEvents)
			require.Empty(t, f.cmdRepo.executionUpdates)
		})
	}
}

func TestMatchingLegacyCallbackStillApplies(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	legacySS := "ss-legacy"
	f.request.ProcessingRunID = nil
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: &legacySS, ModelVersion: stringPointer("1.0.0"),
	}

	callback := f.processingCallback("running", legacySS)
	callback.ProcessingRunID = ""
	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusRunning, f.queryRepo.job.Status)
	require.Equal(t, legacySS, trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
}

func TestStaleLegacyCallbackConcurrentUpdateRejected(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	legacySS := "ss-legacy"
	f.request.ProcessingRunID = nil
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: &legacySS, ModelVersion: stringPointer("1.0.0"),
	}

	var wg sync.WaitGroup
	outcomes := make(chan string, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(stale bool) {
			defer wg.Done()
			ss := legacySS
			if stale {
				ss = "ss-legacy-stale"
			}
			callback := f.processingCallback("running", ss)
			callback.ProcessingRunID = ""
			result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
			require.NoError(t, err)
			outcomes <- result.Outcome
		}(i == 0)
	}
	wg.Wait()
	close(outcomes)

	got := map[string]int{}
	for outcome := range outcomes {
		got[outcome]++
	}
	require.Equal(t, 1, got["applied"])
	require.Equal(t, 1, got["ignored"])
	require.Equal(t, legacySS, trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusRunning, f.queryRepo.job.Status)
}

func TestLegacyFailedOrphanedDispatchRaceSurfacesError(t *testing.T) {
	f := legacyFailedDispatchFixture(t, "ss-a")
	err := f.service.persistAcceptedDispatchState(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-orphan"},
	)
	require.ErrorIs(t, err, errLegacyFailedOrphanedDispatch)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, "ss-a", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Empty(t, f.cmdRepo.executionUpdates)
}

type trackingDispatchCommandRepository struct {
	*raceDispatchCommandRepository
	lastDispatchError *string
}

func (r *trackingDispatchCommandRepository) UpdateCandidateDispatchState(data repositoryTypes.UpdateCandidateDispatchState) error {
	r.lastDispatchError = data.LastDispatchError
	return nil
}

func TestLegacyFailedOrphanedDispatchThroughEntryPointPersistsCandidateError(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	ssA := "ss-a"
	pending := entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusPending,
	}
	failed := entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusFailed,
		StudyServiceJobID: &ssA,
	}
	query := &sequencedLegacyQueryRepository{
		raceDispatchQueryRepository: f.queryRepo,
		pending:                     pending,
		failed:                      failed,
	}
	f.queryRepo.missing = false
	f.queryRepo.job = pending
	f.cmdRepo.insertErr = errors.New(apiError.DuplicateRecord)
	f.cmdRepo.query = f.queryRepo
	tracking := &trackingDispatchCommandRepository{raceDispatchCommandRepository: f.cmdRepo}
	f.service.InferenceQueryRepositoryInterface = query
	f.service.InferenceCommandRepositoryInterface = tracking

	dispatcher := &legacyRetryDispatcher{
		guardedProcessingDispatcher: &guardedProcessingDispatcher{},
		deployment:                  f.request.Deployment,
		responses:                   []serviceTypes.DispatchStudyResponse{{JobID: "ss-orphan"}},
	}
	f.service.ProcessingDispatcherInterface = dispatcher
	configureReadyInferenceContainer(f.service)
	f.job.ContainerID = "container-1"
	f.job.DICOMModality = "XA"

	err := f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "", "request-orphan-race",
	)
	require.Error(t, err)
	require.ErrorIs(t, err, errLegacyFailedOrphanedDispatch)
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, ssA, trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.NotNil(t, tracking.lastDispatchError)
	require.Contains(t, *tracking.lastDispatchError, "FAILED")
	require.Zero(t, f.docker.Calls())
}

type sequencedLegacyQueryRepository struct {
	*raceDispatchQueryRepository
	mu      sync.Mutex
	calls   int
	pending entity.InferenceIngestionProcessingJob
	failed  entity.InferenceIngestionProcessingJob
}

func (r *sequencedLegacyQueryRepository) SelectLegacyInferenceIngestionProcessingJobByCandidateModel(string, string) (entity.InferenceIngestionProcessingJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls == 1 {
		return r.pending, nil
	}
	r.raceDispatchQueryRepository.job = r.failed
	return r.failed, nil
}

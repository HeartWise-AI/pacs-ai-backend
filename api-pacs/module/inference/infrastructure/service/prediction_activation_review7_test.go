package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestAlreadyPresentUncorrelatedPendingClearsPlannedVersionForOriginalCallback(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	v1 := "1.0.0"
	v2 := "2.0.0"
	f.job.ModelVersion = v2
	f.runRepo.execution.ModelVersion = &v2
	f.runRepo.execution.StudyServiceJobID = nil
	f.request.Deployment.ModelVersion = v2

	ssJob := "ss-original-v1"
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

	require.NoError(t, f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-uncorrelated",
	))
	require.Nil(t, f.runRepo.execution.ModelVersion,
		"planned V2 must be cleared so a real V1 callback is not rejected")
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID),
		"AlreadyPresent must durably correlate the reused job for reconciliation")
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Empty(t, f.store.jobBindings)

	callback := f.processingCallback("completed", ssJob)
	callback.ModelVersion = v1
	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, f.runRepo.execution.Status)
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion))
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))

	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusQueued
	f.runRepo.execution.ModelVersion = nil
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

func TestAlreadyPresentMatchingPlannedVersionWithoutCorrelationClearsAndCorrelates(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	v2 := "2.0.0"
	f.job.ModelVersion = v2
	f.runRepo.execution.ModelVersion = &v2
	f.runRepo.execution.StudyServiceJobID = nil

	ssJob := f.response.JobID
	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: ssJob, AlreadyPresent: true},
	))
	require.Nil(t, f.runRepo.execution.ModelVersion)
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Empty(t, f.store.jobBindings)
}

func TestAlreadyPresentVerifiedCorrelatedOriginalVersionPreserved(t *testing.T) {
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
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Empty(t, f.store.jobBindings)
}

func TestAlreadyPresentLegacyInsertWithoutHistoryFailsClosed(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	f.queryRepo.missing = true
	f.job.ModelVersion = "2.0.0"

	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-reused", AlreadyPresent: true},
	)
	require.ErrorIs(t, err, errAlreadyPresentModelVersionUnknown)
	require.Empty(t, f.cmdRepo.executionInserts, "must not insert planned ModelVersion as trusted evidence")
	require.Empty(t, f.store.jobBindings)
}

func TestLegacyFailedEmptyStudyServiceJobIDOrphanedDispatchThroughEntryPoint(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	pending := entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusPending,
	}
	failed := entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusFailed,
		StudyServiceJobID: nil,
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
		context.Background(), f.job, f.candidate, "", "request-orphan-empty-ss",
	)
	require.Error(t, err)
	require.ErrorIs(t, err, errLegacyFailedOrphanedDispatch)
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Empty(t, trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Empty(t, f.store.jobBindings, "must not fabricate activation bindings for the orphan")
	require.Empty(t, f.cmdRepo.executionUpdates)
	require.NotNil(t, tracking.lastDispatchError)
	require.Contains(t, *tracking.lastDispatchError, "FAILED")
	require.Zero(t, f.docker.Calls())
}

func TestAlreadyPresentLegacyUncorrelatedPendingClearsPlannedVersion(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	v2 := "2.0.0"
	f.job.ModelVersion = v2
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusPending,
		ModelVersion: &v2, StudyServiceJobID: nil,
	}
	f.cmdRepo.query = f.queryRepo

	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-reused", AlreadyPresent: true},
	))
	require.Nil(t, f.queryRepo.job.ModelVersion)
	require.Equal(t, "ss-reused", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.job.Status)
	require.Empty(t, f.cmdRepo.executionInserts)
	require.Empty(t, f.store.jobBindings)
}

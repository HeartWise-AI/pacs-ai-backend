package service

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestAlreadyPresentDurableCorrelationRecoversViaReconciliationWorker(t *testing.T) {
	t.Setenv(reconciliationPendingStaleMinutesEnv, "1")
	t.Setenv(reconciliationQueuedStaleMinutesEnv, "1")
	t.Setenv(reconciliationRunningStaleMinutesEnv, "65")
	t.Setenv(reconciliationModelRunningStaleMinutesEnv, "")

	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	v1 := "1.0.0"
	v2 := "2.0.0"
	ssJob := "ss-earlier-run-v1"
	f.job.ModelVersion = v2
	f.runRepo.execution.ModelVersion = &v2
	f.runRepo.execution.StudyServiceJobID = nil
	f.runRepo.execution.UpdatedAt = time.Now().Add(-2 * time.Minute)
	f.runRepo.run.Phase = entity.InferenceIngestionProcessingRunPhaseQueued
	f.runRepo.run.RunTrigger = entity.InferenceIngestionProcessingRunTriggerAuto
	f.request.Deployment.ModelVersion = v2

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
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-reconcile",
	))
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Nil(t, f.runRepo.execution.ModelVersion)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Empty(t, f.store.jobBindings)

	completedAt := time.Now().Add(-time.Minute)
	reconcileDispatcher := &reconciliationWorkerDispatcher{
		jobsByID: map[string]serviceTypes.StudyServiceJob{
			ssJob: {
				JobID: ssJob, StudyInstanceUID: f.candidate.StudyInstanceUID, TenantID: &f.candidate.TenantID,
				CandidateID: stringPointer("candidate-earlier"), ProcessingRunID: stringPointer("run-earlier"),
				ModelName: f.job.ModelName, ModelVersion: &v1, Modality: "XA",
				Status: "completed", CompletedAt: &completedAt,
			},
		},
	}
	recreated := &InferenceCommandService{
		ActivationLineage:                         f.store,
		InferenceProcessingRunRepositoryInterface: f.runRepo,
		InferenceCommandRepositoryInterface:       f.cmdRepo,
		InferenceQueryRepositoryInterface:         f.queryRepo,
		ProcessingDispatcherInterface:             reconcileDispatcher,
		DockerSDKInterface:                        f.docker,
	}

	require.NoError(t, recreated.ExecuteInferenceIngestionReconciliationWorker(context.Background()))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, f.runRepo.execution.Status)
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion))
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Equal(t, []string{f.candidate.TenantID + ":" + ssJob}, reconcileDispatcher.jobIDCalls)
	require.Empty(t, reconcileDispatcher.calls, "must not fall back to candidate job listing after exact GetJobByID")
	require.Equal(t, 1, dispatcher.dispatchCalls, "reconciliation must not redispatch")
	require.Empty(t, f.store.jobBindings)

	view, err := recreated.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", f.runRepo.execution.ID)
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.Zero(t, f.docker.Calls())
}

func TestAlreadyPresentMismatchedJobIDDoesNotOverwriteCorrelation(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	bound := "ss-bound"
	v1 := "1.0.0"
	f.runRepo.execution.StudyServiceJobID = &bound
	f.runRepo.execution.ModelVersion = &v1
	f.job.ModelVersion = "2.0.0"

	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-other", AlreadyPresent: true},
	)
	require.ErrorIs(t, err, errAlreadyPresentModelVersionUnknown)
	require.Equal(t, bound, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusPending, f.runRepo.execution.Status)
	require.Empty(t, f.store.jobBindings)
}

func TestAlreadyPresentConcurrentCallbackEvidencePreserved(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	v1 := "1.0.0"
	v2 := "2.0.0"
	ssJob := "ss-concurrent"
	f.job.ModelVersion = v2
	f.runRepo.execution.ModelVersion = &v2
	f.runRepo.execution.StudyServiceJobID = nil

	var once sync.Once
	f.service.dispatchPersistGate = func() {
		once.Do(func() {
			f.runRepo.mu.Lock()
			defer f.runRepo.mu.Unlock()
			f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusRunning
			ss := ssJob
			f.runRepo.execution.StudyServiceJobID = &ss
			f.runRepo.execution.ModelVersion = &v1
		})
	}

	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: ssJob, AlreadyPresent: true},
	))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusRunning, f.runRepo.execution.Status)
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Equal(t, v1, trimmedPointerValue(f.runRepo.execution.ModelVersion),
		"concurrent callback evidence must not be cleared or overwritten")
	require.Empty(t, f.store.jobBindings)
}

func TestAlreadyPresentCorrelatedEmptyVersionStaysUnknown(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	ssJob := f.response.JobID
	f.job.ModelVersion = "2.0.0"
	f.request.Deployment.ModelVersion = "2.0.0"
	f.runRepo.execution.StudyServiceJobID = &ssJob
	f.runRepo.execution.ModelVersion = nil

	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: ssJob, AlreadyPresent: true},
	))
	require.Nil(t, f.runRepo.execution.ModelVersion,
		"missing original model version must stay unknown without inheriting deployed version")
	require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Empty(t, f.store.jobBindings)
}

func TestAlreadyPresentRejectsTenantStudyModelMismatchOnReconcile(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	ssJob := "ss-mismatch"
	f.runRepo.execution.StudyServiceJobID = &ssJob
	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusQueued
	f.runRepo.execution.UpdatedAt = time.Now().Add(-2 * time.Minute)
	f.runRepo.run.RunTrigger = entity.InferenceIngestionProcessingRunTriggerAuto

	tests := []struct {
		name string
		job  serviceTypes.StudyServiceJob
	}{
		{
			name: "tenant",
			job: serviceTypes.StudyServiceJob{
				JobID: ssJob, StudyInstanceUID: f.candidate.StudyInstanceUID,
				TenantID: stringPointer("other-tenant"), ModelName: f.job.ModelName, Status: "completed",
			},
		},
		{
			name: "study",
			job: serviceTypes.StudyServiceJob{
				JobID: ssJob, StudyInstanceUID: "other-study",
				TenantID: &f.candidate.TenantID, ModelName: f.job.ModelName, Status: "completed",
			},
		},
		{
			name: "model",
			job: serviceTypes.StudyServiceJob{
				JobID: ssJob, StudyInstanceUID: f.candidate.StudyInstanceUID,
				TenantID: &f.candidate.TenantID, ModelName: "OtherModel", Status: "completed",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, isReusedAutomaticStudyServiceJob(f.runRepo.run, f.runRepo.execution, tc.job))
			err := validateReconciledStudyServiceJob(f.runRepo.run, f.runRepo.execution, tc.job)
			require.Error(t, err)
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
			require.Nil(t, f.runRepo.execution.ModelVersion)
		})
	}
}

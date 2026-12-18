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

func TestAlreadyPresentDoesNotFabricateActivationLineage(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	})
	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-c", ActivationSeq: 3, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0", // same digest as A, distinct identity
	})

	// Activation A accepted; binding persistence exhausted (no durable binding).
	f.store.bindFailuresRemaining = acceptedDispatchPersistAttempts
	err := f.service.persistAcceptedDispatchState(
		context.Background(), f.candidate, f.job, f.request, f.response,
	)
	require.Error(t, err)
	require.Empty(t, f.store.jobBindings)

	ssJob := f.response.JobID
	f.runRepo.execution.StudyServiceJobID = &ssJob
	f.runRepo.execution.ModelVersion = stringPointer("1.0.0")
	f.sealUnknownTerminal(f.runRepo.execution)

	deploymentB := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-b", ActivationSeq: 2,
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	}
	deploymentC := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-c", ActivationSeq: 3,
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	}
	dispatcher := &legacyRetryDispatcher{
		guardedProcessingDispatcher: &guardedProcessingDispatcher{},
		deployment:                  deploymentB,
		responses: []serviceTypes.DispatchStudyResponse{
			{JobID: ssJob, AlreadyPresent: true},
			{JobID: ssJob, AlreadyPresent: true},
		},
	}
	recreated := &InferenceCommandService{
		ActivationLineage:                         f.store,
		InferenceProcessingRunRepositoryInterface: f.runRepo,
		InferenceCommandRepositoryInterface:       f.cmdRepo,
		InferenceQueryRepositoryInterface:         f.queryRepo,
		ProcessingDispatcherInterface:             dispatcher,
		DockerSDKInterface:                        f.docker,
	}
	configureReadyInferenceContainer(recreated)
	f.job.ContainerID = "container-1"
	f.job.DICOMModality = "XA"
	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusPending

	require.NoError(t, recreated.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-b",
	))
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Empty(t, f.store.jobBindings, "AlreadyPresent must not mint lineage from deployment B")

	view, err := recreated.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.NotEqual(t, "act-b", view.ActivationID)
	require.NotEqual(t, "act-c", view.ActivationID)

	// Same-digest rollback C: still unknown, never attributed to C.
	dispatcher.deployment = deploymentC
	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusPending
	require.NoError(t, recreated.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-c",
	))
	require.Equal(t, 2, dispatcher.dispatchCalls)
	require.Empty(t, f.store.jobBindings, "AlreadyPresent must not mint lineage from rollback C")

	view, err = recreated.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.NotEqual(t, "act-c", view.ActivationID)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.Zero(t, f.docker.Calls())
}

func TestAlreadyPresentPreservesVerifiedActivationAUnderB(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	require.NoError(t, f.service.persistAcceptedDispatchState(
		context.Background(), f.candidate, f.job, f.request, f.response,
	))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)

	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	})
	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-c", ActivationSeq: 3, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	})

	ssJob := f.response.JobID
	f.runRepo.execution.StudyServiceJobID = &ssJob
	f.runRepo.execution.ModelVersion = stringPointer("1.0.0")
	f.sealUnknownTerminal(f.runRepo.execution)

	deploymentB := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-b", ActivationSeq: 2,
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	}
	deploymentC := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-c", ActivationSeq: 3,
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	}
	dispatcher := &legacyRetryDispatcher{
		guardedProcessingDispatcher: &guardedProcessingDispatcher{},
		deployment:                  deploymentB,
		responses: []serviceTypes.DispatchStudyResponse{
			{JobID: ssJob, AlreadyPresent: true},
			{JobID: ssJob, AlreadyPresent: true},
		},
	}
	f.service.ProcessingDispatcherInterface = dispatcher
	configureReadyInferenceContainer(f.service)
	f.job.ContainerID = "container-1"
	f.job.DICOMModality = "XA"
	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusPending

	require.NoError(t, f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-a-b",
	))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)

	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.NotEqual(t, "act-b", view.ActivationID)
	require.NotEqual(t, "act-c", view.ActivationID)

	// Same-digest rollback C must keep A; digest identity must not rewrite lineage.
	dispatcher.deployment = deploymentC
	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusPending
	require.NoError(t, f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "run-1", "request-already-present-a-c",
	))
	require.Equal(t, 2, dispatcher.dispatchCalls)
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)

	view, err = f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.NotEqual(t, "act-c", view.ActivationID)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.Zero(t, f.docker.Calls())
}

func TestDelayedUnboundAttemptCannotReopenFailedAfterNewerAttempt(t *testing.T) {
	f := legacyFailedDispatchFixture(t, "ss-b")
	// Attempt A was never persisted; only B is bound and FAILED.
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "exec-1:ss-b", f.store.jobBindings[0].AttemptID)
	terminalsBefore := f.store.terminalClinicalEvents

	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-a"},
	)
	require.ErrorIs(t, err, errLegacyFailedOrphanedDispatch)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, "ss-b", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Len(t, f.store.jobBindings, 1, "delayed A must not mint a binding to self-prove recency")
	require.Equal(t, "exec-1:ss-b", f.store.jobBindings[0].AttemptID)
	require.Equal(t, terminalsBefore, f.store.terminalClinicalEvents)
	require.Zero(t, f.docker.Calls())
}

func TestLegacyDispatchIgnoresCoexistingProcessingRunRow(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	legacySS := "ss-legacy"
	runID := "run-newer"
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusPending,
		StudyServiceJobID: &legacySS,
	}
	// Processing-run row would win the run-aware lookup; legacy lookup must ignore it.
	f.queryRepo.runAwareJob = entity.InferenceIngestionProcessingJob{
		ID: "run-exec", ProcessingRunID: &runID, CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusFailed,
		StudyServiceJobID: stringPointer("ss-run"),
	}
	f.cmdRepo.insertErr = errors.New(apiError.DuplicateRecord)
	f.cmdRepo.query = f.queryRepo

	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-legacy-2"},
	))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.job.Status)
	require.Equal(t, "ss-legacy-2", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.runAwareJob.Status)
	require.Equal(t, "ss-run", trimmedPointerValue(f.queryRepo.runAwareJob.StudyServiceJobID))
}

func TestLegacyFailedDispatchIgnoresCoexistingProcessingRunRow(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	runID := "run-newer"
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusPending,
	}
	f.queryRepo.runAwareJob = entity.InferenceIngestionProcessingJob{
		ID: "run-exec", ProcessingRunID: &runID, CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: stringPointer("ss-run"),
	}
	f.cmdRepo.insertErr = errors.New(apiError.DuplicateRecord)
	f.cmdRepo.query = f.queryRepo

	f.service.recordFailedProcessingDispatchWithAttention(
		context.Background(), f.candidate, f.job, f.request,
		errors.New("study-service refused legacy dispatch"),
		entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, "study-service refused legacy dispatch", trimmedPointerValue(f.queryRepo.job.ErrorMessage))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.runAwareJob.Status)
	require.Equal(t, "ss-run", trimmedPointerValue(f.queryRepo.runAwareJob.StudyServiceJobID))
	require.Nil(t, f.queryRepo.runAwareJob.ErrorMessage)
	require.Len(t, f.cmdRepo.executionUpdates, 1)
	require.Equal(t, "legacy-exec", f.cmdRepo.executionUpdates[0].ID)
}

func TestStaleLegacyCallbackCannotOverwriteProcessingRunCorrelation(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
	runSS := "ss-run-final"
	runID := "run-1"
	f.runRepo.execution.StudyServiceJobID = &runSS
	priorSeq := int64(4)
	eventID := "evt-run-failed"
	f.runRepo.execution.LastEventSequence = &priorSeq
	f.runRepo.execution.LastEventID = &eventID
	f.store.terminalClinicalEvents = 1

	legacySS := "ss-legacy"
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "legacy-exec", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: &legacySS,
	}
	f.queryRepo.runAwareJob = entity.InferenceIngestionProcessingJob{
		ID: f.runRepo.execution.ID, ProcessingRunID: &runID, CandidateID: f.candidate.ID,
		TenantID: f.candidate.TenantID, ModelName: f.job.ModelName,
		Status: entity.InferenceIngestionProcessingJobStatusFailed, StudyServiceJobID: &runSS,
	}

	callback := f.processingCallback("failed", "ss-legacy-stale")
	callback.ProcessingRunID = ""
	callback.EventID = "evt-stale"
	seq := int64(99)
	callback.Sequence = &seq
	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
	require.NoError(t, err)
	require.Equal(t, "ignored", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.runRepo.execution.Status)
	require.Equal(t, runSS, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID),
		"legacy callback must not overwrite processing-run study-service correlation")
	require.Equal(t, legacySS, trimmedPointerValue(f.queryRepo.job.StudyServiceJobID),
		"stale legacy callback must not overwrite active legacy correlation")
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.job.Status)
	require.Equal(t, runSS, trimmedPointerValue(f.queryRepo.runAwareJob.StudyServiceJobID))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.runAwareJob.Status)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
}

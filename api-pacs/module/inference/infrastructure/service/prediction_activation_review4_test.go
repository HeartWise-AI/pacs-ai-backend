package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestFailedQueuedCallbackCannotReopenTerminalFailed(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sequence *int64
	}{
		{name: "same_attempt_unsequenced"},
		{name: "same_attempt_higher_sequence", sequence: int64Ptr(10)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
			ssJob := "ss-failed-1"
			f.runRepo.execution.StudyServiceJobID = &ssJob
			priorSeq := int64(3)
			eventID := "evt-failed"
			f.runRepo.execution.LastEventSequence = &priorSeq
			f.runRepo.execution.LastEventID = &eventID
			require.NoError(t, f.service.bindQueuedJobActivation(
				"exec-1", "tenant-a", ssJob, f.request.Deployment,
			))
			f.store.mu.Lock()
			f.store.terminalClinicalEvents = 1
			f.store.runEvidence["tenant-a/exec-1"] = infraRepository.PredictionActivationEvidence{
				RunID: "exec-1", EventID: eventID, EventType: "human-output",
				Provenance: entity.ActivationProvenanceUnknown,
			}
			f.store.eventLinks[eventID] = memoryEventAttemptLink{
				EventID: eventID, TenantID: "tenant-a", RunID: "exec-1",
				JobID: "exec-1", StudyServiceJobID: ssJob, AttemptID: "exec-1:" + ssJob,
			}
			f.store.mu.Unlock()

			callback := f.processingCallback("queued", ssJob)
			if tc.sequence != nil {
				callback.EventID = "evt-queued-late"
				callback.Sequence = tc.sequence
			}
			result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
			require.NoError(t, err)
			require.Equal(t, "ignored", result.Outcome)
			require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.runRepo.execution.Status)
			require.Equal(t, ssJob, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
			require.Equal(t, 1, f.store.terminalClinicalEvents)
			require.Len(t, f.store.jobBindings, 1)
			require.Zero(t, f.docker.Calls())
		})
	}
}

func TestReconciliationQueuedCannotReopenTerminalFailed(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
	ssJob := "ss-failed-1"
	f.runRepo.execution.StudyServiceJobID = &ssJob
	require.NoError(t, f.service.bindQueuedJobActivation(
		"exec-1", "tenant-a", ssJob, f.request.Deployment,
	))
	f.store.mu.Lock()
	f.store.terminalClinicalEvents = 1
	f.store.mu.Unlock()

	result, err := f.service.handleReconciledStudyServiceJob(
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
			Modality:         f.request.Modality,
			Status:           "queued",
		},
	)
	require.NoError(t, err)
	require.Equal(t, "ignored", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.runRepo.execution.Status)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.Zero(t, f.docker.Calls())
}

func TestProcessingRunFailedDispatchDoesNotReopenFailedRow(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
	priorSS := "ss-failed-1"
	f.runRepo.execution.StudyServiceJobID = &priorSS
	require.NoError(t, f.service.bindQueuedJobActivation(
		"exec-1", "tenant-a", priorSS, f.request.Deployment,
	))

	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-retry-2"},
	)
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.runRepo.execution.Status)
	require.Equal(t, priorSS, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Empty(t, f.cmdRepo.executionUpdates)
	require.Zero(t, f.docker.Calls())
}

func legacyFailedDispatchFixture(t *testing.T, studyServiceJobID string) *raceDispatchFixtureState {
	t.Helper()
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
	f.request.ProcessingRunID = nil
	ss := studyServiceJobID
	f.queryRepo.missing = false
	f.queryRepo.job = entity.InferenceIngestionProcessingJob{
		ID: "exec-1", CandidateID: f.candidate.ID, TenantID: f.candidate.TenantID,
		ModelName: f.job.ModelName, Status: entity.InferenceIngestionProcessingJobStatusFailed,
		StudyServiceJobID: &ss,
	}
	f.cmdRepo.insertErr = errors.New(apiError.DuplicateRecord)
	f.cmdRepo.query = f.queryRepo
	require.NoError(t, f.service.bindQueuedJobActivation(
		"exec-1", "tenant-a", studyServiceJobID, f.request.Deployment,
	))
	return f
}

func TestLegacyFailedRetryRequiresNewestAttempt(t *testing.T) {
	deploymentA := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-dispatch", ActivationSeq: 1,
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	}
	f := legacyFailedDispatchFixture(t, "ss-a")
	f.request.Deployment = deploymentA

	// Legitimate newer retry B through the legacy duplicate-dispatch path.
	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-b"},
	))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.job.Status)
	require.Equal(t, "ss-b", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.True(t, f.store.IsNewestAttempt("exec-1", "exec-1:ss-b"))
	require.Len(t, f.store.jobBindings, 2)

	// Attempt B fails.
	f.queryRepo.job.Status = entity.InferenceIngestionProcessingJobStatusFailed
	require.NoError(t, f.service.bindQueuedJobActivation(
		"exec-1", "tenant-a", "ss-b", deploymentA,
	))

	// Delayed response from historical Attempt A must not reopen FAILED.
	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "ss-a"},
	)
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, "ss-b", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.True(t, f.store.IsNewestAttempt("exec-1", "exec-1:ss-b"))
	require.Equal(t, "exec-1:ss-a", f.store.jobBindings[0].AttemptID)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Equal(t, "exec-1:ss-b", f.store.jobBindings[1].AttemptID)
	require.Zero(t, f.docker.Calls())
}

func TestLegacyFailedRetryRejectsEmptyOrMissingCorrelation(t *testing.T) {
	f := legacyFailedDispatchFixture(t, "ss-a")
	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: "   "},
	)
	require.Error(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, "ss-a", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
}

type legacyRetryDispatcher struct {
	*guardedProcessingDispatcher
	deployment *entity.ActiveDeployment
	responses  []serviceTypes.DispatchStudyResponse
}

func (d *legacyRetryDispatcher) BuildDispatchStudyRequest(
	ctx context.Context,
	data serviceTypes.BuildStudyServiceDispatchRequestInput,
) (serviceTypes.DispatchStudyRequest, error) {
	request, err := d.guardedProcessingDispatcher.BuildDispatchStudyRequest(ctx, data)
	if err != nil {
		return request, err
	}
	request.Deployment = d.deployment
	request.Modality = "XA"
	return request, nil
}

func (d *legacyRetryDispatcher) DispatchStudy(
	ctx context.Context,
	request serviceTypes.DispatchStudyRequest,
) (serviceTypes.DispatchStudyResponse, error) {
	if len(d.responses) > 0 {
		response := d.responses[0]
		d.responses = d.responses[1:]
		d.dispatchCalls++
		return response, nil
	}
	return d.guardedProcessingDispatcher.DispatchStudy(ctx, request)
}

func TestLegacyFailedRetryThroughDispatchEntryPoint(t *testing.T) {
	f := legacyFailedDispatchFixture(t, "ss-a")
	deploymentA := f.request.Deployment
	dispatcher := &legacyRetryDispatcher{
		guardedProcessingDispatcher: &guardedProcessingDispatcher{},
		deployment:                  deploymentA,
		responses: []serviceTypes.DispatchStudyResponse{
			{JobID: "ss-b"},
			{JobID: "ss-a"},
		},
	}
	f.service.ProcessingDispatcherInterface = dispatcher
	configureReadyInferenceContainer(f.service)
	f.job.ContainerID = "container-1"
	f.job.DICOMModality = "XA"

	// Genuine retry B via the production outer dispatch entry point (no processing run).
	require.NoError(t, f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "", "request-retry-b",
	))
	require.Equal(t, 1, dispatcher.dispatchCalls)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.queryRepo.job.Status)
	require.Equal(t, "ss-b", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.True(t, f.store.IsNewestAttempt("exec-1", "exec-1:ss-b"))

	// B fails; delayed historical A arrives through another outer dispatch.
	f.queryRepo.job.Status = entity.InferenceIngestionProcessingJobStatusFailed
	require.NoError(t, f.service.dispatchRetrievedCandidateToStudyService(
		context.Background(), f.job, f.candidate, "", "request-late-a",
	))
	require.Equal(t, 2, dispatcher.dispatchCalls)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.queryRepo.job.Status)
	require.Equal(t, "ss-b", trimmedPointerValue(f.queryRepo.job.StudyServiceJobID))
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Equal(t, "act-dispatch", f.store.jobBindings[1].ActivationID)
	require.Zero(t, f.docker.Calls())
}

func TestPersistAcceptedDispatchStateFailsClosedAfterSnapshotLoss(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	})
	f.store.bindFailuresRemaining = acceptedDispatchPersistAttempts

	err := f.service.persistAcceptedDispatchState(
		context.Background(), f.candidate, f.job, f.request, f.response,
	)
	require.Error(t, err)
	require.Empty(t, f.store.jobBindings)
	require.Empty(t, f.cmdRepo.executionUpdates)

	// Operator-visible attention from the production accepted-job failure path.
	require.NoError(t, f.service.markProcessingRunDispatchAttention(
		context.Background(), f.candidate.TenantID, "run-1",
	))
	require.True(t, f.runRepo.run.AttentionRequired)
	require.NotEmpty(t, f.runRepo.run.AttentionReasons)
	require.Equal(t, entity.InferenceIngestionProcessingRunAttentionDispatchFailed, f.runRepo.run.AttentionReasons[0].Code)

	// Lose the in-memory dispatch snapshot (service/manager recreation). Promote B.
	recreated := &InferenceCommandService{
		ActivationLineage:                         f.store,
		InferenceProcessingRunRepositoryInterface: f.runRepo,
		InferenceCommandRepositoryInterface:       f.cmdRepo,
		InferenceQueryRepositoryInterface:         f.queryRepo,
		DockerSDKInterface:                        f.docker,
	}
	ssJob := f.response.JobID
	f.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusCompleted
	f.runRepo.execution.StudyServiceJobID = &ssJob
	f.sealUnknownTerminal(f.runRepo.execution)

	view, err := recreated.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.NotEqual(t, "act-b", view.ActivationID)
	require.NotEqual(t, "act-dispatch", view.ActivationID)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.True(t, f.runRepo.run.AttentionRequired)
	require.Zero(t, f.docker.Calls())
}

func int64Ptr(v int64) *int64 { return &v }

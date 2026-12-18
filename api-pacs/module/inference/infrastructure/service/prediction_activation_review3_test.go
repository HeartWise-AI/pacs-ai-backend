package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/module/inference/domain/entity"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestSealedSourceNullRecoveryResolvesOriginalActivation(t *testing.T) {
	for _, outcome := range []string{"completed", "failed", "cancelled"} {
		t.Run(outcome, func(t *testing.T) {
			f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)

			result, err := f.service.HandleStudyServiceProcessingCallback(
				context.Background(), f.processingCallback(outcome, f.response.JobID),
			)
			require.NoError(t, err)
			require.Equal(t, "applied", result.Outcome)
			require.Equal(t, 1, f.store.terminalClinicalEvents)

			f.store.mu.Lock()
			evidence := f.store.runEvidence["tenant-a/exec-1"]
			_, hasLink := f.store.eventLinks[evidence.EventID]
			f.store.mu.Unlock()
			require.True(t, hasLink, "terminal outbox insert must create durable event→attempt link")
			require.Empty(t, evidence.SourceJobID, "sealed events must clear source")
			require.Empty(t, evidence.StudyServiceJobID, "sealed events must clear source")
			require.Equal(t, entity.ActivationProvenanceUnknown, evidence.Provenance)

			require.NoError(t, f.service.recordQueuedProcessingDispatch(
				context.Background(), f.candidate, f.job, f.request, f.response,
			))
			require.Len(t, f.store.jobBindings, 1)
			require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
			require.Equal(t, "exec-1:ss-job-1", f.store.jobBindings[0].AttemptID)

			ctx := lineageReadCtx("tenant-a")
			view, err := f.service.LookupPredictionActivation(ctx, "tenant-a", "exec-1")
			require.NoError(t, err)
			require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
			require.Equal(t, "act-dispatch", view.ActivationID)
			require.Equal(t, 1, f.store.terminalClinicalEvents)

			// Recreate the reader (new service over the same durable store).
			reader := &InferenceCommandService{ActivationLineage: f.store}
			view2, err := reader.LookupPredictionActivation(ctx, "tenant-a", "exec-1")
			require.NoError(t, err)
			require.Equal(t, "act-dispatch", view2.ActivationID)
			require.Equal(t, entity.ActivationProvenanceTrusted, view2.Provenance)
			require.Equal(t, 1, f.store.terminalClinicalEvents)
			require.Zero(t, f.docker.Calls())
		})
	}
}

func TestMissingEventAttemptLinkRemainsUnknown(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.store.mu.Lock()
	f.store.runEvidence["tenant-a/exec-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "exec-1", EventID: "evt-orphan", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
	}
	f.store.terminalClinicalEvents = 1
	f.store.mu.Unlock()

	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
}

func TestDispatchPersistGateDoesNotRegressTerminalOrRunning(t *testing.T) {
	for _, status := range []string{"running", "completed", "failed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
			ready := make(chan struct{})
			resume := make(chan struct{})
			var readyOnce sync.Once
			f.service.dispatchPersistGate = func() {
				readyOnce.Do(func() { close(ready) })
				<-resume
			}

			errCh := make(chan error, 1)
			go func() {
				errCh <- f.service.recordQueuedProcessingDispatch(
					context.Background(), f.candidate, f.job, f.request, f.response,
				)
			}()

			select {
			case <-ready:
			case err := <-errCh:
				t.Fatalf("dispatch finished before gate: %v", err)
			}

			ssJob := f.response.JobID
			if status == "running" {
				// PENDING cannot transition directly to RUNNING; a concurrent writer
				// may queue first, then the running callback lands before dispatch resumes.
				queued, err := f.runRepo.ApplyProcessingRunExecutionTransition(
					context.Background(),
					repositoryTypes.ApplyInferenceIngestionProcessingTransition{
						TenantID: f.candidate.TenantID, ProcessingRunID: "run-1",
						ExecutionID: "exec-1", CandidateID: f.candidate.ID, ModelName: f.job.ModelName,
						Status: entity.InferenceIngestionProcessingJobStatusQueued, StudyServiceJobID: &ssJob,
					},
				)
				require.NoError(t, err)
				require.Equal(t, "applied", queued.Outcome)
			}
			result, err := f.service.HandleStudyServiceProcessingCallback(
				context.Background(), f.processingCallback(status, ssJob),
			)
			require.NoError(t, err)
			require.Equal(t, "applied", result.Outcome)
			expected := entity.InferenceIngestionProcessingJobStatus(status)
			require.Equal(t, expected, f.runRepo.execution.Status)

			close(resume)
			require.NoError(t, <-errCh)
			require.Equal(t, expected, f.runRepo.execution.Status, "dispatch must not regress status")
			require.Equal(t, f.response.JobID, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
			require.Len(t, f.store.jobBindings, 1)
			require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)

			if expected.IsTerminal() {
				require.Equal(t, 1, f.store.terminalClinicalEvents)
			} else {
				require.Zero(t, f.store.terminalClinicalEvents)
			}

			// Repeated dispatch stays idempotent: no status regression, no duplicate terminals.
			require.NoError(t, f.service.recordQueuedProcessingDispatch(
				context.Background(), f.candidate, f.job, f.request, f.response,
			))
			require.Equal(t, expected, f.runRepo.execution.Status)
			if expected.IsTerminal() {
				require.Equal(t, 1, f.store.terminalClinicalEvents)
			}
			require.Zero(t, f.docker.Calls())
		})
	}
}

func TestPersistAcceptedDispatchStateRecoversWithoutRedispatch(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	})

	f.store.bindFailuresRemaining = 1
	require.NoError(t, f.service.persistAcceptedDispatchState(
		context.Background(), f.candidate, f.job, f.request, f.response,
	))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Zero(t, f.docker.Calls())

	// Full failure then outer recovery after deployment B is promoted: still bind A.
	f2 := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f2.store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	})
	f2.store.bindFailuresRemaining = acceptedDispatchPersistAttempts
	err := f2.service.persistAcceptedDispatchState(
		context.Background(), f2.candidate, f2.job, f2.request, f2.response,
	)
	require.Error(t, err)
	require.Empty(t, f2.store.jobBindings)
	require.Empty(t, f2.cmdRepo.executionUpdates)

	// Deployment B is now the live/active registration; recovery still uses the
	// original server-selected activation snapshot on the accepted dispatch request.
	f2.request.Deployment = &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-dispatch", ActivationSeq: 1,
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	}
	require.NoError(t, f2.service.persistAcceptedDispatchState(
		context.Background(), f2.candidate, f2.job, f2.request, f2.response,
	))
	require.Len(t, f2.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f2.store.jobBindings[0].ActivationID)
	require.NotEqual(t, "act-b", f2.store.jobBindings[0].ActivationID)
	require.Zero(t, f2.docker.Calls())
}

func TestFailedJobRetryAllowsDistinctStudyServiceJobOnly(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusFailed)
	priorSS := "ss-failed-1"
	f.runRepo.execution.StudyServiceJobID = &priorSS
	require.NoError(t, f.service.bindQueuedJobActivation(
		"exec-1", "tenant-a", priorSS, f.request.Deployment,
	))
	require.Len(t, f.store.jobBindings, 1)
	priorAttemptID := f.store.jobBindings[0].AttemptID
	priorActivation := f.store.jobBindings[0].ActivationID

	// Late response for the same failed attempt: keep FAILED, preserve evidence.
	err := f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request,
		serviceTypes.DispatchStudyResponse{JobID: priorSS},
	)
	require.NoError(t, err)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusFailed, f.runRepo.execution.Status)
	require.Equal(t, priorSS, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, priorAttemptID, f.store.jobBindings[0].AttemptID)
	require.Equal(t, priorActivation, f.store.jobBindings[0].ActivationID)
	require.Empty(t, f.cmdRepo.executionUpdates)

	// Genuine new retry with a distinct study-service job ID.
	newSS := "ss-retry-2"
	f.response.JobID = newSS
	require.NoError(t, f.service.recordQueuedProcessingDispatch(
		context.Background(), f.candidate, f.job, f.request, f.response,
	))
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.runRepo.execution.Status)
	require.Equal(t, newSS, trimmedPointerValue(f.runRepo.execution.StudyServiceJobID))
	require.Len(t, f.store.jobBindings, 2)
	require.Equal(t, priorAttemptID, f.store.jobBindings[0].AttemptID)
	require.Equal(t, priorActivation, f.store.jobBindings[0].ActivationID)
	require.Equal(t, "exec-1:"+newSS, f.store.jobBindings[1].AttemptID)
	require.Equal(t, "act-dispatch", f.store.jobBindings[1].ActivationID)
	require.Zero(t, f.docker.Calls())
}

func TestRecordQueuedDispatchRetriesAfterBindingFailure(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.store.bindFailuresRemaining = acceptedDispatchPersistAttempts

	err := f.service.persistAcceptedDispatchState(context.Background(), f.candidate, f.job, f.request, f.response)
	require.Error(t, err)
	require.Empty(t, f.store.jobBindings)
	require.Empty(t, f.cmdRepo.executionUpdates, "status must not advance when bind fails first")

	require.NoError(t, f.service.persistAcceptedDispatchState(
		context.Background(), f.candidate, f.job, f.request, f.response,
	))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Len(t, f.cmdRepo.executionUpdates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, f.cmdRepo.executionUpdates[0].Status)

	f.store.bindErr = errors.New("mirror unavailable")
	response2 := serviceTypes.DispatchStudyResponse{JobID: "ss-job-2"}
	err = f.service.persistAcceptedDispatchState(context.Background(), f.candidate, f.job, f.request, response2)
	require.Error(t, err)
	_, ok := f.store.ActiveBinding("exec-1")
	require.False(t, ok)

	// Terminal evidence for the unbound attempt must stay unknown — never inherit
	// attempt 1's activation while attempt 2's binding is missing.
	f.store.mu.Lock()
	f.store.runEvidence["tenant-a/exec-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "exec-1", EventID: "evt-exec-1", EventType: "human-output",
		Provenance:        entity.ActivationProvenanceUnknown,
		StudyServiceJobID: "ss-job-2", SourceJobID: "exec-1",
	}
	f.store.terminalClinicalEvents++
	f.store.mu.Unlock()
	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.Zero(t, f.docker.Calls())
}

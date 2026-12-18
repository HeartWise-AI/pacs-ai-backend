package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type raceDispatchRunRepository struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	mu        sync.Mutex
	execution entity.InferenceIngestionProcessingJob
}

func (r *raceDispatchRunRepository) SelectProcessingRunExecution(context.Context, string, string, string, string) (entity.InferenceIngestionProcessingJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.execution, nil
}

func (r *raceDispatchRunRepository) setStatus(status entity.InferenceIngestionProcessingJobStatus, studyServiceJobID *string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.execution.Status = status
	if studyServiceJobID != nil {
		r.execution.StudyServiceJobID = studyServiceJobID
	}
}

type raceDispatchCommandRepository struct {
	domainRepository.InferenceCommandRepositoryInterface
	mu               sync.Mutex
	executionUpdates []repositoryTypes.UpdateInferenceIngestionProcessingJob
	executionInserts []repositoryTypes.AddInferenceIngestionProcessingJob
	updateErr        error
	insertErr        error
	dockerCalls      int
}

func (r *raceDispatchCommandRepository) UpdateInferenceIngestionProcessingJob(data repositoryTypes.UpdateInferenceIngestionProcessingJob) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.executionUpdates = append(r.executionUpdates, data)
	return r.updateErr
}

func (r *raceDispatchCommandRepository) InsertInferenceIngestionProcessingJob(data repositoryTypes.AddInferenceIngestionProcessingJob) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.executionInserts = append(r.executionInserts, data)
	return r.insertErr
}

func (r *raceDispatchCommandRepository) UpdateCandidateDispatchState(repositoryTypes.UpdateCandidateDispatchState) error {
	return nil
}

type raceDispatchQueryRepository struct {
	domainRepository.InferenceQueryRepositoryInterface
	job entity.InferenceIngestionProcessingJob
}

func (r *raceDispatchQueryRepository) SelectInferenceIngestionProcessingJobByCandidateModel(string, string) (entity.InferenceIngestionProcessingJob, error) {
	return r.job, nil
}

func raceDispatchFixture(t *testing.T, status entity.InferenceIngestionProcessingJobStatus) (
	*InferenceCommandService, *memoryActivationLineage, *raceDispatchRunRepository, *raceDispatchCommandRepository, entity.InferenceIngestionCandidate, entity.InferenceIngestionJob, serviceTypes.DispatchStudyRequest, serviceTypes.DispatchStudyResponse,
) {
	t.Helper()
	t.Setenv("PACS_SITE_ID", "site-a")
	store := newMemoryActivationLineage()
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-dispatch", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	})
	executionID := "exec-1"
	ssJob := "ss-job-1"
	runRepo := &raceDispatchRunRepository{execution: entity.InferenceIngestionProcessingJob{
		ID: executionID, CandidateID: "cand-1", TenantID: "tenant-a", ModelName: "DeepCORO", Status: status,
	}}
	cmdRepo := &raceDispatchCommandRepository{}
	service := &InferenceCommandService{
		ActivationLineage:                          store,
		InferenceProcessingRunRepositoryInterface:  runRepo,
		InferenceCommandRepositoryInterface:        cmdRepo,
		InferenceQueryRepositoryInterface:          &raceDispatchQueryRepository{},
	}
	candidate := entity.InferenceIngestionCandidate{ID: "cand-1", TenantID: "tenant-a"}
	job := entity.InferenceIngestionJob{ID: "ingestion-1", ModelName: "DeepCORO", ModelVersion: "1.0.0"}
	runID := "run-1"
	request := serviceTypes.DispatchStudyRequest{
		ProcessingRunID: &runID,
		Modality:        "XA",
		Deployment: &entity.ActiveDeployment{
			TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-dispatch", ActivationSeq: 1,
			ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
		},
	}
	response := serviceTypes.DispatchStudyResponse{JobID: ssJob}
	return service, store, runRepo, cmdRepo, candidate, job, request, response
}

func sealUnknownTerminal(store *memoryActivationLineage, jobID, studyServiceJobID string) {
	store.runEvidence["tenant-a/"+jobID] = infraRepository.PredictionActivationEvidence{
		RunID: jobID, EventID: "evt-" + jobID, EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
		StudyServiceJobID: studyServiceJobID, SourceJobID: jobID,
	}
}

func TestRecordQueuedDispatchBindsAfterEarlyCompletedCallback(t *testing.T) {
	service, store, runRepo, cmdRepo, candidate, job, request, response := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusCompleted)
	ssJob := response.JobID
	runRepo.setStatus(entity.InferenceIngestionProcessingJobStatusCompleted, &ssJob)
	sealUnknownTerminal(store, "exec-1", ssJob)

	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.Len(t, store.jobBindings, 1)
	require.Equal(t, "exec-1:ss-job-1", store.jobBindings[0].AttemptID)
	require.Equal(t, "act-dispatch", store.jobBindings[0].ActivationID)
	require.Empty(t, cmdRepo.executionUpdates, "must not rewrite terminal status back to queued")

	view, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.Equal(t, "evt-exec-1", view.EventID)
}

func TestRecordQueuedDispatchBindsAfterEarlyRunningCallback(t *testing.T) {
	service, store, runRepo, cmdRepo, candidate, job, request, response := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusRunning)
	ssJob := response.JobID
	runRepo.setStatus(entity.InferenceIngestionProcessingJobStatusRunning, &ssJob)

	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.Len(t, store.jobBindings, 1)
	require.Equal(t, "act-dispatch", store.jobBindings[0].ActivationID)
	require.Empty(t, cmdRepo.executionUpdates)

	store.runEvidence["tenant-a/exec-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "exec-1", EventID: "evt-start", EventType: "inference-start",
		Provenance: entity.ActivationProvenanceUnknown,
		StudyServiceJobID: ssJob, SourceJobID: "exec-1",
	}
	view, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, "act-dispatch", view.ActivationID)
}

func TestRecordQueuedDispatchBindsWhenCallbackBetweenQueuedAndBind(t *testing.T) {
	service, store, runRepo, cmdRepo, candidate, job, request, response := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)

	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.Len(t, store.jobBindings, 1)
	require.Len(t, cmdRepo.executionUpdates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, cmdRepo.executionUpdates[0].Status)

	ssJob := response.JobID
	runRepo.setStatus(entity.InferenceIngestionProcessingJobStatusCompleted, &ssJob)
	sealUnknownTerminal(store, "exec-1", ssJob)
	cmdRepo.executionUpdates = nil

	// Duplicate dispatch acceptance after early completion must reaffirm binding
	// without rewriting status or inserting a new execution.
	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.Len(t, store.jobBindings, 1)
	require.Empty(t, cmdRepo.executionUpdates)
	require.Empty(t, cmdRepo.executionInserts)

	view, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, "act-dispatch", view.ActivationID)
}

func TestDuplicateDispatchAfterEarlyCompletionIsIdempotent(t *testing.T) {
	service, store, runRepo, cmdRepo, candidate, job, request, response := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusCompleted)
	ssJob := response.JobID
	runRepo.setStatus(entity.InferenceIngestionProcessingJobStatusCompleted, &ssJob)
	sealUnknownTerminal(store, "exec-1", ssJob)

	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.Len(t, store.jobBindings, 1)
	require.Empty(t, cmdRepo.executionInserts)
	require.Empty(t, cmdRepo.executionUpdates)
	require.Zero(t, cmdRepo.dockerCalls)
}

func TestRecordQueuedDispatchRetriesAfterBindingFailure(t *testing.T) {
	service, store, _, cmdRepo, candidate, job, request, response := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	store.bindErr = errors.New("mirror unavailable")

	err := service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response)
	require.Error(t, err)
	require.Empty(t, store.jobBindings)
	require.Empty(t, cmdRepo.executionUpdates, "status must not advance when bind fails first")

	store.bindErr = nil
	require.NoError(t, service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request, response))
	require.Len(t, store.jobBindings, 1)
	require.Equal(t, "act-dispatch", store.jobBindings[0].ActivationID)
	require.Len(t, cmdRepo.executionUpdates, 1)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusQueued, cmdRepo.executionUpdates[0].Status)

	// Unbound attempt must not inherit a prior attempt while bind is missing.
	store.bindErr = errors.New("mirror unavailable")
	request2 := request
	response2 := serviceTypes.DispatchStudyResponse{JobID: "ss-job-2"}
	err = service.recordQueuedProcessingDispatch(context.Background(), candidate, job, request2, response2)
	require.Error(t, err)
	_, ok := store.ActiveBinding("exec-1")
	require.False(t, ok)
	sealUnknownTerminal(store, "exec-1", "ss-job-2")
	view, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
}

func TestLookupDoesNotLeakEventMetadataForRestrictedUnknown(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	store := newMemoryActivationLineage()
	store.runEvidence["tenant-a/run-other"] = infraRepository.PredictionActivationEvidence{
		RunID: "run-other", EventID: "evt-secret", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown, RegistrationID: "reg-b",
	}
	store.runEvidence["tenant-a/run-unverifiable"] = infraRepository.PredictionActivationEvidence{
		RunID: "run-unverifiable", EventID: "evt-unverifiable", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
	}
	service := &InferenceCommandService{ActivationLineage: store}

	ctxRegA := lineageReadCtx("tenant-a", "reg-a")
	_, err := service.LookupPredictionActivation(ctxRegA, "tenant-a", "run-other")
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = service.LookupPredictionActivation(ctxRegA, "tenant-a", "run-unverifiable")
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = service.LookupPredictionActivation(ctxRegA, "tenant-a", "missing")
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestLookupUnmaterializedEvidenceDoesNotInheritOlderActivation(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	store := newMemoryActivationLineage()
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-a", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-1",
	})
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 2, TenantID: "tenant-a", RegistrationID: "reg-1",
	})
	service := &InferenceCommandService{ActivationLineage: store}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-a", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-a", ActivationSeq: 1,
	}))

	// Latest attempt B is unsealed: must not return A's activation.
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown, Unsealed: true,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	view, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "job-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.Equal(t, "evt-b", view.EventID)

	// Rejected B also stays unknown (no inheritance of A).
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown, Rejected: true,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	view, err = service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "job-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)

	// Explicit unknown for B.
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	view, err = service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "job-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)

	// After B binds and materializes, Lookup returns B — still not A.
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-b", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-b", ActivationSeq: 2,
	}))
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		ActivationID: "act-b", RegistrationID: "reg-1",
		Provenance: entity.ActivationProvenanceTrusted,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	view, err = service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "job-1")
	require.NoError(t, err)
	require.Equal(t, "act-b", view.ActivationID)
	require.NotEqual(t, "act-a", view.ActivationID)
}

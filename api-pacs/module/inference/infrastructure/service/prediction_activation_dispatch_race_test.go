package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// countingDockerSDK fails closed and counts any Docker surface touch.
type countingDockerSDK struct {
	dockerTypes.DockerSDKInterface
	mu    sync.Mutex
	calls int
}

func (sdk *countingDockerSDK) bump() {
	sdk.mu.Lock()
	sdk.calls++
	sdk.mu.Unlock()
}

func (sdk *countingDockerSDK) Calls() int {
	sdk.mu.Lock()
	defer sdk.mu.Unlock()
	return sdk.calls
}

func (sdk *countingDockerSDK) CreateContainer(context.Context, dockerTypes.CreateContainer) (string, error) {
	sdk.bump()
	return "", errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) GetContainerInfo(context.Context, string) (dockerTypes.GetContainerInfoResult, error) {
	sdk.bump()
	return dockerTypes.GetContainerInfoResult{}, errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) PullImage(context.Context, string) error {
	sdk.bump()
	return errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) RemoveContainer(context.Context, string) error {
	sdk.bump()
	return errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) RestartContainer(context.Context, string) error {
	sdk.bump()
	return errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) StartContainer(context.Context, string) error {
	sdk.bump()
	return errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) StopContainer(context.Context, string) error {
	sdk.bump()
	return errors.New("unexpected docker call")
}
func (sdk *countingDockerSDK) RenameContainer(context.Context, string, string) error {
	sdk.bump()
	return errors.New("unexpected docker call")
}

type raceDispatchRunRepository struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	mu         sync.Mutex
	run        entity.InferenceIngestionProcessingRun
	execution  entity.InferenceIngestionProcessingJob
	onTerminal func(job entity.InferenceIngestionProcessingJob)
}

func (r *raceDispatchRunRepository) SelectProcessingRun(context.Context, string, string) (entity.InferenceIngestionProcessingRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.run, nil
}

func (r *raceDispatchRunRepository) SelectProcessingRunExecution(context.Context, string, string, string, string) (entity.InferenceIngestionProcessingJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.execution, nil
}

func (r *raceDispatchRunRepository) ListProcessingRunExecutions(context.Context, string, string) ([]entity.InferenceIngestionProcessingJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []entity.InferenceIngestionProcessingJob{r.execution}, nil
}

func (r *raceDispatchRunRepository) ListProcessingRunsForReconciliation(
	context.Context, repositoryTypes.ListInferenceIngestionProcessingRunsForReconciliation,
) ([]entity.InferenceIngestionProcessingRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []entity.InferenceIngestionProcessingRun{r.run}, nil
}

func (r *raceDispatchRunRepository) RecordProcessingRunReconciliationAttempt(
	_ context.Context,
	data repositoryTypes.RecordInferenceIngestionProcessingRunReconciliationAttempt,
) (entity.InferenceIngestionProcessingRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if data.Succeeded {
		r.run.ReconciliationFailureCount = 0
	} else {
		r.run.ReconciliationFailureCount++
	}
	r.run.LastReconciliationAt = &data.AttemptedAt
	return r.run, nil
}

func (r *raceDispatchRunRepository) UpdateProcessingRunAggregate(
	_ context.Context,
	data repositoryTypes.UpdateInferenceIngestionProcessingRunAggregate,
) (entity.InferenceIngestionProcessingRun, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.run.AttentionRequired = data.AttentionRequired
	r.run.AttentionReasons = data.AttentionReasons
	r.run.Version++
	return r.run, nil
}

func (r *raceDispatchRunRepository) ApplyProcessingRunExecutionTransition(
	_ context.Context,
	data repositoryTypes.ApplyInferenceIngestionProcessingTransition,
) (repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.execution.Status.CanTransitionTo(data.Status) {
		return repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{Outcome: "ignored"}, nil
	}
	incomingSS := trimmedPointerValue(data.StudyServiceJobID)
	priorSS := trimmedPointerValue(r.execution.StudyServiceJobID)
	if incomingSS != "" && priorSS != "" && priorSS != incomingSS {
		return repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
			Outcome: "ignored", Execution: r.execution, Run: r.run,
		}, nil
	}
	wasTerminal := r.execution.Status.IsTerminal()
	previous := r.execution.Status
	r.execution.Status = data.Status
	if data.StudyServiceJobID != nil && priorSS == "" {
		r.execution.StudyServiceJobID = data.StudyServiceJobID
	}
	if data.ModelVersion != nil && trimmedPointerValue(r.execution.ModelVersion) == "" {
		r.execution.ModelVersion = data.ModelVersion
	}
	if data.Modality != nil {
		r.execution.Modality = data.Modality
	}
	if data.EventID != nil {
		r.execution.LastEventID = data.EventID
	}
	if data.EventSequence != nil {
		r.execution.LastEventSequence = data.EventSequence
	}
	changed := previous != data.Status || (data.StudyServiceJobID != nil && priorSS == "")
	if data.Status.IsTerminal() && !wasTerminal && r.onTerminal != nil {
		r.onTerminal(r.execution)
	}
	return repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult{
		Outcome: "applied", Changed: changed, Execution: r.execution, Run: r.run,
	}, nil
}

type raceDispatchCommandRepository struct {
	domainRepository.InferenceCommandRepositoryInterface
	mu                 sync.Mutex
	executionUpdates   []repositoryTypes.UpdateInferenceIngestionProcessingJob
	executionInserts   []repositoryTypes.AddInferenceIngestionProcessingJob
	updateErr          error
	insertErr          error
	query              *raceDispatchQueryRepository
	runRepo            *raceDispatchRunRepository
	store              *memoryActivationLineage
	afterInsert        func(repositoryTypes.AddInferenceIngestionProcessingJob)
	onTerminal         func(job entity.InferenceIngestionProcessingJob)
	beforeQueuedUpdate func()
}

func (r *raceDispatchCommandRepository) UpdateInferenceIngestionProcessingJob(data repositoryTypes.UpdateInferenceIngestionProcessingJob) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateErr != nil {
		return r.updateErr
	}
	incomingSS := ""
	if data.StudyServiceJobID != nil {
		incomingSS = strings.TrimSpace(*data.StudyServiceJobID)
	}
	rejectMismatch := func(bound *string) bool {
		prior := trimmedPointerValue(bound)
		return incomingSS != "" && prior != "" && prior != incomingSS
	}
	if r.runRepo != nil {
		r.runRepo.mu.Lock()
		if r.runRepo.execution.ID == data.ID && rejectMismatch(r.runRepo.execution.StudyServiceJobID) {
			r.runRepo.mu.Unlock()
			return infraRepository.ErrProcessingJobUpdateRejected
		}
		r.runRepo.mu.Unlock()
	}
	if r.query != nil {
		r.query.mu.Lock()
		if r.query.job.ID == data.ID && rejectMismatch(r.query.job.StudyServiceJobID) {
			r.query.mu.Unlock()
			return infraRepository.ErrProcessingJobUpdateRejected
		}
		r.query.mu.Unlock()
	}
	r.executionUpdates = append(r.executionUpdates, data)
	if r.runRepo != nil {
		r.runRepo.mu.Lock()
		if r.runRepo.execution.ID == data.ID {
			r.runRepo.execution.Status = data.Status
			if data.StudyServiceJobID != nil && trimmedPointerValue(r.runRepo.execution.StudyServiceJobID) == "" {
				r.runRepo.execution.StudyServiceJobID = data.StudyServiceJobID
			}
			if data.ModelVersion != nil && trimmedPointerValue(r.runRepo.execution.ModelVersion) == "" {
				r.runRepo.execution.ModelVersion = data.ModelVersion
			}
		}
		r.runRepo.mu.Unlock()
	}
	if r.query != nil {
		r.query.mu.Lock()
		if r.query.job.ID == data.ID {
			wasTerminal := r.query.job.Status.IsTerminal()
			r.query.job.Status = data.Status
			if data.StudyServiceJobID != nil && trimmedPointerValue(r.query.job.StudyServiceJobID) == "" {
				r.query.job.StudyServiceJobID = data.StudyServiceJobID
			}
			if data.ModelVersion != nil && trimmedPointerValue(r.query.job.ModelVersion) == "" {
				r.query.job.ModelVersion = data.ModelVersion
			}
			if data.ErrorMessage != nil {
				r.query.job.ErrorMessage = data.ErrorMessage
			}
			onTerminal := r.onTerminal
			jobCopy := r.query.job
			terminalNow := data.Status.IsTerminal() && !wasTerminal
			r.query.mu.Unlock()
			if terminalNow && onTerminal != nil {
				onTerminal(jobCopy)
			}
		} else {
			r.query.mu.Unlock()
		}
	}
	return nil
}

func (r *raceDispatchCommandRepository) InsertInferenceIngestionProcessingJob(data repositoryTypes.AddInferenceIngestionProcessingJob) error {
	r.mu.Lock()
	if r.insertErr != nil {
		err := r.insertErr
		r.mu.Unlock()
		return err
	}
	r.executionInserts = append(r.executionInserts, data)
	if r.query != nil {
		r.query.job = entity.InferenceIngestionProcessingJob{
			ID: data.ID, CandidateID: data.CandidateID, TenantID: data.TenantID,
			ModelName: data.ModelName, ModelVersion: data.ModelVersion, Modality: data.Modality,
			Status: data.Status, StudyServiceJobID: data.StudyServiceJobID,
		}
	}
	after := r.afterInsert
	r.mu.Unlock()
	if after != nil {
		after(data)
	}
	return nil
}

func (r *raceDispatchCommandRepository) UpdateCandidateDispatchState(repositoryTypes.UpdateCandidateDispatchState) error {
	return nil
}

func (r *raceDispatchCommandRepository) MarkInferenceIngestionProcessingJobQueuedIfPending(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	if r.beforeQueuedUpdate != nil {
		r.beforeQueuedUpdate()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateErr != nil {
		return false, r.updateErr
	}
	status := entity.InferenceIngestionProcessingJobStatusPending
	matchedQuery := false
	if r.query != nil && r.query.job.ID == data.ID {
		status = r.query.job.Status
		matchedQuery = true
	} else if r.runRepo != nil && r.runRepo.execution.ID == data.ID {
		r.runRepo.mu.Lock()
		status = r.runRepo.execution.Status
		r.runRepo.mu.Unlock()
	}
	if status != entity.InferenceIngestionProcessingJobStatusPending {
		return false, nil
	}
	r.executionUpdates = append(r.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
		ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		ModelVersion: data.ModelVersion, Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID,
	})
	if matchedQuery {
		r.query.job.Status = entity.InferenceIngestionProcessingJobStatusQueued
		if data.StudyServiceJobID != nil {
			r.query.job.StudyServiceJobID = data.StudyServiceJobID
		}
		if data.ModelVersion != nil && trimmedPointerValue(r.query.job.ModelVersion) == "" {
			r.query.job.ModelVersion = data.ModelVersion
		}
	}
	if r.runRepo != nil && r.runRepo.execution.ID == data.ID {
		r.runRepo.mu.Lock()
		r.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusQueued
		if data.StudyServiceJobID != nil {
			r.runRepo.execution.StudyServiceJobID = data.StudyServiceJobID
		}
		if data.ModelVersion != nil && trimmedPointerValue(r.runRepo.execution.ModelVersion) == "" {
			r.runRepo.execution.ModelVersion = data.ModelVersion
		}
		r.runRepo.mu.Unlock()
	}
	return true, nil
}

func (r *raceDispatchCommandRepository) MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	if r.beforeQueuedUpdate != nil {
		r.beforeQueuedUpdate()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.updateErr != nil {
		return false, r.updateErr
	}
	incoming := ""
	if data.StudyServiceJobID != nil {
		incoming = strings.TrimSpace(*data.StudyServiceJobID)
	}
	if incoming == "" {
		return false, nil
	}
	attemptID := strings.TrimSpace(data.ID) + ":" + incoming
	if r.store != nil && !r.store.IsNewestAttempt(data.ID, attemptID) {
		return false, nil
	}
	if r.query != nil {
		r.query.mu.Lock()
		defer r.query.mu.Unlock()
		if r.query.job.Status != entity.InferenceIngestionProcessingJobStatusFailed {
			return false, nil
		}
		prior := trimmedPointerValue(r.query.job.StudyServiceJobID)
		if prior != "" && prior == incoming {
			return false, nil
		}
		r.query.job.Status = entity.InferenceIngestionProcessingJobStatusQueued
		r.query.job.StudyServiceJobID = data.StudyServiceJobID
		r.executionUpdates = append(r.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
			ModelVersion: data.ModelVersion, Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID,
		})
		return true, nil
	}
	if r.runRepo == nil {
		return false, nil
	}
	r.runRepo.mu.Lock()
	defer r.runRepo.mu.Unlock()
	if r.runRepo.execution.Status != entity.InferenceIngestionProcessingJobStatusFailed {
		return false, nil
	}
	prior := trimmedPointerValue(r.runRepo.execution.StudyServiceJobID)
	if prior != "" && prior == incoming {
		return false, nil
	}
	r.runRepo.execution.Status = entity.InferenceIngestionProcessingJobStatusQueued
	r.runRepo.execution.StudyServiceJobID = data.StudyServiceJobID
	r.executionUpdates = append(r.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
		ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
		ModelVersion: data.ModelVersion, Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID,
	})
	return true, nil
}

func (r *raceDispatchCommandRepository) CorrelateInferenceIngestionProcessingStudyServiceJob(jobID, studyServiceJobID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runRepo != nil {
		r.runRepo.mu.Lock()
		if trimmedPointerValue(r.runRepo.execution.StudyServiceJobID) == "" {
			ss := strings.TrimSpace(studyServiceJobID)
			r.runRepo.execution.StudyServiceJobID = &ss
		}
		r.runRepo.mu.Unlock()
	}
	if r.query != nil && trimmedPointerValue(r.query.job.StudyServiceJobID) == "" {
		ss := strings.TrimSpace(studyServiceJobID)
		r.query.job.StudyServiceJobID = &ss
	}
	return nil
}

func (r *raceDispatchCommandRepository) MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	studyServiceJobID := ""
	if data.StudyServiceJobID != nil {
		studyServiceJobID = strings.TrimSpace(*data.StudyServiceJobID)
	}
	if strings.TrimSpace(data.ID) == "" || studyServiceJobID == "" {
		return false, nil
	}
	apply := func(job *entity.InferenceIngestionProcessingJob) bool {
		if job.ID != data.ID || job.Status != entity.InferenceIngestionProcessingJobStatusPending {
			return false
		}
		if trimmedPointerValue(job.StudyServiceJobID) != "" {
			return false
		}
		job.Status = entity.InferenceIngestionProcessingJobStatusQueued
		ss := studyServiceJobID
		job.StudyServiceJobID = &ss
		job.ModelVersion = nil
		if data.Modality != nil {
			job.Modality = data.Modality
		}
		return true
	}
	updated := false
	if r.runRepo != nil {
		r.runRepo.mu.Lock()
		updated = apply(&r.runRepo.execution) || updated
		r.runRepo.mu.Unlock()
	}
	if r.query != nil {
		updated = apply(&r.query.job) || updated
	}
	if updated {
		r.executionUpdates = append(r.executionUpdates, repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID: data.ID, Status: entity.InferenceIngestionProcessingJobStatusQueued,
			Modality: data.Modality, StudyServiceJobID: data.StudyServiceJobID, ModelVersion: nil,
		})
	}
	return updated, nil
}

type raceDispatchQueryRepository struct {
	domainRepository.InferenceQueryRepositoryInterface
	mu          sync.Mutex
	candidate   entity.InferenceIngestionCandidate
	job         entity.InferenceIngestionProcessingJob
	runAwareJob entity.InferenceIngestionProcessingJob
	missing     bool
}

func (r *raceDispatchQueryRepository) SelectInferenceIngestionCandidateByID(string) (entity.InferenceIngestionCandidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.candidate, nil
}

func (r *raceDispatchQueryRepository) SelectInferenceIngestionProcessingJobByCandidateModel(string, string) (entity.InferenceIngestionProcessingJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.runAwareJob.ID != "" {
		return r.runAwareJob, nil
	}
	if r.missing || r.job.ID == "" {
		return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
	}
	return r.job, nil
}

func (r *raceDispatchQueryRepository) SelectLegacyInferenceIngestionProcessingJobByCandidateModel(string, string) (entity.InferenceIngestionProcessingJob, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.missing || r.job.ID == "" {
		return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
	}
	if r.job.ProcessingRunID != nil && strings.TrimSpace(*r.job.ProcessingRunID) != "" {
		return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
	}
	job := r.job
	return job, nil
}

type raceDispatchFixtureState struct {
	service   *InferenceCommandService
	store     *memoryActivationLineage
	runRepo   *raceDispatchRunRepository
	cmdRepo   *raceDispatchCommandRepository
	queryRepo *raceDispatchQueryRepository
	docker    *countingDockerSDK
	candidate entity.InferenceIngestionCandidate
	job       entity.InferenceIngestionJob
	request   serviceTypes.DispatchStudyRequest
	response  serviceTypes.DispatchStudyResponse
}

func (f *raceDispatchFixtureState) sealUnknownTerminal(job entity.InferenceIngestionProcessingJob) {
	ssJob := trimmedPointerValue(job.StudyServiceJobID)
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	key := job.TenantID + "/" + job.ID
	if existing, ok := f.store.runEvidence[key]; ok && existing.EventType == "human-output" {
		return
	}
	eventID := "evt-" + job.ID
	// Production sealing clears source to NULL. Correlation survives only via
	// medlog_event_attempt_links written atomically with the outbox insert.
	if f.store.eventLinks == nil {
		f.store.eventLinks = map[string]memoryEventAttemptLink{}
	}
	f.store.eventLinks[eventID] = memoryEventAttemptLink{
		EventID: eventID, TenantID: job.TenantID, RunID: job.ID,
		JobID: job.ID, StudyServiceJobID: ssJob, AttemptID: IngestionAttemptID(job.ID, ssJob),
	}
	f.store.runEvidence[key] = infraRepository.PredictionActivationEvidence{
		RunID: job.ID, EventID: eventID, EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
		// source = NULL after sealing — do not retain job_id / study_service_job_id.
	}
	f.store.terminalClinicalEvents++
}

func raceDispatchFixture(t *testing.T, status entity.InferenceIngestionProcessingJobStatus) *raceDispatchFixtureState {
	t.Helper()
	t.Setenv("PACS_SITE_ID", "site-a")
	store := newMemoryActivationLineage()
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-dispatch", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	})
	processingRunID := "run-1"
	executionID := "exec-1"
	fixture := &raceDispatchFixtureState{
		store:  store,
		docker: &countingDockerSDK{},
		candidate: entity.InferenceIngestionCandidate{
			ID: "cand-1", TenantID: "tenant-a", StudyInstanceUID: "study-1", IngestionJobID: "ingestion-1",
		},
		job: entity.InferenceIngestionJob{ID: "ingestion-1", ModelName: "DeepCORO", ModelVersion: "1.0.0"},
		request: serviceTypes.DispatchStudyRequest{
			ProcessingRunID: &processingRunID,
			Modality:        "XA",
			Deployment: &entity.ActiveDeployment{
				TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-dispatch", ActivationSeq: 1,
				ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
			},
		},
		response: serviceTypes.DispatchStudyResponse{JobID: "ss-job-1"},
	}
	runRepo := &raceDispatchRunRepository{
		run: entity.InferenceIngestionProcessingRun{
			ID: processingRunID, TenantID: "tenant-a", StudyInstanceUID: "study-1",
			Phase:      entity.InferenceIngestionProcessingRunPhaseProcessing,
			RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
		},
		execution: entity.InferenceIngestionProcessingJob{
			ID: executionID, ProcessingRunID: &processingRunID, CandidateID: "cand-1",
			TenantID: "tenant-a", ModelName: "DeepCORO", Status: status,
		},
	}
	queryRepo := &raceDispatchQueryRepository{candidate: fixture.candidate}
	cmdRepo := &raceDispatchCommandRepository{query: queryRepo, runRepo: runRepo, store: store}
	runRepo.onTerminal = fixture.sealUnknownTerminal
	cmdRepo.onTerminal = fixture.sealUnknownTerminal
	fixture.runRepo = runRepo
	fixture.cmdRepo = cmdRepo
	fixture.queryRepo = queryRepo
	fixture.service = &InferenceCommandService{
		ActivationLineage:                         store,
		InferenceProcessingRunRepositoryInterface: runRepo,
		InferenceCommandRepositoryInterface:       cmdRepo,
		InferenceQueryRepositoryInterface:         queryRepo,
		DockerSDKInterface:                        fixture.docker,
	}
	return fixture
}

func (f *raceDispatchFixtureState) processingCallback(status, studyServiceJobID string) serviceTypes.HandleStudyServiceProcessingCallback {
	return serviceTypes.HandleStudyServiceProcessingCallback{
		CandidateID:        f.candidate.ID,
		PayloadCandidateID: f.candidate.ID,
		TenantID:           f.candidate.TenantID,
		IngestionJobID:     f.candidate.IngestionJobID,
		ProcessingRunID:    trimmedPointerValue(f.request.ProcessingRunID),
		StudyInstanceUID:   f.candidate.StudyInstanceUID,
		ModelName:          f.job.ModelName,
		ModelVersion:       f.job.ModelVersion,
		Modality:           f.request.Modality,
		Status:             status,
		StudyServiceJobID:  studyServiceJobID,
	}
}

func TestRecordQueuedDispatchBindsAfterEarlyCompletedCallback(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)

	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), f.processingCallback("completed", f.response.JobID))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, f.runRepo.execution.Status)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.Equal(t, entity.ActivationProvenanceUnknown, f.store.runEvidence["tenant-a/exec-1"].Provenance)

	require.NoError(t, f.service.recordQueuedProcessingDispatch(context.Background(), f.candidate, f.job, f.request, f.response))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "exec-1:ss-job-1", f.store.jobBindings[0].AttemptID)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Empty(t, f.cmdRepo.executionUpdates, "must not rewrite terminal status back to queued")

	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.Equal(t, "evt-exec-1", view.EventID)
	require.Equal(t, 1, f.store.terminalClinicalEvents, "sealed unknown event must not be rewritten")
	require.Zero(t, f.docker.Calls())
}

func TestRecordQueuedDispatchBindsAfterEarlyRunningCallback(t *testing.T) {
	// Simulate the post-queued / pre-bind window: status already advanced to
	// queued with study-service correlation, but activation binding is missing.
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusQueued)
	ssJob := f.response.JobID
	f.runRepo.execution.StudyServiceJobID = &ssJob
	require.Empty(t, f.store.jobBindings)

	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), f.processingCallback("running", ssJob))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, entity.InferenceIngestionProcessingJobStatusRunning, f.runRepo.execution.Status)
	require.Zero(t, f.store.terminalClinicalEvents)
	require.Empty(t, f.store.jobBindings, "RUNNING must arrive before activation binding")

	require.NoError(t, f.service.recordQueuedProcessingDispatch(context.Background(), f.candidate, f.job, f.request, f.response))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Empty(t, f.cmdRepo.executionUpdates)

	result, err = f.service.HandleStudyServiceProcessingCallback(context.Background(), f.processingCallback("completed", ssJob))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, 1, f.store.terminalClinicalEvents)

	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Zero(t, f.docker.Calls())
}

func TestRecordQueuedDispatchBindsWhenCallbackBetweenQueuedAndBind(t *testing.T) {
	// Queued status already persisted with study-service correlation, but the
	// activation binding has not landed yet (the historic race window).
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusQueued)
	ssJob := f.response.JobID
	f.runRepo.execution.StudyServiceJobID = &ssJob
	require.Empty(t, f.store.jobBindings)

	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), f.processingCallback("completed", ssJob))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.Empty(t, f.store.jobBindings, "terminal callback arrived before activation binding")
	require.Equal(t, entity.ActivationProvenanceUnknown, f.store.runEvidence["tenant-a/exec-1"].Provenance)

	require.NoError(t, f.service.recordQueuedProcessingDispatch(context.Background(), f.candidate, f.job, f.request, f.response))
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)
	require.Empty(t, f.cmdRepo.executionUpdates)
	require.Empty(t, f.cmdRepo.executionInserts)

	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.Equal(t, "evt-exec-1", view.EventID)
	require.Equal(t, 1, f.store.terminalClinicalEvents, "sealed unknown MedLog event must not be rewritten")
	require.Zero(t, f.docker.Calls())
}

func TestDuplicateDispatchAfterEarlyCompletionIsIdempotent(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)

	result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), f.processingCallback("completed", f.response.JobID))
	require.NoError(t, err)
	require.Equal(t, "applied", result.Outcome)
	require.Equal(t, 1, f.store.terminalClinicalEvents)

	require.NoError(t, f.service.recordQueuedProcessingDispatch(context.Background(), f.candidate, f.job, f.request, f.response))
	require.NoError(t, f.service.recordQueuedProcessingDispatch(context.Background(), f.candidate, f.job, f.request, f.response))
	require.Len(t, f.store.jobBindings, 1)
	require.Empty(t, f.cmdRepo.executionInserts)
	require.Empty(t, f.cmdRepo.executionUpdates)
	require.Equal(t, 1, f.store.terminalClinicalEvents, "duplicate dispatch must not emit another clinical event")
	require.Zero(t, f.docker.Calls())

	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "exec-1")
	require.NoError(t, err)
	require.Equal(t, "act-dispatch", view.ActivationID)
}

func TestNonProcessingRunInsertBindWindowReconcilesEarlyCallback(t *testing.T) {
	f := raceDispatchFixture(t, entity.InferenceIngestionProcessingJobStatusPending)
	f.request.ProcessingRunID = nil
	f.queryRepo.missing = true

	f.cmdRepo.afterInsert = func(inserted repositoryTypes.AddInferenceIngestionProcessingJob) {
		f.queryRepo.mu.Lock()
		f.queryRepo.missing = false
		f.queryRepo.mu.Unlock()
		callback := f.processingCallback("completed", f.response.JobID)
		callback.ProcessingRunID = ""
		result, err := f.service.HandleStudyServiceProcessingCallback(context.Background(), callback)
		require.NoError(t, err)
		require.Equal(t, "applied", result.Outcome)
		require.Equal(t, entity.InferenceIngestionProcessingJobStatusCompleted, f.queryRepo.job.Status)
		require.Equal(t, 1, f.store.terminalClinicalEvents)
		require.Empty(t, f.store.jobBindings, "binding must not exist yet in the insert→bind window")
	}

	require.NoError(t, f.service.recordQueuedProcessingDispatch(context.Background(), f.candidate, f.job, f.request, f.response))
	require.Len(t, f.cmdRepo.executionInserts, 1)
	require.Len(t, f.store.jobBindings, 1)
	require.Equal(t, "act-dispatch", f.store.jobBindings[0].ActivationID)

	jobID := f.cmdRepo.executionInserts[0].ID
	view, err := f.service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", jobID)
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Equal(t, "act-dispatch", view.ActivationID)
	require.Equal(t, 1, f.store.terminalClinicalEvents)
	require.Zero(t, f.docker.Calls())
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
	ctx := lineageReadCtx("tenant-a")

	assertNoInheritance := func(t *testing.T) {
		t.Helper()
		for i := 0; i < 3; i++ {
			view, err := service.LookupPredictionActivation(ctx, "tenant-a", "job-1")
			require.NoError(t, err)
			require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
			require.Empty(t, view.ActivationID)
			require.NotEqual(t, "act-a", view.ActivationID)
			require.Equal(t, "evt-b", view.EventID)
		}
	}

	// Queued / unsealed attempt B: repeated reads never inherit A.
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown, Unsealed: true,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	assertNoInheritance(t)

	// During worker processing before materialization (still unsealed).
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown, Unsealed: true,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	assertNoInheritance(t)

	// Rejected B also stays unknown (no inheritance of A).
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown, Rejected: true,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	assertNoInheritance(t)

	// Explicit unknown for B.
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		Provenance:        entity.ActivationProvenanceUnknown,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	assertNoInheritance(t)

	// After B binds and materializes, repeated reads consistently return B.
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-b", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-b", ActivationSeq: 2,
	}))
	store.runEvidence["tenant-a/job-1"] = infraRepository.PredictionActivationEvidence{
		RunID: "job-1", EventID: "evt-b", EventType: "human-output",
		ActivationID: "act-b", RegistrationID: "reg-1",
		Provenance:        entity.ActivationProvenanceTrusted,
		StudyServiceJobID: "ss-b", SourceJobID: "job-1",
	}
	for i := 0; i < 3; i++ {
		view, err := service.LookupPredictionActivation(ctx, "tenant-a", "job-1")
		require.NoError(t, err)
		require.Equal(t, "act-b", view.ActivationID)
		require.NotEqual(t, "act-a", view.ActivationID)
		require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	}
}

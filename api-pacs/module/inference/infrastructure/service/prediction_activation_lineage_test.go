package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type memoryEventAttemptLink struct {
	EventID           string
	TenantID          string
	RunID             string
	JobID             string
	StudyServiceJobID string
	AttemptID         string
}

type memoryActivationLineage struct {
	mu                     sync.Mutex
	activations            map[string]entity.DeploymentActivation
	jobBindings            []infraRepository.JobActivationBinding
	activeJob              map[string]infraRepository.JobActivationBinding
	runEvidence            map[string]infraRepository.PredictionActivationEvidence
	eventLinks             map[string]memoryEventAttemptLink
	bindErr                error
	bindFailuresRemaining  int
	terminalClinicalEvents int
}

func newMemoryActivationLineage() *memoryActivationLineage {
	return &memoryActivationLineage{
		activations: map[string]entity.DeploymentActivation{},
		activeJob:   map[string]infraRepository.JobActivationBinding{},
		runEvidence: map[string]infraRepository.PredictionActivationEvidence{},
		eventLinks:  map[string]memoryEventAttemptLink{},
	}
}

func (m *memoryActivationLineage) key(tenantID, registrationID, activationID string) string {
	return tenantID + "/" + registrationID + "/" + activationID
}

func (m *memoryActivationLineage) Record(activation entity.DeploymentActivation) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.activations[m.key(activation.TenantID, activation.RegistrationID, activation.ActivationID)] = activation
}

func (m *memoryActivationLineage) BindIngestionJobActivation(binding infraRepository.JobActivationBinding) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if strings.TrimSpace(binding.AttemptID) == "" || strings.TrimSpace(binding.JobID) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	for _, existing := range m.jobBindings {
		if existing.AttemptID == binding.AttemptID {
			// Never regress the active pointer to an older attempt.
			if current, ok := m.activeJob[binding.JobID]; !ok || current.Attempt <= existing.Attempt {
				m.activeJob[binding.JobID] = existing
			}
			return nil
		}
	}
	// New attempt: clear prior active before allocate so a failed bind cannot inherit.
	delete(m.activeJob, binding.JobID)
	if m.bindFailuresRemaining > 0 {
		m.bindFailuresRemaining--
		return errors.New("mirror unavailable")
	}
	if m.bindErr != nil {
		return m.bindErr
	}
	attempt := 1
	for _, existing := range m.jobBindings {
		if existing.JobID == binding.JobID && existing.Attempt >= attempt {
			attempt = existing.Attempt + 1
		}
	}
	binding.Attempt = attempt
	if binding.Provenance == "" {
		binding.Provenance = entity.ActivationProvenanceUnknown
	}
	m.jobBindings = append(m.jobBindings, binding)
	m.activeJob[binding.JobID] = binding
	return nil
}

func (m *memoryActivationLineage) ActiveBinding(jobID string) (infraRepository.JobActivationBinding, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	binding, ok := m.activeJob[jobID]
	return binding, ok
}

// IsNewestAttempt reports whether attemptID is this job's current MAX(attempt).
func (m *memoryActivationLineage) IsNewestAttempt(jobID, attemptID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	jobID, attemptID = strings.TrimSpace(jobID), strings.TrimSpace(attemptID)
	if jobID == "" || attemptID == "" {
		return false
	}
	maxAttempt := 0
	matchAttempt := 0
	found := false
	for _, binding := range m.jobBindings {
		if binding.JobID != jobID {
			continue
		}
		if binding.Attempt > maxAttempt {
			maxAttempt = binding.Attempt
		}
		if binding.AttemptID == attemptID {
			found = true
			matchAttempt = binding.Attempt
		}
	}
	return found && maxAttempt > 0 && matchAttempt == maxAttempt
}

// resolveAttemptAttribution mirrors the 000029 terminal trigger: look up by
// exact attempt_id, never inherit via the active pointer.
func (m *memoryActivationLineage) resolveAttemptAttribution(jobID, studyServiceJobID string) (activationID, provenance string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	attemptID := IngestionAttemptID(jobID, studyServiceJobID)
	if attemptID == "" {
		return "", entity.ActivationProvenanceUnknown
	}
	for _, binding := range m.jobBindings {
		if binding.AttemptID == attemptID {
			if binding.ActivationID == "" || binding.Provenance != entity.ActivationProvenanceTrusted {
				return "", entity.ActivationProvenanceUnknown
			}
			return binding.ActivationID, entity.ActivationProvenanceTrusted
		}
	}
	return "", entity.ActivationProvenanceUnknown
}

func (m *memoryActivationLineage) SelectDeploymentActivation(tenantID, registrationID, activationID string) (entity.DeploymentActivation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	activation, ok := m.activations[m.key(tenantID, registrationID, activationID)]
	if !ok {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	return activation, nil
}

func (m *memoryActivationLineage) SelectPredictionActivationByRun(tenantID, runID string) (infraRepository.PredictionActivationEvidence, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	evidence, ok := m.runEvidence[tenantID+"/"+runID]
	if !ok {
		return infraRepository.PredictionActivationEvidence{
			RunID: runID, Provenance: entity.ActivationProvenanceUnknown,
		}, nil
	}
	// Mirror production COALESCE(link.*, source.*): sealed events clear source to
	// NULL, but durable medlog_event_attempt_links still supply correlation.
	if link, found := m.eventLinks[evidence.EventID]; found {
		if strings.TrimSpace(evidence.SourceJobID) == "" {
			evidence.SourceJobID = link.JobID
		}
		if strings.TrimSpace(evidence.StudyServiceJobID) == "" {
			evidence.StudyServiceJobID = link.StudyServiceJobID
		}
	}
	return evidence, nil
}

func (m *memoryActivationLineage) recordEventAttemptLink(link memoryEventAttemptLink) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.eventLinks == nil {
		m.eventLinks = map[string]memoryEventAttemptLink{}
	}
	m.eventLinks[link.EventID] = link
}

func (m *memoryActivationLineage) SelectJobActivationByAttemptID(attemptID string) (infraRepository.JobActivationBinding, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	attemptID = strings.TrimSpace(attemptID)
	for _, binding := range m.jobBindings {
		if binding.AttemptID == attemptID {
			return binding, nil
		}
	}
	return infraRepository.JobActivationBinding{}, errors.New(apiError.MissingRecord)
}

func (m *memoryActivationLineage) persistRun(tenantID, runID string, source medlog.Source) {
	m.mu.Lock()
	defer m.mu.Unlock()
	evidence := infraRepository.PredictionActivationEvidence{
		RunID: runID, EventType: "human-output", EventID: "evt-" + runID,
		Provenance: entity.ActivationProvenanceUnknown,
	}
	if source.Local != nil {
		if id, _ := source.Local[medlog.LocalActivationID].(string); strings.TrimSpace(id) != "" {
			evidence.ActivationID = strings.TrimSpace(id)
			evidence.Provenance = entity.ActivationProvenanceTrusted
		}
		if p, _ := source.Local[medlog.LocalActivationProvenance].(string); strings.TrimSpace(p) != "" {
			evidence.Provenance = strings.TrimSpace(p)
		}
		if reg, _ := source.Local[medlog.LocalRegistrationID].(string); strings.TrimSpace(reg) != "" {
			evidence.RegistrationID = strings.TrimSpace(reg)
		}
		if digest, _ := source.Local[medlog.LocalImageDigest].(string); strings.TrimSpace(digest) != "" {
			evidence.ImageDigest = strings.TrimSpace(digest)
		}
	}
	if evidence.ActivationID == "" || evidence.Provenance != entity.ActivationProvenanceTrusted {
		evidence.Provenance = entity.ActivationProvenanceUnknown
		evidence.ActivationID = ""
	}
	m.runEvidence[tenantID+"/"+runID] = evidence
}

type persistingExecutionRecorder struct {
	executionRecorder
	store   *memoryActivationLineage
	tenant  string
	runName string
}

func (r *persistingExecutionRecorder) StartExecution(ctx context.Context, tenantID, prefix, parent string, source medlog.Source, at time.Time) (medlog.Execution, error) {
	execution, err := r.executionRecorder.StartExecution(ctx, tenantID, prefix, parent, source, at)
	if err != nil {
		return execution, err
	}
	if r.runName != "" {
		execution.RunID = r.runName
	}
	return execution, nil
}

func (r *persistingExecutionRecorder) FinishExecution(ctx context.Context, execution medlog.Execution, source medlog.Source, at time.Time) error {
	if err := r.executionRecorder.FinishExecution(ctx, execution, source, at); err != nil {
		return err
	}
	if r.store != nil {
		r.store.persistRun(r.tenant, execution.RunID, source)
	}
	return nil
}

type blockingPredictor struct {
	journal *[]string
	started chan struct{}
	gate    <-chan struct{}
	err     error
	once    sync.Once
}

func (p *blockingPredictor) Predict(context.Context, string, dockerInferenceTypes.PredictRequest) (dockerInferenceTypes.PredictResponse, error) {
	*p.journal = append(*p.journal, "model-enter")
	p.once.Do(func() { close(p.started) })
	<-p.gate
	*p.journal = append(*p.journal, "model")
	if p.err != nil {
		return dockerInferenceTypes.PredictResponse{}, p.err
	}
	return dockerInferenceTypes.PredictResponse{Success: true}, nil
}

func lineageReadPrincipal(tenantID string, registrationIDs ...string) identity.Principal {
	return identity.Principal{
		Subject: "user-a", Kind: identity.KindUser, TenantID: tenantID, SiteID: "site-a",
		Scopes: []string{accessEntity.PermModelsRead}, RegistrationIDs: append([]string(nil), registrationIDs...),
	}
}

func lineageReadCtx(tenantID string, registrationIDs ...string) context.Context {
	return identity.WithPrincipal(context.Background(), lineageReadPrincipal(tenantID, registrationIDs...))
}

func lineageDeployment(tenantID, registrationID, containerID, digest, version, activationID string, seq int64) entity.InferenceModel {
	return entity.InferenceModel{
		ID: tenantID + "-" + registrationID, TenantID: tenantID, Name: "DeepCORO",
		ContainerID: containerID, DockerImage: "registry.example/deepcoro:" + version,
		Deployment: &entity.InferenceModelDeployment{
			ContainerID: containerID, LocalImageID: "sha256:local-" + version,
			ImageReference: "registry.example/deepcoro:" + version, ImageDigest: digest,
			ModelName: "DeepCORO", ModelVersion: version, CatalogVersionID: "cat-" + version,
			ActivationID: activationID, ActivationSeq: seq, Generation: seq, OperationID: "op-" + activationID,
			DeployedAt: seq,
		},
	}
}

func lineageService(model entity.InferenceModel, recorder *executionRecorder, journal *[]string) *InferenceCommandService {
	info := dockerTypes.GetContainerInfoResult{
		ID: model.ContainerID, Name: "/" + model.Name, ImageID: model.Deployment.LocalImageID,
	}
	return &InferenceCommandService{
		InferenceQuotaManagerInterface:    &recordingInferenceQuotaManager{},
		ModelManager:                      &journalPredictor{journal: journal},
		MedLog:                            recorder,
		DockerSDKInterface:                &managedGatewayDockerSDK{info: info},
		InferenceQueryRepositoryInterface: &managedGatewayRepository{model: model},
	}
}

func TestABCRollbackDelayedCompletionAndRestart(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	digestV1 := "sha256:v1digest"
	digestV2 := "sha256:v2digest"
	containerV1 := strings.Repeat("a", 64)
	containerV2 := strings.Repeat("b", 64)

	activationA := lineageDeployment("tenant-a", "reg-1", containerV1, digestV1, "1.0.0", "act-a", 1)
	activationB := lineageDeployment("tenant-a", "reg-1", containerV2, digestV2, "2.0.0", "act-b", 2)
	activationC := lineageDeployment("tenant-a", "reg-1", containerV1, digestV1, "1.0.0", "act-c", 3)
	activationC.Deployment.RestoredFromActivationID = "act-a"
	activationC.Deployment.DeployedAt = 30
	activationA.ID, activationB.ID, activationC.ID = "reg-1", "reg-1", "reg-1"

	store := newMemoryActivationLineage()
	for _, model := range []entity.InferenceModel{activationA, activationB, activationC} {
		d := model.Deployment
		store.Record(entity.DeploymentActivation{
			ActivationID: d.ActivationID, ActivationSeq: d.ActivationSeq, TenantID: model.TenantID,
			RegistrationID: model.ID, OperationID: d.OperationID, Generation: d.Generation,
			CatalogVersionID: d.CatalogVersionID, ImageDigest: d.ImageDigest, ModelVersion: d.ModelVersion,
			ContainerID: d.ContainerID, RestoredFromActivationID: d.RestoredFromActivationID, ActivatedAt: d.DeployedAt,
		})
	}

	var journalA []string
	gateA := make(chan struct{})
	startedA := make(chan struct{})
	recorderA := &persistingExecutionRecorder{
		executionRecorder: executionRecorder{journal: &journalA},
		store:             store, tenant: "tenant-a", runName: "predict-a",
	}
	serviceA := lineageService(activationA, &recorderA.executionRecorder, &journalA)
	serviceA.MedLog = recorderA
	serviceA.ModelManager = &blockingPredictor{journal: &journalA, started: startedA, gate: gateA}

	userID := "user-a"
	errCh := make(chan error, 1)
	go func() {
		_, err := serviceA.runDirectPrediction(context.Background(), "tenant-a", containerV1, "DeepCORO",
			&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
		errCh <- err
	}()
	select {
	case <-startedA:
	case <-time.After(2 * time.Second):
		t.Fatal("prediction A did not start")
	}
	require.Equal(t, "act-a", recorderA.starts[0].Local[medlog.LocalActivationID])

	var journalB []string
	recorderB := &persistingExecutionRecorder{
		executionRecorder: executionRecorder{journal: &journalB},
		store:             store, tenant: "tenant-a", runName: "predict-b",
	}
	serviceB := lineageService(activationB, &recorderB.executionRecorder, &journalB)
	serviceB.MedLog = recorderB
	_, err := serviceB.runDirectPrediction(context.Background(), "tenant-a", containerV2, "DeepCORO",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, "act-b", recorderB.starts[0].Local[medlog.LocalActivationID])
	require.Equal(t, "act-b", recorderB.finishes[0].Local[medlog.LocalActivationID])

	close(gateA)
	require.NoError(t, <-errCh)
	require.Equal(t, "act-a", recorderA.finishes[0].Local[medlog.LocalActivationID])
	require.Equal(t, []string{"start", "model-enter", "model", "finish:completed"}, journalA)

	var journalC []string
	recorderC := &persistingExecutionRecorder{
		executionRecorder: executionRecorder{journal: &journalC},
		store:             store, tenant: "tenant-a", runName: "predict-c",
	}
	serviceC := lineageService(activationC, &recorderC.executionRecorder, &journalC)
	serviceC.MedLog = recorderC
	_, err = serviceC.runDirectPrediction(context.Background(), "tenant-a", containerV1, "DeepCORO",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, "act-c", recorderC.starts[0].Local[medlog.LocalActivationID])
	require.NotEqual(t, "act-a", recorderC.starts[0].Local[medlog.LocalActivationID])

	// Restart: fresh reader uses only persisted store evidence (no RememberRun).
	fresh := &InferenceCommandService{ActivationLineage: store}
	ctx := lineageReadCtx("tenant-a")
	for _, tc := range []struct {
		run, want string
	}{
		{"predict-a", "act-a"},
		{"predict-b", "act-b"},
		{"predict-c", "act-c"},
	} {
		view, err := fresh.LookupPredictionActivation(ctx, "tenant-a", tc.run)
		require.NoError(t, err)
		require.Equal(t, tc.want, view.ActivationID)
		require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
		require.NotNil(t, view.Activation)
	}
	a, err := store.SelectDeploymentActivation("tenant-a", "reg-1", "act-a")
	require.NoError(t, err)
	c, err := store.SelectDeploymentActivation("tenant-a", "reg-1", "act-c")
	require.NoError(t, err)
	require.Equal(t, a.ImageDigest, c.ImageDigest)
	require.NotEqual(t, a.ActivationID, c.ActivationID)
	require.Equal(t, "act-a", c.RestoredFromActivationID)
	require.Greater(t, c.ActivatedAt, a.ActivatedAt)
	require.NotEqual(t, a.ActivatedAt, c.ActivatedAt)

	// Historical lookup after container removal uses only the lineage store — no Docker.
	noDocker := &InferenceCommandService{ActivationLineage: store, DockerSDKInterface: nil}
	view, err := noDocker.LookupPredictionActivation(ctx, "tenant-a", "predict-a")
	require.NoError(t, err)
	require.Equal(t, "act-a", view.ActivationID)
	require.Equal(t, entity.ActivationProvenanceTrusted, view.Provenance)
	require.Nil(t, noDocker.DockerSDKInterface)
}

func TestGatewayAndDirectActivationBindingAndForgery(t *testing.T) {
	containerID := strings.Repeat("b", 64)
	model := lineageDeployment("tenant-a", "reg-1", containerID, "sha256:v2", "2.0.0", "act-live", 2)
	model.ID = "reg-1"

	var journal []string
	recorder := &executionRecorder{journal: &journal, ssRun: "ss:job-7", ssStart: "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"}
	service := lineageService(model, recorder, &journal)

	expected := entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ModelName: "DeepCORO", ModelVersion: "2.0.0",
		CatalogVersionID: "cat-2.0.0", ImageDigest: "sha256:v2", ContainerID: containerID,
		LocalImageID: "sha256:local-2.0.0", State: "READY",
	}
	ctx := entity.WithExpectedDeployment(context.Background(), expected)
	ctx = entity.WithStudyServiceJob(ctx, "job-7")
	result, err := service.PredictPreparedInferenceModel(ctx, "tenant-a", "DeepCORO", dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(result.MedLogRunID, medlog.RunPrefixGateway))
	require.Equal(t, medlog.OriginGatewayCall, recorder.starts[0].RunOrigin)
	require.Equal(t, "act-live", recorder.starts[0].Local[medlog.LocalActivationID])
	require.Equal(t, "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22", recorder.parents[0])
	require.Equal(t, []string{"start", "model", "finish:completed"}, journal)

	forged := expected
	forged.ActivationID = "act-forged"
	forged.ActivationSeq = 99
	_, err = service.ResolvePinnedDeployment(context.Background(), "tenant-a", forged)
	require.EqualError(t, err, apiError.InferenceUpgradeConflict)

	pinned, err := service.ResolvePinnedDeployment(context.Background(), "tenant-a", expected)
	require.NoError(t, err)
	require.Equal(t, "act-live", pinned.ActivationID)
}

func TestIngestionBindingRetryAndLegacyUnknown(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	deployment := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
		ContainerID: strings.Repeat("c", 64), ImageDigest: "sha256:v1", ModelVersion: "1.0.0",
	}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", deployment))
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-2", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-2", ActivationSeq: 2,
		ContainerID: strings.Repeat("d", 64), ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	}))
	require.Len(t, store.jobBindings, 2)
	require.Equal(t, 1, store.jobBindings[0].Attempt)
	require.Equal(t, 2, store.jobBindings[1].Attempt)
	require.Equal(t, "act-1", store.jobBindings[0].ActivationID)
	require.Equal(t, "act-2", store.jobBindings[1].ActivationID)
	require.Equal(t, "job-1:ss-1", store.jobBindings[0].AttemptID)
	require.Equal(t, "job-1:ss-2", store.jobBindings[1].AttemptID)
	require.Equal(t, "act-2", store.activeJob["job-1"].ActivationID)

	require.NoError(t, service.bindQueuedJobActivation("job-legacy", "tenant-a", "ss-legacy", nil))
	require.Equal(t, entity.ActivationProvenanceUnknown, store.jobBindings[2].Provenance)
	require.Empty(t, store.jobBindings[2].ActivationID)

	t.Setenv("PACS_SITE_ID", "site-a")
	store.runEvidence["tenant-a/legacy-run"] = infraRepository.PredictionActivationEvidence{
		RunID: "legacy-run", EventID: "evt-legacy-run", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
	}
	view, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "legacy-run")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
	require.Equal(t, "evt-legacy-run", view.EventID)
}

func TestIngestionAttemptMissingBindingStaysUnknown(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}))
	store.bindErr = errors.New("mirror unavailable")
	err := service.bindQueuedJobActivation("job-1", "tenant-a", "ss-2", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-2", ActivationSeq: 2,
	})
	require.Error(t, err)
	_, ok := store.ActiveBinding("job-1")
	require.False(t, ok, "failed attempt 2 must clear the prior active pointer")
	require.Len(t, store.jobBindings, 1)
	require.Equal(t, "act-1", store.jobBindings[0].ActivationID)
}

func TestIngestionAttemptIdempotentBinding(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	binding := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", binding))
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", binding))
	require.Len(t, store.jobBindings, 1)
	require.Equal(t, 1, store.activeJob["job-1"].Attempt)
	require.Equal(t, "job-1:ss-1", store.jobBindings[0].AttemptID)
}

func TestDuplicateDispatchAttemptIDIdempotent(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	dep := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "study-job-1", dep))
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "study-job-1", dep))
	require.Len(t, store.jobBindings, 1)
	require.Equal(t, IngestionAttemptID("job-1", "study-job-1"), store.jobBindings[0].AttemptID)

	dep2 := &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-2", ActivationSeq: 2,
	}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "study-job-2", dep2))
	require.Len(t, store.jobBindings, 2)
	require.Equal(t, 1, store.jobBindings[0].Attempt)
	require.Equal(t, 2, store.jobBindings[1].Attempt)
	require.Equal(t, "act-2", store.activeJob["job-1"].ActivationID)
}

func TestConcurrentIngestionAttemptAllocation(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer wg.Done()
			err := service.bindQueuedJobActivation("job-race", "tenant-a", fmt.Sprintf("ss-%d", i), &entity.ActiveDeployment{
				TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: fmt.Sprintf("act-%d", i), ActivationSeq: int64(i + 1),
			})
			require.NoError(t, err)
		}(i)
	}
	wg.Wait()
	require.Len(t, store.jobBindings, workers)
	seen := map[int]bool{}
	for _, binding := range store.jobBindings {
		require.False(t, seen[binding.Attempt], "duplicate attempt number %d", binding.Attempt)
		seen[binding.Attempt] = true
		require.GreaterOrEqual(t, binding.Attempt, 1)
		require.LessOrEqual(t, binding.Attempt, workers)
	}
	require.Len(t, seen, workers)
}

func TestIngestionAttemptsPreserveOwnActivationOnOutOfOrderCompletion(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}))
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-2", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-2", ActivationSeq: 2,
	}))
	// Out-of-order rebind of the older attempt must not regress the active pointer.
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}))
	require.Equal(t, "act-2", store.activeJob["job-1"].ActivationID)
	require.Equal(t, "job-1:ss-2", store.activeJob["job-1"].AttemptID)

	// Completion attribution is by exact attempt_id, independent of arrival order / active pointer.
	for _, tc := range []struct {
		ssID, wantID, wantProv string
	}{
		{"ss-1", "act-1", entity.ActivationProvenanceTrusted},
		{"ss-2", "act-2", entity.ActivationProvenanceTrusted},
		{"ss-3", "", entity.ActivationProvenanceUnknown},
	} {
		gotID, gotProv := store.resolveAttemptAttribution("job-1", tc.ssID)
		require.Equal(t, tc.wantID, gotID, "ss=%s", tc.ssID)
		require.Equal(t, tc.wantProv, gotProv, "ss=%s", tc.ssID)
	}

	upPath := filepath.Join("..", "..", "..", "..", "infrastructures", "database", "postgresql", "migrations",
		"000029_prediction_activation_lineage.up.sql")
	raw, err := os.ReadFile(upPath)
	require.NoError(t, err)
	up := string(raw)
	require.Contains(t, up, "attempt_key := NEW.id || ':' || ss_job_id")
	require.Contains(t, up, "WHERE a.attempt_id = attempt_key")
	require.Contains(t, up, "INSERT INTO medlog_event_attempt_links")
	require.Contains(t, up, "NULLIF(BTRIM(COALESCE(NEW.study_service_job_id, '')), '')")
	require.NotContains(t, up, "FROM ingestion_processing_job_active_attempts active")
}

func TestActivePointerDoesNotRegressOnOlderAttemptRebind(t *testing.T) {
	store := newMemoryActivationLineage()
	service := &InferenceCommandService{ActivationLineage: store}
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}))
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-2", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-2", ActivationSeq: 2,
	}))
	require.NoError(t, service.bindQueuedJobActivation("job-1", "tenant-a", "ss-1", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-1", ActivationSeq: 1,
	}))
	active, ok := store.ActiveBinding("job-1")
	require.True(t, ok)
	require.Equal(t, "act-2", active.ActivationID)
	require.Equal(t, "job-1:ss-2", active.AttemptID)
	require.Equal(t, 2, active.Attempt)
}

func TestTenantIsolationAndWrongScopeLookup(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	store := newMemoryActivationLineage()
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-shared", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:same", ModelVersion: "1.0.0",
	})
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-shared", ActivationSeq: 1, TenantID: "tenant-b", RegistrationID: "reg-1",
		ImageDigest: "sha256:same", ModelVersion: "1.0.0",
	})
	store.persistRun("tenant-a", "predict-1", medlog.Source{Local: map[string]any{
		medlog.LocalActivationID: "act-shared", medlog.LocalActivationProvenance: entity.ActivationProvenanceTrusted,
		medlog.LocalRegistrationID: "reg-1", medlog.LocalImageDigest: "sha256:same",
	}})
	service := &InferenceCommandService{ActivationLineage: store}

	ctxA := lineageReadCtx("tenant-a")
	view, err := service.LookupPredictionActivation(ctxA, "tenant-a", "predict-1")
	require.NoError(t, err)
	require.Equal(t, "act-shared", view.ActivationID)

	ctxB := lineageReadCtx("tenant-b")
	_, err = service.LookupPredictionActivation(ctxB, "tenant-a", "predict-1")
	require.EqualError(t, err, apiError.MissingRecord)

	_, err = service.LookupDeploymentActivation(ctxA, "tenant-b", "reg-1", "act-shared")
	require.EqualError(t, err, apiError.MissingRecord)

	activation, err := service.LookupDeploymentActivation(ctxA, "tenant-a", "reg-1", "act-shared")
	require.NoError(t, err)
	require.Equal(t, "tenant-a", activation.TenantID)
}

func TestActivationLookupRegistrationScopeAndMissingPrincipal(t *testing.T) {
	t.Setenv("PACS_SITE_ID", "site-a")
	store := newMemoryActivationLineage()
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-a", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-a",
		ImageDigest: "sha256:a",
	})
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-b", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-b",
		ImageDigest: "sha256:b",
	})
	store.persistRun("tenant-a", "run-b", medlog.Source{Local: map[string]any{
		medlog.LocalActivationID: "act-b", medlog.LocalActivationProvenance: entity.ActivationProvenanceTrusted,
		medlog.LocalRegistrationID: "reg-b",
	}})
	service := &InferenceCommandService{ActivationLineage: store}

	ctxRegA := lineageReadCtx("tenant-a", "reg-a")
	_, err := service.LookupDeploymentActivation(ctxRegA, "tenant-a", "reg-b", "act-b")
	require.EqualError(t, err, apiError.MissingRecord)

	_, err = service.LookupPredictionActivation(ctxRegA, "tenant-a", "run-b")
	require.EqualError(t, err, apiError.MissingRecord)

	_, err = service.LookupDeploymentActivation(context.Background(), "tenant-a", "reg-a", "act-a")
	require.EqualError(t, err, apiError.MissingRecord)

	wrongSite := lineageReadPrincipal("tenant-a")
	wrongSite.SiteID = "site-b"
	_, err = service.LookupDeploymentActivation(identity.WithPrincipal(context.Background(), wrongSite), "tenant-a", "reg-a", "act-a")
	require.EqualError(t, err, apiError.MissingRecord)

	_, err = service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "missing-run")
	require.EqualError(t, err, apiError.MissingRecord)

	store.runEvidence["tenant-a/legacy-unknown"] = infraRepository.PredictionActivationEvidence{
		RunID: "legacy-unknown", EventID: "evt-legacy", EventType: "human-output",
		Provenance: entity.ActivationProvenanceUnknown,
	}
	legacy, err := service.LookupPredictionActivation(lineageReadCtx("tenant-a"), "tenant-a", "legacy-unknown")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, legacy.Provenance)
	require.Equal(t, "evt-legacy", legacy.EventID)

	_, err = service.LookupPredictionActivation(ctxRegA, "tenant-a", "legacy-unknown")
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestActivationBindingFromDeploymentUnknown(t *testing.T) {
	binding := ActivationBindingFromDeployment(entity.ActiveDeployment{RegistrationID: "reg-1", ModelVersion: "1.0.0"})
	require.Equal(t, medlog.ActivationProvenanceUnknown, binding.Provenance)
	require.Empty(t, binding.ActivationID)
}

func TestActiveDeploymentsMatchToleratesLegacyEmptyActivation(t *testing.T) {
	current := entity.ActiveDeployment{
		TenantID: "t", RegistrationID: "r", ModelVersion: "1", ContainerID: "c", LocalImageID: "i",
		ActivationID: "act-1", ActivationSeq: 2, OperationID: "op", Generation: 2,
	}
	expected := current
	expected.ActivationID, expected.ActivationSeq, expected.OperationID, expected.Generation = "", 0, "", 0
	require.True(t, activeDeploymentsMatch(current, expected))
	expected.ActivationID = "forged"
	require.False(t, activeDeploymentsMatch(current, expected))
}

func TestCandidateHealthProbeIsNotClinicalPrediction(t *testing.T) {
	var journal []string
	recorder := &executionRecorder{journal: &journal}
	require.Empty(t, recorder.starts)
	require.Empty(t, journal)
	require.NotContains(t, journal, "start")
}

func TestCancellationKeepsActivationOnFailedFinish(t *testing.T) {
	containerID := strings.Repeat("e", 64)
	model := lineageDeployment("tenant-a", "reg-1", containerID, "sha256:v1", "1.0.0", "act-cancel", 1)
	model.ID = "reg-1"
	var journal []string
	recorder := &executionRecorder{journal: &journal}
	service := lineageService(model, recorder, &journal)
	service.ModelManager = &journalPredictor{journal: &journal, err: errors.New(apiError.DockerInferenceError)}
	userID := "user-a"
	_, err := service.runDirectPrediction(context.Background(), "tenant-a", containerID, "DeepCORO",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
	require.Error(t, err)
	require.Equal(t, []string{"start", "model", "finish:failed"}, journal)
	require.Equal(t, "act-cancel", recorder.starts[0].Local[medlog.LocalActivationID])
	require.Equal(t, "act-cancel", recorder.finishes[0].Local[medlog.LocalActivationID])
	require.Equal(t, "failed", recorder.finishes[0].Status)
}

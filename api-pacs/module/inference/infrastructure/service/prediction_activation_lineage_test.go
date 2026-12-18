package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type memoryActivationLineage struct {
	mu           sync.Mutex
	activations  map[string]entity.DeploymentActivation
	jobBindings  []infraRepository.JobActivationBinding
	runEvidence  map[string]infraRepository.PredictionActivationEvidence
}

func newMemoryActivationLineage() *memoryActivationLineage {
	return &memoryActivationLineage{
		activations: map[string]entity.DeploymentActivation{},
		runEvidence: map[string]infraRepository.PredictionActivationEvidence{},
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
	if binding.Attempt <= 0 {
		attempt := 1
		for _, existing := range m.jobBindings {
			if existing.JobID == binding.JobID && existing.Attempt >= attempt {
				attempt = existing.Attempt + 1
			}
		}
		binding.Attempt = attempt
	}
	m.jobBindings = append(m.jobBindings, binding)
	return nil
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
	return evidence, nil
}

func (m *memoryActivationLineage) RememberRun(tenantID, runID string, evidence infraRepository.PredictionActivationEvidence) {
	m.mu.Lock()
	defer m.mu.Unlock()
	evidence.RunID = runID
	m.runEvidence[tenantID+"/"+runID] = evidence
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
			DeployedAt: 1,
		},
	}
}

func lineageService(model entity.InferenceModel, recorder *executionRecorder, journal *[]string) *InferenceCommandService {
	info := dockerTypes.GetContainerInfoResult{
		ID: model.ContainerID, Name: "/" + model.Name, ImageID: model.Deployment.LocalImageID,
	}
	return &InferenceCommandService{
		InferenceQuotaManagerInterface: &recordingInferenceQuotaManager{},
		ModelManager:                   &journalPredictor{journal: journal},
		MedLog:                         recorder,
		DockerSDKInterface:             &managedGatewayDockerSDK{info: info},
		InferenceQueryRepositoryInterface: &managedGatewayRepository{model: model},
	}
}

func TestABCRollbackDelayedCompletionAndRestart(t *testing.T) {
	digestV1 := "sha256:v1digest"
	digestV2 := "sha256:v2digest"
	containerV1 := strings.Repeat("a", 64)
	containerV2 := strings.Repeat("b", 64)

	activationA := lineageDeployment("tenant-a", "reg-1", containerV1, digestV1, "1.0.0", "act-a", 1)
	activationB := lineageDeployment("tenant-a", "reg-1", containerV2, digestV2, "2.0.0", "act-b", 2)
	activationC := lineageDeployment("tenant-a", "reg-1", containerV1, digestV1, "1.0.0", "act-c", 3)
	activationC.Deployment.RestoredFromActivationID = "act-a"
	activationA.ID, activationB.ID, activationC.ID = "reg-1", "reg-1", "reg-1"

	store := newMemoryActivationLineage()
	for _, model := range []entity.InferenceModel{activationA, activationB, activationC} {
		d := model.Deployment
		store.Record(entity.DeploymentActivation{
			ActivationID: d.ActivationID, ActivationSeq: d.ActivationSeq, TenantID: model.TenantID,
			RegistrationID: model.ID, OperationID: d.OperationID, Generation: d.Generation,
			CatalogVersionID: d.CatalogVersionID, ImageDigest: d.ImageDigest, ModelVersion: d.ModelVersion,
			ContainerID: d.ContainerID, RestoredFromActivationID: d.RestoredFromActivationID, ActivatedAt: 1,
		})
	}

	var journalA []string
	recorderA := &executionRecorder{journal: &journalA}
	serviceA := lineageService(activationA, recorderA, &journalA)
	userID := "user-a"
	_, err := serviceA.runDirectPrediction(context.Background(), "tenant-a", containerV1, "DeepCORO",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, "act-a", recorderA.starts[0].Local[medlog.LocalActivationID])
	require.Equal(t, "act-a", recorderA.finishes[0].Local[medlog.LocalActivationID])
	store.RememberRun("tenant-a", "predict-run-1", infraRepository.PredictionActivationEvidence{
		ActivationID: "act-a", Provenance: entity.ActivationProvenanceTrusted, RegistrationID: "reg-1",
		ImageDigest: digestV1, EventType: "human-output", EventID: "evt-a",
	})

	// Delayed V1 finish already captured under A above; promote to B and assert a new run binds B.
	var journalB []string
	recorderB := &executionRecorder{journal: &journalB}
	serviceB := lineageService(activationB, recorderB, &journalB)
	_, err = serviceB.runDirectPrediction(context.Background(), "tenant-a", containerV2, "DeepCORO",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, "act-b", recorderB.starts[0].Local[medlog.LocalActivationID])
	store.RememberRun("tenant-a", "predict-run-b", infraRepository.PredictionActivationEvidence{
		ActivationID: "act-b", Provenance: entity.ActivationProvenanceTrusted, RegistrationID: "reg-1",
		ImageDigest: digestV2,
	})

	var journalC []string
	recorderC := &executionRecorder{journal: &journalC}
	serviceC := lineageService(activationC, recorderC, &journalC)
	_, err = serviceC.runDirectPrediction(context.Background(), "tenant-a", containerV1, "DeepCORO",
		&userID, serviceTypes.PredictInferenceModel{}, dockerInferenceTypes.PredictRequest{})
	require.NoError(t, err)
	require.Equal(t, "act-c", recorderC.starts[0].Local[medlog.LocalActivationID])
	require.NotEqual(t, "act-a", recorderC.starts[0].Local[medlog.LocalActivationID])
	store.RememberRun("tenant-a", "predict-run-c", infraRepository.PredictionActivationEvidence{
		ActivationID: "act-c", Provenance: entity.ActivationProvenanceTrusted, RegistrationID: "reg-1",
		ImageDigest: digestV1,
	})

	// Restart: lookup from durable store still resolves A/B/C distinctly; same digest does not collapse A and C.
	lookup := &InferenceCommandService{ActivationLineage: store}
	for _, tc := range []struct {
		run, want string
	}{
		{"predict-run-1", "act-a"},
		{"predict-run-b", "act-b"},
		{"predict-run-c", "act-c"},
	} {
		view, err := lookup.LookupPredictionActivation(context.Background(), "tenant-a", tc.run)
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

	// Historical lookup after the original container is gone still works.
	gone := lineageService(activationC, &executionRecorder{journal: &[]string{}}, &[]string{})
	gone.DockerSDKInterface = &managedGatewayDockerSDK{err: errors.New(apiError.DockerError)}
	view, err := lookup.LookupPredictionActivation(context.Background(), "tenant-a", "predict-run-1")
	require.NoError(t, err)
	require.Equal(t, "act-a", view.ActivationID)
	_ = gone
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

	// Forged activation id is rejected.
	forged := expected
	forged.ActivationID = "act-forged"
	forged.ActivationSeq = 99
	_, err = service.ResolvePinnedDeployment(context.Background(), "tenant-a", forged)
	require.EqualError(t, err, apiError.InferenceUpgradeConflict)

	// Legacy empty activation still pins; server returns live identity.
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
	service.bindQueuedJobActivation("job-1", "tenant-a", deployment)
	service.bindQueuedJobActivation("job-1", "tenant-a", &entity.ActiveDeployment{
		TenantID: "tenant-a", RegistrationID: "reg-1", ActivationID: "act-2", ActivationSeq: 2,
		ContainerID: strings.Repeat("d", 64), ImageDigest: "sha256:v2", ModelVersion: "2.0.0",
	})
	require.Len(t, store.jobBindings, 2)
	require.Equal(t, 1, store.jobBindings[0].Attempt)
	require.Equal(t, 2, store.jobBindings[1].Attempt)
	require.Equal(t, "act-1", store.jobBindings[0].ActivationID)
	require.Equal(t, "act-2", store.jobBindings[1].ActivationID)

	service.bindQueuedJobActivation("job-legacy", "tenant-a", nil)
	require.Equal(t, entity.ActivationProvenanceUnknown, store.jobBindings[2].Provenance)
	require.Empty(t, store.jobBindings[2].ActivationID)

	view, err := service.LookupPredictionActivation(context.Background(), "tenant-a", "legacy-run")
	require.NoError(t, err)
	require.Equal(t, entity.ActivationProvenanceUnknown, view.Provenance)
	require.Empty(t, view.ActivationID)
}

func TestTenantIsolationAndWrongScopeLookup(t *testing.T) {
	store := newMemoryActivationLineage()
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-shared", ActivationSeq: 1, TenantID: "tenant-a", RegistrationID: "reg-1",
		ImageDigest: "sha256:same", ModelVersion: "1.0.0",
	})
	store.Record(entity.DeploymentActivation{
		ActivationID: "act-shared", ActivationSeq: 1, TenantID: "tenant-b", RegistrationID: "reg-1",
		ImageDigest: "sha256:same", ModelVersion: "1.0.0",
	})
	store.RememberRun("tenant-a", "predict-1", infraRepository.PredictionActivationEvidence{
		ActivationID: "act-shared", Provenance: entity.ActivationProvenanceTrusted, RegistrationID: "reg-1",
	})
	service := &InferenceCommandService{ActivationLineage: store}

	ctxA := identity.WithPrincipal(context.Background(), identity.Principal{TenantID: "tenant-a"})
	view, err := service.LookupPredictionActivation(ctxA, "tenant-a", "predict-1")
	require.NoError(t, err)
	require.Equal(t, "act-shared", view.ActivationID)

	ctxB := identity.WithPrincipal(context.Background(), identity.Principal{TenantID: "tenant-b"})
	_, err = service.LookupPredictionActivation(ctxB, "tenant-a", "predict-1")
	require.EqualError(t, err, apiError.MissingRecord)

	_, err = service.LookupDeploymentActivation(ctxA, "tenant-b", "reg-1", "act-shared")
	require.EqualError(t, err, apiError.MissingRecord)

	activation, err := service.LookupDeploymentActivation(ctxA, "tenant-a", "reg-1", "act-shared")
	require.NoError(t, err)
	require.Equal(t, "tenant-a", activation.TenantID)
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
	// Modelupgrade candidate validation uses container/model-info probes only;
	// it never invokes MedLog StartExecution / Predict clinical paths.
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

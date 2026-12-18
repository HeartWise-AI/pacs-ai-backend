package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

func validRegistrationReplacement() repositoryTypes.ReplaceInferenceModelRegistration {
	sourceRevision := "source-revision"
	return repositoryTypes.ReplaceInferenceModelRegistration{
		ID:                     "registration-1",
		TenantID:               "tenant-1",
		ExpectedContainerID:    "old-container",
		ExpectedImageReference: "heartwise/model:1.0.0",
		Deployment: entity.InferenceModelDeployment{
			ContainerID:      "new-container",
			CatalogVersionID: "catalog-version",
			ArtifactModelID:  "model-1",
			ImageReference:   "heartwise/model:2.0.0",
			ImageDigest:      "sha256:digest",
			LocalImageID:     "sha256:local",
			ModelVersion:     "2.0.0",
			Provenance: &entity.InferenceModelProvenance{
				SourceRepository: "HeartWise-AI/pacs-ai-backend",
				SourceRevision:   &sourceRevision,
				ModelRepository:  "heartwise/model",
				ModelRevision:    "model-revision",
				WeightsPath:      "weights/model.pt",
				WeightsSHA256:    "weights-digest",
			},
			DeployedAt: time.Now().Unix(),
		},
	}
}

func TestValidateRegistrationReplacementRequiresCompleteDistinctDeployment(t *testing.T) {
	valid := validRegistrationReplacement()
	if err := validateRegistrationReplacement(valid); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name   string
		change func(*repositoryTypes.ReplaceInferenceModelRegistration)
	}{
		{name: "model ID", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.ID = "" }},
		{name: "tenant ID", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.TenantID = "" }},
		{name: "expected container", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.ExpectedContainerID = "" }},
		{name: "expected image", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.ExpectedImageReference = "" }},
		{name: "candidate container", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.ContainerID = "" }},
		{name: "catalog version", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.CatalogVersionID = "" }},
		{name: "artifact model", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.ArtifactModelID = "" }},
		{name: "same container", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) {
			data.Deployment.ContainerID = data.ExpectedContainerID
		}},
		{name: "candidate image", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.ImageReference = "" }},
		{name: "image digest", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.ImageDigest = "" }},
		{name: "local image ID", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.LocalImageID = "" }},
		{name: "model version", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.ModelVersion = "" }},
		{name: "provenance", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.Provenance = nil }},
		{name: "source revision", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) {
			data.Deployment.Provenance.SourceRevision = nil
		}},
		{name: "deployment time", change: func(data *repositoryTypes.ReplaceInferenceModelRegistration) { data.Deployment.DeployedAt = 0 }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			data := validRegistrationReplacement()
			test.change(&data)
			if err := validateRegistrationReplacement(data); err == nil || err.Error() != apiError.InvalidPayload {
				t.Fatalf("invalid replacement returned %v", err)
			}
		})
	}
}

func TestValidateRegistrationRestoreSupportsCompleteAndLegacyBaselines(t *testing.T) {
	replacement := validRegistrationReplacement()
	complete := repositoryTypes.RestoreInferenceModelRegistration{
		ID:                     replacement.ID,
		TenantID:               replacement.TenantID,
		ExpectedContainerID:    replacement.Deployment.ContainerID,
		ExpectedImageReference: replacement.Deployment.ImageReference,
		Previous:               replacement.Deployment,
	}
	complete.Previous.ContainerID = replacement.ExpectedContainerID
	complete.Previous.ImageReference = replacement.ExpectedImageReference
	if persist, err := validateRegistrationRestore(complete); err != nil || !persist {
		t.Fatalf("complete rollback baseline: persist=%v err=%v", persist, err)
	}

	legacy := complete
	legacy.Previous = entity.InferenceModelDeployment{
		ContainerID: replacement.ExpectedContainerID, ImageReference: replacement.ExpectedImageReference,
	}
	if persist, err := validateRegistrationRestore(legacy); err != nil || persist {
		t.Fatalf("legacy rollback baseline: persist=%v err=%v", persist, err)
	}

	partial := legacy
	partial.Previous.ImageDigest = "sha256:unknown"
	if _, err := validateRegistrationRestore(partial); err == nil || err.Error() != apiError.InvalidPayload {
		t.Fatalf("partial rollback baseline returned %v", err)
	}

	sameContainer := legacy
	sameContainer.Previous.ContainerID = sameContainer.ExpectedContainerID
	if _, err := validateRegistrationRestore(sameContainer); err == nil || err.Error() != apiError.InvalidPayload {
		t.Fatalf("same-container rollback returned %v", err)
	}
}

func TestRegisteredDeploymentUsesOnlySnapshotMatchingLiveRegistration(t *testing.T) {
	persisted := &entity.InferenceModelDeployment{
		ContainerID: "active", ImageReference: "heartwise/model:2.0.0", ImageDigest: "sha256:digest",
	}
	current := registeredDeployment(entity.InferenceModel{
		ContainerID: "active", DockerImage: "heartwise/model:2.0.0", Deployment: persisted,
	})
	if current.ImageDigest != persisted.ImageDigest {
		t.Fatalf("matching deployment snapshot was not preserved: %+v", current)
	}

	legacy := registeredDeployment(entity.InferenceModel{
		ContainerID: "manually-replaced", DockerImage: "heartwise/model:3.0.0", Deployment: persisted,
	})
	if legacy.ContainerID != "manually-replaced" || legacy.ImageReference != "heartwise/model:3.0.0" || legacy.ImageDigest != "" {
		t.Fatalf("stale snapshot overrode the live registration: %+v", legacy)
	}
}

func TestValidateCurrentRegistrationRejectsStaleReplacement(t *testing.T) {
	data := validRegistrationReplacement()
	model := entity.InferenceModel{
		TenantID: data.TenantID, ContainerID: data.ExpectedContainerID, DockerImage: data.ExpectedImageReference,
	}
	if err := validateCurrentRegistration(model, data.TenantID, data.ExpectedContainerID, data.ExpectedImageReference); err != nil {
		t.Fatal(err)
	}

	staleContainer := model
	staleContainer.ContainerID = "already-replaced"
	if err := validateCurrentRegistration(staleContainer, data.TenantID, data.ExpectedContainerID, data.ExpectedImageReference); err == nil || err.Error() != apiError.InferenceUpgradeConflict {
		t.Fatalf("stale container returned %v", err)
	}
	staleImage := model
	staleImage.DockerImage = "heartwise/model:other"
	if err := validateCurrentRegistration(staleImage, data.TenantID, data.ExpectedContainerID, data.ExpectedImageReference); err == nil || err.Error() != apiError.InferenceUpgradeConflict {
		t.Fatalf("stale image returned %v", err)
	}
	otherTenant := model
	otherTenant.TenantID = "tenant-2"
	if err := validateCurrentRegistration(otherTenant, data.TenantID, data.ExpectedContainerID, data.ExpectedImageReference); err == nil || err.Error() != apiError.MissingRecord {
		t.Fatalf("cross-tenant registration returned %v", err)
	}
}

type registrationCommandRepository struct {
	domainRepository.InferenceCommandRepositoryInterface
	received        repositoryTypes.ReplaceInferenceModelRegistration
	receivedRestore repositoryTypes.RestoreInferenceModelRegistration
	result          entity.InferenceModelDeployment
	err             error
}

func (repository *registrationCommandRepository) RestoreInferenceModelRegistration(
	_ context.Context,
	data repositoryTypes.RestoreInferenceModelRegistration,
) (entity.InferenceModelDeployment, error) {
	repository.receivedRestore = data
	return repository.result, repository.err
}

func (repository *registrationCommandRepository) ReplaceInferenceModelRegistration(
	_ context.Context,
	data repositoryTypes.ReplaceInferenceModelRegistration,
) (entity.InferenceModelDeployment, entity.InferenceModelDeployment, error) {
	repository.received = data
	return repository.result, data.Deployment, repository.err
}

func TestRegistrationCircuitBreakerDelegatesRollback(t *testing.T) {
	replacement := validRegistrationReplacement()
	data := repositoryTypes.RestoreInferenceModelRegistration{
		ID:                     replacement.ID,
		TenantID:               replacement.TenantID,
		ExpectedContainerID:    replacement.Deployment.ContainerID,
		ExpectedImageReference: replacement.Deployment.ImageReference,
		Previous: entity.InferenceModelDeployment{
			ContainerID: replacement.ExpectedContainerID, ImageReference: replacement.ExpectedImageReference,
		},
	}
	inner := &registrationCommandRepository{}
	decorator := InferenceCommandRepositoryCircuitBreaker{InferenceCommandRepositoryInterface: inner}

	if _, err := decorator.RestoreInferenceModelRegistration(context.Background(), data); err != nil {
		t.Fatal(err)
	}
	if inner.receivedRestore.ID != data.ID || inner.receivedRestore.Previous.ContainerID != data.Previous.ContainerID {
		t.Fatalf("rollback request was not preserved: %+v", inner.receivedRestore)
	}

	inner.err = errors.New(apiError.InferenceUpgradeConflict)
	if _, err := decorator.RestoreInferenceModelRegistration(context.Background(), data); err == nil || err.Error() != apiError.InferenceUpgradeConflict {
		t.Fatalf("rollback error was not preserved: %v", err)
	}
}

func TestRegistrationCircuitBreakerReturnsRollbackBaseline(t *testing.T) {
	data := validRegistrationReplacement()
	baseline := entity.InferenceModelDeployment{ContainerID: data.ExpectedContainerID}
	inner := &registrationCommandRepository{result: baseline}
	decorator := InferenceCommandRepositoryCircuitBreaker{InferenceCommandRepositoryInterface: inner}

	previous, committed, err := decorator.ReplaceInferenceModelRegistration(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	if previous.ContainerID != baseline.ContainerID || inner.received.ID != data.ID {
		t.Fatalf("replacement result was not preserved: %+v", previous)
	}
	if committed.ContainerID != data.Deployment.ContainerID {
		t.Fatalf("committed deployment was not preserved: %+v", committed)
	}

	inner.err = errors.New(apiError.InferenceUpgradeConflict)
	if _, _, err = decorator.ReplaceInferenceModelRegistration(context.Background(), data); err == nil || err.Error() != apiError.InferenceUpgradeConflict {
		t.Fatalf("replacement error was not preserved: %v", err)
	}
}

func TestRollbackDeploymentRetainsPersistedGPUPreference(t *testing.T) {
	model := entity.InferenceModel{ContainerID: "current", DockerImage: "image", PreferredGPUUUID: "GPU-preferred", Deployment: &entity.InferenceModelDeployment{ContainerID: "current", ImageReference: "image"}}
	previous := registeredDeployment(model)
	if previous.GPUUUID != "GPU-preferred" {
		t.Fatal("rollback baseline lost previous placement preference")
	}
	if model.Deployment.GPUUUID != "" {
		t.Fatal("rollback snapshot mutated current registration")
	}
}

func TestRegistrationOfAMovedLocalImageNeedsNoRegistryDigest(t *testing.T) {
	moved := validRegistrationReplacement()
	moved.Deployment.ImageDigest = ""
	if err := validateRegistrationReplacement(moved); err == nil || err.Error() != apiError.InvalidPayload {
		t.Fatalf("a catalog deployment without a digest returned %v", err)
	}
	moved.KeepsRunningImage = true
	if err := validateRegistrationReplacement(moved); err != nil {
		t.Fatalf("a moved local image was refused: %v", err)
	}
	moved.Deployment.LocalImageID = ""
	if err := validateRegistrationReplacement(moved); err == nil {
		t.Fatal("a move must still record the local image it runs")
	}

	// The registration of a hand-deployed local build is the rollback baseline
	// of a move; it must be restorable, with its snapshot kept.
	replacement := validRegistrationReplacement()
	baseline := repositoryTypes.RestoreInferenceModelRegistration{
		ID: replacement.ID, TenantID: replacement.TenantID,
		ExpectedContainerID: replacement.Deployment.ContainerID, ExpectedImageReference: replacement.Deployment.ImageReference,
		Previous: replacement.Deployment,
	}
	baseline.Previous.ContainerID = replacement.ExpectedContainerID
	baseline.Previous.ImageReference = replacement.ExpectedImageReference
	baseline.Previous.ImageDigest = ""
	if persist, err := validateRegistrationRestore(baseline); err != nil || !persist {
		t.Fatalf("local build rollback baseline: persist=%v err=%v", persist, err)
	}
}

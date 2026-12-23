package modelupgrade

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/containerd/errdefs"
	"github.com/distribution/reference"

	api "api-pacs/infrastructures/providers/api/dockerinference/types"
	docker "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/modelmanager"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

type UpgradeStage = entity.InferenceModelDeploymentOperationStage

const (
	UpgradeStageResolveActive  = entity.InferenceModelDeploymentStageResolveActive
	UpgradeStageResolveVersion = entity.InferenceModelDeploymentStageResolveVersion
	UpgradeStagePull           = entity.InferenceModelDeploymentStagePull
	UpgradeStageCreate         = entity.InferenceModelDeploymentStageCreate
	UpgradeStageValidate       = entity.InferenceModelDeploymentStageValidate
	UpgradeStageDrain          = entity.InferenceModelDeploymentStageDrain
	UpgradeStagePrepare        = entity.InferenceModelDeploymentStagePrepare
	UpgradeStageActivate       = entity.InferenceModelDeploymentStageActivate
)

// UpgradeError identifies the failed stage and reports rollback separately.
type UpgradeError struct {
	Stage             UpgradeStage
	Err               error
	RollbackAttempted bool
	RollbackErr       error
}

func (err *UpgradeError) Error() string {
	if err.RollbackErr != nil {
		return fmt.Sprintf("model upgrade failed at %s: %v; rollback: %v", err.Stage, err.Err, err.RollbackErr)
	}
	return fmt.Sprintf("model upgrade failed at %s: %v", err.Stage, err.Err)
}

func (err *UpgradeError) Unwrap() error { return err.Err }

type UpgradeRequest struct {
	OperationID         string
	TargetGPUUUID       string
	ExpectedContainerID string
	TenantID            string
	ModelID             string
	VersionID           string
	// KeepRunningImage makes this a move: the candidate is recreated from the
	// image and configuration of the running container instead of the catalog
	// version, which is then only the reference the running image is compared
	// with. If the running image is no longer present locally the catalog
	// version is deployed as before, unless Automatic is set.
	KeepRunningImage bool
	// Automatic marks a move started by the placement loop rather than by an
	// administrator. It is refused when the model is serving or has waiting
	// requests, and when it could not keep the running image.
	Automatic bool
	OnStage   func(context.Context, UpgradeStage) error
}

type UpgradeResult struct {
	Previous             entity.InferenceModelDeployment
	Active               entity.InferenceModelDeployment
	ContainerName        string
	UpdatedIngestionJobs int
	CleanupWarning       string
	// Image reports, for a move, which image the new container was created from.
	Image *RunningImage
	// ImageSource is "running" when a move kept the running container's image
	// and "registered" when the catalog version was deployed.
	ImageSource string
}

const (
	ImageSourceRunning    = "running"
	ImageSourceRegistered = "registered"
)

// ErrModelBusy refuses an automatic move of a model that is in use.
var ErrModelBusy = modelmanager.ErrModelBusy

// ErrMoveWouldChangeImage refuses an automatic move that could not recreate
// the container from the image it runs.
var ErrMoveWouldChangeImage = errors.New("moving the model would change its image")

// idleDrainer is implemented by a manager that can refuse to drain a model
// that has an admitted or waiting request.
type idleDrainer interface {
	BlockAndDrainIdle(context.Context, string) error
}

type CoordinatorConfig struct {
	DrainTimeout              time.Duration
	RollbackTimeout           time.Duration
	AllowCandidateDeployments bool
	// ConfirmDeployment checks study-service discovery before linked jobs resume.
	ConfirmDeployment func(context.Context, entity.ActiveDeployment) error
	// CheckDiscovery asks study-service, before the model is drained, whether
	// ConfirmDeployment can succeed at all. Its discovery may be disabled.
	CheckDiscovery func(context.Context) error
	Retention      *PredecessorRetention
	// The offline GPU migration owns the stop, network changes and rollback.
	ExternalPredecessorCleanup bool
	// NameHandOverTimeout bounds the name hand-over that ends a move,
	// including the wait for the model's admitted request to finish.
	NameHandOverTimeout time.Duration
	// NameVerifyTimeout bounds the wait for the moved model to answer under
	// its name before the renames are undone.
	NameVerifyTimeout time.Duration
}

type UpgradeDocker interface {
	docker.CandidateDockerSDKInterface
}

type UpgradeAPI interface {
	CandidateAPI
}

type UpgradeValidator interface {
	ValidateImageReference(string, string) (string, error)
	ResolveImage(context.Context, string, string) (ResolvedCandidateImage, error)
	ValidateContainer(context.Context, ValidateCandidateContainer) (ValidatedCandidate, error)
}

type UpgradeManager interface {
	BlockAndDrain(context.Context, string) error
	ReplaceDrained(string, string) error
	PrepareBlocked(context.Context, string) error
	Unblock(string) error
	// RestorePredecessor ends a rollback in one manager step: the candidate is
	// given up and the previous container admits requests again. It reports
	// whether the previous container admits requests.
	RestorePredecessor(ctx context.Context, predecessorID, candidateID string) (bool, error)
}

type UpgradeModelReader interface {
	SelectInferenceModelByID(context.Context, string) (entity.InferenceModel, error)
	ListActiveModelRegistrations(context.Context) ([]entity.InferenceModel, error)
}

type UpgradeVersionReader interface {
	SelectInferenceModelVersion(context.Context, string) (entity.InferenceModelVersion, error)
}

type UpgradeRegistrationRepository interface {
	ReplaceInferenceModelRegistration(
		context.Context,
		repositoryTypes.ReplaceInferenceModelRegistration,
	) (entity.InferenceModelDeployment, error)
	RestoreInferenceModelRegistration(context.Context, repositoryTypes.RestoreInferenceModelRegistration) error
}

type LinkedIngestionJobPropagator interface {
	LoadPaused(context.Context, string) (*IngestionJobPropagationPlan, error)
	HasRunningJobs(context.Context, IngestionJobPropagationRequest) (bool, error)
	PrepareAndDrain(context.Context, IngestionJobPropagationRequest) (*IngestionJobPropagationPlan, error)
	Activate(context.Context, *IngestionJobPropagationPlan) (int, error)
	// Restore ends the pause without the switch. With resumeRunning false the
	// jobs that were running stay paused.
	Restore(ctx context.Context, plan *IngestionJobPropagationPlan, resumeRunning bool) error
}

type UpgradeCoordinator struct {
	docker        UpgradeDocker
	api           UpgradeAPI
	validator     UpgradeValidator
	manager       UpgradeManager
	models        UpgradeModelReader
	versions      UpgradeVersionReader
	registrations UpgradeRegistrationRepository
	ingestionJobs LinkedIngestionJobPropagator
	config        CoordinatorConfig
	now           func() time.Time
	inFlightMu    sync.Mutex
	inFlight      map[string]struct{}
}

func NewUpgradeCoordinator(
	dockerClient UpgradeDocker,
	apiClient UpgradeAPI,
	validator UpgradeValidator,
	manager UpgradeManager,
	models UpgradeModelReader,
	versions UpgradeVersionReader,
	registrations UpgradeRegistrationRepository,
	config CoordinatorConfig,
	ingestionJobs ...LinkedIngestionJobPropagator,
) (*UpgradeCoordinator, error) {
	if dockerClient == nil || apiClient == nil || validator == nil || manager == nil || models == nil || versions == nil || registrations == nil {
		return nil, errors.New("model upgrade coordinator dependencies are required")
	}
	if config.DrainTimeout <= 0 {
		config.DrainTimeout = 5 * time.Minute
	}
	if config.RollbackTimeout <= 0 {
		config.RollbackTimeout = 5 * time.Minute
	}
	if config.NameHandOverTimeout <= 0 {
		config.NameHandOverTimeout = 2 * time.Minute
	}
	if config.NameVerifyTimeout <= 0 {
		config.NameVerifyTimeout = 10 * time.Second
	}
	if len(ingestionJobs) > 1 {
		return nil, errors.New("only one ingestion job propagator may be configured")
	}
	var propagator LinkedIngestionJobPropagator
	if len(ingestionJobs) == 1 {
		propagator = ingestionJobs[0]
	}
	return &UpgradeCoordinator{
		docker: dockerClient, api: apiClient, validator: validator, manager: manager,
		models: models, versions: versions, registrations: registrations, ingestionJobs: propagator,
		config: config, now: time.Now,
		inFlight: make(map[string]struct{}),
	}, nil
}

// Upgrade stages and validates a candidate before closing active admission.
// After the switch commits, stop the drained predecessor but keep it for
// rollback. GPU moves manage their own stop and name hand-over.
func (coordinator *UpgradeCoordinator) Upgrade(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.ModelID = strings.TrimSpace(request.ModelID)
	request.VersionID = strings.TrimSpace(request.VersionID)
	if request.TenantID == "" || request.ModelID == "" || request.VersionID == "" {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New(apiError.InvalidPayload), nil)
	}
	// Staging a candidate can start its process before drain. Do not let an
	// unaccounted startup inventory create another potential GPU consumer.
	if manager, ok := coordinator.manager.(interface {
		Snapshot() modelmanager.Snapshot
	}); ok && !manager.Snapshot().Ready {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, modelmanager.ErrNotReconciled, nil)
	}
	upgradeKey := request.TenantID + "\x00" + request.ModelID
	if !coordinator.beginUpgrade(upgradeKey) {
		return UpgradeResult{}, upgradeFailure(
			UpgradeStageResolveActive, errors.New(apiError.InferenceUpgradeConflict), nil,
		)
	}
	defer coordinator.endUpgrade(upgradeKey)
	if err := reportUpgradeStage(ctx, request, UpgradeStageResolveActive); err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, err, nil)
	}

	registered, err := coordinator.models.SelectInferenceModelByID(ctx, request.ModelID)
	if err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, err, nil)
	}
	if registered.TenantID != request.TenantID {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New(apiError.MissingRecord), nil)
	}
	if request.ExpectedContainerID != "" && registered.ContainerID != request.ExpectedContainerID {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New(apiError.InferenceUpgradeConflict), nil)
	}
	registered.ContainerID = strings.TrimSpace(registered.ContainerID)
	registered.DockerImage = strings.TrimSpace(registered.DockerImage)
	if registered.ContainerID == "" || registered.DockerImage == "" {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New("active registration is incomplete"), nil)
	}
	activeContainer, err := coordinator.docker.GetContainerInfo(ctx, registered.ContainerID)
	bootstrapMissing := errdefs.IsNotFound(err) && registered.Deployment == nil
	if err != nil && !bootstrapMissing {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, err, nil)
	}
	activeName := strings.TrimPrefix(strings.TrimSpace(activeContainer.Name), "/")
	var activeModelInfo api.GetModelInfoResponse
	var version entity.InferenceModelVersion
	versionSelected := false
	if bootstrapMissing {
		// A legacy record can outlive its Docker container. There is no active
		// runtime identity to inspect, so bind recovery to the same image
		// repository and the explicitly selected immutable catalog artifact.
		// Modern registrations retain their deployment snapshot and must use the
		// normal path, even if their container is unexpectedly missing.
		if request.KeepRunningImage || strings.TrimSpace(request.TargetGPUUUID) != "" || strings.TrimSpace(registered.PreferredGPUUUID) != "" {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New(apiError.InferenceUpgradeUnavailable), nil)
		}
		version, err = coordinator.versions.SelectInferenceModelVersion(ctx, request.VersionID)
		if err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveVersion, err, nil)
		}
		version.Normalize()
		if err = version.Validate(); err != nil || version.ID != request.VersionID ||
			version.Status != entity.InferenceModelVersionAvailable ||
			!sameImageRepository(registered.DockerImage, version.ImageReference) {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveVersion, errors.New(apiError.InvalidPayload), nil)
		}
		if version.Channel == entity.InferenceModelVersionCandidate && !coordinator.config.AllowCandidateDeployments {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveVersion, errors.New(apiError.InferenceCandidateDeploymentDisabled), nil)
		}
		versionSelected = true
		activeName = strings.TrimSpace(registered.Name)
		if activeName == "" {
			activeName = version.ModelID
		}
		activeModelInfo.Data.ModelID = version.ModelID
		log.Printf(
			"[model-deployment] event=legacy_missing_bootstrap model_id=%s missing_container=%.12s target_version=%s",
			request.ModelID, registered.ContainerID, version.Version,
		)
	} else {
		if activeContainer.ID != registered.ContainerID || activeName == "" {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New("active container identity does not match registration"), nil)
		}
		activeModelInfo, err = coordinator.api.GetModelInfo(ctx, activeName)
		if err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, err, nil)
		}
	}
	targetGPUUUID := strings.TrimSpace(request.TargetGPUUUID)
	if targetGPUUUID == "" {
		targetGPUUUID = strings.TrimSpace(registered.PreferredGPUUUID)
	}
	if targetGPUUUID != "" {
		var validate func(string, api.ModelResources) error
		if strings.TrimSpace(request.TargetGPUUUID) == "" {
			if preference, ok := coordinator.manager.(interface {
				ValidateGPUPreference(string, api.ModelResources) error
			}); ok {
				validate = preference.ValidateGPUPreference
			}
		}
		if placement, ok := coordinator.manager.(interface {
			ValidateGPUPlacement(string, api.ModelResources) error
		}); ok && validate == nil {
			validate = placement.ValidateGPUPlacement
		}
		if validate == nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, errors.New(apiError.InferenceUpgradeUnavailable), nil)
		}
		if err := validate(targetGPUUUID, activeModelInfo.Data.Resources); err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveActive, err, nil)
		}
	}
	if err = reportUpgradeStage(ctx, request, UpgradeStageResolveVersion); err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageResolveVersion, err, nil)
	}
	if !versionSelected {
		version, err = coordinator.versions.SelectInferenceModelVersion(ctx, request.VersionID)
	}
	var running *RunningImage
	if request.KeepRunningImage {
		// A move does not deploy the catalog version; a registration whose
		// catalog entry is unreadable can still be moved on its own image.
		var catalog *entity.InferenceModelVersion
		if err == nil {
			version.Normalize()
			catalog = &version
		}
		resolved := ResolveRunningImage(ctx, coordinator.docker, activeContainer, registered, catalog)
		switch {
		case resolved.Available:
			running = &resolved
			log.Printf(
				"[model-deployment] event=move_image model_id=%s container=%.12s image_source=running running_image=%q running_image_id=%s registered_image=%q image_drift=%t",
				request.ModelID, registered.ContainerID, resolved.Reference, resolved.ImageID, resolved.RegisteredReference, resolved.Drift,
			)
		case request.Automatic:
			log.Printf(
				"[model-deployment] event=move_refused model_id=%s container=%.12s reason=running_image_unavailable running_image_id=%s registered_image=%q",
				request.ModelID, registered.ContainerID, resolved.ImageID, resolved.RegisteredReference,
			)
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveVersion, ErrMoveWouldChangeImage, nil)
		default:
			log.Printf(
				"[model-deployment] event=move_image model_id=%s container=%.12s image_source=registered reason=running_image_unavailable running_image_id=%s registered_image=%q",
				request.ModelID, registered.ContainerID, resolved.ImageID, resolved.RegisteredReference,
			)
		}
	}
	if running == nil {
		if err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStageResolveVersion, err, nil)
		}
		version.Normalize()
		if err = version.Validate(); err != nil || version.ID != request.VersionID ||
			version.Status != entity.InferenceModelVersionAvailable || version.ModelID != activeModelInfo.Data.ModelID {
			return UpgradeResult{}, upgradeFailure(
				UpgradeStageResolveVersion, errors.New(apiError.InvalidPayload), nil,
			)
		}
		if version.Channel == entity.InferenceModelVersionCandidate && !coordinator.config.AllowCandidateDeployments {
			return UpgradeResult{}, upgradeFailure(
				UpgradeStageResolveVersion, errors.New(apiError.InferenceCandidateDeploymentDisabled), nil,
			)
		}
	}

	if err = reportUpgradeStage(ctx, request, UpgradeStagePull); err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStagePull, err, nil)
	}
	var resolvedImage ResolvedCandidateImage
	if running != nil {
		// Nothing is pulled: the image is the one already running here.
		resolvedImage = ResolvedCandidateImage{
			Reference: running.Reference, Digest: running.Digest, LocalImageID: running.ImageID,
		}
	} else {
		normalizedImage, referenceErr := coordinator.validator.ValidateImageReference(version.ImageReference, version.ImageDigest)
		if referenceErr != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStagePull, referenceErr, nil)
		}
		if err = coordinator.docker.PullImage(ctx, normalizedImage); err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStagePull, err, nil)
		}
		resolvedImage, err = coordinator.validator.ResolveImage(ctx, normalizedImage, version.ImageDigest)
		if err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStagePull, err, nil)
		}
	}
	if err = reportUpgradeStage(ctx, request, UpgradeStageCreate); err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageCreate, err, nil)
	}
	candidateName, err := newCandidateContainerName(activeName)
	if err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageCreate, err, nil)
	}
	create := docker.CreateCandidateContainer{
		GPUUUID: targetGPUUUID, Name: candidateName, Image: resolvedImage.LocalImageID,
		Envs: append([]string(nil), registered.Envs...), ActiveContainerID: registered.ContainerID,
	}
	if running != nil {
		create.Image, create.Envs = running.CreateReference, nil
		create.KeepActiveConfiguration, create.ExpectedImageID = true, running.ImageID
	}
	var candidateID string
	if bootstrapMissing {
		candidateID, err = coordinator.docker.CreateContainer(ctx, docker.CreateContainer{
			Name: candidateName, Image: resolvedImage.LocalImageID, Envs: append([]string(nil), registered.Envs...),
		})
	} else {
		candidateID, err = coordinator.docker.CreateCandidateContainer(ctx, create)
	}
	if err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageCreate, err, nil)
	}
	candidateID = strings.TrimSpace(candidateID)
	if candidateID == "" {
		return UpgradeResult{}, upgradeFailure(
			UpgradeStageCreate, errors.New("Docker returned an empty candidate container ID"),
			coordinator.removeCandidate(ctx, candidateID),
		)
	}

	if err = reportUpgradeStage(ctx, request, UpgradeStageValidate); err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageValidate, err, coordinator.removeCandidate(ctx, candidateID))
	}
	validated, err := coordinator.validator.ValidateContainer(ctx, ValidateCandidateContainer{
		ContainerID: candidateID, Image: resolvedImage, ActiveModelInfo: activeModelInfo.Data,
		RegisteredOutputMode: registered.OutputMode, SameImageAsActive: running != nil,
	})
	if err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageValidate, err, coordinator.removeCandidate(ctx, candidateID))
	}
	if targetGPUUUID != "" && validated.GPUUUID != targetGPUUUID {
		return UpgradeResult{}, upgradeFailure(UpgradeStageValidate, errors.New("candidate GPU placement does not match requested device"), coordinator.removeCandidate(ctx, candidateID))
	}
	var deployment entity.InferenceModelDeployment
	if running != nil {
		// The whole point of a move: the new container must run the image the
		// old one runs. Checked on the created container, not on the request.
		created, inspectErr := coordinator.docker.GetContainerInfo(ctx, candidateID)
		if inspectErr != nil || created.ImageID != running.ImageID || validated.LocalImageID != running.ImageID {
			log.Printf(
				"[model-deployment] event=move_refused model_id=%s container=%.12s reason=image_changed running_image_id=%s candidate_image_id=%s",
				request.ModelID, registered.ContainerID, running.ImageID, created.ImageID,
			)
			return UpgradeResult{}, upgradeFailure(UpgradeStageValidate, ErrMoveWouldChangeImage, coordinator.removeCandidate(ctx, candidateID))
		}
		deployment, err = DeploymentFromMovedCandidate(validated, registered, *running, request.VersionID, coordinator.now())
	} else {
		if err = validateCatalogCandidate(version, validated); err != nil {
			return UpgradeResult{}, upgradeFailure(UpgradeStageValidate, err, coordinator.removeCandidate(ctx, candidateID))
		}
		deployment, err = DeploymentFromCandidate(validated, version.ID, coordinator.now())
	}
	if err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageValidate, err, coordinator.removeCandidate(ctx, candidateID))
	}

	if err = reportUpgradeStage(ctx, request, UpgradeStageDrain); err != nil {
		return UpgradeResult{}, upgradeFailure(UpgradeStageDrain, err, coordinator.removeCandidate(ctx, candidateID))
	}
	var ingestionPlan *IngestionJobPropagationPlan
	var propagation IngestionJobPropagationRequest
	if coordinator.ingestionJobs != nil {
		// Moves keep the same image/version but still create a new container_id.
		// Linked jobs must be re-pointed or they keep routing to the drained one.
		// Match against the active registration container even if a stale
		// deployment snapshot still names an older one.
		previous := &entity.InferenceModelDeployment{ContainerID: registered.ContainerID}
		if registered.Deployment != nil {
			snapshot := *registered.Deployment
			snapshot.ContainerID = registered.ContainerID
			previous = &snapshot
		}
		propagation = IngestionJobPropagationRequest{
			OperationID: request.OperationID, RequireRefresh: coordinator.config.ConfirmDeployment != nil,
			TenantID: request.TenantID, RegistrationID: request.ModelID,
			Previous: previous, Target: deployment,
		}
		// Ask before any job is paused: a site whose discovery is disabled then
		// has nothing to restore, even if the API restarts now.
		running := false
		if coordinator.config.CheckDiscovery != nil {
			running, err = coordinator.ingestionJobs.HasRunningJobs(ctx, propagation)
		}
		if err == nil && running {
			err = coordinator.checkDiscovery(ctx, request)
		}
		if err != nil {
			return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageDrain, err, coordinator.removeCandidate(ctx, candidateID))
		}
	}
	drainCtx, cancelDrain := context.WithTimeout(ctx, coordinator.config.DrainTimeout)
	if coordinator.ingestionJobs != nil {
		ingestionPlan, err = coordinator.ingestionJobs.PrepareAndDrain(drainCtx, propagation)
		if err != nil {
			cancelDrain()
			return UpgradeResult{}, upgradeRollbackFailure(
				UpgradeStageDrain, err, coordinator.removeCandidate(ctx, candidateID),
			)
		}
		// Ask again before the live model is drained: draining the jobs can take
		// minutes, a job may have been started meanwhile, and after the switch
		// the same answer costs a full rollback.
		if ingestionPlan.resumesJobs() {
			if err = coordinator.checkDiscovery(ctx, request); err != nil {
				cancelDrain()
				return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageDrain, err, errors.Join(
					coordinator.removeCandidate(ctx, candidateID),
					coordinator.restoreIngestionJobs(ctx, ingestionPlan, true),
				))
			}
		}
	}
	if request.Automatic {
		// An automatic move never waits for, or closes admission on, a model
		// that is in use: the check and the gate are one atomic step.
		if drainer, ok := coordinator.manager.(idleDrainer); ok {
			err = drainer.BlockAndDrainIdle(drainCtx, registered.ContainerID)
		} else {
			err = errors.New(apiError.InferenceUpgradeUnavailable)
		}
		if err != nil && (errors.Is(err, ErrModelBusy) || err.Error() == apiError.InferenceUpgradeUnavailable) {
			cancelDrain()
			log.Printf("[model-deployment] event=move_refused model_id=%s container=%.12s reason=%q", request.ModelID, registered.ContainerID, err.Error())
			// Admission was never closed, so there is nothing to reopen.
			rollbackErr := errors.Join(
				coordinator.removeCandidate(ctx, candidateID),
				coordinator.restoreIngestionJobs(ctx, ingestionPlan, true),
			)
			return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageDrain, err, rollbackErr)
		}
	} else {
		err = coordinator.manager.BlockAndDrain(drainCtx, registered.ContainerID)
	}
	cancelDrain()
	// From here on the registered container is closed or drained. Every failure
	// ends the same way; the registration has not changed yet.
	rollback := func() error {
		return coordinator.returnToPredecessor(ctx, request, registered.ContainerID, candidateID, bootstrapMissing, false, ingestionPlan)
	}
	if err != nil {
		// Nothing replaced the container yet: it reopens even if it was missing,
		// and the candidate never reached the manager.
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageDrain, err,
			coordinator.returnToPredecessor(ctx, request, registered.ContainerID, candidateID, false, true, ingestionPlan))
	}
	if err = reportUpgradeStage(ctx, request, UpgradeStagePrepare); err != nil {
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStagePrepare, err, rollback())
	}
	if err = coordinator.manager.ReplaceDrained(registered.ContainerID, candidateID); err != nil {
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStagePrepare, err, rollback())
	}
	if err = coordinator.manager.PrepareBlocked(ctx, candidateID); err != nil {
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStagePrepare, err, rollback())
	}
	if err = coordinator.verifyPreparedCandidate(ctx, validated); err != nil {
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStagePrepare, err, rollback())
	}

	if err = reportUpgradeStage(ctx, request, UpgradeStageActivate); err != nil {
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageActivate, err, rollback())
	}
	previous, err := coordinator.registrations.ReplaceInferenceModelRegistration(ctx, repositoryTypes.ReplaceInferenceModelRegistration{
		ID: request.ModelID, TenantID: request.TenantID,
		ExpectedContainerID: registered.ContainerID, ExpectedImageReference: registered.DockerImage,
		Deployment: deployment, KeepsRunningImage: running != nil,
	})
	if err != nil {
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageActivate, err, rollback())
	}
	updatedIngestionJobs := 0
	err = coordinator.manager.Unblock(candidateID)
	if err == nil && ingestionPlan != nil {
		if confirm := coordinator.config.ConfirmDeployment; confirm != nil && ingestionPlan.resumesJobs() {
			err = coordinator.confirmLinkedDeployment(ctx, request.TenantID, request.ModelID, deployment)
		}
		if err == nil {
			updatedIngestionJobs, err = coordinator.ingestionJobs.Activate(ctx, ingestionPlan)
		}
	}
	if err != nil {
		rollbackErr := coordinator.rollbackActivated(ctx, request, registered, deployment, previous, candidateID, bootstrapMissing, ingestionPlan)
		return UpgradeResult{}, upgradeRollbackFailure(UpgradeStageActivate, err, rollbackErr)
	}

	result := UpgradeResult{
		Previous: previous, Active: deployment, ContainerName: validated.ContainerName,
		UpdatedIngestionJobs: updatedIngestionJobs, ImageSource: ImageSourceRegistered,
	}
	if running != nil {
		result.Image, result.ImageSource = running, ImageSourceRunning
		log.Printf(
			"[model-deployment] event=moved model_id=%s from_container=%.12s to_container=%.12s gpu=%s image_source=running image=%q image_id=%s registered_image=%q image_drift=%t",
			request.ModelID, registered.ContainerID, candidateID, deployment.GPUUUID, running.Reference, running.ImageID, running.RegisteredReference, running.Drift,
		)
	} else if request.KeepRunningImage {
		log.Printf(
			"[model-deployment] event=moved model_id=%s from_container=%.12s to_container=%.12s gpu=%s image_source=registered image=%q",
			request.ModelID, registered.ContainerID, candidateID, deployment.GPUUUID, deployment.ImageReference,
		)
	}
	if request.KeepRunningImage {
		// The move is active and can no longer roll back. Whatever happens to
		// the names from here on is logged and never fails it.
		handOver := coordinator.handOverContainerNames(ctx, nameHandOver{
			Name: activeName, ModelID: request.ModelID, OldID: registered.ContainerID, NewID: candidateID,
		})
		if handOver.NewName != "" {
			result.ContainerName = handOver.NewName
		}
	} else if !bootstrapMissing && !coordinator.config.ExternalPredecessorCleanup {
		// The registration and linked ingestion jobs have committed. Cleanup
		// failure must never trigger a rollback of a now-live deployment.
		result.CleanupWarning = coordinator.stopPredecessor(ctx, request, registered.ContainerID, result)
		if result.CleanupWarning != "" {
			log.Printf("[model-deployment] event=predecessor_stop_failed model_id=%s old=%.12s active=%.12s reason=%s",
				request.ModelID, registered.ContainerID, candidateID, result.CleanupWarning)
		}
	}
	return result, nil
}

// checkDiscovery has its own deadline, whatever the drain has used.
func (coordinator *UpgradeCoordinator) checkDiscovery(ctx context.Context, request UpgradeRequest) error {
	if coordinator.config.CheckDiscovery == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := coordinator.config.CheckDiscovery(ctx)
	if err != nil {
		log.Printf("[model-deployment] event=discovery_unavailable deployment_id=%s model_id=%s reason=%q",
			request.OperationID, request.ModelID, "study-service cannot confirm the new version for the running ingestion jobs")
	}
	return err
}

func (coordinator *UpgradeCoordinator) restoreIngestionJobs(
	ctx context.Context,
	plan *IngestionJobPropagationPlan,
	resumeRunning bool,
) error {
	if coordinator.ingestionJobs == nil || plan == nil {
		return nil
	}
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coordinator.config.RollbackTimeout)
	defer cancel()
	return coordinator.ingestionJobs.Restore(rollbackCtx, plan, resumeRunning)
}

func reportUpgradeStage(ctx context.Context, request UpgradeRequest, stage UpgradeStage) error {
	if request.OnStage == nil {
		return nil
	}
	return request.OnStage(ctx, stage)
}

func validateCatalogCandidate(version entity.InferenceModelVersion, candidate ValidatedCandidate) error {
	if candidate.ModelInfo.ModelID != version.ModelID || candidate.ModelInfo.Version != version.Version ||
		candidate.ImageReference != version.ImageReference || candidate.ImageDigest != version.ImageDigest {
		return fmt.Errorf("%w: candidate does not match the selected catalog version", ErrCandidateContract)
	}
	if candidate.ModelInfo.Provenance == nil || version.Provenance == nil {
		return fmt.Errorf("%w: catalog provenance is incomplete", ErrCandidateContract)
	}
	candidateProvenance := candidate.ModelInfo.Provenance
	catalogProvenance := version.Provenance
	if candidateProvenance.SourceRevision == nil || catalogProvenance.SourceRevision == nil ||
		candidateProvenance.SourceRepository != catalogProvenance.SourceRepository ||
		*candidateProvenance.SourceRevision != *catalogProvenance.SourceRevision ||
		candidateProvenance.ModelRepository != catalogProvenance.ModelRepository ||
		candidateProvenance.ModelRevision != catalogProvenance.ModelRevision ||
		candidateProvenance.WeightsPath != catalogProvenance.WeightsPath ||
		candidateProvenance.WeightsSHA256 != catalogProvenance.WeightsSHA256 {
		return fmt.Errorf("%w: candidate provenance does not match the selected catalog version", ErrCandidateContract)
	}
	if !reflect.DeepEqual(registeredProvenance(candidateProvenance).SameOutputsAs, catalogProvenance.SameOutputsAs) {
		return fmt.Errorf("%w: candidate provenance.sameOutputsAs does not match the selected catalog version", ErrCandidateContract)
	}
	return nil
}

func sameImageRepository(left, right string) bool {
	leftNamed, leftErr := reference.ParseNormalizedNamed(strings.TrimSpace(left))
	rightNamed, rightErr := reference.ParseNormalizedNamed(strings.TrimSpace(right))
	if leftErr != nil || rightErr != nil {
		return false
	}
	return reference.Domain(leftNamed) == reference.Domain(rightNamed) && reference.Path(leftNamed) == reference.Path(rightNamed)
}

func (coordinator *UpgradeCoordinator) beginUpgrade(key string) bool {
	coordinator.inFlightMu.Lock()
	defer coordinator.inFlightMu.Unlock()
	if _, exists := coordinator.inFlight[key]; exists {
		return false
	}
	coordinator.inFlight[key] = struct{}{}
	return true
}

func (coordinator *UpgradeCoordinator) endUpgrade(key string) {
	coordinator.inFlightMu.Lock()
	delete(coordinator.inFlight, key)
	coordinator.inFlightMu.Unlock()
}

func (coordinator *UpgradeCoordinator) verifyPreparedCandidate(ctx context.Context, candidate ValidatedCandidate) error {
	runtime, err := coordinator.api.GetModelRuntime(ctx, candidate.ContainerName)
	if err != nil {
		return err
	}
	if err = runtime.Validate(); err != nil {
		return err
	}
	if runtime.State != api.RuntimeReady || !runtime.Loaded || runtime.ActiveRequests != 0 {
		return errors.New("prepared candidate is not idle and READY")
	}
	return nil
}

// rollbackStepFailed logs where a rollback failed: the operation only records
// that it did.
func rollbackStepFailed(request UpgradeRequest, step string, err error) error {
	if err == nil {
		return nil
	}
	log.Printf("[model-deployment] event=rollback_step_failed deployment_id=%s model_id=%s step=%s err=%v",
		request.OperationID, request.ModelID, step, err)
	return fmt.Errorf("%s: %w", step, err)
}

// returnToPredecessor ends every rollback once the registration names the
// previous container (again). The manager gives the candidate up and reopens
// the previous container in one step, which no failed unload or load can
// stop. The candidate container is removed only when the manager step
// succeeded, or when the candidate never reached the manager (candidateUnused);
// otherwise it is kept as evidence.
//
// The linked jobs get back the status they had, with one exception: a job
// that was RUNNING stays paused when the previous container does not admit
// requests, because every study it sent would be refused. That happens when
// the candidate is still busy at the end of RollbackTimeout. The manager then
// reopens the previous container by itself once the candidate is idle, and
// the job waits for an administrator's Start or the next deployment of the
// model that succeeds. Jobs that were stopped are given back in every case.
func (coordinator *UpgradeCoordinator) returnToPredecessor(
	ctx context.Context,
	request UpgradeRequest,
	oldContainerID, candidateID string,
	bootstrapMissing, candidateUnused bool,
	ingestionPlan *IngestionJobPropagationPlan,
) error {
	predecessorID := oldContainerID
	if bootstrapMissing {
		// The legacy container was already gone: its tombstone stays closed
		// instead of pretending it can be admitted.
		predecessorID = ""
	}
	managerCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coordinator.config.RollbackTimeout)
	admitting, managerErr := coordinator.manager.RestorePredecessor(managerCtx, predecessorID, candidateID)
	cancel()
	managerErr = rollbackStepFailed(request, "restore_predecessor", managerErr)
	var removeErr error
	if managerErr == nil || candidateUnused {
		removeErr = rollbackStepFailed(request, "remove_candidate", coordinator.removeCandidate(ctx, candidateID))
	}
	resumeRunning := admitting || bootstrapMissing
	var pausedErr error
	if !resumeRunning && ingestionPlan.resumesJobs() {
		// Restore logs event=ingestion_jobs_left_paused with their number.
		pausedErr = errors.New("running ingestion jobs were left paused: the previous container does not admit requests yet")
	}
	return errors.Join(managerErr, removeErr, pausedErr,
		rollbackStepFailed(request, "restore_ingestion_jobs", coordinator.restoreIngestionJobs(ctx, ingestionPlan, resumeRunning)))
}

// rollbackActivated undoes a switch whose registration was already replaced.
func (coordinator *UpgradeCoordinator) rollbackActivated(
	ctx context.Context,
	request UpgradeRequest,
	registered entity.InferenceModel,
	candidate, previous entity.InferenceModelDeployment,
	candidateID string,
	bootstrapMissing bool,
	ingestionPlan *IngestionJobPropagationPlan,
) error {
	// The registration comes first and does not depend on the manager. While it
	// names the candidate, the candidate keeps serving and the jobs stay
	// paused: an uncertain rollback is left for the next deployment.
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coordinator.config.RollbackTimeout)
	err := coordinator.registrations.RestoreInferenceModelRegistration(restoreCtx, repositoryTypes.RestoreInferenceModelRegistration{
		ID: request.ModelID, TenantID: request.TenantID,
		ExpectedContainerID: candidate.ContainerID, ExpectedImageReference: candidate.ImageReference,
		Previous: previous,
	})
	cancel()
	if err != nil {
		return rollbackStepFailed(request, "restore_registration", err)
	}
	return coordinator.returnToPredecessor(ctx, request, registered.ContainerID, candidateID, bootstrapMissing, false, ingestionPlan)
}

func (coordinator *UpgradeCoordinator) removeCandidate(ctx context.Context, candidateID string) error {
	if strings.TrimSpace(candidateID) == "" {
		return nil
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), coordinator.config.RollbackTimeout)
	defer cancel()
	return coordinator.docker.RemoveContainer(cleanupCtx, candidateID)
}

func newCandidateContainerName(activeName string) (string, error) {
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate candidate container name: %w", err)
	}
	// Activated candidates retain their names. Strip only our generated trailing
	// suffixes so subsequent upgrades/moves do not keep growing the hostname.
	base := strings.TrimSpace(activeName)
	for {
		index := strings.LastIndex(base, "-candidate-")
		if index < 0 || len(base[index+len("-candidate-"):]) != 12 {
			break
		}
		if _, err := hex.DecodeString(base[index+len("-candidate-"):]); err != nil {
			break
		}
		base = base[:index]
	}
	// Docker permits names that are not DNS labels (including dots and
	// underscores), but readiness checks address the candidate by hostname.
	base = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, strings.ToLower(base))
	suffix := "-candidate-" + hex.EncodeToString(random)
	const maxDNSLabelLength = 63
	if len(base) > maxDNSLabelLength-len(suffix) {
		base = base[:maxDNSLabelLength-len(suffix)]
	}
	base = strings.Trim(base, "-")
	if base == "" {
		base = "model"
	}
	return base + suffix, nil
}

func upgradeFailure(stage UpgradeStage, err, rollbackErr error) error {
	if err == nil {
		err = errors.New("unknown model upgrade failure")
	}
	return &UpgradeError{Stage: stage, Err: err, RollbackErr: rollbackErr}
}

func upgradeRollbackFailure(stage UpgradeStage, err, rollbackErr error) error {
	upgradeErr := upgradeFailure(stage, err, rollbackErr).(*UpgradeError)
	upgradeErr.RollbackAttempted = true
	return upgradeErr
}

var _ UpgradeManager = (*modelmanager.Manager)(nil)

package modelupgrade

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"

	api "api-pacs/infrastructures/providers/api/dockerinference/types"
	docker "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

const (
	testActiveContainerID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testOldImageReference = "heartwisehub/model:1.0.0"
)

type coordinatorDocker struct {
	events       *[]string
	created      docker.CreateCandidateContainer
	createErr    error
	removeErr    error
	stopErr      error
	stopped      []string
	inspectOld   func() (docker.GetContainerInfoResult, error)
	removed      []string
	activeInfo   docker.GetContainerInfoResult
	activeErr    error
	pullErr      error
	pulled       string
	candidateID  string
	bootstrap    docker.CreateContainer
	pullStarted  chan struct{}
	continuePull chan struct{}
	// images answers InspectImage by reference or ID; infos overrides
	// GetContainerInfo for specific containers.
	images map[string]docker.InspectImageResult
	infos  map[string]docker.GetContainerInfoResult
}

func (fake *coordinatorDocker) PullImage(_ context.Context, reference string) error {
	fake.record("docker.pull")
	fake.pulled = reference
	if fake.pullStarted != nil {
		close(fake.pullStarted)
	}
	if fake.continuePull != nil {
		<-fake.continuePull
	}
	return fake.pullErr
}

func (fake *coordinatorDocker) InspectImage(_ context.Context, reference string) (docker.InspectImageResult, error) {
	if fake.images == nil {
		return docker.InspectImageResult{}, nil
	}
	if image, ok := fake.images[reference]; ok {
		return image, nil
	}
	return docker.InspectImageResult{}, errors.New("No such image: " + reference)
}

func (fake *coordinatorDocker) CreateCandidateContainer(
	_ context.Context,
	request docker.CreateCandidateContainer,
) (string, error) {
	fake.record("docker.create")
	fake.created = request
	return fake.candidateID, fake.createErr
}

func (fake *coordinatorDocker) CreateContainer(
	_ context.Context,
	request docker.CreateContainer,
) (string, error) {
	fake.record("docker.create-bootstrap")
	fake.bootstrap = request
	return fake.candidateID, fake.createErr
}

func (fake *coordinatorDocker) GetContainerInfo(_ context.Context, id string) (docker.GetContainerInfoResult, error) {
	if info, ok := fake.infos[id]; ok {
		return info, nil
	}
	if id == testActiveContainerID && fake.created.ActiveContainerID != "" && fake.inspectOld != nil {
		return fake.inspectOld()
	}
	fake.record("docker.active")
	return fake.activeInfo, fake.activeErr
}

func (fake *coordinatorDocker) StartContainer(context.Context, string) error { return nil }
func (fake *coordinatorDocker) StopContainer(_ context.Context, id string) error {
	fake.record("docker.stop:" + id)
	fake.stopped = append(fake.stopped, id)
	return fake.stopErr
}
func (fake *coordinatorDocker) RenameContainer(context.Context, string, string) error {
	return nil
}

func (fake *coordinatorDocker) RemoveContainer(_ context.Context, id string) error {
	fake.record("docker.remove:" + id)
	fake.removed = append(fake.removed, id)
	return fake.removeErr
}

func (fake *coordinatorDocker) record(event string) { *fake.events = append(*fake.events, event) }

type coordinatorAPI struct {
	events     *[]string
	modelInfo  api.GetModelInfoResponse
	runtime    api.ModelRuntime
	runtimeErr error
}

func (fake *coordinatorAPI) GetModelInfo(context.Context, string) (api.GetModelInfoResponse, error) {
	*fake.events = append(*fake.events, "api.active-model-info")
	return fake.modelInfo, nil
}

func (fake *coordinatorAPI) GetModelRuntime(context.Context, string) (api.ModelRuntime, error) {
	*fake.events = append(*fake.events, "api.candidate-runtime")
	return fake.runtime, fake.runtimeErr
}

type coordinatorValidator struct {
	gpuUUID     string
	events      *[]string
	validateErr error
	modelInfo   api.ModelInfo
	resolved    ResolvedCandidateImage
	request     ValidateCandidateContainer
}

func (fake *coordinatorValidator) ValidateImageReference(reference, _ string) (string, error) {
	*fake.events = append(*fake.events, "validator.reference")
	return reference, nil
}

func (fake *coordinatorValidator) ResolveImage(context.Context, string, string) (ResolvedCandidateImage, error) {
	*fake.events = append(*fake.events, "validator.resolve")
	if fake.resolved.Reference != "" {
		return fake.resolved, nil
	}
	return validResolvedImage(), nil
}

func (fake *coordinatorValidator) ValidateContainer(
	_ context.Context,
	request ValidateCandidateContainer,
) (ValidatedCandidate, error) {
	*fake.events = append(*fake.events, "validator.container")
	fake.request = request
	if fake.validateErr != nil {
		return ValidatedCandidate{}, fake.validateErr
	}
	modelInfo := fake.modelInfo
	if modelInfo.ModelID == "" {
		modelInfo = validCandidateModelInfo()
	}
	return ValidatedCandidate{
		GPUUUID:        fake.gpuUUID,
		ContainerID:    request.ContainerID,
		ContainerName:  "candidate-model",
		ImageReference: request.Image.Reference,
		ImageDigest:    request.Image.Digest,
		LocalImageID:   request.Image.LocalImageID,
		ModelInfo:      modelInfo,
		Runtime:        api.ModelRuntime{State: api.RuntimeUnloaded},
	}, nil
}

type coordinatorManager struct {
	events *[]string
	fail   map[string]error
}

func (fake *coordinatorManager) BlockAndDrain(_ context.Context, id string) error {
	return fake.operation("drain:" + id)
}

func (fake *coordinatorManager) ReplaceDrained(oldID, newID string) error {
	return fake.operation("replace:" + oldID + ":" + newID)
}

func (fake *coordinatorManager) PrepareBlocked(_ context.Context, id string) error {
	return fake.operation("prepare:" + id)
}

func (fake *coordinatorManager) Unblock(id string) error {
	return fake.operation("unblock:" + id)
}

func (fake *coordinatorManager) operation(event string) error {
	*fake.events = append(*fake.events, "manager."+event)
	return fake.fail[event]
}

type coordinatorModels struct {
	events        *[]string
	model         entity.InferenceModel
	registrations []entity.InferenceModel
	listErr       error
}

func (fake *coordinatorModels) ListActiveModelRegistrations(context.Context) ([]entity.InferenceModel, error) {
	*fake.events = append(*fake.events, "models.list")
	return fake.registrations, fake.listErr
}

type coordinatorVersions struct {
	events  *[]string
	version entity.InferenceModelVersion
	err     error
}

func (fake *coordinatorVersions) SelectInferenceModelVersion(
	context.Context,
	string,
) (entity.InferenceModelVersion, error) {
	*fake.events = append(*fake.events, "versions.select")
	return fake.version, fake.err
}

func (fake *coordinatorModels) SelectInferenceModelByID(context.Context, string) (entity.InferenceModel, error) {
	*fake.events = append(*fake.events, "models.select")
	return fake.model, nil
}

type coordinatorRegistrations struct {
	events     *[]string
	previous   entity.InferenceModelDeployment
	replaceErr error
	restoreErr error
	replaced   repositoryTypes.ReplaceInferenceModelRegistration
	restored   repositoryTypes.RestoreInferenceModelRegistration
}

type coordinatorIngestionJobs struct {
	events        *[]string
	plan          *IngestionJobPropagationPlan
	request       IngestionJobPropagationRequest
	activatedPlan *IngestionJobPropagationPlan
	restoredPlan  *IngestionJobPropagationPlan
	prepareErr    error
	activateErr   error
	restoreErr    error
	updated       int
}

func (fake *coordinatorIngestionJobs) LoadPaused(context.Context, string) (*IngestionJobPropagationPlan, error) {
	return fake.plan, nil
}

func (fake *coordinatorIngestionJobs) PrepareAndDrain(
	_ context.Context,
	request IngestionJobPropagationRequest,
) (*IngestionJobPropagationPlan, error) {
	*fake.events = append(*fake.events, "ingestion.prepare")
	fake.request = request
	if fake.prepareErr != nil {
		return nil, fake.prepareErr
	}
	if fake.plan == nil {
		jobs := []ingestionJobPropagationSnapshot{}
		if request.Previous != nil && strings.TrimSpace(request.Previous.ContainerID) != "" {
			jobs = append(jobs, ingestionJobPropagationSnapshot{
				ID: "job-linked", TenantID: request.TenantID,
				ContainerID: request.Previous.ContainerID, ModelID: request.RegistrationID,
				ModelVersion: request.Previous.ModelVersion, Status: entity.InferenceIngestionJobStatusRunning,
			})
		}
		fake.plan = &IngestionJobPropagationPlan{
			TenantID: request.TenantID, RegistrationID: request.RegistrationID,
			Target: request.Target, Jobs: jobs,
		}
	}
	return fake.plan, nil
}

func (fake *coordinatorIngestionJobs) Activate(
	_ context.Context,
	plan *IngestionJobPropagationPlan,
) (int, error) {
	*fake.events = append(*fake.events, "ingestion.activate")
	fake.activatedPlan = plan
	if fake.activateErr != nil {
		return 0, fake.activateErr
	}
	if plan == nil || strings.TrimSpace(plan.Target.ContainerID) == "" {
		return 0, errors.New("activation requires a propagation target container")
	}
	if fake.updated != 0 {
		return fake.updated, nil
	}
	return len(plan.Jobs), nil
}

func (fake *coordinatorIngestionJobs) Restore(
	_ context.Context,
	plan *IngestionJobPropagationPlan,
) error {
	*fake.events = append(*fake.events, "ingestion.restore")
	fake.restoredPlan = plan
	return fake.restoreErr
}

func (fake *coordinatorRegistrations) ReplaceInferenceModelRegistration(
	_ context.Context,
	request repositoryTypes.ReplaceInferenceModelRegistration,
) (entity.InferenceModelDeployment, entity.InferenceModelDeployment, error) {
	*fake.events = append(*fake.events, "registration.replace")
	fake.replaced = request
	committed := request.Deployment
	if committed.ActivationID == "" {
		committed.ActivationID = "activation-replaced"
		committed.ActivationSeq = 1
		committed.Generation = 1
		committed.OperationID = request.OperationID
	}
	if fake.replaceErr != nil {
		return fake.previous, entity.InferenceModelDeployment{}, fake.replaceErr
	}
	return fake.previous, committed, nil
}

func (fake *coordinatorRegistrations) RestoreInferenceModelRegistration(
	_ context.Context,
	request repositoryTypes.RestoreInferenceModelRegistration,
) (entity.InferenceModelDeployment, error) {
	*fake.events = append(*fake.events, "registration.restore")
	fake.restored = request
	committed := request.Previous
	committed.RestoredFromActivationID = committed.ActivationID
	committed.ActivationID = "activation-restored"
	committed.ActivationSeq = committed.ActivationSeq + 1
	if committed.ActivationSeq <= 1 {
		committed.ActivationSeq = 2
	}
	committed.Generation = committed.ActivationSeq
	committed.OperationID = request.OperationID
	if fake.restoreErr != nil {
		return entity.InferenceModelDeployment{}, fake.restoreErr
	}
	return committed, nil
}

type coordinatorFixture struct {
	coordinator   *UpgradeCoordinator
	docker        *coordinatorDocker
	api           *coordinatorAPI
	validator     *coordinatorValidator
	manager       *coordinatorManager
	versions      *coordinatorVersions
	registrations *coordinatorRegistrations
	events        *[]string
}

func newCoordinatorFixture(t *testing.T) coordinatorFixture {
	t.Helper()
	events := []string{}
	dockerFake := &coordinatorDocker{
		events:      &events,
		candidateID: testCandidateID,
		infos: map[string]docker.GetContainerInfoResult{
			testCandidateID: {ID: testCandidateID, Lifecycle: docker.LifecycleRunning, ImageID: testImageID},
		},
		activeInfo: docker.GetContainerInfoResult{
			ID: testActiveContainerID, Name: "/active-model", ImageID: "sha256:old", Lifecycle: docker.LifecycleRunning,
		},
	}
	apiFake := &coordinatorAPI{
		events:    &events,
		modelInfo: api.GetModelInfoResponse{Success: true, Data: api.ModelInfo{ModelID: "model-1", Version: "1.0.0"}},
		runtime:   api.ModelRuntime{State: api.RuntimeReady, Loaded: true},
	}
	validatorFake := &coordinatorValidator{events: &events}
	managerFake := &coordinatorManager{events: &events, fail: map[string]error{}}
	modelsFake := &coordinatorModels{events: &events, model: entity.InferenceModel{
		ID:          "registration-1",
		TenantID:    "tenant-1",
		ContainerID: testActiveContainerID,
		DockerImage: testOldImageReference,
		Envs:        []string{"TOKEN=secret"},
		OutputMode:  entity.OutputModeHTML,
	}}
	modelsFake.registrations = []entity.InferenceModel{
		{ID: modelsFake.model.ID, TenantID: modelsFake.model.TenantID, ContainerID: testCandidateID},
	}
	versionsFake := &coordinatorVersions{events: &events, version: validCoordinatorVersion()}
	registrationsFake := &coordinatorRegistrations{
		events: &events,
		previous: entity.InferenceModelDeployment{
			ContainerID: testActiveContainerID, ImageReference: testOldImageReference,
		},
	}
	coordinator, err := NewUpgradeCoordinator(
		dockerFake,
		apiFake,
		validatorFake,
		managerFake,
		modelsFake,
		versionsFake,
		registrationsFake,
		CoordinatorConfig{DrainTimeout: time.Second, RollbackTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	coordinator.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	return coordinatorFixture{
		coordinator: coordinator, docker: dockerFake, api: apiFake, validator: validatorFake,
		manager: managerFake, versions: versionsFake, registrations: registrationsFake, events: &events,
	}
}

func (fixture coordinatorFixture) upgrade(t *testing.T) (UpgradeResult, error) {
	t.Helper()
	return fixture.coordinator.Upgrade(context.Background(), UpgradeRequest{
		TenantID: "tenant-1", ModelID: "registration-1", VersionID: "catalog-version-2",
	})
}

func validCoordinatorVersion() entity.InferenceModelVersion {
	modelInfo := validCandidateModelInfo()
	provenance := modelInfo.Provenance
	return entity.InferenceModelVersion{
		ID:             "catalog-version-2",
		ModelID:        modelInfo.ModelID,
		Version:        modelInfo.Version,
		ImageReference: "heartwisehub/model:2.0.0",
		ImageDigest:    testDigest,
		Status:         entity.InferenceModelVersionAvailable,
		Provenance: &entity.InferenceModelProvenance{
			SourceRepository: provenance.SourceRepository,
			SourceRevision:   provenance.SourceRevision,
			ModelRepository:  provenance.ModelRepository,
			ModelRevision:    provenance.ModelRevision,
			WeightsPath:      provenance.WeightsPath,
			WeightsSHA256:    provenance.WeightsSHA256,
		},
	}
}

func TestUpgradeCoordinatorActivatesValidatedCandidate(t *testing.T) {
	fixture := newCoordinatorFixture(t)

	result, err := fixture.upgrade(t)
	if err != nil {
		t.Fatal(err)
	}
	wantEvents := []string{
		"models.select", "docker.active", "api.active-model-info", "versions.select", "validator.reference",
		"docker.pull", "validator.resolve", "docker.create", "validator.container",
		"manager.drain:" + testActiveContainerID,
		"manager.replace:" + testActiveContainerID + ":" + testCandidateID,
		"manager.prepare:" + testCandidateID, "api.candidate-runtime", "registration.replace",
		"manager.unblock:" + testCandidateID,
		"docker.active", "models.list", "docker.stop:" + testActiveContainerID,
	}
	if !reflect.DeepEqual(*fixture.events, wantEvents) {
		t.Fatalf("events:\n got: %v\nwant: %v", *fixture.events, wantEvents)
	}
	if fixture.docker.created.Image != testImageID {
		t.Fatalf("candidate was created from %q instead of immutable local image %q", fixture.docker.created.Image, testImageID)
	}
	if fixture.docker.created.ActiveContainerID != testActiveContainerID ||
		!reflect.DeepEqual(fixture.docker.created.Envs, []string{"TOKEN=secret"}) {
		t.Fatalf("candidate did not inherit active runtime settings: %+v", fixture.docker.created)
	}
	if len(fixture.docker.removed) != 0 {
		t.Fatalf("successful upgrade removed rollback baseline: %v", fixture.docker.removed)
	}
	if result.Active.ContainerID != testCandidateID || result.Previous.ContainerID != testActiveContainerID {
		t.Fatalf("unexpected upgrade result: %+v", result)
	}
}

func TestUpgradeCoordinatorPropagatesActivatedVersionToLinkedIngestionJobs(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	ingestionJobs := &coordinatorIngestionJobs{events: fixture.events, updated: 3}
	fixture.coordinator.ingestionJobs = ingestionJobs

	result, err := fixture.upgrade(t)
	if err != nil {
		t.Fatal(err)
	}
	wantEvents := []string{
		"models.select", "docker.active", "api.active-model-info", "versions.select", "validator.reference",
		"docker.pull", "validator.resolve", "docker.create", "validator.container",
		"ingestion.prepare", "manager.drain:" + testActiveContainerID,
		"manager.replace:" + testActiveContainerID + ":" + testCandidateID,
		"manager.prepare:" + testCandidateID, "api.candidate-runtime", "registration.replace",
		"manager.unblock:" + testCandidateID, "ingestion.activate",
		"docker.active", "models.list", "docker.stop:" + testActiveContainerID,
	}
	if !reflect.DeepEqual(*fixture.events, wantEvents) {
		t.Fatalf("events:\n got: %v\nwant: %v", *fixture.events, wantEvents)
	}
	if result.UpdatedIngestionJobs != 3 {
		t.Fatalf("updated ingestion jobs = %d want 3", result.UpdatedIngestionJobs)
	}
	if ingestionJobs.plan.Target.ContainerID != testCandidateID ||
		ingestionJobs.plan.Target.ModelVersion != fixture.versions.version.Version {
		t.Fatalf("propagation target = %+v", ingestionJobs.plan.Target)
	}
}

func TestVersionCleanupPreservesCommittedDeployment(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*coordinatorDocker, *coordinatorModels)
		warning   string
		stop      bool
	}{
		{"stopped", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.activeInfo.Lifecycle = docker.LifecycleStopped
		}, "", false},
		{"gone after activation", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.inspectOld = func() (docker.GetContainerInfoResult, error) {
				return docker.GetContainerInfoResult{}, errdefs.ErrNotFound
			}
		}, "", false},
		{"inspect returns active ID", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.inspectOld = func() (docker.GetContainerInfoResult, error) {
				return d.infos[testCandidateID], nil
			}
		}, "predecessor_unverified", false},
		{"replacement failed", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.infos[testCandidateID] = docker.GetContainerInfoResult{ID: testCandidateID, Lifecycle: docker.LifecycleStopped, ImageID: testImageID}
		}, "replacement_unverified", false},
		{"replacement image drift", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.infos[testCandidateID] = docker.GetContainerInfoResult{ID: testCandidateID, Lifecycle: docker.LifecycleRunning, ImageID: "sha256:other"}
		}, "replacement_unverified", false},
		{"registration reverted", func(_ *coordinatorDocker, m *coordinatorModels) {
			m.registrations[0].ContainerID = testActiveContainerID
		}, "predecessor_registered", false},
		{"referenced elsewhere", func(_ *coordinatorDocker, m *coordinatorModels) {
			m.registrations = append(m.registrations, entity.InferenceModel{ID: "other", TenantID: "tenant-b", ContainerID: testActiveContainerID})
		}, "predecessor_registered", false},
		{"registration replaced again", func(_ *coordinatorDocker, m *coordinatorModels) {
			m.registrations[0].ContainerID = strings.Repeat("f", 64)
		}, "registration_changed", false},
		{"registry unavailable", func(_ *coordinatorDocker, m *coordinatorModels) {
			m.listErr = errors.New("offline")
		}, "registry_unavailable", false},
		{"stop failed", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.stopErr = errors.New("engine unavailable")
		}, "stop_failed", true},
		{"gone before stop", func(d *coordinatorDocker, _ *coordinatorModels) {
			d.stopErr = errdefs.ErrNotFound
		}, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			f.coordinator.ingestionJobs = &coordinatorIngestionJobs{events: f.events, updated: 2}
			tc.configure(f.docker, f.coordinator.models.(*coordinatorModels))
			result, err := f.upgrade(t)
			if err != nil || result.Active.ContainerID != testCandidateID || result.UpdatedIngestionJobs != 2 ||
				result.CleanupWarning != tc.warning {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			var want []string
			if tc.stop {
				want = []string{testActiveContainerID}
			}
			if !slices.Equal(f.docker.stopped, want) || len(f.docker.removed) != 0 {
				t.Fatalf("unexpected Docker actions: %+v", *f.events)
			}
			assertEventAbsent(t, *f.events, "registration.restore")
			assertEventAbsent(t, *f.events, "ingestion.restore")
		})
	}
}

func TestMaintenanceMigrationOwnsPredecessorStop(t *testing.T) {
	f := newCoordinatorFixture(t)
	f.coordinator.config.ExternalPredecessorCleanup = true
	if _, err := f.upgrade(t); err != nil {
		t.Fatal(err)
	}
	assertEventAbsent(t, *f.events, "docker.stop:")
}

func TestLinkedJobsWaitForStudyService(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"confirmed", nil},
		{"stale", errors.New(apiError.InferenceUpgradeConflict)},
		{"unavailable", errors.New(apiError.InferenceUpgradeUnavailable)},
		{"timeout", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCoordinatorFixture(t)
			jobs := &coordinatorIngestionJobs{events: f.events}
			f.coordinator.ingestionJobs = jobs
			f.coordinator.config.ConfirmDeployment = func(ctx context.Context, target entity.ActiveDeployment) error {
				*f.events = append(*f.events, "study.confirm")
				if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 30*time.Second {
					t.Fatal("unbounded study-service refresh")
				}
				want := entity.ActiveDeployment{
					TenantID: "tenant-1", RegistrationID: "registration-1", State: "READY",
					ModelName: "Test model", ModelVersion: "2.0.0", CatalogVersionID: "catalog-version-2",
					ContainerID: testCandidateID, ImageDigest: testDigest, LocalImageID: testImageID,
					ActivationID: "activation-replaced", ActivationSeq: 1, Generation: 1,
				}
				if target != want {
					t.Fatalf("discovery target = %+v, want %+v", target, want)
				}
				return tc.err
			}

			result, err := f.upgrade(t)
			if tc.err == nil {
				if err != nil || result.UpdatedIngestionJobs != 1 {
					t.Fatalf("result=%+v err=%v", result, err)
				}
				assertEventsEndWith(t, *f.events, "registration.replace", "manager.unblock:"+testCandidateID,
					"study.confirm", "ingestion.activate", "docker.active", "models.list", "docker.stop:"+testActiveContainerID)
				return
			}
			failure := assertUpgradeStage(t, err, UpgradeStageActivate)
			if !errors.Is(err, tc.err) || !failure.RollbackAttempted || failure.RollbackErr != nil ||
				jobs.activatedPlan != nil || jobs.restoredPlan != jobs.plan {
				t.Fatalf("unexpected rollback: %v, events=%v", err, *f.events)
			}
			assertEventAbsent(t, *f.events, "docker.stop:")
			assertEventsEndWith(t, *f.events, "study.confirm", "manager.drain:"+testCandidateID,
				"manager.replace:"+testCandidateID+":"+testActiveContainerID, "manager.prepare:"+testActiveContainerID,
				"registration.restore", "manager.unblock:"+testActiveContainerID, "docker.remove:"+testCandidateID, "ingestion.restore")
		})
	}
}

func TestNoLinkedJobsDoNotRequireStudyService(t *testing.T) {
	f := newCoordinatorFixture(t)
	f.coordinator.ingestionJobs = &coordinatorIngestionJobs{
		events: f.events,
		plan:   &IngestionJobPropagationPlan{Target: entity.InferenceModelDeployment{ContainerID: testCandidateID}},
	}
	f.coordinator.config.ConfirmDeployment = func(context.Context, entity.ActiveDeployment) error {
		return errors.New("unexpected refresh")
	}
	if _, err := f.upgrade(t); err != nil {
		t.Fatal(err)
	}
}

func TestUnconfirmedRegistrationRollbackKeepsLinkedJobsPaused(t *testing.T) {
	f := newCoordinatorFixture(t)
	f.coordinator.ingestionJobs = &coordinatorIngestionJobs{events: f.events}
	f.coordinator.config.ConfirmDeployment = func(context.Context, entity.ActiveDeployment) error {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	f.registrations.restoreErr = errors.New("registration changed")
	_, err := f.upgrade(t)
	failure := assertUpgradeStage(t, err, UpgradeStageActivate)
	if !errors.Is(failure.RollbackErr, f.registrations.restoreErr) {
		t.Fatalf("missing registration rollback error: %v", err)
	}
	assertEventAbsent(t, *f.events, "ingestion.activate")
	assertEventAbsent(t, *f.events, "ingestion.restore")
}

func TestUpgradeCoordinatorRestoresIngestionJobsWhenPropagationActivationFails(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	propagationErr := errors.New("ingestion propagation conflict")
	fixture.coordinator.ingestionJobs = &coordinatorIngestionJobs{
		events: fixture.events, activateErr: propagationErr,
	}

	_, err := fixture.upgrade(t)
	assertEventAbsent(t, *fixture.events, "docker.stop:")
	upgradeErr := assertUpgradeStage(t, err, UpgradeStageActivate)
	if !errors.Is(upgradeErr.Err, propagationErr) {
		t.Fatalf("upgrade error = %v want propagation error", upgradeErr)
	}
	assertEventsEndWith(t, *fixture.events,
		"ingestion.activate",
		"manager.drain:"+testCandidateID,
		"manager.replace:"+testCandidateID+":"+testActiveContainerID,
		"manager.prepare:"+testActiveContainerID,
		"registration.restore",
		"manager.unblock:"+testActiveContainerID,
		"docker.remove:"+testCandidateID,
		"ingestion.restore",
	)
}

func TestUpgradeCoordinatorRestoresIngestionJobsWhenAutomaticUpgradeIsUnavailable(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.coordinator.ingestionJobs = &coordinatorIngestionJobs{events: fixture.events}

	_, err := fixture.coordinator.Upgrade(context.Background(), UpgradeRequest{
		TenantID: "tenant-1", ModelID: "registration-1", VersionID: "catalog-version-2", Automatic: true,
	})
	upgradeErr := assertUpgradeStage(t, err, UpgradeStageDrain)
	if upgradeErr.Err.Error() != apiError.InferenceUpgradeUnavailable {
		t.Fatalf("automatic upgrade error = %v want unavailable", upgradeErr)
	}
	assertEventsEndWith(t, *fixture.events,
		"ingestion.prepare",
		"docker.remove:"+testCandidateID,
		"ingestion.restore",
	)
}

func TestUpgradeCoordinatorBootstrapsMissingLegacyContainer(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.docker.activeInfo = docker.GetContainerInfoResult{}
	fixture.docker.activeErr = errdefs.ErrNotFound
	fixture.registrations.previous = entity.InferenceModelDeployment{
		ContainerID: testActiveContainerID, ImageReference: testOldImageReference,
	}

	result, err := fixture.upgrade(t)
	if err != nil {
		t.Fatal(err)
	}
	wantEvents := []string{
		"models.select", "docker.active", "versions.select", "validator.reference",
		"docker.pull", "validator.resolve", "docker.create-bootstrap", "validator.container",
		"manager.drain:" + testActiveContainerID,
		"manager.replace:" + testActiveContainerID + ":" + testCandidateID,
		"manager.prepare:" + testCandidateID, "api.candidate-runtime", "registration.replace",
		"manager.unblock:" + testCandidateID,
	}
	if !reflect.DeepEqual(*fixture.events, wantEvents) {
		t.Fatalf("events:\n got: %v\nwant: %v", *fixture.events, wantEvents)
	}
	if fixture.docker.bootstrap.Name == "" || fixture.docker.bootstrap.Image != testImageID ||
		!reflect.DeepEqual(fixture.docker.bootstrap.Envs, []string{"TOKEN=secret"}) {
		t.Fatalf("bootstrap container did not use the selected image and registration settings: %+v", fixture.docker.bootstrap)
	}
	if fixture.validator.request.ActiveModelInfo.ModelID != fixture.versions.version.ModelID {
		t.Fatalf("candidate was not bound to selected catalog identity: %+v", fixture.validator.request.ActiveModelInfo)
	}
	if result.Active.ContainerID != testCandidateID || result.Previous.ContainerID != testActiveContainerID {
		t.Fatalf("unexpected bootstrap result: %+v", result)
	}
}

func TestUpgradeCoordinatorDoesNotBootstrapMissingModernContainer(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.docker.activeErr = errdefs.ErrNotFound
	fixture.coordinator.models.(*coordinatorModels).model.Deployment = &entity.InferenceModelDeployment{
		ContainerID: testActiveContainerID, ImageReference: testOldImageReference,
	}

	_, err := fixture.upgrade(t)
	var upgradeErr *UpgradeError
	if !errors.As(err, &upgradeErr) || upgradeErr.Stage != UpgradeStageResolveActive ||
		!errors.Is(upgradeErr, ErrActiveContainerMissing) || !errors.Is(upgradeErr, errdefs.ErrNotFound) {
		t.Fatalf("missing modern container error = %v", err)
	}
	if slices.Contains(*fixture.events, "docker.create-bootstrap") {
		t.Fatalf("modern registration used legacy bootstrap: %v", *fixture.events)
	}
}

func TestUpgradeCoordinatorPullImageNotFoundIsNotActiveContainerMissing(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.docker.pullErr = errdefs.ErrNotFound

	_, err := fixture.upgrade(t)
	var upgradeErr *UpgradeError
	if !errors.As(err, &upgradeErr) || upgradeErr.Stage != UpgradeStagePull {
		t.Fatalf("pull not-found error = %v", err)
	}
	if errors.Is(err, ErrActiveContainerMissing) {
		t.Fatal("PullImage not-found must not wrap ErrActiveContainerMissing")
	}
	if !errors.Is(err, errdefs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestUpgradeCoordinatorRejectsMissingLegacyContainerForAnotherRepository(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.docker.activeErr = errdefs.ErrNotFound
	fixture.versions.version.ImageReference = "heartwisehub/another-model:2.0.0"

	_, err := fixture.upgrade(t)
	var upgradeErr *UpgradeError
	if !errors.As(err, &upgradeErr) || upgradeErr.Stage != UpgradeStageResolveVersion ||
		upgradeErr.Err.Error() != apiError.InvalidPayload {
		t.Fatalf("cross-repository bootstrap error = %v", err)
	}
	if slices.Contains(*fixture.events, "docker.create-bootstrap") {
		t.Fatalf("cross-repository bootstrap created a container: %v", *fixture.events)
	}
}

func TestUpgradeCoordinatorRestoresMissingTombstoneWhenBootstrapPreparationFails(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.docker.activeErr = errdefs.ErrNotFound
	prepareErr := errors.New("candidate preparation failed")
	fixture.manager.fail["prepare:"+testCandidateID] = prepareErr

	_, err := fixture.upgrade(t)
	var upgradeErr *UpgradeError
	if !errors.As(err, &upgradeErr) || upgradeErr.Stage != UpgradeStagePrepare || !errors.Is(err, prepareErr) ||
		!upgradeErr.RollbackAttempted || upgradeErr.RollbackErr != nil {
		t.Fatalf("bootstrap preparation error = %v", err)
	}
	wantTail := []string{
		"manager.drain:" + testCandidateID,
		"manager.replace:" + testCandidateID + ":" + testActiveContainerID,
		"docker.remove:" + testCandidateID,
	}
	if len(*fixture.events) < len(wantTail) || !reflect.DeepEqual((*fixture.events)[len(*fixture.events)-len(wantTail):], wantTail) {
		t.Fatalf("rollback tail = %v want %v", *fixture.events, wantTail)
	}
	if fixture.registrations.replaced.ID != "" {
		t.Fatalf("failed bootstrap changed registration: %+v", fixture.registrations.replaced)
	}
}

func TestUpgradeCoordinatorReportsEveryStageInOrder(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	stages := make([]UpgradeStage, 0, 8)
	_, err := fixture.coordinator.Upgrade(context.Background(), UpgradeRequest{
		TenantID: "tenant-1", ModelID: "registration-1", VersionID: "catalog-version-2",
		OnStage: func(_ context.Context, stage UpgradeStage) error {
			stages = append(stages, stage)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []UpgradeStage{
		UpgradeStageResolveActive, UpgradeStageResolveVersion, UpgradeStagePull, UpgradeStageCreate,
		UpgradeStageValidate, UpgradeStageDrain, UpgradeStagePrepare, UpgradeStageActivate,
	}
	if !reflect.DeepEqual(stages, want) {
		t.Fatalf("stages = %v want %v", stages, want)
	}
}

func TestUpgradeCoordinatorCleansCandidateWhenStagePersistenceFails(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	persistErr := errors.New("persist stage")
	_, err := fixture.coordinator.Upgrade(context.Background(), UpgradeRequest{
		TenantID: "tenant-1", ModelID: "registration-1", VersionID: "catalog-version-2",
		OnStage: func(_ context.Context, stage UpgradeStage) error {
			if stage == UpgradeStageValidate {
				return persistErr
			}
			return nil
		},
	})
	upgradeErr := assertUpgradeStage(t, err, UpgradeStageValidate)
	if !errors.Is(upgradeErr.Err, persistErr) || !reflect.DeepEqual(fixture.docker.removed, []string{testCandidateID}) {
		t.Fatalf("upgrade error=%v removed=%v", upgradeErr, fixture.docker.removed)
	}
	if slices.Contains(*fixture.events, "manager.drain:"+testActiveContainerID) {
		t.Fatal("active model was drained after progress persistence failed")
	}
}

func TestUpgradeCoordinatorRejectsUnavailableOrMismatchedCatalogVersionBeforePull(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*entity.InferenceModelVersion)
	}{
		{name: "revoked", change: func(version *entity.InferenceModelVersion) {
			version.Status = entity.InferenceModelVersionRevoked
		}},
		{name: "wrong model", change: func(version *entity.InferenceModelVersion) {
			version.ModelID = "other-model"
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newCoordinatorFixture(t)
			test.change(&fixture.versions.version)
			_, err := fixture.upgrade(t)
			assertUpgradeStage(t, err, UpgradeStageResolveVersion)
			assertEventAbsent(t, *fixture.events, "docker.pull")
		})
	}
}

func TestUpgradeCoordinatorRejectsCandidateWhenEnvironmentDisallowsIt(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	version := &fixture.versions.version
	version.Channel = entity.InferenceModelVersionCandidate
	version.BaseVersion = "2.0.0"
	version.Version = "2.0.0-rc.366.abcdef123456"
	version.ImageReference = "heartwisehub/model:" + version.Version
	version.SourceBranch = "issue-365-transactional-model-upgrades"
	version.PullRequest = 366
	version.WorkflowRun = "123456789"

	_, err := fixture.upgrade(t)
	upgradeErr := assertUpgradeStage(t, err, UpgradeStageResolveVersion)
	if upgradeErr.Err.Error() != apiError.InferenceCandidateDeploymentDisabled {
		t.Fatalf("candidate deployment returned %v", upgradeErr)
	}
	assertEventAbsent(t, *fixture.events, "docker.pull")
}

func TestUpgradeCoordinatorAllowsCandidateInConfiguredEnvironment(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	candidateInfo := validCandidateModelInfo()
	candidateInfo.Version = "2.0.0-rc.366.abcdef123456"
	fixture.validator.modelInfo = candidateInfo
	fixture.validator.resolved = validResolvedImage()
	fixture.validator.resolved.Reference = "heartwisehub/model:" + candidateInfo.Version
	fixture.validator.resolved.Tag = candidateInfo.Version
	fixture.coordinator.config.AllowCandidateDeployments = true
	version := &fixture.versions.version
	version.Channel = entity.InferenceModelVersionCandidate
	version.BaseVersion = "2.0.0"
	version.Version = candidateInfo.Version
	version.ImageReference = "heartwisehub/model:" + version.Version
	version.SourceBranch = "issue-365-transactional-model-upgrades"
	version.PullRequest = 366
	version.WorkflowRun = "123456789"

	result, err := fixture.upgrade(t)
	if err != nil {
		t.Fatal(err)
	}
	if result.Active.CatalogVersionID != version.ID {
		t.Fatalf("candidate deployment result = %+v", result)
	}
}

func TestUpgradeCoordinatorDoesNotDrainWhenCandidateValidationFails(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.validator.validateErr = errors.New("candidate rejected")

	_, err := fixture.upgrade(t)
	assertUpgradeStage(t, err, UpgradeStageValidate)
	assertEventAbsent(t, *fixture.events, "manager.")
	assertEventsEndWith(t, *fixture.events, "validator.container", "docker.remove:"+testCandidateID)
}

func TestUpgradeCoordinatorRollsBackManagerWhenCandidatePreparationFails(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.manager.fail["prepare:"+testCandidateID] = errors.New("load failed")

	_, err := fixture.upgrade(t)
	assertUpgradeStage(t, err, UpgradeStagePrepare)
	assertEventsEndWith(t, *fixture.events,
		"manager.prepare:"+testCandidateID,
		"manager.drain:"+testCandidateID,
		"manager.replace:"+testCandidateID+":"+testActiveContainerID,
		"manager.prepare:"+testActiveContainerID,
		"manager.unblock:"+testActiveContainerID,
		"docker.remove:"+testCandidateID,
	)
}

func TestUpgradeCoordinatorRollsBackManagerWhenRegistrationSwitchFails(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.registrations.replaceErr = errors.New("registration conflict")

	_, err := fixture.upgrade(t)
	assertUpgradeStage(t, err, UpgradeStageActivate)
	assertEventAbsent(t, *fixture.events, "registration.restore")
	assertEventsEndWith(t, *fixture.events,
		"registration.replace",
		"manager.drain:"+testCandidateID,
		"manager.replace:"+testCandidateID+":"+testActiveContainerID,
		"manager.prepare:"+testActiveContainerID,
		"manager.unblock:"+testActiveContainerID,
		"docker.remove:"+testCandidateID,
	)
}

func TestUpgradeCoordinatorRestoresRegistrationWhenCandidateCannotBeUnblocked(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.manager.fail["unblock:"+testCandidateID] = errors.New("candidate unsafe")

	_, err := fixture.upgrade(t)
	assertUpgradeStage(t, err, UpgradeStageActivate)
	assertEventsEndWith(t, *fixture.events,
		"registration.replace",
		"manager.unblock:"+testCandidateID,
		"manager.drain:"+testCandidateID,
		"manager.replace:"+testCandidateID+":"+testActiveContainerID,
		"manager.prepare:"+testActiveContainerID,
		"registration.restore",
		"manager.unblock:"+testActiveContainerID,
		"docker.remove:"+testCandidateID,
	)
	if fixture.registrations.restored.Previous.ContainerID != testActiveContainerID ||
		fixture.registrations.restored.ExpectedContainerID != testCandidateID {
		t.Fatalf("incorrect registration rollback: %+v", fixture.registrations.restored)
	}
}

func TestUpgradeCoordinatorRetainsCandidateWhenRollbackCannotBeConfirmed(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	rollbackErr := errors.New("candidate drain failed")
	fixture.manager.fail["prepare:"+testCandidateID] = errors.New("load failed")
	fixture.manager.fail["drain:"+testCandidateID] = rollbackErr

	_, err := fixture.upgrade(t)
	upgradeErr := assertUpgradeStage(t, err, UpgradeStagePrepare)
	if !errors.Is(upgradeErr.RollbackErr, rollbackErr) {
		t.Fatalf("rollback error was not preserved: %v", upgradeErr.RollbackErr)
	}
	assertEventAbsent(t, *fixture.events, "docker.remove:")
}

func TestUpgradeCoordinatorRejectsConcurrentUpgradeForSameModel(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.docker.pullStarted = make(chan struct{})
	fixture.docker.continuePull = make(chan struct{})
	firstDone := make(chan error, 1)
	go func() {
		_, err := fixture.upgrade(t)
		firstDone <- err
	}()

	<-fixture.docker.pullStarted
	_, err := fixture.upgrade(t)
	upgradeErr := assertUpgradeStage(t, err, UpgradeStageResolveActive)
	if upgradeErr.Err.Error() != "INFERENCE_UPGRADE_CONFLICT" {
		t.Fatalf("concurrent upgrade returned %v", upgradeErr)
	}

	close(fixture.docker.continuePull)
	if err = <-firstDone; err != nil {
		t.Fatalf("first upgrade failed: %v", err)
	}
}

func assertUpgradeStage(t *testing.T, err error, stage UpgradeStage) *UpgradeError {
	t.Helper()
	var upgradeErr *UpgradeError
	if !errors.As(err, &upgradeErr) || upgradeErr.Stage != stage {
		t.Fatalf("upgrade error = %v, want stage %s", err, stage)
	}
	return upgradeErr
}

func assertEventAbsent(t *testing.T, events []string, prefix string) {
	t.Helper()
	for _, event := range events {
		if len(event) >= len(prefix) && event[:len(prefix)] == prefix {
			t.Fatalf("unexpected event %q in %v", event, events)
		}
	}
}

func assertEventsEndWith(t *testing.T, events []string, suffix ...string) {
	t.Helper()
	if len(events) < len(suffix) || !reflect.DeepEqual(events[len(events)-len(suffix):], suffix) {
		t.Fatalf("events %v do not end with %v", events, suffix)
	}
}

func TestUpgradeCoordinatorRejectsWhenReleaseEvidenceRequiredAndVerifierNil(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.coordinator.config.RequireReleaseEvidenceVerification = true
	fixture.coordinator.config.ReleaseEvidenceVerifier = nil

	_, err := fixture.upgrade(t)
	upgradeErr := assertUpgradeStage(t, err, UpgradeStagePull)
	if !errors.Is(upgradeErr.Err, ErrReleaseEvidenceVerifierUnavailable) {
		t.Fatalf("upgrade error = %v", upgradeErr.Err)
	}
	assertEventAbsent(t, *fixture.events, "docker.pull")
	assertEventAbsent(t, *fixture.events, "docker.create")
	assertEventAbsent(t, *fixture.events, "docker.create-bootstrap")
	if fixture.docker.pulled != "" || fixture.docker.created.Name != "" {
		t.Fatalf("untrusted image reached docker: pulled=%q created=%+v", fixture.docker.pulled, fixture.docker.created)
	}
}

func TestUpgradeCoordinatorRejectsWhenReleaseEvidenceVerifierRejects(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	fixture.coordinator.config.RequireReleaseEvidenceVerification = true
	fixture.coordinator.config.ReleaseEvidenceVerifier = &staticReleaseEvidenceVerifier{
		err: errors.New("unexpected signer"),
	}

	_, err := fixture.upgrade(t)
	upgradeErr := assertUpgradeStage(t, err, UpgradeStagePull)
	if !errors.Is(upgradeErr.Err, ErrReleaseEvidenceRejected) {
		t.Fatalf("upgrade error = %v", upgradeErr.Err)
	}
	assertEventAbsent(t, *fixture.events, "docker.pull")
	assertEventAbsent(t, *fixture.events, "docker.create")
	if fixture.docker.pulled != "" {
		t.Fatalf("rejected verification still pulled %q", fixture.docker.pulled)
	}
}

func TestUpgradeCoordinatorPullsImmutableDigestAfterReleaseEvidenceVerifies(t *testing.T) {
	fixture := newCoordinatorFixture(t)
	verifier := &staticReleaseEvidenceVerifier{}
	fixture.coordinator.config.RequireReleaseEvidenceVerification = true
	fixture.coordinator.config.ReleaseEvidenceVerifier = verifier

	result, err := fixture.upgrade(t)
	if err != nil {
		t.Fatal(err)
	}
	wantPull := "heartwisehub/model@" + testDigest
	if fixture.docker.pulled != wantPull {
		t.Fatalf("pulled %q, want immutable digest reference %q", fixture.docker.pulled, wantPull)
	}
	if verifier.calls != 1 {
		t.Fatalf("verifier calls = %d", verifier.calls)
	}
	if verifier.lastReq.PackagedWeights != testWeightsSHA || verifier.lastReq.Platform != "linux/amd64" {
		t.Fatalf("verifier request = %+v", verifier.lastReq)
	}
	if result.Active.ContainerID != testCandidateID {
		t.Fatalf("active container = %q", result.Active.ContainerID)
	}
}

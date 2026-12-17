package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	inferenceRepository "api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

type createOnlyCommandRepository struct {
	repository.InferenceCommandRepositoryInterface
	mu                  sync.Mutex
	reservations        map[string]string
	models              map[string]repositoryTypes.AddInferenceModel
	reserveCalls        int
	releaseCalls        int
	insertCalls         int
	deleteCalls         int
	deleteJobCalls      int
	failReserve         error
	failInsert          error
	failRelease         error
	insertCommitsAnyway bool
	calls               []string
	sharedOrder         *[]string
}

func (repository *createOnlyCommandRepository) ReserveInferenceModelRegistration(
	_ context.Context,
	data repositoryTypes.ReserveInferenceModelRegistration,
) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.reserveCalls++
	if repository.failReserve != nil {
		return repository.failReserve
	}
	if repository.reservations == nil {
		repository.reservations = map[string]string{}
	}
	identity, err := inferenceRepository.RegistrationIdentityKey(data.TenantID, data.Name)
	if err != nil {
		return err
	}
	if owner, exists := repository.reservations[identity]; exists && owner != data.ModelID {
		return errors.New(apiError.DuplicateRecord)
	}
	for _, model := range repository.models {
		if model.TenantID == data.TenantID && strings.EqualFold(model.Name, data.Name) && model.ID != data.ModelID {
			return errors.New(apiError.DuplicateRecord)
		}
	}
	repository.reservations[identity] = data.ModelID
	return nil
}

func (repository *createOnlyCommandRepository) ReleaseInferenceModelRegistration(
	_ context.Context,
	data repositoryTypes.ReleaseInferenceModelRegistration,
) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.releaseCalls++
	repository.calls = append(repository.calls, "release")
	if repository.sharedOrder != nil {
		*repository.sharedOrder = append(*repository.sharedOrder, "release")
	}
	if repository.failRelease != nil {
		return repository.failRelease
	}
	identity, err := inferenceRepository.RegistrationIdentityKey(data.TenantID, data.Name)
	if err != nil {
		return err
	}
	if owner := repository.reservations[identity]; owner == data.ModelID {
		delete(repository.reservations, identity)
	}
	return nil
}

func (repository *createOnlyCommandRepository) InsertInferenceModel(
	_ context.Context,
	data repositoryTypes.AddInferenceModel,
) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.insertCalls++
	identity, err := inferenceRepository.RegistrationIdentityKey(data.TenantID, data.Name)
	if err != nil {
		return err
	}
	if owner := repository.reservations[identity]; owner != data.ID {
		return errors.New(apiError.DuplicateRecord)
	}
	if repository.models == nil {
		repository.models = map[string]repositoryTypes.AddInferenceModel{}
	}
	if repository.failInsert != nil {
		if repository.insertCommitsAnyway {
			repository.models[data.ID] = data
		}
		return repository.failInsert
	}
	repository.models[data.ID] = data
	return nil
}

func (repository *createOnlyCommandRepository) DeleteInferenceModel(context.Context, string) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.deleteCalls++
	return nil
}

func (repository *createOnlyCommandRepository) DeleteInferenceIngestionJobByContainerID(string, string) error {
	repository.mu.Lock()
	defer repository.mu.Unlock()
	repository.deleteJobCalls++
	return nil
}

type createOnlyQueryRepository struct {
	repository.InferenceQueryRepositoryInterface
	model          entity.InferenceModel
	jobs           []entity.InferenceIngestionJob
	commands       *createOnlyCommandRepository
	failJobs       error
	failSelectByID error
}

func (repository *createOnlyQueryRepository) SelectInferenceModelByID(_ context.Context, id string) (entity.InferenceModel, error) {
	if repository.failSelectByID != nil {
		return entity.InferenceModel{}, repository.failSelectByID
	}
	if repository.commands != nil {
		repository.commands.mu.Lock()
		defer repository.commands.mu.Unlock()
		model, ok := repository.commands.models[id]
		if !ok {
			return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
		}
		return entity.InferenceModel{
			ID: model.ID, TenantID: model.TenantID, Name: model.Name, ContainerID: model.ContainerID, DockerImage: model.DockerImage,
		}, nil
	}
	if repository.model.ID != id {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	return repository.model, nil
}

func (repository *createOnlyQueryRepository) SelectInferenceIngestionJobs(tenantID *string) ([]entity.InferenceIngestionJob, error) {
	if repository.failJobs != nil {
		return nil, repository.failJobs
	}
	if tenantID == nil || (repository.model.TenantID != "" && *tenantID != repository.model.TenantID) {
		return nil, nil
	}
	return append([]entity.InferenceIngestionJob(nil), repository.jobs...), nil
}

type createOnlyDockerContainer struct {
	id     string
	name   string
	labels map[string]string
}

type createOnlyDocker struct {
	dockerTypes.DockerSDKInterface
	mu                  sync.Mutex
	pulls               []string
	creates             []dockerTypes.CreateContainer
	starts              []string
	removes             []string
	calls               []string
	containersByID      map[string]createOnlyDockerContainer
	containersByName    map[string]string
	failPull            bool
	failCreateConflict  bool
	failCreatePreflight bool
	failCreateLost      bool // create stores the container then returns an error with empty ID
	failStart           bool
	failRemove          error
	nextID              int
	sharedOrder         *[]string
}

func (docker *createOnlyDocker) ensureMaps() {
	if docker.containersByID == nil {
		docker.containersByID = map[string]createOnlyDockerContainer{}
	}
	if docker.containersByName == nil {
		docker.containersByName = map[string]string{}
	}
}

func (docker *createOnlyDocker) seedContainer(name, id string, labels map[string]string) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.ensureMaps()
	copied := map[string]string{}
	for key, value := range labels {
		copied[key] = value
	}
	docker.containersByID[id] = createOnlyDockerContainer{id: id, name: name, labels: copied}
	docker.containersByName[name] = id
}

func (docker *createOnlyDocker) PullImage(_ context.Context, image string) error {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.pulls = append(docker.pulls, image)
	if docker.failPull {
		return errors.New("pull failed")
	}
	return nil
}

func (docker *createOnlyDocker) CreateContainer(_ context.Context, data dockerTypes.CreateContainer) (string, error) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.ensureMaps()
	docker.creates = append(docker.creates, data)
	if docker.failCreatePreflight {
		return "", &dockerTypes.CreatePreflightError{Err: errors.New("configured GPU placement requires NVIDIA runtime")}
	}
	if docker.failCreateConflict {
		return "", fmt.Errorf("%w: name already in use", cerrdefs.ErrConflict)
	}
	if _, taken := docker.containersByName[data.Name]; taken {
		return "", fmt.Errorf("%w: name already in use", cerrdefs.ErrConflict)
	}
	docker.nextID++
	id := strings.Repeat("a", 63) + strconv.Itoa(docker.nextID)
	labels := map[string]string{}
	for key, value := range data.Labels {
		labels[key] = value
	}
	docker.containersByID[id] = createOnlyDockerContainer{id: id, name: data.Name, labels: labels}
	docker.containersByName[data.Name] = id
	if docker.failCreateLost {
		return "", errors.New("create response lost")
	}
	return id, nil
}

func (docker *createOnlyDocker) StartContainer(_ context.Context, id string) error {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.starts = append(docker.starts, id)
	if docker.failStart {
		return errors.New("start failed")
	}
	return nil
}

func (docker *createOnlyDocker) GetContainerInfo(_ context.Context, reference string) (dockerTypes.GetContainerInfoResult, error) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.ensureMaps()
	id := reference
	if mapped, ok := docker.containersByName[reference]; ok {
		id = mapped
	}
	container, ok := docker.containersByID[id]
	if !ok {
		return dockerTypes.GetContainerInfoResult{}, fmt.Errorf("%w: container not found", cerrdefs.ErrNotFound)
	}
	labels := map[string]string{}
	for key, value := range container.labels {
		labels[key] = value
	}
	return dockerTypes.GetContainerInfoResult{
		ID:     container.id,
		Name:   container.name,
		Labels: labels,
	}, nil
}

func (docker *createOnlyDocker) RemoveContainer(_ context.Context, id string) error {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.ensureMaps()
	docker.removes = append(docker.removes, id)
	docker.calls = append(docker.calls, "remove:"+id)
	if docker.sharedOrder != nil {
		*docker.sharedOrder = append(*docker.sharedOrder, "remove")
	}
	if docker.failRemove != nil {
		return docker.failRemove
	}
	if container, ok := docker.containersByID[id]; ok {
		delete(docker.containersByID, id)
		delete(docker.containersByName, container.name)
		return nil
	}
	if mapped, ok := docker.containersByName[id]; ok {
		delete(docker.containersByID, mapped)
		delete(docker.containersByName, id)
	}
	return nil
}

func TestAddInferenceModelIsCreateOnlyAgainstDuplicateIdentity(t *testing.T) {
	key, err := inferenceRepository.RegistrationIdentityKey("tenant-a", "CathEF-CLIP")
	require.NoError(t, err)
	commands := &createOnlyCommandRepository{
		models: map[string]repositoryTypes.AddInferenceModel{
			"existing": {ID: "existing", TenantID: "tenant-a", Name: "CathEF-CLIP", ContainerID: "old"},
		},
		reservations: map[string]string{key: "existing"},
	}
	docker := &createOnlyDocker{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	err = service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "cathef-clip", DockerImage: "heartwisehub/pacs-ai-cathef-clip:1.0.0", OutputMode: entity.OutputModeJSON,
	})
	require.EqualError(t, err, apiError.DuplicateRecord)
	require.Zero(t, commands.insertCalls)
	require.Zero(t, commands.deleteCalls)
	require.Zero(t, commands.deleteJobCalls)
	require.Empty(t, docker.pulls)
	require.Empty(t, docker.creates)
	require.Empty(t, docker.removes)
}

func TestAddInferenceModelCleansOnlyOwnedResourcesOnCandidateFailure(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	docker := &createOnlyDocker{failStart: true}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	err := service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Fresh-Model", DockerImage: "heartwisehub/pacs-ai-fresh-model:1.0.0", OutputMode: entity.OutputModeJSON,
	})
	require.EqualError(t, err, apiError.DockerError)
	require.Equal(t, 1, commands.reserveCalls)
	require.Equal(t, 1, commands.releaseCalls)
	require.Zero(t, commands.insertCalls)
	require.Zero(t, commands.deleteCalls)
	require.Len(t, docker.creates, 1)
	require.Len(t, docker.removes, 1)
	require.Empty(t, commands.models)
	require.Empty(t, commands.reservations)
}

func TestAddInferenceModelAllowsFreshRegistrationOnce(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	docker := &createOnlyDocker{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.NoError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Fresh-Model", DockerImage: "heartwisehub/pacs-ai-fresh-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}))
	require.Equal(t, 1, commands.insertCalls)
	require.Zero(t, commands.releaseCalls)
	require.Len(t, commands.models, 1)
}

func TestRacingAddInferenceModelOnlyOneReservationWins(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	serviceA := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  &createOnlyDocker{},
	}
	serviceB := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  &createOnlyDocker{},
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, svc := range []*InferenceCommandService{serviceA, serviceB} {
		wg.Add(1)
		go func(service *InferenceCommandService) {
			defer wg.Done()
			errs <- service.AddInferenceModel(ctx, types.AddInferenceModel{
				TenantID: "tenant-a", Name: "Race-Model", DockerImage: "heartwisehub/pacs-ai-race-model:1.0.0", OutputMode: entity.OutputModeJSON,
			})
		}(svc)
	}
	wg.Wait()
	close(errs)

	var success, duplicates int
	for err := range errs {
		switch {
		case err == nil:
			success++
		case err.Error() == apiError.DuplicateRecord:
			duplicates++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	require.Equal(t, 1, success)
	require.Equal(t, 1, duplicates)
	require.Equal(t, 1, commands.insertCalls)
	require.Zero(t, commands.deleteCalls)
	require.Len(t, commands.models, 1)
}

func TestRemoveInferenceModelNeverDeletesHistory(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	queries := &createOnlyQueryRepository{
		model: entity.InferenceModel{
			ID: "model-a", TenantID: "tenant-a", Name: "CathEF-CLIP",
			ContainerID: strings.Repeat("c", 64),
		},
	}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
		DockerSDKInterface:                  &createOnlyDocker{},
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsDecommission)

	require.EqualError(t, service.RemoveInferenceModel(ctx, "tenant-a", "model-a"), apiError.InferenceModelDecommissionRequired)
	require.Zero(t, commands.deleteCalls)
	require.Zero(t, commands.deleteJobCalls)
}

func TestAddInferenceModelCleanupRemovesContainerBeforeReleasingKey(t *testing.T) {
	order := []string{}
	commands := &createOnlyCommandRepository{sharedOrder: &order}
	docker := &createOnlyDocker{failStart: true, sharedOrder: &order}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Order-Model", DockerImage: "heartwisehub/pacs-ai-order-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.DockerError)
	require.Len(t, docker.removes, 1)
	require.Equal(t, 1, commands.releaseCalls)
	require.Equal(t, []string{"remove", "release"}, order)
}

func TestAddInferenceModelLogsCleanupFailuresWithoutMaskingOriginalError(t *testing.T) {
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })

	commands := &createOnlyCommandRepository{failRelease: errors.New("release-failed")}
	docker := &createOnlyDocker{failStart: true, failRemove: errors.New("remove-failed")}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Log-Model", DockerImage: "heartwisehub/pacs-ai-log-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.DockerError)
	require.Contains(t, logs.String(), "registration_cleanup_failed")
	require.Contains(t, logs.String(), "remove_container")
	require.Contains(t, logs.String(), "release_reservation")
	require.Contains(t, logs.String(), "tenant_id=tenant-a")
	require.Contains(t, logs.String(), "name=Log-Model")
}

func TestAddInferenceModelDoesNotRemoveForeignContainerOnNameConflict(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	docker := &createOnlyDocker{}
	foreignID := "foreign-container-aaaaaaaa"
	docker.seedContainer("Shared-Name", foreignID, map[string]string{
		registrationAttemptLabel: "other-attempt",
		registrationTenantLabel:  "tenant-b",
		registrationNameLabel:    "Shared-Name",
	})
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Shared-Name", DockerImage: "heartwisehub/pacs-ai-shared-name:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.DockerError)
	require.Empty(t, docker.removes)
	require.Equal(t, 1, commands.releaseCalls)
	info, err := docker.GetContainerInfo(context.Background(), "Shared-Name")
	require.NoError(t, err)
	require.Equal(t, foreignID, info.ID)
}

func TestAddInferenceModelDoesNotRemoveOnCreatePreflightError(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	docker := &createOnlyDocker{failCreatePreflight: true}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Preflight-Model", DockerImage: "heartwisehub/pacs-ai-preflight-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.DockerError)
	require.Empty(t, docker.removes)
	require.Equal(t, 1, commands.releaseCalls)
	require.Empty(t, docker.containersByID)
}

func TestAddInferenceModelRemovesOwnedContainerWhenCreateResponseIsLost(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	docker := &createOnlyDocker{failCreateLost: true}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Lost-Create", DockerImage: "heartwisehub/pacs-ai-lost-create:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.DockerError)
	require.Len(t, docker.creates, 1)
	attempt := docker.creates[0].Labels[registrationAttemptLabel]
	require.NotEmpty(t, attempt)
	require.Equal(t, "tenant-a", docker.creates[0].Labels[registrationTenantLabel])
	require.Equal(t, "Lost-Create", docker.creates[0].Labels[registrationNameLabel])
	require.Len(t, docker.removes, 1)
	require.NotEqual(t, "Lost-Create", docker.removes[0], "cleanup must remove by inspected ID after token match, not blindly by name")
	require.Empty(t, docker.containersByID)
	require.Equal(t, 1, commands.releaseCalls)
	require.Empty(t, commands.reservations)
}

func TestAddInferenceModelDoesNotRemoveWhenLostResponseFindsDifferentAttemptToken(t *testing.T) {
	commands := &createOnlyCommandRepository{}
	docker := &createOnlyDockerLostForeign{createOnlyDocker: &createOnlyDocker{}}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Token-Mismatch", DockerImage: "heartwisehub/pacs-ai-token-mismatch:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.DockerError)
	require.Empty(t, docker.removes)
	require.Equal(t, 1, commands.releaseCalls)
	require.Len(t, docker.containersByID, 1)
	require.Len(t, docker.creates, 1)
	require.NotEmpty(t, docker.creates[0].Labels[registrationAttemptLabel])
	require.NotEqual(t, "foreign-token", docker.creates[0].Labels[registrationAttemptLabel])
}

// createOnlyDockerLostForeign returns a lost create response while leaving a
// container on that name that does not carry this attempt's token.
type createOnlyDockerLostForeign struct {
	*createOnlyDocker
}

func (docker *createOnlyDockerLostForeign) CreateContainer(_ context.Context, data dockerTypes.CreateContainer) (string, error) {
	docker.mu.Lock()
	defer docker.mu.Unlock()
	docker.ensureMaps()
	docker.creates = append(docker.creates, data)
	docker.nextID++
	id := strings.Repeat("a", 63) + strconv.Itoa(docker.nextID)
	labels := map[string]string{
		registrationAttemptLabel: "foreign-token",
		registrationTenantLabel:  "tenant-b",
		registrationNameLabel:    data.Name,
	}
	docker.containersByID[id] = createOnlyDockerContainer{id: id, name: data.Name, labels: labels}
	docker.containersByName[data.Name] = id
	return "", errors.New("create response lost")
}

func TestAddInferenceModelTreatsAmbiguousInsertAsSuccessWhenCommitted(t *testing.T) {
	commands := &createOnlyCommandRepository{
		failInsert:          errors.New(apiError.FirestoreError),
		insertCommitsAnyway: true,
	}
	queries := &createOnlyQueryRepository{commands: commands}
	docker := &createOnlyDocker{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.NoError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Committed-Model", DockerImage: "heartwisehub/pacs-ai-committed-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}))
	require.Equal(t, 1, commands.insertCalls)
	require.Zero(t, commands.releaseCalls)
	require.Empty(t, docker.removes)
	require.Len(t, commands.models, 1)
}

func TestAddInferenceModelCleansUpWhenAmbiguousInsertWasNotCommitted(t *testing.T) {
	commands := &createOnlyCommandRepository{failInsert: errors.New(apiError.FirestoreError)}
	queries := &createOnlyQueryRepository{commands: commands}
	docker := &createOnlyDocker{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Uncommitted-Model", DockerImage: "heartwisehub/pacs-ai-uncommitted-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.FirestoreError)
	require.Equal(t, 1, commands.releaseCalls)
	require.Len(t, docker.removes, 1)
	require.Empty(t, commands.models)
	require.Empty(t, commands.reservations)
}

func TestAddInferenceModelSkipsDestructiveCleanupWhenInsertOutcomeIsIndeterminate(t *testing.T) {
	commands := &createOnlyCommandRepository{failInsert: errors.New(apiError.FirestoreError)}
	queries := &createOnlyQueryRepository{
		commands:       commands,
		failSelectByID: errors.New(apiError.FirestoreError),
	}
	docker := &createOnlyDocker{}
	service := &InferenceCommandService{
		InferenceCommandRepositoryInterface: commands,
		InferenceQueryRepositoryInterface:   queries,
		DockerSDKInterface:                  docker,
	}
	ctx := modelAdminTestPrincipal(t, "tenant-a", accessEntity.PermModelsRegister)

	require.EqualError(t, service.AddInferenceModel(ctx, types.AddInferenceModel{
		TenantID: "tenant-a", Name: "Indeterminate-Model", DockerImage: "heartwisehub/pacs-ai-indeterminate-model:1.0.0", OutputMode: entity.OutputModeJSON,
	}), apiError.FirestoreError)
	require.Zero(t, commands.releaseCalls)
	require.Empty(t, docker.removes)
}

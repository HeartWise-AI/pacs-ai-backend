package service

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/module/inference/domain/entity"
)

// fileDockerSDK serves metadata files of stopped containers.
type fileDockerSDK struct {
	*inferenceModelsDockerSDK
	files map[string]string
	reads int
}

func (sdk *fileDockerSDK) ReadContainerFile(_ context.Context, containerID, filePath string) ([]byte, error) {
	sdk.reads++
	if body, ok := sdk.files[containerID+filePath]; ok {
		return []byte(body), nil
	}
	return nil, errors.New("no such file")
}

func newSleepingFixture() (*InferenceQueryService, *fileDockerSDK) {
	models := []entity.InferenceModel{
		{ID: "run", TenantID: "t1", ContainerID: "container-run", Name: "panecho", OutputMode: entity.OutputModeHTML},
		{ID: "mg", TenantID: "t1", ContainerID: "container-mg", Name: "med-gemma", OutputMode: entity.OutputModeHTML},
		{ID: "gone", TenantID: "t1", ContainerID: "container-gone", Name: "gone"},
		{ID: "other", TenantID: "t2", ContainerID: "container-other", Name: "other"},
	}
	sdk := &fileDockerSDK{
		inferenceModelsDockerSDK: &inferenceModelsDockerSDK{
			infos: map[string]dockerTypes.GetContainerInfoResult{
				"container-run":   {ID: "container-run", Name: "/panecho", Lifecycle: dockerTypes.LifecycleRunning},
				"container-mg":    {ID: "container-mg", Name: "/med-gemma", Lifecycle: dockerTypes.LifecycleStopped},
				"container-other": {ID: "container-other", Name: "/other", Lifecycle: dockerTypes.LifecycleStopped},
			},
			errors: map[string]error{"container-gone": errors.New("no such container")},
		},
		files: map[string]string{
			"container-mg/app/data/model_info.json":  `{"modelId":"MedGemma_1.5","modelName":"MedGemma_1.5","version":"1.5.2","supportedDicomModalities":["DX","CR"],"dicomTargetLevel":"SERIES","resources":{"gpuRequired":true,"residentMemoryMiB":9712,"peakMemoryMiB":9712,"maxConcurrentInferences":1,"idleTimeoutSeconds":600}}`,
			"container-mg/app/data/model_facts.json": `{"en":{"summary":"chest x-ray"}}`,
		},
	}
	service := &InferenceQueryService{
		InferenceQueryRepositoryInterface: &inferenceModelsQueryRepository{models: models},
		DockerSDKInterface:                sdk,
	}
	return service, sdk
}

func TestSleepingModelsComeFromTheStoppedContainersMetadata(t *testing.T) {
	service, sdk := newSleepingFixture()
	sleeping, err := service.GetInferenceSleepingModels(context.Background(), "t1")
	require.NoError(t, err)
	require.Len(t, sleeping, 1, "running, missing and other-tenant containers are not sleeping models")
	mg := sleeping[0]
	require.Equal(t, ModelStateSleeping, mg.State)
	require.Equal(t, "mg", mg.RegistrationID)
	require.Equal(t, "MedGemma_1.5", mg.ModelID)
	require.Equal(t, []string{"DX", "CR"}, mg.SupportedDicomModalities)
	require.Equal(t, "med-gemma", mg.ContainerName)
	require.Equal(t, entity.OutputModeHTML, mg.OutputMode)
	require.Equal(t, "chest x-ray", mg.ModelFacts.En["summary"])

	// Remembered: the image is not read again on the next list.
	reads := sdk.reads
	_, err = service.GetInferenceSleepingModels(context.Background(), "t1")
	require.NoError(t, err)
	require.Equal(t, reads, sdk.reads)
}

func TestStartingContainerIsReportedAsWaking(t *testing.T) {
	service, sdk := newSleepingFixture()
	info := sdk.infos["container-mg"]
	info.Lifecycle = dockerTypes.LifecycleStarting
	sdk.infos["container-mg"] = info
	sleeping, err := service.GetInferenceSleepingModels(context.Background(), "t1")
	require.NoError(t, err)
	require.Len(t, sleeping, 1)
	require.Equal(t, ModelStateWaking, sleeping[0].State)
}

type powerReaderFake struct{ session entity.ModelPower }

func (fake powerReaderFake) PowerOf(_ string, lifecycle dockerTypes.Lifecycle) entity.ModelPower {
	return modelPowerFrom(lifecycle, fake.session)
}

func (powerReaderFake) Begin(string) (func(), bool) { return func() {}, true }

// A container that is neither stopped nor running used to vanish from the list.
func TestEveryNonRunningContainerIsListedWithItsPower(t *testing.T) {
	for _, test := range []struct {
		lifecycle dockerTypes.Lifecycle
		session   entity.ModelPower
		power     entity.ModelPower
		state     string
	}{
		{dockerTypes.LifecycleStopped, "", entity.ModelPowerSleeping, ModelStateSleeping},
		{dockerTypes.LifecycleStarting, "", entity.ModelPowerWaking, ModelStateWaking},
		{dockerTypes.LifecycleStopping, "", entity.ModelPowerIdleStopping, ModelStateSleeping},
		{dockerTypes.LifecyclePaused, "", entity.ModelPowerUnavailable, ModelStateSleeping},
		{dockerTypes.LifecycleDegraded, "", entity.ModelPowerUnavailable, ModelStateSleeping},
		{dockerTypes.LifecycleUnknown, "", entity.ModelPowerUnavailable, ModelStateSleeping},
		{dockerTypes.LifecycleRunning, entity.ModelPowerWaking, entity.ModelPowerWaking, ModelStateRunning},
		{dockerTypes.LifecycleRunning, entity.ModelPowerIdleStopping, entity.ModelPowerIdleStopping, ModelStateRunning},
		{dockerTypes.LifecycleRunning, entity.ModelPowerUnavailable, entity.ModelPowerUnavailable, ModelStateRunning},
	} {
		service, sdk := newSleepingFixture()
		service.ModelPower = powerReaderFake{session: test.session}
		delete(sdk.infos, "container-run")
		info := sdk.infos["container-mg"]
		info.Lifecycle = test.lifecycle
		sdk.infos["container-mg"] = info
		sleeping, err := service.GetInferenceSleepingModels(context.Background(), "t1")
		require.NoError(t, err)
		require.Len(t, sleeping, 1, "%s must be listed", test.lifecycle)
		require.Equal(t, test.power, sleeping[0].Power, "%s", test.lifecycle)
		require.Equal(t, test.state, sleeping[0].State, "%s", test.lifecycle)
	}
}

func TestUnreadableUnavailableContainerIsNotReadOnEveryList(t *testing.T) {
	service, sdk := newSleepingFixture()
	sdk.files = map[string]string{}
	info := sdk.infos["container-mg"]
	info.Lifecycle = dockerTypes.LifecycleDegraded
	sdk.infos["container-mg"] = info
	for range 3 {
		_, err := service.GetInferenceSleepingModels(context.Background(), "t1")
		require.NoError(t, err)
	}
	require.Equal(t, len(sleepingModelInfoPaths), sdk.reads)
}

func TestSleepingModelWithoutMetadataIsSkipped(t *testing.T) {
	service, sdk := newSleepingFixture()
	sdk.files = map[string]string{}
	sleeping, err := service.GetInferenceSleepingModels(context.Background(), "t1")
	require.NoError(t, err)
	require.Empty(t, sleeping, "a model whose modalities are unknown cannot be offered")
}

// A model image older than the resource contract (no "resources" in its
// model-info, e.g. MedGemma 1.0) cannot be listed: the gateway would refuse
// its model-info once it runs, so offering to wake it would only fail later.
func TestLegacyModelInfoWithoutResourcesIsNotOffered(t *testing.T) {
	service, sdk := newSleepingFixture()
	sdk.files["container-mg/app/data/model_info.json"] = `{"modelId":"MedGemma_1.5","modelName":"MedGemma_1.5","version":"1.5.0","supportedDicomModalities":["DX","CR"]}`
	sleeping, err := service.GetInferenceSleepingModels(context.Background(), "t1")
	require.NoError(t, err)
	require.Empty(t, sleeping)
}

type countingInfoAPI struct {
	dockerInferenceTypes.DockerInferenceAPIInterface
	calls int
}

func (fake *countingInfoAPI) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	fake.calls++
	return dockerInferenceTypes.GetModelInfoResponse{}, errors.New("not listening yet")
}

// A model that is waking or going to sleep is listed from what is known about
// it, without waiting for an answer it cannot give.
func TestKnownModelThatIsNotReadyIsListedWithoutAskingIt(t *testing.T) {
	service, sdk := newSleepingFixture()
	_, err := service.GetInferenceSleepingModels(context.Background(), "t1") // remembers med-gemma
	require.NoError(t, err)
	delete(sdk.infos, "container-run")
	sdk.errors["container-run"] = errors.New("no such container")
	info := sdk.infos["container-mg"]
	info.Lifecycle = dockerTypes.LifecycleRunning
	sdk.infos["container-mg"] = info
	service.ModelPower = powerReaderFake{session: entity.ModelPowerWaking}
	api := &countingInfoAPI{}
	service.DockerInferenceAPIInterface = api
	models, err := service.GetInferenceAvailableModels(context.Background(), "t1")
	require.NoError(t, err)
	require.Len(t, models, 1, "still listed, as before")
	require.Equal(t, entity.ModelPowerWaking, models[0].Power)
	require.Zero(t, api.calls)
}

func TestTriedImagesOfRemovedContainersAreForgotten(t *testing.T) {
	service, _ := newSleepingFixture()
	service.imageInfoTried.Store("removed", true)
	service.imageInfoTried.Store("container-mg", true)
	service.retainModelInfo(context.Background(), map[string]struct{}{"container-mg": {}})
	_, removed := service.imageInfoTried.Load("removed")
	_, kept := service.imageInfoTried.Load("container-mg")
	require.False(t, removed)
	require.True(t, kept)
}

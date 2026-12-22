package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	api "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

// A wake session may stop a container only on a start that is provably its own.

// hostDocker gives the administrators' actions of InferenceCommandService the
// Docker host of the wake service.
type hostDocker struct {
	dockerTypes.DockerSDKInterface
	host *powerDockerFake
}

func (docker hostDocker) GetContainerInfo(ctx context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	return docker.host.GetContainerInfo(ctx, id)
}

func (docker hostDocker) StartContainer(_ context.Context, id string) error {
	docker.host.start(id)
	return nil
}

func (docker hostDocker) StopContainer(_ context.Context, id string) error {
	docker.host.set(id, dockerTypes.LifecycleStopped)
	return nil
}

func (docker hostDocker) RestartContainer(_ context.Context, id string) error {
	docker.host.set(id, dockerTypes.LifecycleStopped)
	docker.host.start(id)
	return nil
}

// administeredHost has one model, m1, stopped in lifecycleContainerID.
func administeredHost() (*powerHost, *ModelWakeService, *InferenceCommandService) {
	host := newPowerHost(gpu("g0", 40000))
	host.docker.info = map[string]dockerTypes.GetContainerInfoResult{
		lifecycleContainerID: {ID: lifecycleContainerID, Name: "/med-gemma", Lifecycle: dockerTypes.LifecycleStopped, GPUUUID: "g0"},
	}
	wakes := host.administered()
	return host, wakes, &InferenceCommandService{
		InferenceQueryRepositoryInterface: lifecycleModels{}, DockerSDKInterface: hostDocker{host: host.docker}, ModelPower: wakes,
	}
}

func (host *powerHost) administered() *ModelWakeService {
	wakes := host.process()
	wakes.Models = wakeModelsFake{models: map[string]entity.InferenceModel{
		"m1": {ID: "m1", TenantID: "tenant-a", Name: "med-gemma", ContainerID: lifecycleContainerID},
	}}
	return wakes
}

func wakeM1(service *ModelWakeService) (WakeResult, error) {
	return service.Wake(context.Background(), WakeRequest{TenantID: "tenant-a", UserID: "u1", RegistrationID: "m1"})
}

func startByAdministrator(admin *InferenceCommandService) error {
	return admin.StartInferenceModelContainer(context.Background(), "tenant-a", lifecycleContainerID)
}

// staysOn lets idle hours pass in this process and in a restarted one.
func (host *powerHost) staysOn(t *testing.T, service *ModelWakeService) {
	t.Helper()
	for _, process := range []*ModelWakeService{service, host.administered()} {
		for range 4 {
			host.now = host.now.Add(2 * time.Hour)
			process.tick(context.Background())
		}
	}
	require.Empty(t, host.docker.stopped, "an always-on container was stopped")
	require.Empty(t, host.store.rows)
	require.Equal(t, dockerTypes.LifecycleRunning, host.lifecycle(lifecycleContainerID))
}

type snapshotDuring struct {
	wakeGPUsFake
	during func()
}

func (fake snapshotDuring) Snapshot(ctx context.Context, tenant string) (GPUAdministrationSnapshot, error) {
	fake.during()
	return fake.wakeGPUsFake.Snapshot(ctx, tenant)
}

// Review 2, finding 1: whoever starts the container at any moment of a wake
// owns it, even within the same second.
func TestWakeNeverClaimsTheStartOfSomebodyElse(t *testing.T) {
	outside := func(host *powerHost, _ *InferenceCommandService) error {
		host.docker.start(lifecycleContainerID) // docker CLI or a dispatch
		return nil
	}
	button := func(_ *powerHost, admin *InferenceCommandService) error { return startByAdministrator(admin) }
	for name, test := range map[string]struct {
		start func(*powerHost, *InferenceCommandService) error
		at    func(*powerHost, *ModelWakeService, func())
	}{
		"outside, GPU snapshot":       {outside, duringSnapshot},
		"administrator, GPU snapshot": {button, duringSnapshot},
		"outside, claim stored": {outside, func(host *powerHost, _ *ModelWakeService, start func()) {
			host.store.onMove = func(to entity.ModelPower) {
				if to == entity.ModelPowerWaking {
					start()
				}
			}
		}},
		"outside, before Docker answers": {outside, func(host *powerHost, _ *ModelWakeService, start func()) { host.docker.onStart = start }},
	} {
		t.Run(name, func(t *testing.T) {
			host, wakes, admin := administeredHost()
			test.at(host, wakes, func() {
				host.now = host.now.Add(150 * time.Millisecond)
				require.NoError(t, test.start(host, admin))
				host.now = host.now.Add(350 * time.Millisecond)
			})
			result, err := wakeM1(wakes)
			require.NoError(t, err)
			host.staysOn(t, wakes)
			require.Equal(t, ModelStateRunning, result.State)
		})
	}
}

func duringSnapshot(host *powerHost, wakes *ModelWakeService, start func()) {
	wakes.GPUs = snapshotDuring{wakeGPUsFake{devices: host.gpus}, start}
}

// The same when Docker claims our call did it but the start time says no.
func TestOwnStartNeedsAStartTimeWithinTheCall(t *testing.T) {
	for name, startedAt := range map[string]func(before time.Time, now time.Time) time.Time{
		"before the call": func(_, now time.Time) time.Time { return now.Add(-time.Nanosecond) },
		"after the call":  func(_, now time.Time) time.Time { return now.Add(time.Nanosecond) },
		"unchanged":       func(before, _ time.Time) time.Time { return before },
	} {
		t.Run(name, func(t *testing.T) {
			host, wakes, _ := administeredHost()
			before := host.now
			info := host.docker.info[lifecycleContainerID]
			info.StartedAt = before
			host.docker.info[lifecycleContainerID] = info
			host.docker.now = func() time.Time { return startedAt(before, host.now) }
			_, err := wakeM1(wakes)
			require.NoError(t, err)
			host.staysOn(t, wakes)
		})
	}
}

// The start is stored at once: a restart right after a wake keeps the session.
// A crash of api-pacs before that leaves an unproven start, which stays on.
func TestStartIsRecordedAtOnceAndAnUnrecordedOneStaysOn(t *testing.T) {
	host, wakes, _ := administeredHost()
	_, err := wakeM1(wakes)
	require.NoError(t, err)
	row := host.store.rows[lifecycleContainerID]
	require.NotNil(t, row.StartedAt)
	row.StartedAt = nil
	host.store.rows[lifecycleContainerID] = row
	host.staysOn(t, host.administered())
}

// Review 2, finding 2: after a failed start, a start by anybody within 70 s was
// taken for ours and stopped.
func TestContainerStartedAfterAFailedWakeStaysOn(t *testing.T) {
	host, wakes, _ := administeredHost()
	host.docker.startErr = errors.New("no such device")
	_, err := wakeM1(wakes)
	require.EqualError(t, err, apiError.DockerError)
	require.Equal(t, entity.ModelPowerUnavailable, host.store.state(lifecycleContainerID))
	host.now = host.now.Add(14 * time.Second)
	host.docker.start(lifecycleContainerID)
	host.now = host.now.Add(20 * time.Second)
	wakes.tick(context.Background())
	host.now = host.now.Add(time.Minute)
	wakes.tick(context.Background())
	host.staysOn(t, wakes)
}

// Review 2, finding 3: Start during an adoption was lost.
func TestStartDuringAnAdoptionKeepsTheModelOn(t *testing.T) {
	adopt := func(wakes *ModelWakeService) error {
		return wakes.Adopt(context.Background(), "tenant-a", "admin", "m1")
	}
	// While the adoption is being stored: the takeover waits, then ends it.
	host, wakes, admin := administeredHost()
	host.docker.start(lifecycleContainerID)
	started := make(chan error, 1)
	host.store.onMove = func(to entity.ModelPower) {
		if to == entity.ModelPowerRunning {
			go func() { started <- startByAdministrator(admin) }()
			time.Sleep(60 * time.Millisecond)
		}
	}
	require.NoError(t, adopt(wakes))
	require.NoError(t, <-started)
	host.staysOn(t, wakes)

	// Before it is stored: the adoption gives way.
	host, wakes, admin = administeredHost()
	host.docker.start(lifecycleContainerID)
	inspected := false
	wakes.Docker = inspectDuring{host.docker, func() {
		if !inspected {
			inspected = true
			require.NoError(t, startByAdministrator(admin))
		}
	}}
	require.Error(t, adopt(wakes))
	host.staysOn(t, wakes)
}

type inspectDuring struct {
	*powerDockerFake
	during func()
}

func (fake inspectDuring) GetContainerInfo(ctx context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	info, err := fake.powerDockerFake.GetContainerInfo(ctx, id)
	fake.during()
	return info, err
}

func TestAdoptionEndsAStaleSessionAndAcceptsOneOfAnotherProcess(t *testing.T) {
	host, wakes, _ := administeredHost()
	host.row(lifecycleContainerID, entity.ModelPowerRunning)
	require.NoError(t, wakes.restore(context.Background()))
	host.docker.set(lifecycleContainerID, dockerTypes.LifecycleStopped)
	host.now = host.now.Add(time.Minute)
	host.docker.start(lifecycleContainerID)
	other := host.administered()
	require.NoError(t, wakes.Adopt(context.Background(), "tenant-a", "admin", "m1"), "the session is of an earlier start")
	require.True(t, host.store.rows[lifecycleContainerID].StartedAt.Equal(host.now))

	require.NoError(t, other.restore(context.Background()))
	delete(other.sessions, lifecycleContainerID) // adopted after this process read the sessions
	require.NoError(t, other.Adopt(context.Background(), "tenant-a", "admin", "m1"))
	require.Equal(t, 1, wakes.transitions["sleeping->running"], "a transition like any other")
}

// Review 2, finding 4: a second wake deleted the session under a waiting
// administrator, and a refused administrator's action deleted it later.
func TestTakeoverWaitsForAWakeThatStartsTheContainer(t *testing.T) {
	host, wakes, admin := administeredHost()
	started := make(chan error, 1)
	host.docker.onStart = func() {
		go func() { started <- startByAdministrator(admin) }()
		time.Sleep(60 * time.Millisecond)
		result, err := wakes.Wake(context.Background(), WakeRequest{TenantID: "tenant-a", UserID: "u2", RegistrationID: "m1"})
		require.NoError(t, err)
		require.Equal(t, ModelStateWaking, result.State)
	}
	_, err := wakeM1(wakes)
	require.NoError(t, err)
	require.NoError(t, <-started)
	require.Len(t, host.docker.started, 1)
	host.staysOn(t, wakes)
}

func TestRefusedTakeoverLeavesTheWakeSession(t *testing.T) {
	host, wakes, admin := administeredHost()
	host.docker.onStart = func() {
		for _, press := range []func(context.Context, string, string) error{admin.StartInferenceModelContainer, admin.StopInferenceModelContainer} {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			require.EqualError(t, press(ctx, "tenant-a", lifecycleContainerID), apiError.ModelGoingToSleep)
			cancel()
		}
	}
	_, err := wakeM1(wakes)
	require.NoError(t, err)
	wakes.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state(lifecycleContainerID))
	host.now = host.now.Add(2 * time.Hour)
	host.sweep(wakes)
	require.Equal(t, []string{lifecycleContainerID}, host.docker.stopped, "a viewer woke it, so it sleeps")
}

// Review 2, finding 6: Start of a running model answered 200 although its
// session was still stored; after a restart auto-sleep stopped it.
func TestStartIsNotConfirmedWhileTheSessionMayStillBeStored(t *testing.T) {
	host, wakes, admin := administeredHost()
	host.row(lifecycleContainerID, entity.ModelPowerRunning)
	require.NoError(t, wakes.restore(context.Background()))
	host.store.err = errors.New("database down")
	require.EqualError(t, startByAdministrator(admin), apiError.InferenceUpgradeUnavailable)
	// A restart gives the container a new start: the old session is harmless.
	host.now = host.now.Add(time.Second)
	require.NoError(t, admin.RestartInferenceModelContainer(context.Background(), "tenant-a", lifecycleContainerID))
	host.store.err = nil
	host.staysOn(t, host.administered())

	// So does the start of a stopped one, with or without a database.
	host, _, admin = administeredHost()
	host.row(lifecycleContainerID, entity.ModelPowerRunning)
	host.docker.set(lifecycleContainerID, dockerTypes.LifecycleStopped)
	host.store.err = errors.New("no such table")
	host.now = host.now.Add(time.Second)
	require.NoError(t, startByAdministrator(admin))
	host.store.err = nil
	host.staysOn(t, host.administered())
}

func TestStartEndsASessionThisProcessDoesNotKnow(t *testing.T) {
	host, wakes, admin := administeredHost()
	require.NoError(t, wakes.restore(context.Background()))
	host.row(lifecycleContainerID, entity.ModelPowerRunning) // by another process
	require.NoError(t, startByAdministrator(admin))
	require.Empty(t, host.store.rows)
	host.staysOn(t, host.administered())
}

func TestStopDuringAWakeLeavesTheContainerStopped(t *testing.T) {
	host, wakes, admin := administeredHost()
	stopped := make(chan error, 1)
	host.docker.onStart = func() {
		go func() {
			stopped <- admin.StopInferenceModelContainer(context.Background(), "tenant-a", lifecycleContainerID)
		}()
		time.Sleep(60 * time.Millisecond)
	}
	_, err := wakeM1(wakes)
	require.NoError(t, err)
	require.NoError(t, <-stopped)
	require.Equal(t, dockerTypes.LifecycleStopped, host.lifecycle(lifecycleContainerID))
	require.Empty(t, host.store.rows)
}

// viewerRunOnIdleModel is a viewer run on a woken model past its idle time.
func viewerRunOnIdleModel(t *testing.T) (*viewerRunFixture, *powerHost, *ModelWakeService) {
	host := newPowerHost()
	host.docker.info["container-1"] = dockerTypes.GetContainerInfoResult{ID: "container-1", Name: "/jepa", Lifecycle: dockerTypes.LifecycleStopped}
	host.row("container-1", entity.ModelPowerRunning)
	wakes := host.process()
	require.NoError(t, wakes.restore(context.Background()))
	host.now = host.now.Add(2 * time.Hour)
	fixture := newViewerRunFixture(t)
	fixture.service.ModelPower = wakes
	return fixture, host, wakes
}

type modelInfoDuring struct {
	*viewerModelInfoAPI
	during func()
}

func (fake modelInfoDuring) GetModelInfo(ctx context.Context, name string) (api.GetModelInfoResponse, error) {
	fake.during()
	return fake.viewerModelInfoAPI.GetModelInfo(ctx, name)
}

// Review 2, finding 5: a viewer run did not hold its model before its execution
// was stored, nor its dispatch between the readiness check and the run.
func TestViewerRunHoldsItsModel(t *testing.T) {
	fixture, host, wakes := viewerRunOnIdleModel(t)
	checks := 0
	sweep := func() {
		checks++
		host.now = host.now.Add(2 * time.Hour)
		wakes.tick(context.Background())
	}
	fixture.service.DockerInferenceAPIInterface = modelInfoDuring{fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI), sweep}
	create := fixture.runs.create
	fixture.runs.create = func(data repositoryTypes.CreateInferenceIngestionProcessingRunPlan) (repositoryTypes.CreateInferenceIngestionProcessingRunPlanResult, error) {
		sweep()
		return create(data)
	}
	_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())
	require.NoError(t, err)
	select {
	case <-fixture.dispatchCalls:
	case <-time.After(5 * time.Second):
		t.Fatal("not dispatched")
	}
	require.GreaterOrEqual(t, checks, 3)
	require.Empty(t, host.docker.stopped)
}

func TestViewerRunIsRefusedWhileItsModelIsStoppedOrItsWakeFailed(t *testing.T) {
	for _, state := range []entity.ModelPower{entity.ModelPowerIdleStopping, entity.ModelPowerUnavailable} {
		fixture, host, _ := viewerRunOnIdleModel(t)
		host.row("container-1", state)
		wakes := host.process()
		require.NoError(t, wakes.restore(context.Background()))
		fixture.service.ModelPower = wakes
		_, err := fixture.service.CreateViewerModelRun(context.Background(), viewerRunInput())
		require.EqualError(t, err, apiError.InferenceModelUnavailable, "%s", state)
		require.Empty(t, fixture.plans)
	}
}

// A run stored while the runtime is being asked is still seen.
func TestRunStoredDuringTheFinalChecksHoldsTheModel(t *testing.T) {
	host, service := runningWoken(t)
	waiting := false
	service.Runs = func(context.Context, entity.ModelPowerSession) (bool, error) { return waiting, nil }
	service.Activity = func(context.Context, string) (ModelActivity, error) {
		waiting = host.store.state("c1") == entity.ModelPowerIdleStopping
		return ModelActivity{}, nil
	}
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped)
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
}

// docker restart while the final checks run gives a start that is not ours.
func TestContainerRestartedDuringTheFinalChecksStaysOn(t *testing.T) {
	for _, state := range []entity.ModelPower{entity.ModelPowerIdleStopping, entity.ModelPowerUnavailable} {
		host, _, _ := administeredHost()
		host.row(lifecycleContainerID, state)
		wakes := host.administered()
		host.now = host.now.Add(2 * time.Hour)
		wakes.Activity = func(context.Context, string) (ModelActivity, error) {
			host.now = host.now.Add(time.Second)
			host.docker.set(lifecycleContainerID, dockerTypes.LifecycleStopped)
			host.docker.start(lifecycleContainerID)
			return ModelActivity{}, nil
		}
		wakes.tick(context.Background())
		host.staysOn(t, wakes)
	}
}

// An accepted run that arrives while the container is being stopped waits for
// the end of the stop, then may start it again.
func TestDispatchWaitsForAStopInProgress(t *testing.T) {
	host, service := runningWoken(t)
	held := make(chan dockerTypes.Lifecycle, 1)
	host.docker.onStop = func() {
		go func() {
			end, ok := service.Hold(context.Background(), "c1")
			defer end()
			if ok {
				held <- host.lifecycle("c1")
			}
		}()
		time.Sleep(60 * time.Millisecond)
	}
	service.tick(context.Background())
	require.Equal(t, dockerTypes.LifecycleStopped, <-held)
}

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type wakeModelsFake struct {
	models map[string]entity.InferenceModel
}

func (fake wakeModelsFake) SelectInferenceModelByID(_ context.Context, id string) (entity.InferenceModel, error) {
	model, ok := fake.models[id]
	if !ok {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	return model, nil
}

type wakeDockerFake struct {
	now     func() time.Time
	info    map[string]dockerTypes.GetContainerInfoResult
	started []string
	stopped []string
}

func (fake *wakeDockerFake) GetContainerInfo(_ context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	info, ok := fake.info[id]
	if !ok {
		return dockerTypes.GetContainerInfoResult{}, errors.New("missing")
	}
	return info, nil
}

func (fake *wakeDockerFake) StartContainer(_ context.Context, id string) error {
	fake.started = append(fake.started, id)
	info := fake.info[id]
	info.StartedAt = fake.now()
	fake.info[id] = info
	return nil
}

func (fake *wakeDockerFake) StartStoppedContainer(ctx context.Context, id string) (bool, error) {
	return true, fake.StartContainer(ctx, id)
}

func (fake *wakeDockerFake) StopContainer(_ context.Context, id string) error {
	fake.stopped = append(fake.stopped, id)
	info := fake.info[id]
	info.Lifecycle = dockerTypes.LifecycleStopped
	fake.info[id] = info
	return nil
}

type wakeGPUsFake struct{ devices []GPUDeviceView }

func (fake wakeGPUsFake) Snapshot(context.Context, string) (GPUAdministrationSnapshot, error) {
	return GPUAdministrationSnapshot{Devices: fake.devices}, nil
}

func intPtr(value int) *int { return &value }

func newWakeFixture(lifecycle dockerTypes.Lifecycle, gpuUUID string, devices ...GPUDeviceView) (*ModelWakeService, *wakeDockerFake, *time.Time) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	docker := &wakeDockerFake{info: map[string]dockerTypes.GetContainerInfoResult{
		"c1": {ID: "c1", Name: "/med-gemma", Lifecycle: lifecycle, GPUUUID: gpuUUID},
	}, now: func() time.Time { return now }}
	service := &ModelWakeService{
		Models:        wakeModelsFake{models: map[string]entity.InferenceModel{"m1": {ID: "m1", TenantID: "t1", Name: "med-gemma", ContainerID: "c1"}}},
		Docker:        docker,
		GPUs:          wakeGPUsFake{devices: devices},
		DefaultGPUMiB: 10000,
		MarginMiB:     1000,
		IdleTimeout:   time.Hour,
		RateWindow:    30 * time.Second,
		Now:           func() time.Time { return now },
	}
	return service, docker, &now
}

func sweepIdle(service *ModelWakeService) {
	service.sleepIdle(context.Background(), service.inState(entity.ModelPowerRunning))
}

func gpu(uuid string, free int) GPUDeviceView {
	return GPUDeviceView{UUID: uuid, FreeMemoryMiB: intPtr(free)}
}

func TestWakeStartsAStoppedModelWhenEveryGPUHasRoom(t *testing.T) {
	service, docker, _ := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 12000), gpu("g1", 15000))
	result, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	if err != nil {
		t.Fatalf("wake: %v", err)
	}
	if result.State != ModelStateWaking || len(docker.started) != 1 || docker.started[0] != "c1" {
		t.Fatalf("expected the container to start, got %+v started=%v", result, docker.started)
	}
}

func TestWakeRefusesWhenAnyGPUOfAnUnpinnedContainerIsShort(t *testing.T) {
	service, docker, _ := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 5000), gpu("g1", 15000))
	_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	var capacity *WakeCapacityError
	if !errors.As(err, &capacity) || capacity.RequiredMiB != 10000 || capacity.AvailableMiB != 5000 {
		t.Fatalf("expected a capacity refusal, got %v", err)
	}
	if len(docker.started) != 0 {
		t.Fatal("nothing may start without GPU room")
	}
}

func TestWakeOfAPinnedContainerChecksOnlyItsGPU(t *testing.T) {
	service, docker, _ := newWakeFixture(dockerTypes.LifecycleStopped, "g1", gpu("g0", 1000), gpu("g1", 15000))
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); err != nil {
		t.Fatalf("wake: %v", err)
	}
	if len(docker.started) != 1 {
		t.Fatal("expected a start")
	}
}

func TestWakeRefusesAnUnmeasuredGPUAndRespectsTheManagerLedger(t *testing.T) {
	service, _, _ := newWakeFixture(dockerTypes.LifecycleStopped, "", GPUDeviceView{UUID: "g0"})
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); !errors.As(err, new(*WakeCapacityError)) {
		t.Fatalf("unmeasured GPU must refuse, got %v", err)
	}
	ledger := gpu("g0", 20000)
	ledger.ManagerCapacityMiB, ledger.ManagerAvailableMiB = 24000, 6000
	service, _, _ = newWakeFixture(dockerTypes.LifecycleStopped, "", ledger)
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); !errors.As(err, new(*WakeCapacityError)) {
		t.Fatalf("manager reservations must count, got %v", err)
	}
}

func TestWakeIsIdempotentAndRateLimited(t *testing.T) {
	service, docker, _ := newWakeFixture(dockerTypes.LifecycleRunning, "", gpu("g0", 20000))
	result, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	if err != nil || result.State != ModelStateRunning || len(docker.started) != 0 {
		t.Fatalf("running model must be reported, not restarted: %+v %v", result, err)
	}
	service, docker, _ = newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 20000))
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); err != nil {
		t.Fatal(err)
	}
	// A second click while the model is waking returns the wake in progress.
	again, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	if err != nil || again.State != ModelStateWaking || again.RequiredMiB != 10000 {
		t.Fatalf("expected the wake in progress, got %+v %v", again, err)
	}
	if len(docker.started) != 1 {
		t.Fatalf("one start expected, got %v", docker.started)
	}
	// A refused wake asked again within the window is rate limited.
	service, _, _ = newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 2000))
	for _, want := range []string{apiError.ModelWakeNoGPUCapacity, apiError.ModelWakeRateLimited} {
		if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); err == nil || err.Error() != want {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
}

func TestWakeChecksTheTenantAndUsesPerModelMemory(t *testing.T) {
	service, _, _ := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 20000))
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "other", UserID: "u1", RegistrationID: "m1"}); err == nil || err.Error() != apiError.MissingRecord {
		t.Fatalf("another tenant's model must not be found, got %v", err)
	}
	service, _, _ = newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 20000))
	service.PerModelGPUMiB = map[string]int{"med-gemma": 30000}
	var capacity *WakeCapacityError
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); !errors.As(err, &capacity) || capacity.RequiredMiB != 30000 {
		t.Fatalf("per-model memory must apply, got %v", err)
	}
}

func TestIdleSleepStopsOnlyIdleWokenModels(t *testing.T) {
	service, docker, now := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 20000))
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); err != nil {
		t.Fatal(err)
	}
	info := docker.info["c1"]
	info.Lifecycle = dockerTypes.LifecycleRunning
	docker.info["c1"] = info

	service.checkWaking(context.Background())
	*now = now.Add(30 * time.Minute)
	end, admitted := service.Begin("c1")
	if !admitted {
		t.Fatal("a prediction on a running woken model must be admitted")
	}
	*now = now.Add(2 * time.Hour)
	sweepIdle(service)
	if len(docker.stopped) != 0 {
		t.Fatal("a model with a running prediction must not be stopped")
	}
	end()
	*now = now.Add(59 * time.Minute)
	sweepIdle(service)
	if len(docker.stopped) != 0 {
		t.Fatal("stopped before the idle timeout")
	}
	*now = now.Add(2 * time.Minute)
	sweepIdle(service)
	if len(docker.stopped) != 1 || docker.stopped[0] != "c1" {
		t.Fatalf("expected auto-sleep, got %v", docker.stopped)
	}
	// Models this process did not wake are never stopped.
	endOther, _ := service.Begin("other")
	endOther()
	sweepIdle(service)
	if len(docker.stopped) != 1 {
		t.Fatal("unexpected stop")
	}
}

// stopDockerFake blocks StopContainer until released, to admit a prediction
// in the middle of an auto-sleep stop.
type blockingStopDocker struct {
	*wakeDockerFake
	during     func()
	inspectErr error
}

func (fake *blockingStopDocker) GetContainerInfo(ctx context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	if fake.inspectErr != nil {
		return dockerTypes.GetContainerInfoResult{}, fake.inspectErr
	}
	return fake.wakeDockerFake.GetContainerInfo(ctx, id)
}

func (fake *blockingStopDocker) StopContainer(ctx context.Context, id string) error {
	if fake.during != nil {
		fake.during()
	}
	return fake.wakeDockerFake.StopContainer(ctx, id)
}

func wokenRunning(t *testing.T) (*ModelWakeService, *wakeDockerFake, *time.Time) {
	t.Helper()
	service, docker, now := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 20000))
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); err != nil {
		t.Fatal(err)
	}
	info := docker.info["c1"]
	info.Lifecycle = dockerTypes.LifecycleRunning
	docker.info["c1"] = info
	service.checkWaking(context.Background())
	*now = now.Add(2 * time.Hour)
	return service, docker, now
}

func TestPredictionIsRefusedWhileAutoSleepStopsTheContainer(t *testing.T) {
	service, docker, _ := wokenRunning(t)
	admittedDuringStop := true
	service.Docker = &blockingStopDocker{wakeDockerFake: docker, during: func() {
		_, admittedDuringStop = service.Begin("c1")
	}}
	sweepIdle(service)
	if admittedDuringStop {
		t.Fatal("a prediction must not be admitted on a container auto-sleep is stopping")
	}
	if len(docker.stopped) != 1 {
		t.Fatalf("expected the stop, got %v", docker.stopped)
	}
	if _, ok := service.Begin("c1"); !ok {
		t.Fatal("after the stop the session is gone: Begin no longer refuses")
	}
}

func TestInspectionFailureKeepsTheSessionForALaterTick(t *testing.T) {
	service, docker, _ := wokenRunning(t)
	failing := &blockingStopDocker{wakeDockerFake: docker, inspectErr: errors.New("docker busy")}
	service.Docker = failing
	sweepIdle(service)
	if len(docker.stopped) != 0 {
		t.Fatal("nothing can be stopped while inspection fails")
	}
	failing.inspectErr = nil
	sweepIdle(service)
	if len(docker.stopped) != 1 {
		t.Fatalf("the session must survive a failed inspection and stop later, got %v", docker.stopped)
	}
}

func TestDeclaredModelMemoryIsRequired(t *testing.T) {
	service, _, _ := newWakeFixture(dockerTypes.LifecycleStopped, "", gpu("g0", 5000))
	// 3,320 MiB declared + 1,000 margin fits in 5,000 MiB (the 10,000 default would not).
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1", ModelGPUMiB: 3320}); err != nil {
		t.Fatalf("declared memory must be used, got %v", err)
	}
}

func TestSleepingGPUUsesProcessSamplesWhenNoContainerProbesIt(t *testing.T) {
	device := GPUDeviceView{UUID: "g0", ManagerCapacityMiB: 24000, ManagerAvailableMiB: 24000, ForeignMiB: intPtr(4000), ManagedMiB: intPtr(0)}
	service, _, _ := newWakeFixture(dockerTypes.LifecycleStopped, "g0", device)
	if _, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); err != nil {
		t.Fatalf("a GPU whose containers all sleep must still be measurable, got %v", err)
	}
	unmeasured, _, _ := newWakeFixture(dockerTypes.LifecycleStopped, "g0", GPUDeviceView{UUID: "g0", ManagerCapacityMiB: 24000})
	var capacity *WakeCapacityError
	if _, err := unmeasured.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"}); !errors.As(err, &capacity) {
		t.Fatalf("an unmeasured GPU must still be refused, got %v", err)
	}
}

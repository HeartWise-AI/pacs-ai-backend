package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/dockerinference"
	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// powerStoreFake keeps the rows of model_power_sessions with the conditional
// writes of the repository.
type powerStoreFake struct {
	mu   sync.Mutex
	rows map[string]entity.ModelPowerSession
	err  error
	// onMove runs while a transition is being stored.
	onMove func(to entity.ModelPower)
}

func newPowerStore() *powerStoreFake {
	return &powerStoreFake{rows: map[string]entity.ModelPowerSession{}}
}

func (store *powerStoreFake) LoadModelPowerSessions(context.Context) ([]entity.ModelPowerSession, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	var rows []entity.ModelPowerSession
	for _, row := range store.rows {
		rows = append(rows, row)
	}
	return rows, store.err
}

func (store *powerStoreFake) MoveModelPowerSession(_ context.Context, from entity.ModelPower, session entity.ModelPowerSession) (bool, error) {
	if store.onMove != nil {
		store.onMove(session.State)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.err != nil {
		return false, store.err
	}
	current := entity.ModelPowerSleeping
	if row, ok := store.rows[session.ContainerID]; ok {
		current = row.State
	}
	if current != from || !from.CanTransitionTo(session.State) {
		return false, nil
	}
	if session.State == entity.ModelPowerSleeping {
		delete(store.rows, session.ContainerID)
	} else {
		store.rows[session.ContainerID] = session
	}
	return true, nil
}

func (store *powerStoreFake) TouchModelPowerSession(_ context.Context, session entity.ModelPowerSession) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if row, ok := store.rows[session.ContainerID]; ok && store.err == nil {
		row.LastUsedAt = session.LastUsedAt
		if session.StartedAt != nil {
			row.StartedAt = session.StartedAt
		}
		store.rows[session.ContainerID] = row
	}
	return store.err
}

func (store *powerStoreFake) state(id string) entity.ModelPower {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.rows[id].State
}

// powerDockerFake is a Docker host whose containers really change state.
type powerDockerFake struct {
	mu       sync.Mutex
	now      func() time.Time
	info     map[string]dockerTypes.GetContainerInfoResult
	started  []string
	stopped  []string
	inspects int
	onStart  func()
	onStop   func()
	startErr error
	stopErr  error
}

func (fake *powerDockerFake) GetContainerInfo(_ context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.inspects++
	info, ok := fake.info[id]
	if !ok {
		return dockerTypes.GetContainerInfoResult{}, fmt.Errorf("no such container: %w", errdefs.ErrNotFound)
	}
	return info, nil
}

func (fake *powerDockerFake) set(id string, lifecycle dockerTypes.Lifecycle) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	info := fake.info[id]
	info.Lifecycle = lifecycle
	fake.info[id] = info
}

func (fake *powerDockerFake) StartContainer(ctx context.Context, id string) error {
	_, err := fake.StartStoppedContainer(ctx, id)
	return err
}

func (fake *powerDockerFake) StartStoppedContainer(_ context.Context, id string) (bool, error) {
	if fake.onStart != nil {
		fake.onStart()
	}
	fake.mu.Lock()
	fake.started = append(fake.started, id)
	fake.mu.Unlock()
	if fake.startErr != nil {
		return false, fake.startErr
	}
	return fake.start(id), nil
}

// start is a container start by anybody: it gives a new start time. It reports
// false, as Docker does, when the container already runs.
func (fake *powerDockerFake) start(id string) bool {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	info := fake.info[id]
	if info.Lifecycle == dockerTypes.LifecycleRunning {
		return false
	}
	info.Lifecycle, info.StartedAt = dockerTypes.LifecycleRunning, fake.now()
	fake.info[id] = info
	return true
}

func (fake *powerDockerFake) StopContainer(_ context.Context, id string) error {
	if fake.onStop != nil {
		fake.onStop()
	}
	if fake.stopErr != nil {
		return fake.stopErr
	}
	fake.mu.Lock()
	fake.stopped = append(fake.stopped, id)
	fake.mu.Unlock()
	fake.set(id, dockerTypes.LifecycleStopped)
	return nil
}

// powerHost is one Docker host, one database and a clock; each process() is an
// api-pacs process on it.
type powerHost struct {
	docker *powerDockerFake
	store  *powerStoreFake
	now    time.Time
	ready  bool
	gpus   []GPUDeviceView
}

func newPowerHost(gpus ...GPUDeviceView) *powerHost {
	host := &powerHost{
		docker: &powerDockerFake{info: map[string]dockerTypes.GetContainerInfoResult{
			"c1":        {ID: "c1", Name: "/med-gemma", Lifecycle: dockerTypes.LifecycleStopped, GPUUUID: "g0"},
			"c2":        {ID: "c2", Name: "/other", Lifecycle: dockerTypes.LifecycleStopped, GPUUUID: "g0"},
			"c3":        {ID: "c3", Name: "/far", Lifecycle: dockerTypes.LifecycleStopped, GPUUUID: "g1"},
			"always-on": {ID: "always-on", Name: "/panecho", Lifecycle: dockerTypes.LifecycleRunning, GPUUUID: "g0"},
		}},
		store: newPowerStore(), ready: true, gpus: gpus,
		now: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
	}
	host.docker.now = func() time.Time { return host.now }
	return host
}

// row is a stored session of a container started by it.
func (host *powerHost) row(id string, state entity.ModelPower) {
	host.docker.start(id)
	started := host.docker.info[id].StartedAt
	host.store.rows[id] = entity.ModelPowerSession{ContainerID: id, TenantID: "t1", ModelName: id, State: state,
		StateSince: host.now, WokenAt: host.now, LastUsedAt: host.now, StartedAt: &started}
}

func (host *powerHost) process() *ModelWakeService {
	models := map[string]entity.InferenceModel{}
	for registration, container := range map[string]string{"m1": "c1", "m2": "c2", "m3": "c3", "m4": "always-on"} {
		models[registration] = entity.InferenceModel{ID: registration, TenantID: "t1", Name: registration, ContainerID: container}
	}
	return &ModelWakeService{
		Models: wakeModelsFake{models: models}, Docker: host.docker, GPUs: wakeGPUsFake{devices: host.gpus}, Store: host.store,
		DefaultGPUMiB: 10000, MarginMiB: 1000, IdleTimeout: time.Hour, WakeTimeout: 10 * time.Minute, RateWindow: 30 * time.Second,
		Now:   func() time.Time { return host.now },
		Ready: func(context.Context, string) bool { return host.ready },
	}
}

// takeOver is an administrator's action that is over at once.
func takeOver(service *ModelWakeService, id string) error {
	done, err := service.TakeOver(context.Background(), id)
	done()
	return err
}

func wake(t *testing.T, service *ModelWakeService, registration string) {
	t.Helper()
	result, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: registration})
	require.NoError(t, err)
	require.Equal(t, ModelStateWaking, result.State)
}

func TestModelPowerFromDockerAndSession(t *testing.T) {
	const none = entity.ModelPower("")
	for lifecycle, want := range map[dockerTypes.Lifecycle]map[entity.ModelPower]entity.ModelPower{
		dockerTypes.LifecycleStopped:  {none: "sleeping", "waking": "waking", "running": "sleeping", "idle_stopping": "sleeping", "unavailable": "unavailable"},
		dockerTypes.LifecycleStarting: {none: "waking", "waking": "waking", "running": "waking", "idle_stopping": "idle_stopping", "unavailable": "unavailable"},
		dockerTypes.LifecycleRunning:  {none: "running", "waking": "waking", "running": "running", "idle_stopping": "idle_stopping", "unavailable": "unavailable"},
		dockerTypes.LifecycleStopping: {none: "idle_stopping", "waking": "idle_stopping", "running": "idle_stopping", "idle_stopping": "idle_stopping", "unavailable": "idle_stopping"},
		dockerTypes.LifecyclePaused:   {none: "unavailable", "waking": "unavailable", "running": "unavailable", "idle_stopping": "unavailable", "unavailable": "unavailable"},
		dockerTypes.LifecycleDegraded: {none: "unavailable", "running": "unavailable"},
		dockerTypes.LifecycleUnknown:  {none: "unavailable", "running": "unavailable"},
	} {
		for session, power := range want {
			require.Equal(t, power, modelPowerFrom(lifecycle, session), "%s with session %q", lifecycle, session)
		}
	}
}

// Every (from, to) pair through the only writer: the table's entries succeed
// in memory and in the store, all others change neither.
func TestMoveAllowsOnlyTheTransitionTable(t *testing.T) {
	for _, from := range entity.ModelPowers {
		for _, to := range entity.ModelPowers {
			host := newPowerHost()
			row := entity.ModelPowerSession{ContainerID: "c1", ModelName: "med-gemma", State: from}
			if from != entity.ModelPowerSleeping {
				host.store.rows["c1"] = row
			}
			service := host.process()
			require.NoError(t, service.restore(context.Background()))
			session := service.sessions["c1"]
			if session == nil {
				session = &wakeSession{ModelPowerSession: row}
			}
			moved := service.move(context.Background(), session, to, "test", nil)
			require.Equal(t, from.CanTransitionTo(to), moved, "%s -> %s", from, to)
			want := from
			if moved {
				want = to
			}
			if want == entity.ModelPowerSleeping {
				require.Empty(t, service.sessions)
				require.Empty(t, host.store.rows)
				continue
			}
			require.Equal(t, want, service.sessions["c1"].State)
			require.Equal(t, want, host.store.state("c1"))
		}
	}
}

// Harm: a restart of api-pacs dropped the sessions, so woken models kept their
// GPU memory forever. An always-on model must keep running.
func TestWokenModelSleepsAtItsDeadlineAfterARestart(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	before := host.process()
	before.tick(context.Background())
	wake(t, before, "m1")
	before.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
	host.now = host.now.Add(10 * time.Minute)
	end, ok := before.Begin("c1")
	require.True(t, ok)
	end()
	host.now = host.now.Add(time.Minute)
	before.tick(context.Background()) // stores the last use

	after := host.process()
	after.tick(context.Background())
	host.now = host.now.Add(58 * time.Minute)
	after.tick(context.Background())
	require.Empty(t, host.docker.stopped, "the last use before the restart counts")
	host.now = host.now.Add(2 * time.Minute)
	after.tick(context.Background())
	require.Equal(t, []string{"c1"}, host.docker.stopped, "only the woken model sleeps")
	require.Empty(t, host.store.rows)
	require.Equal(t, entity.ModelPowerRunning, after.PowerOf("always-on", dockerTypes.LifecycleRunning))
}

func TestRestartResumesAWakeAndAStopInProgress(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	host.ready = false
	wake(t, host.process(), "m1")
	host.row("c2", entity.ModelPowerIdleStopping)

	after := host.process()
	after.tick(context.Background())
	require.Equal(t, []string{"c2"}, host.docker.stopped)
	require.Equal(t, 10000, after.reservedMiB("g0", nil), "the wake in progress keeps its reservation")
	host.ready = true
	after.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
	sampled := host.now.Add(time.Second)
	require.Zero(t, after.reservedMiB("g0", &sampled))
}

// Harm: a container that was not "running" at its idle deadline was forgotten.
func TestModelNotRunningAtItsIdleDeadlineStillSleepsLater(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	host.docker.set("c1", dockerTypes.LifecyclePaused)
	host.now = host.now.Add(2 * time.Hour)
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped)
	host.docker.set("c1", dockerTypes.LifecycleStarting)
	host.now = host.now.Add(2 * time.Minute)
	service.tick(context.Background())
	require.Equal(t, []string{"c1"}, host.docker.stopped)
}

// Harm: two wakes read the same free memory and both started.
func TestConcurrentWakesCannotOvercommitAGPU(t *testing.T) {
	for range 20 {
		host := newPowerHost(gpu("g0", 15000), gpu("g1", 15000)) // room for one per GPU
		service := host.process()
		var group sync.WaitGroup
		errs := make([]error, 3)
		for index, registration := range []string{"m1", "m2", "m3"} {
			group.Add(1)
			go func() {
				defer group.Done()
				_, errs[index] = service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u" + registration, RegistrationID: registration})
			}()
		}
		group.Wait()
		refused := 0
		for _, err := range errs[:2] {
			var capacity *WakeCapacityError
			if errors.As(err, &capacity) {
				refused++
				require.Equal(t, 5000, capacity.AvailableMiB)
			}
		}
		require.Equal(t, 1, refused, "exactly one of the two models on g0 must be refused: %v", errs)
		require.NoError(t, errs[2], "a model on another GPU is not held back")
		require.Len(t, host.docker.started, 2)
	}
}

func TestReservationEndsWithTheWake(t *testing.T) {
	for name, finish := range map[string]func(*powerHost){
		"running": func(host *powerHost) { host.ready = true },
		"crashed": func(host *powerHost) { host.docker.set("c1", dockerTypes.LifecycleStopped) },
		"timeout": func(host *powerHost) { host.now = host.now.Add(10 * time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			host := newPowerHost(gpu("g0", 15000))
			host.ready = false
			service := host.process()
			wake(t, service, "m1")
			service.tick(context.Background())
			_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u2", RegistrationID: "m2"})
			require.ErrorAs(t, err, new(*WakeCapacityError))
			finish(host)
			service.tick(context.Background())
			sampled := host.now.Add(time.Second)
			host.gpus[0].TelemetrySampledAt = &sampled
			require.Zero(t, service.reservedMiB("g0", &sampled))
			wake(t, service, "m2") // the GPU fake still reports 15000 MiB free
		})
	}
	// A start Docker refuses releases it at once.
	host := newPowerHost(gpu("g0", 15000))
	host.docker.startErr = errors.New("no such device")
	service := host.process()
	_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	require.EqualError(t, err, apiError.DockerError)
	require.Equal(t, entity.ModelPowerUnavailable, host.store.state("c1"))
	sampled := host.now.Add(time.Second)
	require.Zero(t, service.reservedMiB("g0", &sampled))
}

func TestDoubleWakeIsOneStart(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	host.docker.onStart = func() { // the second request arrives during Docker's start
		result, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u2", RegistrationID: "m1"})
		require.NoError(t, err)
		require.Equal(t, WakeResult{State: ModelStateWaking, ContainerID: "c1", RequiredMiB: 10000}, result)
		service.tick(context.Background()) // must not take the unstarted container for a crash
		require.Equal(t, entity.ModelPowerWaking, host.store.state("c1"))
	}
	wake(t, service, "m1")
	require.Len(t, host.docker.started, 1)

	host = newPowerHost(gpu("g0", 40000))
	service = host.process()
	var group sync.WaitGroup
	for range 10 { // the same user, so the rate limit would refuse nine
		group.Add(1)
		go func() {
			defer group.Done()
			_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
			require.NoError(t, err)
		}()
	}
	group.Wait()
	require.Len(t, host.docker.started, 1)

	// Another process on the same database does not start it again either.
	stale := host.process()
	require.NoError(t, stale.restore(context.Background()))
	delete(stale.sessions, "c1")
	host.docker.set("c1", dockerTypes.LifecycleStopped)
	wake(t, stale, "m1")
	require.Len(t, host.docker.started, 1)
}

func TestWakeTimeoutIsUnavailableThenSleeping(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	host.ready = false
	service := host.process()
	wake(t, service, "m1")
	host.now = host.now.Add(9 * time.Minute)
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerWaking, service.PowerOf("c1", dockerTypes.LifecycleRunning))
	host.now = host.now.Add(time.Minute)
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerUnavailable, service.PowerOf("c1", dockerTypes.LifecycleRunning))
	_, admitted := service.Begin("c1")
	require.False(t, admitted)
	_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	require.EqualError(t, err, apiError.InferenceModelUnavailable)

	host.now = host.now.Add(time.Minute)
	service.tick(context.Background())
	require.Equal(t, []string{"c1"}, host.docker.stopped, "its container must not keep GPU memory")
	require.Empty(t, host.store.rows)
	wake(t, service, "m1")
	require.Equal(t, 1, service.transitions["waking->unavailable"])
	require.Equal(t, 1, service.transitions["unavailable->sleeping"])
	require.Equal(t, 2, service.transitions["sleeping->waking"])
}

func TestFailedStopReturnsToRunningAndIsRetried(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	host.docker.stopErr = errors.New("docker busy")
	host.now = host.now.Add(2 * time.Hour)
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
	host.docker.stopErr = nil
	host.now = host.now.Add(time.Minute)
	service.tick(context.Background())
	require.Equal(t, []string{"c1"}, host.docker.stopped)
	require.Empty(t, host.store.rows)
}

func TestWakeOfAModelGoingToSleepIsRefused(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	session := service.sessions["c1"]
	require.True(t, service.move(context.Background(), session, entity.ModelPowerIdleStopping, "test", nil))
	_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	require.EqualError(t, err, apiError.ModelGoingToSleep)
}

func TestModelStartedByAnAdministratorIsNotPutToSleep(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	host.docker.set("c1", dockerTypes.LifecycleStopped)
	require.NoError(t, takeOver(service, "c1"))
	host.docker.set("c1", dockerTypes.LifecycleRunning)
	host.now = host.now.Add(3 * time.Hour)
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped)
}

func TestSessionOfARemovedContainerEnds(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	delete(host.docker.info, "c1") // replaced by a deployment
	host.now = host.now.Add(2 * time.Hour)
	service.tick(context.Background())
	require.Empty(t, host.store.rows)
}

// Nothing starts without a stored session, or it would never sleep again.
func TestStoreFailureStartsNothingAndLosesNothing(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	host.store.err = errors.New("database down")
	for range 2 {
		_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
		require.EqualError(t, err, apiError.InferenceUpgradeUnavailable)
	}
	require.Empty(t, host.docker.started)
	host.store.err = nil
	wake(t, service, "m1")
	host.store.err = errors.New("database down")
	service.tick(context.Background())
	require.Equal(t, 10000, service.reservedMiB("g0", nil), "an unstored transition is taken back")
	host.store.err = nil
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
}

func TestTicksWithoutWorkAreCheap(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	inspects := host.docker.inspects
	for range 100 { // 50 minutes of sweeps, before the idle deadline
		host.now = host.now.Add(30 * time.Second)
		service.tick(context.Background())
	}
	require.LessOrEqual(t, host.docker.inspects-inspects, 5, "one inspection of a woken model every 10 minutes")
}

type modelAPIFake struct {
	infoErr, runtimeErr error
	state               dockerInferenceTypes.ModelRuntimeState
}

func (fake modelAPIFake) GetModelInfo(context.Context, string) (dockerInferenceTypes.GetModelInfoResponse, error) {
	return dockerInferenceTypes.GetModelInfoResponse{Success: true}, fake.infoErr
}

func (fake modelAPIFake) GetModelRuntime(context.Context, string) (dockerInferenceTypes.ModelRuntime, error) {
	return dockerInferenceTypes.ModelRuntime{State: fake.state}, fake.runtimeErr
}

func TestModelAnswers(t *testing.T) {
	down := errors.New("refused")
	require.False(t, ModelAnswers(modelAPIFake{infoErr: down})(context.Background(), "m"))
	require.False(t, ModelAnswers(modelAPIFake{state: dockerInferenceTypes.RuntimeLoading})(context.Background(), "m"))
	require.True(t, ModelAnswers(modelAPIFake{state: dockerInferenceTypes.RuntimeUnloaded})(context.Background(), "m"))
	require.True(t, ModelAnswers(modelAPIFake{runtimeErr: &dockerinference.LifecycleStatusError{StatusCode: 404}})(context.Background(), "m"), "an image without the runtime endpoint")
	for _, err := range []error{down, context.DeadlineExceeded, &dockerinference.LifecycleStatusError{StatusCode: 502}, &dockerinference.LifecycleStatusError{StatusCode: 401}} {
		require.False(t, ModelAnswers(modelAPIFake{runtimeErr: err})(context.Background(), "m"), "%v", err)
	}
	for _, state := range []dockerInferenceTypes.ModelRuntimeState{dockerInferenceTypes.RuntimeError, dockerInferenceTypes.RuntimeEvicting} {
		require.False(t, ModelAnswers(modelAPIFake{state: state})(context.Background(), "m"), "%s", state)
	}
}

package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	api "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// Two rules hold in every test of this file: a model is never stopped while a
// run uses it, and an always-on model is never stopped.

// runningWoken is a woken model that answers, two idle hours later.
func runningWoken(t *testing.T) (*powerHost, *ModelWakeService) {
	t.Helper()
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
	host.now = host.now.Add(2 * time.Hour)
	return host, service
}

func (host *powerHost) sweep(service *ModelWakeService) {
	host.now = host.now.Add(2 * time.Minute)
	service.tick(context.Background())
}

func (host *powerHost) lifecycle(id string) dockerTypes.Lifecycle {
	host.docker.mu.Lock()
	defer host.docker.mu.Unlock()
	return host.docker.info[id].Lifecycle
}

// The end of a prediction was lost when its session was reloaded meanwhile:
// the model counted as in use forever and never slept.
func TestUseThatSpansAReloadEnds(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	end, ok := service.Begin("c1")
	require.True(t, ok)
	row := host.store.rows["c1"]
	row.State, row.ReservedMiB = entity.ModelPowerRunning, 0 // another process stored it first
	host.store.rows["c1"] = row
	service.tick(context.Background())
	host.now = host.now.Add(2 * time.Hour)
	host.sweep(service)
	require.Empty(t, host.docker.stopped, "still predicting")
	end()
	host.now = host.now.Add(2 * time.Hour)
	host.sweep(service)
	require.Equal(t, []string{"c1"}, host.docker.stopped)
}

func TestReloadKeepsALaterUseAndATransitionInProgress(t *testing.T) {
	host, service := runningWoken(t)
	end, _ := service.Begin("c1")
	end()
	used := host.now
	require.NoError(t, service.reload(context.Background(), "c1"))
	require.Equal(t, used, service.sessions["c1"].LastUsedAt)
	session := service.sessions["c1"]
	host.store.onMove = func(entity.ModelPower) { require.NoError(t, service.reload(context.Background(), "c1")) }
	require.True(t, service.move(context.Background(), session, entity.ModelPowerIdleStopping, "test", nil))
	require.Same(t, session, service.sessions["c1"])
}

// Harm: a prediction that started before the sessions were read (right after a
// restart, or during a database failure) was not counted.
func TestPredictionStartedBeforeTheSessionsAreKnownHoldsTheModel(t *testing.T) {
	host, _ := runningWoken(t)
	after := host.process()
	host.store.err = errors.New("database down")
	after.tick(context.Background())
	end, ok := after.Begin("c1")
	require.True(t, ok)
	host.store.err = nil
	host.sweep(after)
	host.now = host.now.Add(3 * time.Hour)
	host.sweep(after)
	require.Empty(t, host.docker.stopped)
	end()
	host.sweep(after)
	require.Empty(t, host.docker.stopped, "the idle clock starts at the end of the prediction")
	host.now = host.now.Add(time.Hour)
	host.sweep(after)
	require.Equal(t, []string{"c1"}, host.docker.stopped)
}

// An administrator's stop, start or restart makes the model always on,
// whatever the state of its wake session and of the database.
func TestAdministratorsTakeAContainerOverInEveryState(t *testing.T) {
	for _, state := range []entity.ModelPower{entity.ModelPowerWaking, entity.ModelPowerRunning, entity.ModelPowerIdleStopping, entity.ModelPowerUnavailable} {
		for _, restarted := range []bool{true, false} {
			host := newPowerHost(gpu("g0", 40000))
			host.row("c1", state)
			service := host.process() // sessions not read yet
			require.True(t, service.TakenOverByOperator(context.Background(), "c1"))
			if restarted {
				host.docker.set("c1", dockerTypes.LifecycleStopped)
				host.now = host.now.Add(time.Second)
				host.docker.start("c1")
			}
			require.Empty(t, host.store.rows, "%s", state)
			for range 5 {
				host.now = host.now.Add(2 * time.Hour)
				service.tick(context.Background())
			}
			require.Empty(t, host.docker.stopped, "%s", state)
			require.Equal(t, entity.ModelPowerRunning, service.PowerOf("c1", dockerTypes.LifecycleRunning))
		}
	}
}

func TestTakeoverDuringATransitionOrADatabaseFailureIsNotLost(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	wake(t, service, "m1")
	done := make(chan bool, 1)
	host.store.onMove = func(to entity.ModelPower) {
		if to == entity.ModelPowerRunning { // while "the model answers" is being stored
			go func() { done <- service.TakenOverByOperator(context.Background(), "c1") }()
			time.Sleep(30 * time.Millisecond)
		}
	}
	service.tick(context.Background())
	require.True(t, <-done)
	require.Empty(t, host.store.rows)

	host, service = runningWoken(t)
	host.store.err = errors.New("database down")
	require.True(t, service.TakenOverByOperator(context.Background(), "c1"))
	host.sweep(service)
	host.store.err = nil
	host.sweep(service)
	require.Empty(t, host.docker.stopped)
	require.Empty(t, host.store.rows, "deleted by a later tick")
}

// An administrator's start waits for the auto-sleep stop that is already with
// Docker; otherwise that stop would hit the container just started.
func TestTakeoverWaitsForAStopInProgress(t *testing.T) {
	host, service := runningWoken(t)
	done := make(chan bool, 1)
	host.docker.onStop = func() {
		go func() {
			ok := service.TakenOverByOperator(context.Background(), "c1")
			host.docker.start("c1")
			done <- ok
		}()
		time.Sleep(50 * time.Millisecond)
		require.Equal(t, dockerTypes.LifecycleRunning, host.lifecycle("c1"))
	}
	service.tick(context.Background())
	require.True(t, <-done)
	require.Equal(t, dockerTypes.LifecycleRunning, host.lifecycle("c1"), "started after the stop")
	host.docker.onStop = nil
	host.now = host.now.Add(5 * time.Hour)
	host.sweep(service)
	require.Len(t, host.docker.stopped, 1)
}

// A container started by anything that does not tell this service (docker CLI,
// a dispatch, a host restart) is not ours to stop.
func TestContainerStartedAgainOutsideIsNeverStopped(t *testing.T) {
	for _, state := range []entity.ModelPower{entity.ModelPowerWaking, entity.ModelPowerRunning, entity.ModelPowerIdleStopping, entity.ModelPowerUnavailable} {
		host := newPowerHost(gpu("g0", 40000))
		host.row("c1", state)
		host.docker.set("c1", dockerTypes.LifecycleStopped)
		host.now = host.now.Add(2 * time.Hour)
		host.docker.start("c1")
		service := host.process()
		for range 5 {
			host.now = host.now.Add(2 * time.Hour)
			service.tick(context.Background())
		}
		require.Empty(t, host.docker.stopped, "%s", state)
		require.Empty(t, host.store.rows, "%s", state)
	}
	// Also when api-pacs stopped between storing the wake and starting it.
	host := newPowerHost(gpu("g0", 40000))
	host.row("c1", entity.ModelPowerWaking)
	row := host.store.rows["c1"]
	row.StartedAt, row.WokenAt = nil, host.now.Add(-time.Hour)
	host.store.rows["c1"] = row
	service := host.process()
	service.tick(context.Background())
	require.Empty(t, host.store.rows)
}

func TestCrashWhileWakingIsStillAFailedWake(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	host.ready = false
	service := host.process()
	wake(t, service, "m1")
	host.now = host.now.Add(3 * time.Minute)
	info := host.docker.info["c1"]
	info.StartedAt, info.RestartCount = host.now, 2 // Docker's restart policy
	host.docker.info["c1"] = info
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerWaking, host.store.state("c1"))
	host.now = host.now.Add(10 * time.Minute)
	service.tick(context.Background())
	host.sweep(service)
	require.Equal(t, []string{"c1"}, host.docker.stopped, "a crash loop must not keep the GPU")
}

// Every source of use holds the model, and so does an unknown answer.
func TestModelInUseIsNotStopped(t *testing.T) {
	yes := func(context.Context, entity.ModelPowerSession) (bool, error) { return true, nil }
	runtime := func(activity ModelActivity, err error) func(context.Context, string) (ModelActivity, error) {
		return func(_ context.Context, name string) (ModelActivity, error) {
			require.Equal(t, "med-gemma", name)
			return activity, err
		}
	}
	unknown := errors.New("no answer")
	for name, use := range map[string]func(*powerHost, *ModelWakeService){
		"waiting run": func(_ *powerHost, s *ModelWakeService) { s.Runs = yes },
		"runs unknown": func(_ *powerHost, s *ModelWakeService) {
			s.Runs = func(context.Context, entity.ModelPowerSession) (bool, error) { return false, unknown }
		},
		"predicting":      func(_ *powerHost, s *ModelWakeService) { s.Activity = runtime(ModelActivity{Predicting: true}, nil) },
		"loading":         func(_ *powerHost, s *ModelWakeService) { s.Activity = runtime(ModelActivity{Changing: true}, nil) },
		"runtime unknown": func(_ *powerHost, s *ModelWakeService) { s.Activity = runtime(ModelActivity{}, unknown) },
		"used directly": func(host *powerHost, s *ModelWakeService) {
			s.Activity = runtime(ModelActivity{LastUsedAt: host.now.Add(-time.Minute)}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			host, service := runningWoken(t)
			use(host, service)
			service.tick(context.Background())
			host.sweep(service)
			require.Empty(t, host.docker.stopped)
			require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
			// The same for a stop that a restart of api-pacs interrupted.
			host.row("c2", entity.ModelPowerIdleStopping)
			row := host.store.rows["c2"]
			row.LastUsedAt = host.now.Add(-2 * time.Hour)
			host.store.rows["c2"] = row
			resumed := host.process()
			use(host, resumed)
			if activity := resumed.Activity; activity != nil {
				resumed.Activity = func(ctx context.Context, _ string) (ModelActivity, error) { return activity(ctx, "med-gemma") }
			}
			resumed.tick(context.Background())
			require.Empty(t, host.docker.stopped)
			// Free again: it sleeps.
			service.Runs, service.Activity = nil, nil
			host.now = host.now.Add(2 * time.Hour)
			host.sweep(service)
			require.Contains(t, host.docker.stopped, "c1")
		})
	}
}

// A run that appears after the idle decision is seen by the final check.
func TestRunCreatedDuringTheIdleDecisionHoldsTheModel(t *testing.T) {
	host, service := runningWoken(t)
	waiting := false
	service.Runs = func(context.Context, entity.ModelPowerSession) (bool, error) { return waiting, nil }
	host.store.onMove = func(to entity.ModelPower) { waiting = waiting || to == entity.ModelPowerIdleStopping }
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped)
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
}

func TestUnavailableModelWithARunIsNotStopped(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	host.row("c1", entity.ModelPowerUnavailable)
	service := host.process()
	waiting := true
	service.Runs = func(context.Context, entity.ModelPowerSession) (bool, error) { return waiting, nil }
	service.Activity = func(context.Context, string) (ModelActivity, error) { return ModelActivity{}, errors.New("no answer") }
	host.sweep(service)
	require.Empty(t, host.docker.stopped)
	waiting = false
	host.sweep(service)
	require.Equal(t, []string{"c1"}, host.docker.stopped, "a model that never answered is not held by its silence")
}

func TestInterruptedStopWaitsForADeploymentAndIsTriedOncePerSweep(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	host.row("c1", entity.ModelPowerIdleStopping)
	host.now = host.now.Add(2 * time.Hour)
	service := host.process()
	service.RefuseLifecycle = func(context.Context) error { return errors.New(apiError.InferenceUpgradeConflict) }
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped)

	service.RefuseLifecycle = nil
	attempts := 0
	host.docker.onStop = func() { attempts++ }
	host.docker.stopErr = errors.New("docker busy")
	host.row("c2", entity.ModelPowerIdleStopping)
	host.now = host.now.Add(2 * time.Hour)
	other := host.process()
	delete(host.store.rows, "c1")
	other.tick(context.Background())
	require.Equal(t, 1, attempts)
}

func TestDockerCallsOfTheLoopAreBounded(t *testing.T) {
	host, service := runningWoken(t)
	bounded := &deadlineDocker{powerDockerFake: host.docker}
	service.Docker = bounded
	service.tick(context.Background())
	require.Equal(t, []string{"c1"}, host.docker.stopped)
	require.Zero(t, bounded.unbounded)
}

type deadlineDocker struct {
	*powerDockerFake
	unbounded int
}

func (fake *deadlineDocker) GetContainerInfo(ctx context.Context, id string) (dockerTypes.GetContainerInfoResult, error) {
	if _, ok := ctx.Deadline(); !ok {
		fake.unbounded++
	}
	return fake.powerDockerFake.GetContainerInfo(ctx, id)
}

func (fake *deadlineDocker) StopContainer(ctx context.Context, id string) error {
	if _, ok := ctx.Deadline(); !ok {
		fake.unbounded++
	}
	return fake.powerDockerFake.StopContainer(ctx, id)
}

// With auto-sleep off, or long before the deadline, the row of a container
// that was stopped or replaced must not stay.
func TestSessionsOfStoppedContainersEndWithoutAutoSleep(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	service.IdleTimeout = 0
	wake(t, service, "m1")
	service.tick(context.Background())
	host.docker.set("c1", dockerTypes.LifecycleStopped)
	host.now = host.now.Add(10 * time.Minute)
	service.tick(context.Background())
	require.Empty(t, host.store.rows)
}

// Harm: the second click was told "waking" while the claim of the first one
// was still being stored, and that claim then failed.
func TestWakeIsNotReportedBeforeItIsStored(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	service := host.process()
	second := make(chan error, 1)
	host.store.onMove = func(entity.ModelPower) {
		host.store.onMove = nil
		go func() {
			_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u2", RegistrationID: "m1"})
			second <- err
		}()
		time.Sleep(50 * time.Millisecond)
		host.store.mu.Lock()
		host.store.err = errors.New("database down")
		host.store.mu.Unlock()
	}
	_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
	require.Error(t, err)
	require.Error(t, <-second)
	require.Empty(t, host.docker.started)
}

func TestReservationStaysUntilTheTransitionIsStored(t *testing.T) {
	host := newPowerHost(gpu("g0", 15000))
	sampled := host.now.Add(time.Hour) // the sample alone would allow a second model
	host.gpus[0].TelemetrySampledAt = &sampled
	service := host.process()
	wake(t, service, "m1")
	var err error
	host.store.onMove = func(to entity.ModelPower) {
		if to == entity.ModelPowerRunning {
			_, err = service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u2", RegistrationID: "m2"})
		}
	}
	service.tick(context.Background())
	require.ErrorAs(t, err, new(*WakeCapacityError))
}

// Harm: a wake during the last step of auto-sleep answered 503 and then 429.
func TestWakeWhileTheSessionIsBeingDeleted(t *testing.T) {
	host, service := runningWoken(t)
	var err error
	host.store.onMove = func(to entity.ModelPower) {
		if to == entity.ModelPowerSleeping {
			_, err = service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u1", RegistrationID: "m1"})
		}
	}
	service.tick(context.Background())
	require.EqualError(t, err, apiError.ModelGoingToSleep)
	host.store.onMove = nil
	wake(t, service, "m1") // not rate limited
}

// Harm: the GPU sample is up to 5 s (2 min for process samples) old; the
// memory of a model that has just finished waking is not in it.
func TestMemoryOfAModelJustWokenCountsUntilTheGPUIsSampledAgain(t *testing.T) {
	host := newPowerHost(gpu("g0", 15000))
	before := host.now
	host.gpus[0].TelemetrySampledAt = &before
	service := host.process()
	wake(t, service, "m1")
	host.now = host.now.Add(2 * time.Second)
	service.tick(context.Background())
	require.Equal(t, entity.ModelPowerRunning, host.store.state("c1"))
	_, err := service.Wake(context.Background(), WakeRequest{TenantID: "t1", UserID: "u2", RegistrationID: "m2"})
	require.ErrorAs(t, err, new(*WakeCapacityError))
	after := host.now.Add(time.Second)
	host.gpus[0].TelemetrySampledAt = &after
	host.gpus[0].FreeMemoryMiB = intPtr(16000)
	host.now = host.now.Add(time.Minute)
	wake(t, service, "m2")
}

func TestAdoptedModelSleepsAndAnAlwaysOnOneCannotBeAdoptedByAccident(t *testing.T) {
	host := newPowerHost(gpu("g0", 40000))
	host.docker.start("c1")
	service := host.process()
	adopt := func(tenant, registration string) error {
		return service.Adopt(context.Background(), tenant, "admin", registration)
	}
	require.EqualError(t, adopt("t2", "m1"), apiError.MissingRecord)
	require.EqualError(t, adopt("t1", "m2"), apiError.InferenceModelUnavailable, "not running")
	host.now = host.now.Add(5 * time.Hour)
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped, "nothing is adopted by itself")

	require.NoError(t, adopt("t1", "m1"))
	require.NoError(t, adopt("t1", "m1"), "idempotent")
	require.True(t, service.TakenOverByOperator(context.Background(), "c1"), "Start makes it always on again")
	host.now = host.now.Add(5 * time.Hour)
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped)

	require.NoError(t, adopt("t1", "m1"))
	host.now = host.now.Add(59 * time.Minute)
	service.tick(context.Background())
	require.Empty(t, host.docker.stopped, "the idle clock starts at the adoption")
	host.sweep(service)
	require.Equal(t, []string{"c1"}, host.docker.stopped)
}

func TestModelRuntimeActivity(t *testing.T) {
	used := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	for state, want := range map[api.ModelRuntimeState]ModelActivity{
		api.RuntimeReady: {}, api.RuntimeUnloaded: {}, api.RuntimeError: {},
		api.RuntimeBusy: {Predicting: true}, api.RuntimeLoading: {Changing: true}, api.RuntimeEvicting: {Changing: true},
	} {
		want.LastUsedAt = used
		got, err := ModelRuntimeActivity(runtimeFake{runtime: api.ModelRuntime{State: state, LastUsedAt: &used}})(context.Background(), "m")
		require.NoError(t, err)
		require.Equal(t, want, got, "%s", state)
	}
	_, err := ModelRuntimeActivity(runtimeFake{err: errors.New("refused")})(context.Background(), "m")
	require.Error(t, err)
}

type runtimeFake struct {
	runtime api.ModelRuntime
	err     error
}

func (fake runtimeFake) GetModelRuntime(context.Context, string) (api.ModelRuntime, error) {
	return fake.runtime, fake.err
}

type runsFake struct{ names []string }

func (fake *runsFake) HasActiveModelRun(_ context.Context, _, _ string, names []string, _ time.Time) (bool, error) {
	fake.names = names
	return true, nil
}

func TestModelRunsAsksForEveryNameOfTheModel(t *testing.T) {
	runs := &runsFake{}
	models := wakeModelsFake{models: map[string]entity.InferenceModel{"m1": {Name: "MedGemma", Deployment: &entity.InferenceModelDeployment{ModelName: "MedGemma_1.5"}}}}
	waiting, err := ModelRuns(runs, models)(context.Background(), entity.ModelPowerSession{RegistrationID: "m1", ModelName: "med-gemma"})
	require.NoError(t, err)
	require.True(t, waiting)
	require.Equal(t, []string{"med-gemma", "MedGemma", "MedGemma_1.5"}, runs.names)
	_, err = ModelRuns(runs, models)(context.Background(), entity.ModelPowerSession{RegistrationID: "removed", ModelName: "x"})
	require.NoError(t, err, "a removed registration has no other names")
}

// Harm: the gateway counted a prediction under the name in the request. That
// name can mean another container than the one that runs the prediction.
func TestGatewayPredictionHoldsTheContainerThatRunsIt(t *testing.T) {
	id, stale := strings.Repeat("a", 64), strings.Repeat("b", 64)
	host := newPowerHost(gpu("g0", 40000))
	for _, container := range []string{id, stale} {
		host.docker.info[container] = dockerTypes.GetContainerInfoResult{ID: container, Name: "/renamed", Lifecycle: dockerTypes.LifecycleStopped}
		host.row(container, entity.ModelPowerRunning)
	}
	wakes := host.process()
	require.NoError(t, wakes.restore(context.Background()))
	host.now = host.now.Add(2 * time.Hour)
	predictor := &predictingDuring{during: func() {
		wakes.tick(context.Background())
		require.NotContains(t, host.docker.stopped, id, "stopped while it predicts")
		require.Contains(t, host.docker.stopped, stale)
	}}
	service := &InferenceCommandService{
		DockerSDKInterface:                &stableGatewayDocker{infos: map[string]dockerTypes.GetContainerInfoResult{"alias": {ID: id, Name: "/renamed"}}},
		InferenceQueryRepositoryInterface: &stableGatewayRepository{models: []entity.InferenceModel{{TenantID: "tenant-a", ContainerID: id}}},
		ModelManager:                      predictor, ModelPower: wakes,
	}
	_, err := service.PredictPreparedInferenceModel(context.Background(), "tenant-a", "alias", api.PredictRequest{})
	require.NoError(t, err)
	require.True(t, predictor.called)

	require.True(t, wakes.move(context.Background(), wakes.sessions[id], entity.ModelPowerIdleStopping, "test", nil))
	predictor.called = false
	_, err = service.PredictPreparedInferenceModel(context.Background(), "tenant-a", "alias", api.PredictRequest{})
	require.EqualError(t, err, apiError.ModelGoingToSleep)
	require.False(t, predictor.called)
}

func TestUserPredictionIsRefusedWhileTheModelGoesToSleep(t *testing.T) {
	host := newPowerHost()
	host.row("c1", entity.ModelPowerIdleStopping)
	wakes := host.process()
	require.NoError(t, wakes.restore(context.Background()))
	service := &InferenceCommandService{ModelPower: wakes}
	_, err := service.PredictInferenceModel(context.Background(), "t1", "c1", nil, serviceTypes.PredictInferenceModel{})
	require.EqualError(t, err, apiError.ModelGoingToSleep)
}

type predictingDuring struct {
	recordingManagedPredictor
	during func()
	called bool
}

func (fake *predictingDuring) Predict(context.Context, string, api.PredictRequest) (api.PredictResponse, error) {
	fake.called = true
	fake.during()
	return api.PredictResponse{Success: true}, nil
}

// Rendering a stored report uses the model too.
func TestReportRenderingHoldsTheContainer(t *testing.T) {
	host := newPowerHost()
	host.docker.info["container-1"] = dockerTypes.GetContainerInfoResult{ID: "container-1", Name: "/jepa", Lifecycle: dockerTypes.LifecycleStopped}
	host.row("container-1", entity.ModelPowerRunning)
	wakes := host.process()
	require.NoError(t, wakes.restore(context.Background()))
	host.now = host.now.Add(2 * time.Hour)
	service, _, _ := viewerResultsService()
	service.ModelPower = wakes
	service.ModelReportRenderer = renderingDuring(func() {
		wakes.tick(context.Background())
		require.Empty(t, host.docker.stopped)
	})
	_, err := service.renderStoredResult(context.Background(), "tenant-a", "DeepCORO-JEPA", "", json.RawMessage(`{}`))
	require.NoError(t, err)
}

type renderingDuring func()

func (during renderingDuring) RenderReport(context.Context, string, api.RenderReportRequest, int64) (api.RenderReportResponse, error) {
	during()
	var response api.RenderReportResponse
	response.Data.HTMLBase64 = "PHA+"
	return response, nil
}

// Every lifecycle button of an administrator ends the wake session.
func TestAdministratorButtonsEndTheWakeSession(t *testing.T) {
	for name, press := range map[string]func(*InferenceCommandService) error{
		"start": func(s *InferenceCommandService) error {
			return s.StartInferenceModelContainer(context.Background(), "tenant-a", lifecycleContainerID)
		},
		"restart": func(s *InferenceCommandService) error {
			return s.RestartInferenceModelContainer(context.Background(), "tenant-a", lifecycleContainerID)
		},
		"stop": func(s *InferenceCommandService) error {
			return s.StopInferenceModelContainer(context.Background(), "tenant-a", lifecycleContainerID)
		},
		"remove": func(s *InferenceCommandService) error {
			return s.RemoveInferenceModel(context.Background(), "tenant-a", "model-a")
		},
	} {
		t.Run(name, func(t *testing.T) {
			host := newPowerHost()
			host.docker.info[lifecycleContainerID] = dockerTypes.GetContainerInfoResult{ID: lifecycleContainerID, Lifecycle: dockerTypes.LifecycleStopped}
			host.row(lifecycleContainerID, entity.ModelPowerRunning)
			docker := &lifecycleDocker{}
			wakes := host.process()
			require.NoError(t, wakes.restore(context.Background()))
			service := &InferenceCommandService{InferenceQueryRepositoryInterface: lifecycleModels{}, DockerSDKInterface: docker, ModelPower: wakes,
				InferenceCommandRepositoryInterface: removingRepository{}}
			require.NoError(t, press(service))
			require.Equal(t, []string{name + ":" + lifecycleContainerID}, docker.calls)
			require.Empty(t, host.store.rows)
		})
	}
}

type removingRepository struct {
	repository.InferenceCommandRepositoryInterface
}

func (removingRepository) DeleteInferenceModel(context.Context, string) error { return nil }

func (removingRepository) DeleteInferenceIngestionJobByContainerID(string, string) error { return nil }

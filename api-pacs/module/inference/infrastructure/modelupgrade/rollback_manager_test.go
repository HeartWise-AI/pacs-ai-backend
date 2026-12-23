package modelupgrade

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	api "api-pacs/infrastructures/providers/api/dockerinference/types"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/modelmanager"
)

// gpuBackend is a GPU that holds either container, never both.
type gpuBackend struct {
	mu      sync.Mutex
	loaded  map[string]bool
	fail    map[string]int // "load:<id>" or "unload:<id>" -> failures left
	steps   []string       // what was done, in order
	started chan struct{}  // set: Predict on the candidate reports here
	release chan struct{}  // and then ignores its context until this closes
}

func (b *gpuBackend) step(operation, id string, loaded bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail[operation+":"+id] > 0 {
		b.fail[operation+":"+id]--
		return errors.New(operation + " failed")
	}
	b.loaded[id] = loaded
	b.steps = append(b.steps, operation+":"+id)
	return nil
}

func (b *gpuBackend) Prepare(_ context.Context, id string) (modelmanager.Model, error) {
	return modelmanager.Model{ContainerID: id, Name: id[:4], Resources: api.ModelResources{
		GPURequired: true, ResidentMemoryMiB: 80, PeakMemoryMiB: 80, MaxConcurrentInferences: 1, IdleTimeoutSeconds: 600,
	}}, nil
}

func (b *gpuBackend) Inspect(ctx context.Context, id string) (modelmanager.Model, api.ModelRuntime, error) {
	model, _ := b.Prepare(ctx, id)
	runtime, err := b.Runtime(ctx, model)
	return model, runtime, err
}

func (b *gpuBackend) Runtime(_ context.Context, model modelmanager.Model) (api.ModelRuntime, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.loaded[model.ContainerID] {
		return api.ModelRuntime{State: api.RuntimeReady, Loaded: true}, nil
	}
	return api.ModelRuntime{State: api.RuntimeUnloaded}, nil
}

func (b *gpuBackend) Load(_ context.Context, model modelmanager.Model) error {
	return b.step("load", model.ContainerID, true)
}

func (b *gpuBackend) Unload(_ context.Context, model modelmanager.Model) error {
	return b.step("unload", model.ContainerID, false)
}

func (b *gpuBackend) Predict(_ context.Context, model modelmanager.Model, _ api.PredictRequest) (api.PredictResponse, error) {
	if model.ContainerID == testCandidateID && b.started != nil {
		close(b.started)
		<-b.release
	}
	b.mu.Lock()
	b.steps = append(b.steps, "predicted:"+model.ContainerID)
	b.mu.Unlock()
	return api.PredictResponse{Success: true}, nil
}

// failingActivation runs a hook at the last step before the rollback.
type failingActivation struct {
	*coordinatorIngestionJobs
	before func()
}

func (jobs failingActivation) Activate(context.Context, *IngestionJobPropagationPlan) (int, error) {
	jobs.before()
	return 0, errors.New("activation conflict")
}

// Every rollback is run against the real manager, on a GPU that fits one of
// the two models. Whatever failed, the model must be served again by the
// container it had, and the candidate must not hold the GPU.
func TestRollbackWithTheRealManagerServesThePredecessorAgain(t *testing.T) {
	old, candidate := testActiveContainerID, testCandidateID
	for _, tc := range []struct {
		name       string
		stage      UpgradeStage
		failures   map[string]int // set before the deployment
		late       map[string]int // set when the activation fails
		replaceErr bool           // the registration is not switched
		busy       bool           // the candidate computes when the rollback starts
		hung       bool           // and does not finish before RollbackTimeout
		stopped    bool           // the linked job was stopped, not running
		clean      bool           // the rollback reports no error and removes the candidate
	}{
		{name: "activation fails", stage: UpgradeStageActivate, clean: true},
		{name: "candidate does not unload", stage: UpgradeStageActivate, late: map[string]int{"unload:" + candidate: 1}},
		{name: "candidate is computing", stage: UpgradeStageActivate, busy: true, clean: true},
		{name: "candidate does not finish", stage: UpgradeStageActivate, busy: true, hung: true},
		{name: "candidate does not finish, stopped job", stage: UpgradeStageActivate, busy: true, hung: true, stopped: true},
		{name: "predecessor does not unload in the drain", stage: UpgradeStageDrain, clean: true,
			failures: map[string]int{"unload:" + old: 1}},
		{name: "candidate neither loads nor unloads", stage: UpgradeStagePrepare,
			failures: map[string]int{"load:" + candidate: 1, "unload:" + candidate: 2}},
		{name: "registration is not switched, candidate does not unload", stage: UpgradeStageActivate, replaceErr: true,
			failures: map[string]int{"unload:" + candidate: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			backend := &gpuBackend{loaded: map[string]bool{old: true}, fail: map[string]int{}}
			manager, err := modelmanager.New(modelmanager.Config{
				Enabled: true, BudgetMiB: 100, QueueTimeout: 2 * time.Second, OperationTimeout: 2 * time.Second,
			}, backend)
			if err != nil {
				t.Fatal(err)
			}
			if err = manager.Reconcile(ctx, []string{old}); err != nil {
				t.Fatal(err)
			}
			for step, count := range tc.failures {
				backend.fail[step] = count
			}
			f := newCoordinatorFixture(t)
			f.coordinator.config.RollbackTimeout = 2 * time.Second
			if tc.hung {
				f.coordinator.config.RollbackTimeout = 100 * time.Millisecond
			}
			f.coordinator.manager = manager
			if tc.replaceErr {
				f.registrations.replaceErr = errors.New("registration conflict")
			}
			status := entity.InferenceIngestionJobStatusRunning
			if tc.stopped {
				status = entity.InferenceIngestionJobStatusStopped
			}
			jobs := &coordinatorIngestionJobs{events: f.events, plan: linkedJobsPlan(status)}
			inFlight := make(chan struct{})
			if tc.busy {
				backend.started, backend.release = make(chan struct{}), make(chan struct{})
			}
			f.coordinator.ingestionJobs = failingActivation{jobs, func() {
				backend.mu.Lock()
				for step, count := range tc.late {
					backend.fail[step] = count
				}
				backend.mu.Unlock()
				if !tc.busy {
					return
				}
				go func() {
					defer close(inFlight)
					_, _ = manager.Predict(ctx, candidate, api.PredictRequest{})
				}()
				<-backend.started
				if tc.hung {
					return
				}
				// The request ends only once the rollback is seen waiting for
				// it: it closed the candidate while the request was admitted.
				go func() {
					for !manager.Snapshot().Models[candidate].Blocked {
						time.Sleep(time.Millisecond)
					}
					close(backend.release)
				}()
			}}

			_, err = f.upgrade(t)
			failure := assertUpgradeStage(t, err, tc.stage)
			if !failure.RollbackAttempted || (failure.RollbackErr == nil) != tc.clean {
				t.Fatalf("rollback error = %v", failure.RollbackErr)
			}
			if switched := tc.stage == UpgradeStageActivate && !tc.replaceErr; switched != (f.registrations.restored.Previous.ContainerID == old) {
				t.Fatalf("registration restored = %+v", f.registrations.restored)
			}
			if slices.Contains(f.docker.removed, candidate) != tc.clean {
				t.Fatalf("removed containers = %v", f.docker.removed)
			}

			if tc.hung {
				// The candidate still computes: the predecessor stays closed, and
				// a running job must not send it studies.
				snapshot := manager.Snapshot()
				if !snapshot.Models[old].Blocked || !snapshot.Models[candidate].Blocked || jobs.resumeRunning {
					t.Fatalf("models=%+v resume running=%v", snapshot.Models, jobs.resumeRunning)
				}
				// It reopens without a restart or a new deployment, as soon as
				// the candidate's request has ended.
				close(backend.release)
				<-inFlight
				if manager.Snapshot().Models[old].Blocked {
					t.Fatal("the predecessor stayed closed after the candidate finished")
				}
			} else if !jobs.resumeRunning {
				t.Fatal("running jobs were not resumed")
			}
			if jobs.restoredPlan != jobs.plan {
				t.Fatal("the jobs were not given back")
			}
			if leftPaused := tc.hung && !tc.stopped; strings.Contains(err.Error(), "running ingestion jobs were left paused") != leftPaused {
				t.Fatalf("err=%v", err)
			}
			if tc.busy && !tc.hung {
				<-inFlight
				backend.mu.Lock()
				predicted, unloaded := slices.Index(backend.steps, "predicted:"+candidate), slices.Index(backend.steps, "unload:"+candidate)
				backend.mu.Unlock()
				if predicted < 0 || unloaded < predicted {
					t.Fatalf("the candidate was unloaded under its request: %v", backend.steps)
				}
			}

			if _, err = manager.Predict(ctx, old, api.PredictRequest{}); err != nil {
				t.Fatalf("the restored model does not answer: %v", err)
			}
			snapshot := manager.Snapshot()
			if entry, tracked := snapshot.Models[candidate]; tracked && (entry.ReservedMiB != 0 || entry.Loaded || !entry.Blocked) {
				t.Fatalf("abandoned candidate = %+v", entry)
			}
			if snapshot.ReservedMiB != 80 || !backend.loaded[old] || backend.loaded[candidate] {
				t.Fatalf("reserved=%d loaded=%v", snapshot.ReservedMiB, backend.loaded)
			}
		})
	}
}

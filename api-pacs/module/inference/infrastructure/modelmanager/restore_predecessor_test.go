package modelmanager

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	types "api-pacs/infrastructures/providers/api/dockerinference/types"
)

// switched leaves the manager as a deployment does after activation, on a GPU
// that holds one of the two models: container 1 is a drained, closed tombstone
// and container 2, the candidate, serves.
func switched(t *testing.T, b *fakeBackend) *Manager {
	t.Helper()
	b.add(1, 80, 80)
	b.add(2, 80, 80)
	m := manager(t, b, 100)
	receive(t, request(m, 1))
	for _, step := range []func() error{
		func() error { return m.BlockAndDrain(context.Background(), id(1)) },
		func() error { return m.ReplaceDrained(id(1), id(2)) },
		func() error { return m.PrepareBlocked(context.Background(), id(2)) },
		func() error { return m.Unblock(id(2)) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

// holdCandidate makes predictions on the candidate report on started and then
// ignore their context until release is closed.
func holdCandidate(b *fakeBackend) (started chan struct{}, release chan struct{}) {
	started, release = make(chan struct{}, 4), make(chan struct{})
	b.predict = func(_ context.Context, model Model, _ types.PredictRequest) (types.PredictResponse, error) {
		if model.ContainerID == id(2) {
			started <- struct{}{}
			<-release
		}
		return types.PredictResponse{Success: true}, nil
	}
	return started, release
}

func entryOf(m *Manager, n int) entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return *m.models[id(n)]
}

// assertServed checks what a rollback owes: the predecessor answers, and the
// candidate is closed and holds no memory.
func assertServed(t *testing.T, m *Manager) {
	t.Helper()
	receive(t, request(m, 1))
	candidate := entryOf(m, 2)
	if candidate.reserved != 0 || candidate.loaded || !candidate.blocked || !candidate.abandoned {
		t.Fatalf("abandoned candidate = %+v", candidate)
	}
	var blocked *AdmissionBlocked
	if _, err := m.Predict(context.Background(), id(2), types.PredictRequest{}); !errors.As(err, &blocked) {
		t.Fatalf("the abandoned candidate admitted a request: %v", err)
	}
}

func TestRestorePredecessorGivesUpTheCandidateAndReopensThePredecessor(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	admitting, err := m.RestorePredecessor(context.Background(), id(1), id(2))
	if !admitting || err != nil {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if candidate := entryOf(m, 2); candidate.state != types.RuntimeUnloaded || candidate.reserved != 0 {
		t.Fatalf("candidate = %+v", candidate)
	}
	assertServed(t, m)
	if err = m.Unblock(id(2)); err == nil || !entryOf(m, 2).blocked {
		t.Fatalf("an abandoned candidate was reopened: %v", err)
	}
}

// A candidate that cannot be unloaded keeps its reservation, but not for good:
// the predecessor's next request takes the memory.
func TestRestorePredecessorWhenTheCandidateDoesNotUnload(t *testing.T) {
	for _, failures := range []int{1, 2} {
		b := newFake()
		m := switched(t, b)
		previous := abandonedRetryDelay
		abandonedRetryDelay = 30 * time.Millisecond
		t.Cleanup(func() { abandonedRetryDelay = previous })
		left := failures
		b.unload = func(_ context.Context, model Model) error {
			if model.ContainerID == id(2) && left > 0 {
				left--
				return errors.New("unload failed")
			}
			return nil
		}
		admitting, err := m.RestorePredecessor(context.Background(), id(1), id(2))
		if !admitting || err == nil {
			t.Fatalf("failures=%d admitting=%v err=%v", failures, admitting, err)
		}
		candidate := entryOf(m, 2)
		if candidate.state != types.RuntimeError || candidate.reserved != 80 || !candidate.recoverAfter.IsZero() {
			t.Fatalf("failures=%d quarantined candidate = %+v", failures, candidate)
		}
		// The second failure happens inside the waiting request. Nothing else
		// wakes it: it retries by itself once the delay recorded with that
		// failure is over.
		assertServed(t, m)
	}
}

// The deployment's own drain can leave the predecessor in ERROR with its
// reservation. Unblock refuses that; a rollback must not.
func TestRestorePredecessorReopensAPredecessorItsDrainLeftInError(t *testing.T) {
	b := newFake()
	b.add(1, 80, 80)
	m := manager(t, b, 100)
	receive(t, request(m, 1))
	failures := 1
	b.unload = func(context.Context, Model) error {
		if failures > 0 {
			failures--
			return errors.New("unload failed")
		}
		return nil
	}
	if err := m.BlockAndDrain(context.Background(), id(1)); err == nil {
		t.Fatal("the drain should have failed")
	}
	if err := m.Unblock(id(1)); err == nil {
		t.Fatal("Unblock is expected to refuse a quarantined model")
	}
	// The candidate never reached the manager.
	admitting, err := m.RestorePredecessor(context.Background(), id(1), id(2))
	if !admitting || err != nil {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	receive(t, request(m, 1))
}

func TestRestorePredecessorWaitsForTheRequestOfTheCandidate(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	started, release := holdCandidate(b)
	inFlight := request(m, 2)
	<-started
	queued := request(m, 2)
	until(t, func() bool { return m.Snapshot().Models[id(2)].QueueDepth == 1 })
	unloads := len(b.unloads)

	type result struct {
		admitting bool
		err       error
	}
	done := make(chan result, 1)
	go func() {
		admitting, err := m.RestorePredecessor(context.Background(), id(1), id(2))
		done <- result{admitting, err}
	}()
	// The gate is taken under the lock that then sees the request: from here
	// on RestorePredecessor is waiting for it.
	until(t, func() bool { return m.Snapshot().Models[id(2)].Blocked })
	// A request that was only queued is refused at once, not when the
	// admitted one ends.
	var blocked *AdmissionBlocked
	select {
	case err := <-queued:
		if !errors.As(err, &blocked) {
			t.Fatalf("queued request: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the queued request was not woken")
	}
	snapshot := m.Snapshot()
	if !snapshot.Models[id(1)].Blocked || !snapshot.Models[id(2)].Active || len(b.unloads) != unloads {
		t.Fatalf("the predecessor was reopened, or the candidate unloaded, under a running request: %+v", snapshot.Models)
	}
	select {
	case early := <-done:
		t.Fatalf("returned while the candidate was computing: %+v", early)
	default:
	}
	close(release)
	receive(t, inFlight)
	if got := <-done; !got.admitting || got.err != nil {
		t.Fatalf("result = %+v", got)
	}
	assertServed(t, m)
}

// The bounded outcome of a candidate that is still computing at the deadline.
func TestRestorePredecessorOfACandidateThatDoesNotFinish(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	started, release := holdCandidate(b)
	inFlight := request(m, 2)
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	admitting, err := m.RestorePredecessor(ctx, id(1), id(2))
	if admitting || !errors.Is(err, ErrModelBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	// Both stay closed, and the rollback keeps the predecessor's gate.
	snapshot := m.Snapshot()
	if !snapshot.Models[id(1)].Blocked || !snapshot.Models[id(2)].Blocked || !snapshot.Models[id(2)].Active {
		t.Fatalf("models = %+v", snapshot.Models)
	}
	var blocked *AdmissionBlocked
	if _, err = m.Predict(context.Background(), id(1), types.PredictRequest{}); !errors.As(err, &blocked) {
		t.Fatalf("the predecessor admitted a request beside a computing candidate: %v", err)
	}
	if err = m.BlockAndDrain(context.Background(), id(1)); !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("another deployment took the predecessor's gate: %v", err)
	}
	if err = m.Unblock(id(1)); err == nil {
		t.Fatal("the predecessor was reopened beside a computing candidate")
	}
	// The rollback of that other deployment must not reopen it either.
	if admitting, err = m.RestorePredecessor(context.Background(), id(1), id(3)); admitting || !errors.Is(err, ErrModelBusy) {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if !m.Snapshot().Models[id(1)].Blocked {
		t.Fatal("the predecessor was reopened")
	}
	// Nor may that deployment replace or load a container that will reopen.
	if err = m.ReplaceDrained(id(1), id(3)); !errors.Is(err, ErrAdmissionBlocked) {
		t.Fatalf("the waiting predecessor was replaced: %v", err)
	}
	// Refused at once: it must not wait for the memory of the candidate.
	short, stop := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stop()
	if err = m.PrepareBlocked(short, id(1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the waiting predecessor was being loaded beside a computing candidate: %v", err)
	}

	// The candidate finishes: the predecessor reopens under the same lock,
	// before the candidate's request returns.
	close(release)
	receive(t, inFlight)
	snapshot = m.Snapshot()
	if snapshot.Models[id(1)].Blocked || !snapshot.Models[id(2)].Blocked {
		t.Fatalf("models after the candidate finished = %+v", snapshot.Models)
	}
	// Its memory is taken at once: no idle period protects it.
	assertServed(t, m)
	if err = m.BlockAndDrain(context.Background(), id(1)); err != nil {
		t.Fatalf("the next deployment cannot drain the predecessor: %v", err)
	}
}

// A candidate that became idle at the deadline is still unloaded: the unload
// does not run on what is left of the caller's time.
func TestRestorePredecessorUnloadsWithItsOwnDeadline(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	b.unload = func(ctx context.Context, _ Model) error {
		// Its own deadline is the manager's OperationTimeout, one second here.
		if deadline, bounded := ctx.Deadline(); !bounded || time.Until(deadline) > time.Second {
			return errors.New("the unload is not bounded by the operation timeout")
		}
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	admitting, err := m.RestorePredecessor(ctx, id(1), id(2))
	if !admitting || err != nil {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if candidate := entryOf(m, 2); candidate.state != types.RuntimeUnloaded || candidate.reserved != 0 {
		t.Fatalf("an idle candidate was quarantined: %+v", candidate)
	}
}

func TestRestorePredecessorRefusesDuringReconciliation(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	inspecting, release := make(chan struct{}), make(chan struct{})
	b.inspect = func(context.Context, string) (Model, types.ModelRuntime, error) {
		close(inspecting)
		<-release
		return b.models[id(1)], types.ModelRuntime{State: types.RuntimeUnloaded}, nil
	}
	reconciled := make(chan error, 1)
	go func() { reconciled <- m.Reconcile(context.Background(), []string{id(1)}) }()
	<-inspecting
	unloads := len(b.unloads)
	admitting, err := m.RestorePredecessor(context.Background(), id(1), id(2))
	if admitting || !errors.Is(err, ErrNotReconciled) {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if candidate := entryOf(m, 2); candidate.blocked || candidate.abandoned || candidate.active || len(b.unloads) != unloads {
		t.Fatalf("the candidate was touched during reconciliation: %+v", candidate)
	}
	close(release)
	if err = <-reconciled; err != nil {
		t.Fatal(err)
	}
}

// A reconciliation replaces every entry. RestorePredecessor must act on the
// entries of the inventory it wakes up in, not on the ones it saw before.
func TestRestorePredecessorLooksItsEntriesUpAgainAfterWaiting(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	m.mu.Lock()
	stale := m.models[id(2)]
	stale.active = true // some operation holds the candidate
	m.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := m.RestorePredecessor(context.Background(), id(1), id(2))
		done <- err
	}()
	until(t, func() bool { return m.Snapshot().Models[id(2)].Blocked })

	// The holder lets go and a reconciliation swaps the inventory, in one
	// critical section: RestorePredecessor wakes up after both.
	fresh := &entry{model: b.models[id(2)], state: types.RuntimeReady, loaded: true, reserved: 80, lastUsed: time.Now()}
	m.mu.Lock()
	stale.active = false
	m.models = map[string]*entry{
		id(1): {model: b.models[id(1)], state: types.RuntimeUnloaded},
		id(2): fresh,
	}
	m.wakeLocked()
	m.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if stale.active || stale.state != types.RuntimeReady {
		t.Fatalf("an entry that left the inventory was operated on: %+v", *stale)
	}
	if !fresh.blocked || !fresh.abandoned || fresh.loaded || fresh.reserved != 0 {
		t.Fatalf("the live candidate entry was left alone: %+v", *fresh)
	}
}

// A drain of the candidate by another operation is waited for, not shared. The
// candidate is closed for good at once, so the end of that drain cannot reopen
// it, and the predecessor reopens only afterwards.
func TestRestorePredecessorWaitsForADrainOfTheCandidate(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	stopping, proceed := make(chan struct{}), make(chan struct{})
	drained := make(chan error, 1)
	go func() {
		drained <- m.WithManualDrain(context.Background(), id(2), func() error {
			close(stopping)
			<-proceed
			return nil
		})
	}()
	<-stopping
	done := make(chan error, 1)
	go func() {
		_, err := m.RestorePredecessor(context.Background(), id(1), id(2))
		done <- err
	}()
	until(t, func() bool { return entryOf(m, 2).abandoned })
	if candidate := entryOf(m, 2); !candidate.draining || !candidate.active || !m.Snapshot().Models[id(1)].Blocked {
		t.Fatalf("the rollback did not wait for the drain: %+v", candidate)
	}
	close(proceed)
	if err := <-drained; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertServed(t, m)
}

// The harm: a rollback whose deadline ended while another operation held the
// candidate's gate left no trace on the candidate. The end of a manual drain
// then reopened a model that had been rolled back, and the end of a
// preparation left its memory held for a deployment that was over.
func TestRestorePredecessorThatTimesOutUnderAnotherOperationStillGivesTheCandidateUp(t *testing.T) {
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	var refused *AdmissionBlocked

	t.Run("a manual drain ends", func(t *testing.T) {
		b := newFake()
		m := switched(t, b)
		stopping, proceed := make(chan struct{}), make(chan struct{})
		drained := make(chan error, 1)
		go func() {
			drained <- m.WithManualDrain(context.Background(), id(2), func() error {
				close(stopping)
				<-proceed
				return nil
			})
		}()
		<-stopping
		if admitting, err := m.RestorePredecessor(expired, "", id(2)); admitting || !errors.Is(err, ErrModelBusy) {
			t.Fatalf("admitting=%v err=%v", admitting, err)
		}
		close(proceed)
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
		if candidate := entryOf(m, 2); !candidate.blocked || !candidate.abandoned || candidate.draining {
			t.Fatalf("the end of the drain reopened the candidate: %+v", candidate)
		}
		if _, err := m.Predict(context.Background(), id(2), types.PredictRequest{}); !errors.As(err, &refused) {
			t.Fatalf("the candidate admitted a request: %v", err)
		}
	})

	t.Run("a manual drain gives up under a request", func(t *testing.T) {
		b := newFake()
		m := switched(t, b)
		started, release := holdCandidate(b)
		inFlight := request(m, 2)
		<-started
		drainCtx, stopDrain := context.WithCancel(context.Background())
		drained := make(chan error, 1)
		go func() { drained <- m.WithManualDrain(drainCtx, id(2), func() error { return nil }) }()
		until(t, func() bool { return entryOf(m, 2).draining })
		if admitting, err := m.RestorePredecessor(expired, id(1), id(2)); admitting || !errors.Is(err, ErrModelBusy) {
			t.Fatalf("admitting=%v err=%v", admitting, err)
		}
		stopDrain()
		if err := <-drained; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		// The request still runs: neither container admits anything.
		snapshot := m.Snapshot()
		if !snapshot.Models[id(2)].Active || !snapshot.Models[id(2)].Blocked || !snapshot.Models[id(1)].Blocked {
			t.Fatalf("models = %+v", snapshot.Models)
		}
		if _, err := m.Predict(context.Background(), id(2), types.PredictRequest{}); !errors.As(err, &refused) {
			t.Fatalf("the candidate admitted a request: %v", err)
		}
		close(release)
		receive(t, inFlight)
		if m.Snapshot().Models[id(1)].Blocked {
			t.Fatal("the predecessor stayed closed after the candidate finished")
		}
		assertServed(t, m)
	})

	t.Run("a preparation ends", func(t *testing.T) {
		b := newFake()
		for n := 1; n <= 3; n++ {
			b.add(n, 80, 80)
		}
		m := manager(t, b, 100)
		receive(t, request(m, 1))
		if err := errors.Join(m.BlockAndDrain(context.Background(), id(1)), m.ReplaceDrained(id(1), id(2))); err != nil {
			t.Fatal(err)
		}
		loading, proceed := make(chan struct{}), make(chan struct{})
		b.load = func(_ context.Context, model Model) error {
			if model.ContainerID == id(2) {
				close(loading)
				<-proceed
			}
			return nil
		}
		prepared := make(chan error, 1)
		go func() { prepared <- m.PrepareBlocked(context.Background(), id(2)) }()
		<-loading
		if admitting, err := m.RestorePredecessor(expired, "", id(2)); admitting || !errors.Is(err, ErrModelBusy) {
			t.Fatalf("admitting=%v err=%v", admitting, err)
		}
		close(proceed)
		if err := <-prepared; err != nil {
			t.Fatal(err)
		}
		if candidate := entryOf(m, 2); !candidate.blocked || !candidate.abandoned || candidate.reserved != 80 {
			t.Fatalf("prepared candidate = %+v", candidate)
		}
		// Its memory goes to the next request that needs it.
		receive(t, request(m, 3))
		if candidate := entryOf(m, 2); candidate.reserved != 0 || candidate.loaded {
			t.Fatalf("the candidate kept its memory: %+v", candidate)
		}
	})
}

// afterOperation runs a function when the manager reports the end of one kind
// of operation, which it does after releasing its lock.
type afterOperation struct {
	Metrics
	operation string
	run       func()
}

func (hook afterOperation) ObserveOperation(operation, outcome string, duration time.Duration) {
	if operation == hook.operation {
		hook.run()
	}
	hook.Metrics.ObserveOperation(operation, outcome, duration)
}

// The harm: the rollback's unload failed, and before the rollback had the lock
// again a request that needed the memory claimed the candidate to retry the
// unload. The rollback took that claim for a request of the candidate, kept
// the predecessor closed and left the running jobs paused.
func TestRestorePredecessorReopensWhileAnotherRequestRetriesTheUnload(t *testing.T) {
	b := newFake()
	b.add(3, 80, 80)
	m := switched(t, b)
	retrying, release := make(chan struct{}), make(chan struct{})
	var unloads atomic.Int32
	b.unload = func(_ context.Context, model Model) error {
		if model.ContainerID != id(2) {
			return nil
		}
		if unloads.Add(1) == 1 {
			return errors.New("unload failed")
		}
		close(retrying)
		<-release
		return nil
	}
	// Between the end of the rollback's unload and its next look at the
	// candidate, a request for another model arrives and claims the candidate.
	var other <-chan error
	var once sync.Once
	m.metrics = afterOperation{m.metrics, "eviction", func() {
		once.Do(func() {
			other = request(m, 3)
			select {
			case <-retrying:
			case <-time.After(2 * time.Second):
			}
		})
	}}
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	admitting, err := m.RestorePredecessor(expired, id(1), id(2))
	if !admitting || err == nil || errors.Is(err, ErrModelBusy) {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if snapshot := m.Snapshot(); snapshot.Models[id(1)].Blocked || !snapshot.Models[id(2)].Active {
		t.Fatalf("models = %+v", snapshot.Models)
	}
	close(release)
	receive(t, other)
	if candidate := entryOf(m, 2); candidate.reserved != 0 || !candidate.blocked || !candidate.abandoned {
		t.Fatalf("candidate = %+v", candidate)
	}
}

// The same claim can be made the moment the candidate's request ends, before
// the rollback that waits for it runs. Which of the two goroutines gets the
// lock first is not controllable from a test, so the case is repeated: without
// the gate the rollback holds while it waits, the other request wins some of
// the runs and the rollback then reports a busy candidate.
func TestRestorePredecessorKeepsOtherRequestsOffTheCandidateItWaitsFor(t *testing.T) {
	type rollback struct{}
	for run := 0; run < 40; run++ {
		b := newFake()
		b.add(3, 80, 80)
		m := switched(t, b)
		started, release := holdCandidate(b)
		inFlight := request(m, 2)
		<-started
		other := request(m, 3) // waits for the memory of the candidate
		until(t, func() bool { return m.Snapshot().Models[id(3)].Active })

		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), rollback{}, true))
		returned := make(chan struct{})
		var stolen atomic.Bool
		b.unload = func(unloadCtx context.Context, model Model) error {
			// The rollback's unload carries the values of the rollback's context.
			if model.ContainerID == id(2) && unloadCtx.Value(rollback{}) == nil {
				stolen.Store(true)
				cancel() // the rollback's deadline ends during this unload
				select {
				case <-returned:
				case <-time.After(time.Second):
				}
			}
			return nil
		}
		type result struct {
			admitting bool
			err       error
		}
		done := make(chan result, 1)
		go func() {
			admitting, err := m.RestorePredecessor(ctx, id(1), id(2))
			done <- result{admitting, err}
		}()
		until(t, func() bool { return entryOf(m, 2).abandoned })
		close(release)
		got := <-done
		close(returned)
		cancel()
		if !got.admitting || got.err != nil || stolen.Load() {
			t.Fatalf("run %d: admitting=%v err=%v unloaded by the other request=%v", run, got.admitting, got.err, stolen.Load())
		}
		receive(t, inFlight)
		receive(t, other)
	}
}

// The harm: a rollback that waited for the candidate with its gate, and ended
// because the ledger was lost meanwhile, released the gate without a wake. A
// rollback that had given up on the same candidate stayed pending for good,
// and with it every later reconciliation was refused.
func TestRestorePredecessorThatEndsOnALostLedgerSettlesWhatWaitedForItsGate(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	started, release := holdCandidate(b)
	inFlight := request(m, 2)
	<-started
	// A first rollback gives up at its deadline: the predecessor is to be
	// reopened once the candidate is idle.
	expired, cancel := context.WithCancel(context.Background())
	cancel()
	if admitting, err := m.RestorePredecessor(expired, id(1), id(2)); admitting || !errors.Is(err, ErrModelBusy) {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	// A second one waits for the candidate, holding its gate.
	done := make(chan error, 1)
	go func() {
		_, err := m.RestorePredecessor(context.Background(), id(1), id(2))
		done <- err
	}()
	until(t, func() bool { return entryOf(m, 2).draining })
	// The ledger is lost, as after a preparation that could not be cleaned up,
	// and then the candidate's request ends.
	m.mu.Lock()
	m.ready = false
	m.mu.Unlock()
	close(release)
	<-inFlight
	if err := <-done; !errors.Is(err, ErrNotReconciled) {
		t.Fatalf("err=%v", err)
	}
	m.mu.Lock()
	pending, candidate := len(m.reopenAfter), *m.models[id(2)]
	m.mu.Unlock()
	if pending != 0 || candidate.draining || !candidate.blocked || !candidate.abandoned {
		t.Fatalf("pending rollbacks=%d candidate=%+v", pending, candidate)
	}
	if err := m.Reconcile(context.Background(), []string{id(1)}); err != nil {
		t.Fatalf("the manager cannot be reconciled any more: %v", err)
	}
}

// heldPrepare keeps one model in admission until proceed is closed.
type heldPrepare struct {
	*fakeBackend
	id               string
	entered, proceed chan struct{}
}

func (held heldPrepare) Prepare(ctx context.Context, id string) (Model, error) {
	if id == held.id {
		close(held.entered)
		<-held.proceed
	}
	return held.fakeBackend.Prepare(ctx, id)
}

// The harm: at the deadline, a request still queued for the idle candidate,
// which could only leave, made the rollback skip the unload and report a busy
// candidate. The candidate kept its memory and its container.
func TestRestorePredecessorUnloadsAnIdleCandidateAtTheDeadlineDespiteAQueuedRequest(t *testing.T) {
	b := newFake()
	b.add(3, 10, 10)
	m := switched(t, b)
	// Another model is being admitted: requests that arrive now stay queued.
	admitting3, proceed := make(chan struct{}), make(chan struct{})
	m.backend = heldPrepare{b, id(3), admitting3, proceed}
	other := request(m, 3)
	<-admitting3
	queued := request(m, 2)
	until(t, func() bool { return m.Snapshot().Models[id(2)].QueueDepth == 1 })

	expired, cancel := context.WithCancel(context.Background())
	cancel()
	admitting, err := m.RestorePredecessor(expired, id(1), id(2))
	if !admitting || err != nil {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if candidate := entryOf(m, 2); candidate.reserved != 0 || candidate.loaded || !candidate.abandoned {
		t.Fatalf("the idle candidate was not unloaded: %+v", candidate)
	}
	var refused *AdmissionBlocked
	if err = <-queued; !errors.As(err, &refused) {
		t.Fatalf("the queued request was not refused: %v", err)
	}
	close(proceed)
	receive(t, other)
}

// A reconciliation replaces the entries. It does not start while an operation
// owns a gate or a rollback still waits to reopen a container.
func TestReconcileRefusesWhileAGateIsOwned(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	for _, own := range []func(){
		func() { m.models[id(2)].draining = true },
		func() { m.models[id(2)].draining, m.models[id(2)].preparing = false, true },
		func() { m.models[id(2)].preparing, m.reopenAfter[id(1)] = false, id(2) },
	} {
		m.mu.Lock()
		own()
		m.mu.Unlock()
		if err := m.Reconcile(context.Background(), []string{id(2)}); err == nil || !m.Snapshot().Ready {
			t.Fatalf("reconciliation started: %v", err)
		}
	}
}

// A request that needs memory takes it from an abandoned candidate before it
// unloads a model that is in use.
func TestAbandonedCandidateIsEvictedBeforeAnIdleLiveModel(t *testing.T) {
	b := newFake()
	b.add(3, 80, 80)
	b.add(1, 80, 80)
	b.add(2, 80, 80)
	m := manager(t, b, 200)
	receive(t, request(m, 3))
	receive(t, request(m, 2))
	m.mu.Lock()
	m.models[id(2)].blocked, m.models[id(2)].abandoned = true, true
	m.mu.Unlock()
	age(m, 3, 10) // the live model is the least recently used, and past its idle timeout
	receive(t, request(m, 1))
	if slices.Contains(b.unloads, id(3)) || !slices.Contains(b.unloads, id(2)) {
		t.Fatalf("unloads = %v", b.unloads)
	}
}

// The background sweeps release an abandoned candidate as well: at once when
// it is idle, by retrying its unload when it is quarantined, and by dropping
// its reservation when its container is gone.
func TestSweepsReleaseAnAbandonedCandidate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*fakeBackend, *entry)
		sweep func(*Manager)
	}{
		{name: "idle", sweep: func(m *Manager) { m.evictIdle(context.Background()) }},
		{name: "quarantined", setup: func(_ *fakeBackend, e *entry) { e.state = types.RuntimeError },
			sweep: func(m *Manager) { m.recoverQuarantined(context.Background()) }},
		{name: "container removed", setup: func(b *fakeBackend, e *entry) {
			e.state = types.RuntimeError
			b.presence = map[string]ContainerPresence{id(2): {}}
		}, sweep: func(m *Manager) { m.dropGhostReservations(context.Background()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newFake()
			m := switched(t, b)
			m.mu.Lock()
			candidate := m.models[id(2)]
			candidate.blocked, candidate.abandoned = true, true
			if tc.setup != nil {
				tc.setup(b, candidate)
			}
			m.mu.Unlock()
			tc.sweep(m)
			if got := entryOf(m, 2); got.reserved != 0 || !got.blocked {
				t.Fatalf("candidate after the sweep = %+v", got)
			}
		})
	}
	// A closed entry that a deployment still owns is left alone.
	b := newFake()
	m := switched(t, b)
	m.mu.Lock()
	m.models[id(2)].blocked = true
	m.mu.Unlock()
	age(m, 2, 10)
	m.evictIdle(context.Background())
	if got := entryOf(m, 2); got.reserved != 80 {
		t.Fatalf("a deployment's candidate was evicted: %+v", got)
	}
}

func TestRestorePredecessorWithoutAPredecessorOnlyGivesUpTheCandidate(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	admitting, err := m.RestorePredecessor(context.Background(), "", id(2))
	if admitting || err != nil {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if candidate, old := entryOf(m, 2), entryOf(m, 1); candidate.reserved != 0 || !candidate.abandoned || !old.blocked {
		t.Fatalf("candidate=%+v predecessor=%+v", candidate, old)
	}
	// Only a new deployment's ReplaceDrained makes the slot a candidate again.
	if err = m.PrepareBlocked(context.Background(), id(2)); err == nil {
		t.Fatal("an abandoned candidate was loaded again")
	}
	for _, ids := range [][2]string{{id(1), "short"}, {"short", id(2)}, {id(2), id(2)}} {
		if _, err = m.RestorePredecessor(context.Background(), ids[0], ids[1]); err == nil {
			t.Fatalf("accepted container IDs %v", ids)
		}
	}
}

// A container that was given up and is the registered one again, because the
// registration could not be restored, serves once a later rollback returns to it.
func TestRestorePredecessorReopensAnAbandonedContainer(t *testing.T) {
	b := newFake()
	m := switched(t, b)
	if _, err := m.RestorePredecessor(context.Background(), "", id(2)); err != nil {
		t.Fatal(err)
	}
	admitting, err := m.RestorePredecessor(context.Background(), id(2), id(3))
	if !admitting || err != nil {
		t.Fatalf("admitting=%v err=%v", admitting, err)
	}
	if reopened := entryOf(m, 2); reopened.blocked || reopened.abandoned {
		t.Fatalf("reopened container = %+v", reopened)
	}
	receive(t, request(m, 2))
}

package modelmanager

import (
	"context"
	"errors"
	"slices"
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
	b.unload = func(ctx context.Context, _ Model) error { return ctx.Err() }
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

// Another operation that drains the candidate owns its gate, and gives it back
// open. The candidate must end closed all the same, and is never marked
// abandoned while that operation still decides about the gate.
func TestRestorePredecessorDoesNotTakeAGateThatIsBeingDrained(t *testing.T) {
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
	time.Sleep(50 * time.Millisecond)
	if candidate := entryOf(m, 2); candidate.abandoned || !candidate.draining {
		t.Fatalf("candidate marked abandoned under another operation's drain: %+v", candidate)
	}
	if !m.Snapshot().Models[id(1)].Blocked {
		t.Fatal("the predecessor was reopened before the candidate was given up")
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

package modelupgrade

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"github.com/google/uuid"
)

func newAdmittedA5Manager(
	t *testing.T,
	svc *medlog.CutoverService,
	repo *operationTestRepository,
) (*OperationManager, *fencedA5Bridge, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	audit := newFencedA5Bridge(t, svc, svc.SiteID)
	var dockerCalls atomic.Int64
	var launchCalls atomic.Int64
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			return UpgradeResult{}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{
			OperationTimeout:    time.Minute,
			PersistenceTimeout:  time.Second,
			Admission:           svc,
			AdmissionWriterMode: medlog.WriterA5,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.launch = func(func()) { launchCalls.Add(1) }
	return manager, audit, &dockerCalls, &launchCalls
}

func TestStartAdmissionBlocksQuiesceUntilComplete(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	now := time.Now().UTC()
	svc := &medlog.CutoverService{
		Store:      store,
		A5:         &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID:     "site-a",
		Now:        func() time.Time { return now },
		QuiesceTTL: time.Minute,
	}
	repo := newOperationTestRepository()
	manager, audit, dockerCalls, launchCalls := newAdmittedA5Manager(t, svc, repo)
	manager.newID = func() string { return "op-admit-first" }
	manager.launch = func(func()) {}

	entered := make(chan struct{})
	release := make(chan struct{})
	manager.afterAdmitBeforeFirestore = func() {
		close(entered)
		<-release
	}

	var startErr error
	var startWG sync.WaitGroup
	startWG.Add(1)
	go func() {
		defer startWG.Done()
		_, startErr = manager.Start(context.Background(), operationTestRequest())
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not reach afterAdmitBeforeFirestore")
	}

	token := uuid.NewString()
	_, qerr := svc.BeginQuiesce(context.Background(), token)
	if qerr == nil || qerr.Error() != medlog.ReasonAdmissionInFlight {
		t.Fatalf("BeginQuiesce while admitted Start: %v", qerr)
	}
	_, aerr := svc.Activate(context.Background(), token)
	if aerr == nil {
		t.Fatal("Activate must not succeed without quiesce")
	}

	close(release)
	startWG.Wait()
	if startErr != nil {
		t.Fatalf("Start after release: %v", startErr)
	}
	if len(repo.items) != 1 {
		t.Fatalf("Firestore creates=%d", len(repo.items))
	}
	if audit.writes.Load() == 0 {
		t.Fatal("expected durable initial audit")
	}
	open, err := store.HasOpenAdmission(context.Background(), now)
	if err != nil || open {
		t.Fatalf("admission must complete: open=%v err=%v", open, err)
	}
	_ = dockerCalls
	_ = launchCalls
}

func TestStartAfterExpiredAdmissionAndActivateZeroMutations(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	// Use wall-clock base: MemoryCutoverStore.GetGate expires against time.Now().
	base := time.Now().UTC()
	clock := base
	svc := &medlog.CutoverService{
		Store:      store,
		A5:         &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID:     "site-a",
		Now:        func() time.Time { return clock },
		QuiesceTTL: 10 * time.Minute, // longer than admission so Activate stays valid
	}
	repo := newOperationTestRepository()
	manager, audit, dockerCalls, launchCalls := newAdmittedA5Manager(t, svc, repo)
	manager.newID = func() string { return "op-stalled-lease" }
	manager.now = func() time.Time { return clock }
	manager.launch = func(func()) { launchCalls.Add(1) }

	entered := make(chan struct{})
	release := make(chan struct{})
	manager.afterAdmitBeforeFirestore = func() {
		close(entered)
		<-release
	}

	var startErr error
	var startWG sync.WaitGroup
	startWG.Add(1)
	go func() {
		defer startWG.Done()
		_, startErr = manager.Start(context.Background(), operationTestRequest())
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not reach afterAdmitBeforeFirestore")
	}

	// Advance past AdmissionLeaseTTL so BeginQuiesce can purge the lease,
	// while remaining inside QuiesceTTL for Activate.
	clock = base.Add(medlog.AdmissionLeaseTTL + time.Minute)
	token := uuid.NewString()
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatalf("BeginQuiesce after lease expiry: %v", err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatalf("Activate after lease expiry: %v", err)
	}
	if err := svc.AssertWriterAllowed(context.Background(), medlog.WriterA5); err == nil {
		t.Fatal("A5 must be fenced after Activate")
	}

	close(release)
	startWG.Wait()
	if startErr == nil || startErr.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("stalled Start must fail after lease expiry/activate, err=%v", startErr)
	}
	if len(repo.items) != 0 {
		t.Fatalf("Firestore creates=%d", len(repo.items))
	}
	if audit.writes.Load() != 0 {
		t.Fatalf("A5 writes=%d", audit.writes.Load())
	}
	if dockerCalls.Load() != 0 || launchCalls.Load() != 0 {
		t.Fatalf("docker=%d launch=%d", dockerCalls.Load(), launchCalls.Load())
	}
}

func TestBeginQuiesceFirstRefusesStartZeroMutations(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	now := time.Now().UTC()
	svc := &medlog.CutoverService{
		Store:      store,
		A5:         &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID:     "site-a",
		Now:        func() time.Time { return now },
		QuiesceTTL: time.Minute,
	}
	token := uuid.NewString()
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}

	repo := newOperationTestRepository()
	manager, audit, dockerCalls, launchCalls := newAdmittedA5Manager(t, svc, repo)
	manager.newID = func() string { return "op-quiesce-first" }
	hookCalls := 0
	manager.afterAdmitBeforeFirestore = func() { hookCalls++ }

	_, err := manager.Start(context.Background(), operationTestRequest())
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("Start must refuse after quiesce, err=%v", err)
	}
	if len(repo.items) != 0 {
		t.Fatalf("Firestore creates=%d", len(repo.items))
	}
	if audit.writes.Load() != 0 {
		t.Fatalf("A5 writes=%d", audit.writes.Load())
	}
	if dockerCalls.Load() != 0 || launchCalls.Load() != 0 {
		t.Fatalf("docker=%d launch=%d", dockerCalls.Load(), launchCalls.Load())
	}
	if hookCalls != 0 {
		t.Fatalf("afterAdmitBeforeFirestore must not run when RequireAvailable fails, calls=%d", hookCalls)
	}
	open, err := store.HasOpenAdmission(context.Background(), now)
	if err != nil || open {
		t.Fatalf("no open admission expected: open=%v err=%v", open, err)
	}
}

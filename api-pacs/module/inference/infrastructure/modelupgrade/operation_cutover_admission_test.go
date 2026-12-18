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
	inner := &recordingAudit{available: true}
	audit := &gatedRecordingAudit{gate: svc, selection: medlog.WriterA5, inner: inner}
	var dockerCalls atomic.Int64

	entered := make(chan struct{})
	release := make(chan struct{})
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
	manager.newID = func() string { return "op-admit-first" }
	// Do not run the upgrade goroutine; this test only covers admit→Firestore→audit.
	manager.launch = func(func()) {}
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
	if inner.transitions == 0 {
		t.Fatal("expected durable initial audit")
	}
	open, err := store.HasOpenAdmission(context.Background(), now)
	if err != nil || open {
		t.Fatalf("admission must complete: open=%v err=%v", open, err)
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
	inner := &recordingAudit{available: true}
	audit := &gatedRecordingAudit{gate: svc, selection: medlog.WriterA5, inner: inner}
	var dockerCalls atomic.Int64
	var launchCalls atomic.Int64
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			t.Fatal("Docker must not run")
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
	manager.newID = func() string { return "op-quiesce-first" }
	manager.launch = func(func()) { launchCalls.Add(1) }
	hookCalls := 0
	manager.afterAdmitBeforeFirestore = func() { hookCalls++ }

	_, err = manager.Start(context.Background(), operationTestRequest())
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("Start must refuse after quiesce, err=%v", err)
	}
	if len(repo.items) != 0 {
		t.Fatalf("Firestore creates=%d", len(repo.items))
	}
	if inner.transitions != 0 {
		t.Fatalf("A5 writes=%d", inner.transitions)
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

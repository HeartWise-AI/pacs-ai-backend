package modelupgrade

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/internal/medlog"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
)

// Finding 1: terminal Firestore retry must not falsely reject a successful commit
// when the first response is lost and the retry returns conflict.
func TestPersistUpdateLostCommitResponseDoesNotFalseReject(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-f1")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
	}
	ids := 0
	writer.NewID = func() string {
		ids++
		return "f1aaaaaa-bbbb-4ccc-8ddd-" + strings.Repeat("a", 11) + string(rune('0'+ids%10))
	}
	repo := newOperationTestRepository()
	writer.Operations = repo
	bridge := medlogIntentBridge{writer: writer}

	dockerCalls := 0
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls++
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
			}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{
			OperationTimeout:    time.Minute,
			PersistenceTimeout:  time.Second,
			TerminalRetryDelays: []time.Duration{time.Millisecond},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.newID = func() string { return "operation-lost-commit" }
	manager.sleep = func(time.Duration) {}
	var queued func()
	manager.launch = func(run func()) { queued = run }

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "user-1", TenantID: "tenant-1", SiteID: "site-a",
	})
	op, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	// First terminal update commits but returns timeout; retry sees conflict.
	repo.commitDespiteError = true
	repo.failUpdateQueue = []error{
		errors.New(apiError.FirestoreError),
		errors.New(apiError.InferenceUpgradeConflict),
	}
	if queued == nil {
		t.Fatal("expected queued run")
	}
	queued()

	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatalf("status=%s", snap.Status)
	}
	receipt, err := repo.SelectDeploymentTransitionReceipt(context.Background(), op.ID, snap.Sequence)
	if err != nil {
		t.Fatalf("missing terminal receipt: %v", err)
	}
	if receipt.TransitionDigest != entity.TransitionDigestFromOperation(snap) {
		t.Fatal("terminal receipt digest mismatch")
	}
	docs := store.OutboxDocuments()
	rejected := 0
	committedTerminal := 0
	for _, doc := range docs {
		if doc.Deployment == nil || doc.Deployment.OperationID != op.ID {
			continue
		}
		switch doc.Deployment.FactKind {
		case medlog.FactRejected:
			rejected++
		case medlog.FactCommitted:
			if doc.Deployment.Outcome == string(entity.InferenceModelDeploymentOperationCompleted) {
				committedTerminal++
			}
		}
	}
	if rejected != 0 {
		t.Fatalf("false rejection facts=%d", rejected)
	}
	if committedTerminal != 1 {
		t.Fatalf("committed terminal facts=%d want 1", committedTerminal)
	}
	if dockerCalls != 1 {
		t.Fatalf("dockerCalls=%d", dockerCalls)
	}
	if len(repo.failUpdateQueue) != 0 {
		t.Fatalf("unused failUpdateQueue=%d", len(repo.failUpdateQueue))
	}
}

// Finding 2: aborted intermediate intents must free the committed fact key so
// later recovery / finishFailure can proceed from sequence >= 2.
func TestAbortedIntermediateIntentAllowsLaterTransition(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-f2")
	t.Setenv("PACS_SITE_ID", "site-a")
	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return "f2aaaaaa-bbbb-4ccc-8ddd-" + strings.Repeat("a", 11) + string(rune('0'+ids%10))
		},
	}
	repo := newOperationTestRepository()
	writer.Operations = repo

	base := entity.InferenceModelDeploymentOperation{
		ID: "operation-seq2", TenantID: "tenant-1", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationRunning,
		Stage:                entity.InferenceModelDeploymentStageValidate,
		Sequence:             2, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	seed := base
	seed.Sequence = 1
	seed.Status = entity.InferenceModelDeploymentOperationPending
	seed.Stage = entity.InferenceModelDeploymentStageResolveActive
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), seed)

	attr := medlog.DeploymentAttributionInput{
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", Origin: "authenticated",
	}
	// Establish MedLog succession at seq=1 so seq=2 prepare is valid.
	if err := writer.PrepareTransition(context.Background(), seed, attr); err != nil {
		t.Fatalf("prepare seq1=%v last=%s", err, writer.LastErrorCode())
	}
	if err := writer.RecordTransition(context.Background(), seed, attr); err != nil {
		t.Fatalf("record seq1=%v last=%s", err, writer.LastErrorCode())
	}
	// Advance durable op to seq=2.
	if err := repo.UpdateInferenceModelDeploymentOperation(context.Background(), base); err != nil {
		t.Fatal(err)
	}

	if err := writer.PrepareTransition(context.Background(), base, attr); err != nil {
		t.Fatalf("prepare seq2=%v last=%s", err, writer.LastErrorCode())
	}
	if err := writer.AbortTransition(context.Background(), base); err != nil {
		t.Fatalf("abort=%v last=%s", err, writer.LastErrorCode())
	}
	if _, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-1", base.ID, 2, medlog.FactCommitted); err == nil {
		t.Fatal("committed fact key must be free after abort retirement")
	}
	rejected, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-1", base.ID, 2, medlog.FactRejected)
	if err != nil || rejected.State != medlog.IntentAcknowledged {
		t.Fatalf("rejected intent=%+v err=%v", rejected, err)
	}

	// Legitimate later FAILED transition at seq=3 after finishFailure re-read.
	bridge := medlogIntentBridge{writer: writer}
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, errors.New("forced failure")
		}),
		nil,
		bridge,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	op := base
	manager.finishFailure(&op, &UpgradeError{Stage: UpgradeStageValidate, Err: errors.New("forced failure")})
	snap := repo.snapshot(base.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationFailed {
		t.Fatalf("status=%s", snap.Status)
	}
	if snap.Sequence != 3 {
		t.Fatalf("sequence=%d want 3", snap.Sequence)
	}

	// Repeated manager recreation must reconcile without quarantine.
	store.ClearWriterLeases()
	writer2 := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a", Operations: repo,
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
	}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	total, _ := store.QuarantineTotal(context.Background(), "site-a", medlog.ErrCodeConflictingReplay)
	if total != 0 {
		t.Fatalf("quarantine=%d", total)
	}
}

// Finding 4 (round 2): abort seq=2 twice, then commit a legitimate seq=2 transition.
func TestManagerDoubleAbortThenCommitSameSequence(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-f4b")
	t.Setenv("PACS_SITE_ID", "site-a")
	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return fmt.Sprintf("f4baaaaa-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	repo := newOperationTestRepository()
	writer.Operations = repo
	dockerCalls := 0

	seed := entity.InferenceModelDeploymentOperation{
		ID: "operation-double-abort", TenantID: "tenant-1", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationPending,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), seed)
	attr := medlog.DeploymentAttributionInput{
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", Origin: "authenticated",
	}
	if err := writer.PrepareTransition(context.Background(), seed, attr); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), seed, attr); err != nil {
		t.Fatal(err)
	}

	// Firestore stays at sequence 1 while two seq=2 intents crash before commit.
	seq2 := seed
	seq2.Sequence = 2
	seq2.Status = entity.InferenceModelDeploymentOperationRunning
	seq2.Stage = entity.InferenceModelDeploymentStageValidate

	for i := 0; i < 2; i++ {
		if err := writer.PrepareTransition(context.Background(), seq2, attr); err != nil {
			t.Fatalf("prepare %d: %v", i+1, err)
		}
		store.ClearWriterLeases()
		// Crash before Firestore: recreate + reconcile aborts (FS still at seq 1).
		writer2 := &medlog.DeploymentWriter{
			Store: store, SiteID: "site-a", Operations: repo,
			Now: writer.Now, NewID: writer.NewID,
		}
		if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
			t.Fatalf("reconcile abort %d: %v", i+1, err)
		}
	}

	bridge := medlogIntentBridge{writer: writer}
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls++
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
			}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}

	// Legitimate seq=2 via real manager ordering: prepare → Firestore → MedLog.
	ctx := context.Background()
	if err := manager.prepareAudit(ctx, seq2); err != nil {
		t.Fatalf("prepareAudit: %v", err)
	}
	if err := manager.updateOnce(seq2); err != nil {
		t.Fatalf("firestore update: %v", err)
	}
	if err := manager.recordAuditWithRetry(seq2); err != nil {
		t.Fatalf("medlog append: %v", err)
	}
	if dockerCalls != 0 {
		t.Fatalf("dockerCalls=%d", dockerCalls)
	}
	rejected := 0
	committedSeq2 := 0
	for _, doc := range store.OutboxDocuments() {
		if doc.Deployment == nil || doc.Deployment.OperationID != seq2.ID {
			continue
		}
		if doc.Deployment.OperationSeq != 2 {
			continue
		}
		switch doc.Deployment.FactKind {
		case medlog.FactRejected:
			rejected++
		case medlog.FactCommitted:
			committedSeq2++
		}
	}
	if rejected != 2 || committedSeq2 != 1 {
		t.Fatalf("seq2 rejected=%d committed=%d", rejected, committedSeq2)
	}
}

func TestReconcileInterruptedFirestoreListingIsSystemic(t *testing.T) {
	repo := newOperationTestRepository()
	repo.failListNonTerminal = errors.New(apiError.FirestoreError)
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	err = manager.ReconcileInterrupted(context.Background())
	if !errors.Is(err, ErrSystemicDeploymentRecovery) {
		t.Fatalf("err=%v", err)
	}
}

func TestReconcileInterruptedPerOperationFirestoreFailureIsNotSystemic(t *testing.T) {
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-broken", TenantID: "tenant-a", ModelID: "registration-1",
		Status:   entity.InferenceModelDeploymentOperationRunning,
		Stage:    entity.InferenceModelDeploymentStageResolveActive,
		Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
	// Isolated per-operation update failure uses the same FirestoreError string as
	// listing outages — classification must be typed, not string-matched.
	repo.failUpdateQueue = []error{errors.New(apiError.FirestoreError)}

	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(run func()) { run() }

	err = manager.ReconcileInterrupted(context.Background())
	if err == nil {
		t.Fatal("expected per-operation interrupt failure")
	}
	if errors.Is(err, ErrSystemicDeploymentRecovery) {
		t.Fatalf("per-operation Firestore failure must not be systemic: %v", err)
	}
}

func TestDeferredInterruptResumesAfterAuditResolves(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-deferred")
	t.Setenv("PACS_SITE_ID", "site-a")
	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "mgr-writer",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return fmt.Sprintf("dddddddd-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	bridge := medlogIntentBridge{writer: writer}
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-deferred", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationRunning,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
	attr := medlog.DeploymentAttributionInput{
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", Origin: "authenticated",
	}
	if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
		t.Fatalf("prepare: %v last=%s", err, writer.LastErrorCode())
	}
	_ = writer.MarkUncertain(context.Background(), op)
	intent, err := store.GetIntentByFact(context.Background(), "site-a", op.TenantID, op.ID, op.Sequence, medlog.FactCommitted)
	if err != nil || intent.State != medlog.IntentFirestoreUncertain {
		t.Fatalf("uncertain intent=%+v err=%v", intent, err)
	}

	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(run func()) { run() }

	if err := manager.ReconcileInterrupted(context.Background()); err != nil {
		t.Fatalf("startup reconcile: %v", err)
	}
	if repo.snapshot(op.ID).Status != entity.InferenceModelDeploymentOperationRunning {
		t.Fatal("unsafe audit must defer interrupt")
	}
	manager.deferredMu.Lock()
	_, deferred := manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if !deferred {
		t.Fatal("expected deferred interrupt entry")
	}

	// Resolve the blocking intent locally, then resume only the deferred interrupt.
	intent, err = store.GetIntentByFact(context.Background(), "site-a", op.TenantID, op.ID, op.Sequence, medlog.FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, intent.State, medlog.IntentAcknowledged, "", intent.OwnerID, intent.FencingToken)
	if err != nil || !ok {
		t.Fatalf("ack resolve ok=%v err=%v", ok, err)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("deferred: %v", err)
	}
	if repo.snapshot(op.ID).Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("status=%s", repo.snapshot(op.ID).Status)
	}
}

func TestDeferredInterruptSkipsCompletedLiveOperation(t *testing.T) {
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-completed", TenantID: "tenant-a", ModelID: "registration-1",
		Status:   entity.InferenceModelDeploymentOperationRunning,
		Stage:    entity.InferenceModelDeploymentStageResolveActive,
		Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.rememberDeferredInterrupt(op)
	completed := op
	completed.Status = entity.InferenceModelDeploymentOperationCompleted
	completed.Sequence = 2
	completed.FinishedAt = 1700000001000
	repo.mu.Lock()
	repo.items[op.ID] = completed
	delete(repo.active, operationTestKey(op.TenantID, op.ModelID))
	repo.mu.Unlock()

	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if repo.snapshot(op.ID).Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatal("must not interrupt completed operation")
	}
	manager.deferredMu.Lock()
	_, still := manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if still {
		t.Fatal("completed op must leave deferred tracking")
	}
}

func TestDeferredInterruptUsesLiveSequence(t *testing.T) {
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-advanced", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationRunning,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(run func()) { run() }
	stale := op
	manager.rememberDeferredInterrupt(stale)
	advanced := op
	advanced.Sequence = 3
	advanced.Stage = entity.InferenceModelDeploymentStageValidate
	repo.mu.Lock()
	repo.items[op.ID] = advanced
	repo.mu.Unlock()

	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatal(err)
	}
	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("status=%s", snap.Status)
	}
	if snap.Sequence != 4 {
		t.Fatalf("must interrupt from live sequence+1, got %d", snap.Sequence)
	}
}

func TestDeferredInterruptSkipsActiveLocalRun(t *testing.T) {
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-active", TenantID: "tenant-a", ModelID: "registration-1",
		Status:   entity.InferenceModelDeploymentOperationRunning,
		Stage:    entity.InferenceModelDeploymentStageResolveActive,
		Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.rememberDeferredInterrupt(op)
	manager.markActiveRun(op.ID)
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if repo.snapshot(op.ID).Status != entity.InferenceModelDeploymentOperationRunning {
		t.Fatal("active local run must not be interrupted")
	}
	manager.deferredMu.Lock()
	_, still := manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if !still {
		t.Fatal("must remain deferred while locally owned")
	}
}

func TestDeferredInterruptRetainsTrackingOnPersistFailure(t *testing.T) {
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-retry", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationRunning,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
	repo.failUpdateQueue = []error{errors.New(apiError.FirestoreError)}
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("docker must not run for deferred interrupt")
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(run func()) { run() }
	manager.rememberDeferredInterrupt(op)

	err = manager.ReconcileDeferredInterrupts(context.Background())
	if err == nil {
		t.Fatal("expected persist failure")
	}
	manager.deferredMu.Lock()
	_, still := manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if !still {
		t.Fatal("must keep deferred tracking after transient persist failure")
	}
	// Successful retry clears tracking without replaying Docker.
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if repo.snapshot(op.ID).Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("status=%s", repo.snapshot(op.ID).Status)
	}
	manager.deferredMu.Lock()
	_, still = manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if still {
		t.Fatal("must clear deferred after durable interrupt")
	}
}

func TestA5PathStillWritesTransitionReceipts(t *testing.T) {
	repo := newOperationTestRepository()
	manager, queued := newControlledOperationManager(t, repo, operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
		return UpgradeResult{
			Active: entity.InferenceModelDeployment{
				ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
				ImageDigest: "sha256:" + strings.Repeat("b", 64),
			},
		}, nil
	}))
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "user-1", TenantID: "tenant-1", SiteID: "site-a",
	})
	op, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if queued == nil || *queued == nil {
		t.Fatal("expected queued run")
	}
	(*queued)()
	snap := repo.snapshot(op.ID)
	if !snap.Terminal() {
		t.Fatalf("status=%s", snap.Status)
	}
	receipt, err := repo.SelectDeploymentTransitionReceipt(context.Background(), op.ID, snap.Sequence)
	if err != nil {
		t.Fatalf("A5 path must still write receipts: %v", err)
	}
	if receipt.TransitionDigest != entity.TransitionDigestFromOperation(snap) {
		t.Fatal("receipt digest mismatch")
	}
}

func TestConcurrentDeferredIngestionRecoverySingleFlight(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-inflight")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	repo := newOperationTestRepository()
	writer.Operations = repo
	bridge := medlogIntentBridge{writer: writer}

	var dockerCalls atomic.Int32
	var recoverCalls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	recoveryDone := make(chan struct{})

	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			t.Fatal("docker must not run during deferred ingestion recovery")
			return UpgradeResult{}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
			RecoverIngestion: func(ctx context.Context, pending entity.InferenceModelDeploymentOperation) (int, error) {
				n := recoverCalls.Add(1)
				if n == 1 {
					entered <- struct{}{}
					<-release
				}
				return 1, nil
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(fn func()) {
		go func() {
			defer close(recoveryDone)
			fn()
		}()
	}

	attr := medlog.DeploymentAttributionInput{
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", Origin: "authenticated",
	}
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-inflight-recovery", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationPending,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
		t.Fatalf("seed seq1 prepare: %v", err)
	}
	if err := repo.CreateInferenceModelDeploymentOperation(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, attr); err != nil {
		t.Fatalf("seed seq1 record: %v", err)
	}
	op.Status = entity.InferenceModelDeploymentOperationRunning
	op.Stage = UpgradeStageDrain
	op.Sequence = 2
	op.UpdatedAt = 1700000001000
	if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
		t.Fatalf("seed seq2 prepare: %v", err)
	}
	if err := repo.UpdateInferenceModelDeploymentOperation(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, attr); err != nil {
		t.Fatalf("seed seq2 record: %v", err)
	}
	docsBefore := len(store.OutboxDocuments())
	manager.rememberDeferredInterrupt(op)

	pass1Done := make(chan struct{})
	go func() {
		_ = manager.ReconcileDeferredInterrupts(context.Background())
		close(pass1Done)
	}()
	<-entered

	pass2Done := make(chan struct{})
	go func() {
		_ = manager.ReconcileDeferredInterrupts(context.Background())
		close(pass2Done)
	}()
	<-pass2Done
	if recoverCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 concurrent RecoverIngestion, got %d", recoverCalls.Load())
	}

	close(release)
	<-pass1Done
	<-recoveryDone
	if recoverCalls.Load() != 1 {
		t.Fatalf("RecoverIngestion calls=%d after completion", recoverCalls.Load())
	}
	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationInterrupted || !snap.Terminal() {
		t.Fatalf("expected durable interrupted, got %+v", snap)
	}
	if dockerCalls.Load() != 0 {
		t.Fatalf("docker calls=%d", dockerCalls.Load())
	}
	if got := len(store.OutboxDocuments()) - docsBefore; got != 1 {
		t.Fatalf("expected 1 new terminal audit fact, got %d (before=%d after=%d)", got, docsBefore, len(store.OutboxDocuments()))
	}
	terminalDocs := docsForSeq(store, op.ID, snap.Sequence)
	if len(terminalDocs) != 1 || terminalDocs[0].Deployment.FactKind != medlog.FactCommitted {
		t.Fatalf("terminal audit docs=%+v", terminalDocs)
	}
	manager.deferredMu.Lock()
	_, stillDeferred := manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if stillDeferred {
		t.Fatal("must clear deferred after durable terminal")
	}
}

func TestIngestionRecoverySkipsReplayAfterPersistFailure(t *testing.T) {
	repo := newOperationTestRepository()
	op := entity.InferenceModelDeploymentOperation{
		ID: "op-skip-reingest", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationRunning,
		Stage:                UpgradeStageDrain,
		Sequence:             2, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	repo.mu.Lock()
	repo.items[op.ID] = op
	repo.active[operationTestKey(op.TenantID, op.ModelID)] = op.ID
	repo.mu.Unlock()

	var recoverCalls atomic.Int32
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("docker must not run")
			return UpgradeResult{}, nil
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
			RecoverIngestion: func(context.Context, entity.InferenceModelDeploymentOperation) (int, error) {
				recoverCalls.Add(1)
				return 3, nil
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(fn func()) { fn() }
	manager.rememberDeferredInterrupt(op)

	repo.failUpdateQueue = []error{errors.New(apiError.FirestoreError)}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		// Async recoverInterrupted swallows persist errors; deferred reconcile itself is nil.
		t.Fatalf("unexpected deferred err: %v", err)
	}
	if recoverCalls.Load() != 1 {
		t.Fatalf("RecoverIngestion calls=%d", recoverCalls.Load())
	}
	if repo.snapshot(op.ID).Terminal() {
		t.Fatal("expected non-terminal after persist failure")
	}
	manager.deferredMu.Lock()
	_, still := manager.deferredInterrupts[op.ID]
	manager.deferredMu.Unlock()
	if !still {
		t.Fatal("must retain deferred after persist failure")
	}

	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if recoverCalls.Load() != 1 {
		t.Fatalf("persist retry must skip RecoverIngestion, calls=%d", recoverCalls.Load())
	}
	if repo.snapshot(op.ID).Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("status=%s", repo.snapshot(op.ID).Status)
	}
}

func TestDuplicatePrepareRejectsForeignActiveLease(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-foreign-prepare")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	now := func() time.Time { return time.UnixMilli(1700000000000).UTC() }
	idsA, idsB := 0, 0
	writerA := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "worker-a", Now: now,
		NewID: func() string {
			idsA++
			return fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", idsA)
		},
	}
	writerB := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "worker-b", Now: now,
		NewID: func() string {
			idsB++
			return fmt.Sprintf("bbbbbbbb-bbbb-4ccc-8ddd-%012d", idsB)
		},
	}
	repo := newOperationTestRepository()
	writerA.Operations = repo
	writerB.Operations = repo
	bridgeA := medlogIntentBridge{writer: writerA}
	bridgeB := medlogIntentBridge{writer: writerB}

	managerA, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("docker must not run")
			return UpgradeResult{}, nil
		}),
		nil,
		bridgeA,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	managerB, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("docker must not run")
			return UpgradeResult{}, nil
		}),
		nil,
		bridgeB,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	managerA.now = func() time.Time { return time.UnixMilli(1700000000000) }
	managerB.now = func() time.Time { return time.UnixMilli(1700000000000) }
	managerA.launch = func(func()) {}
	managerB.launch = func(func()) {}

	op := entity.InferenceModelDeploymentOperation{
		ID: "op-foreign-prepare", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationPending,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	if err := managerA.prepareAudit(context.Background(), op); err != nil {
		t.Fatalf("worker A prepare: %v", err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", op.TenantID, op.ID, op.Sequence, medlog.FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if intent.OwnerID != "worker-a" || intent.State != medlog.IntentPersisted {
		t.Fatalf("worker A ownership: owner=%s state=%s", intent.OwnerID, intent.State)
	}
	receiptsBefore := len(repo.receipts[op.ID])

	if err := managerB.prepareAudit(context.Background(), op); err == nil {
		t.Fatal("worker B duplicate prepare must reject foreign active lease")
	} else if err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("err=%v", err)
	}

	after, err := store.GetIntentByEventID(context.Background(), intent.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if after.OwnerID != "worker-a" || after.State == medlog.IntentQuarantined {
		t.Fatalf("must not quarantine or steal worker A ownership: owner=%s state=%s", after.OwnerID, after.State)
	}
	if len(repo.receipts[op.ID]) != receiptsBefore {
		t.Fatal("worker B must not mutate Firestore receipts")
	}
	if len(store.OutboxDocuments()) != 0 {
		t.Fatalf("prepare must not seal outbox evidence yet, docs=%d", len(store.OutboxDocuments()))
	}

	// Same-owner idempotent prepare remains allowed.
	if err := managerA.prepareAudit(context.Background(), op); err != nil {
		t.Fatalf("worker A idempotent prepare: %v", err)
	}
}

func TestDuplicatePrepareRejectsForeignExpiredLease(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-foreign-expired")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	start := time.UnixMilli(1700000000000).UTC()
	var clockMu sync.Mutex
	now := start
	clockNow := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}
	idsA, idsB := 0, 0
	writerA := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "worker-a", Lease: medlog.DefaultWriterLease,
		Now: clockNow,
		NewID: func() string {
			idsA++
			return fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", idsA)
		},
	}
	writerB := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "worker-b", Lease: medlog.DefaultWriterLease,
		Now: clockNow,
		NewID: func() string {
			idsB++
			return fmt.Sprintf("bbbbbbbb-bbbb-4ccc-8ddd-%012d", idsB)
		},
	}
	repo := newOperationTestRepository()
	writerA.Operations = repo
	writerB.Operations = repo

	op := entity.InferenceModelDeploymentOperation{
		ID: "op-foreign-expired", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Status:               entity.InferenceModelDeploymentOperationPending,
		Stage:                entity.InferenceModelDeploymentStageResolveActive,
		Sequence:             1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
	attr := medlog.DeploymentAttributionInput{
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", Origin: "authenticated",
	}
	if err := writerA.PrepareTransition(context.Background(), op, attr); err != nil {
		t.Fatalf("worker A prepare: %v", err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", op.TenantID, op.ID, 1, medlog.FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	beforeFence := intent.FencingToken
	advance(medlog.DefaultWriterLease + time.Second)

	if err := writerB.PrepareTransition(context.Background(), op, attr); err == nil {
		t.Fatal("worker B must fail closed on foreign expired lease")
	}
	afterReject, err := store.GetIntentByEventID(context.Background(), intent.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if afterReject.OwnerID != "worker-a" || afterReject.State == medlog.IntentQuarantined {
		t.Fatalf("must not quarantine/steal owner A: owner=%s state=%s", afterReject.OwnerID, afterReject.State)
	}
	if afterReject.FencingToken != beforeFence {
		t.Fatalf("duplicate prepare must not bump fencing: %d -> %d", beforeFence, afterReject.FencingToken)
	}
	if len(store.OutboxDocuments()) != 0 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
	receiptsBefore := len(repo.receipts[op.ID])

	// Recovery acquires ownership atomically with a higher fencing token.
	claimed, ok, err := store.ClaimRecoveryOwnership(
		context.Background(), intent.EventID, "worker-b", clockNow(), medlog.DefaultWriterLease,
	)
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if claimed.OwnerID != "worker-b" || claimed.FencingToken <= beforeFence {
		t.Fatalf("recovery ownership owner=%s fence=%d want> %d", claimed.OwnerID, claimed.FencingToken, beforeFence)
	}
	// Stale foreign worker still cannot prepare / mutate Firestore.
	if err := writerA.PrepareTransition(context.Background(), op, attr); err == nil {
		t.Fatal("stale worker A must not prepare after recovery claim")
	}
	afterClaim, err := store.GetIntentByEventID(context.Background(), intent.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if afterClaim.OwnerID != "worker-b" || afterClaim.State == medlog.IntentQuarantined {
		t.Fatalf("ownership mutated: owner=%s state=%s", afterClaim.OwnerID, afterClaim.State)
	}
	if afterClaim.FencingToken != claimed.FencingToken {
		t.Fatalf("fencing regressed: %d", afterClaim.FencingToken)
	}
	if len(repo.receipts[op.ID]) != receiptsBefore {
		t.Fatal("must not invent Firestore receipts")
	}
	if len(store.OutboxDocuments()) != 0 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestDeferredTerminalAfterRunningMedLogAppendFailure(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-deferred-terminal-append")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return fmt.Sprintf("cccccccc-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	repo := newStrictOperationTestRepository()
	writer.Operations = repo
	bridge := medlogIntentBridge{writer: writer}

	var dockerCalls atomic.Int32
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			if err := request.OnStage(ctx, UpgradeStageResolveActive); err != nil {
				return UpgradeResult{}, err
			}
			return UpgradeResult{}, errors.New("stage boom")
		}),
		nil,
		bridge,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.newID = func() string { return "operation-deferred-terminal-append" }
	manager.sleep = func(time.Duration) {}
	var queued func()
	manager.launch = func(run func()) { queued = run }

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "user-1", TenantID: "tenant-1", SiteID: "site-a",
	})
	op, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	store.FailAppendOutbox = true
	if queued == nil {
		t.Fatal("expected queued run")
	}
	queued()
	if dockerCalls.Load() != 1 {
		t.Fatalf("docker calls=%d", dockerCalls.Load())
	}
	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationRunning || snap.Sequence != 2 {
		t.Fatalf("expected RUNNING seq=2 after append failure, got status=%s seq=%d", snap.Status, snap.Sequence)
	}
	if snap.StartedAt == 0 {
		t.Fatal("RUNNING seq=2 must set nonzero StartedAt")
	}
	wantStartedAt := snap.StartedAt
	wantCreatedAt := snap.CreatedAt
	manager.deferredMu.Lock()
	provenSnap, deferred := manager.deferredInterrupts[op.ID]
	proven, hasProven := manager.deferredTerminals[op.ID]
	manager.deferredMu.Unlock()
	if !deferred || !hasProven {
		t.Fatal("persistTerminal failure must register deferred terminal recovery")
	}
	if proven.StartedAt != wantStartedAt || provenSnap.StartedAt != wantStartedAt {
		t.Fatalf("deferred FAILED snapshot dropped StartedAt: proven=%d deferred=%d want=%d",
			proven.StartedAt, provenSnap.StartedAt, wantStartedAt)
	}
	if manager.isActiveRun(op.ID) {
		t.Fatal("active run must be cleared before deferred recovery")
	}
	docsBeforeRecover := len(store.OutboxDocuments())

	store.FailAppendOutbox = false
	_ = writer.RequireAvailable()
	store.ClearWriterLeases()
	if err := manager.ReconcileAuditIntents(context.Background()); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("deferred: %v", err)
	}
	snap = repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationFailed || !snap.Terminal() {
		t.Fatalf("expected durable FAILED, got %+v", snap)
	}
	if snap.StartedAt != wantStartedAt {
		t.Fatalf("StartedAt must survive recovery: got=%d want=%d", snap.StartedAt, wantStartedAt)
	}
	if snap.CreatedAt != wantCreatedAt {
		t.Fatalf("CreatedAt must survive recovery: got=%d want=%d", snap.CreatedAt, wantCreatedAt)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("recovered terminal Validate: %v", err)
	}
	repo.mu.Lock()
	_, lockHeld := repo.active[operationTestKey(snap.TenantID, snap.ModelID)]
	repo.mu.Unlock()
	if lockHeld {
		t.Fatal("model lock must be released")
	}
	if dockerCalls.Load() != 1 {
		t.Fatalf("recovery must not re-run docker, calls=%d", dockerCalls.Load())
	}
	docsAfter := store.OutboxDocuments()
	if len(docsAfter) <= docsBeforeRecover {
		t.Fatal("expected terminal audit fact after recovery")
	}
	docsCount := len(docsAfter)
	if err := manager.ReconcileAuditIntents(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.OutboxDocuments()) != docsCount {
		t.Fatalf("duplicate audit facts: before=%d after=%d", docsCount, len(store.OutboxDocuments()))
	}

	manager.newID = func() string { return "operation-deferred-terminal-append-2" }
	if _, err := manager.Start(ctx, operationTestRequest()); err != nil {
		t.Fatalf("subsequent deployment: %v", err)
	}
}

func TestDeferredTerminalAfterFailurePersistFirestoreError(t *testing.T) {
	repo := newStrictOperationTestRepository()
	var dockerCalls atomic.Int32
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			return UpgradeResult{}, &UpgradeError{
				Stage: UpgradeStageResolveActive, Err: errors.New("boom"),
			}
		}),
		nil,
		availableTestAudit{},
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.newID = func() string { return "operation-deferred-fail-persist" }
	manager.sleep = func(time.Duration) {}
	var queued func()
	manager.launch = func(run func()) { queued = run }

	op, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	repo.failUpdateQueue = []error{errors.New(apiError.FirestoreError)}
	queued()
	if repo.snapshot(op.ID).Terminal() {
		t.Fatal("expected non-terminal after failure persist error")
	}
	manager.deferredMu.Lock()
	proven, ok := manager.deferredTerminals[op.ID]
	manager.deferredMu.Unlock()
	if !ok || proven.Status != entity.InferenceModelDeploymentOperationFailed {
		t.Fatalf("expected proven FAILED snapshot, got ok=%v status=%s", ok, proven.Status)
	}
	if err := proven.Validate(); err != nil {
		t.Fatalf("proven FAILED Validate: %v", err)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("deferred: %v", err)
	}
	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationFailed || !snap.Terminal() {
		t.Fatalf("status=%s", snap.Status)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("recovered Validate: %v", err)
	}
	repo.mu.Lock()
	_, lockHeld := repo.active[operationTestKey(snap.TenantID, snap.ModelID)]
	repo.mu.Unlock()
	if lockHeld {
		t.Fatal("lock must be released")
	}
	if dockerCalls.Load() != 1 {
		t.Fatalf("docker calls=%d", dockerCalls.Load())
	}
	manager.newID = func() string { return "operation-deferred-fail-persist-2" }
	if _, err := manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatalf("subsequent: %v", err)
	}
}

func TestDeferredTerminalAfterCompletionPersistFailure(t *testing.T) {
	logredact.SetKeyForTest("test-key-codex-deferred-terminal-complete")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return fmt.Sprintf("dddddddd-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	repo := newStrictOperationTestRepository()
	writer.Operations = repo
	bridge := medlogIntentBridge{writer: writer}

	var dockerCalls atomic.Int32
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(ctx context.Context, request UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			if err := request.OnStage(ctx, UpgradeStageResolveActive); err != nil {
				return UpgradeResult{}, err
			}
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
			}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.newID = func() string { return "operation-deferred-complete-persist" }
	manager.sleep = func(time.Duration) {}
	var queued func()
	manager.launch = func(run func()) { queued = run }

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "user-1", TenantID: "tenant-1", SiteID: "site-a",
	})
	op, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	repo.failUpdateQueue = []error{errors.New(apiError.FirestoreError)}
	queued()
	runningOrPending := repo.snapshot(op.ID)
	if runningOrPending.Terminal() {
		t.Fatal("expected non-terminal after completion persist failure")
	}
	if runningOrPending.Status != entity.InferenceModelDeploymentOperationRunning || runningOrPending.StartedAt == 0 {
		t.Fatalf("expected RUNNING with StartedAt after OnStage, got status=%s started=%d",
			runningOrPending.Status, runningOrPending.StartedAt)
	}
	wantStartedAt := runningOrPending.StartedAt
	manager.deferredMu.Lock()
	proven, ok := manager.deferredTerminals[op.ID]
	manager.deferredMu.Unlock()
	if !ok || proven.Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatalf("expected proven COMPLETED snapshot, got ok=%v status=%s", ok, proven.Status)
	}
	if proven.StartedAt != wantStartedAt {
		t.Fatalf("COMPLETED snapshot StartedAt=%d want=%d", proven.StartedAt, wantStartedAt)
	}
	if err := proven.Validate(); err != nil {
		t.Fatalf("proven COMPLETED Validate: %v", err)
	}
	docsBefore := len(store.OutboxDocuments())
	_ = writer.RequireAvailable()
	store.ClearWriterLeases()
	// Orphaned seq=3 prepare from the failed persistTerminal must not block recovery.
	if err := manager.ReconcileAuditIntents(context.Background()); err != nil {
		t.Fatalf("audit: %v", err)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("deferred: %v", err)
	}
	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationCompleted || !snap.Terminal() {
		t.Fatalf("must preserve proven completion, got status=%s", snap.Status)
	}
	if snap.StartedAt != wantStartedAt {
		t.Fatalf("StartedAt must survive completion recovery: got=%d want=%d", snap.StartedAt, wantStartedAt)
	}
	if snap.Active == nil || snap.Active.ContainerID != "new" {
		t.Fatalf("active=%+v", snap.Active)
	}
	if err := snap.Validate(); err != nil {
		t.Fatalf("recovered COMPLETED Validate: %v", err)
	}
	repo.mu.Lock()
	_, lockHeld := repo.active[operationTestKey(snap.TenantID, snap.ModelID)]
	repo.mu.Unlock()
	if lockHeld {
		t.Fatal("lock must be released")
	}
	if dockerCalls.Load() != 1 {
		t.Fatalf("docker calls=%d", dockerCalls.Load())
	}
	if len(store.OutboxDocuments()) <= docsBefore {
		t.Fatal("expected terminal audit fact after recovery")
	}
	docsCount := len(store.OutboxDocuments())
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.OutboxDocuments()) != docsCount {
		t.Fatalf("duplicate audit facts: before=%d after=%d", docsCount, len(store.OutboxDocuments()))
	}
	manager.newID = func() string { return "operation-deferred-complete-persist-2" }
	if _, err := manager.Start(ctx, operationTestRequest()); err != nil {
		t.Fatalf("subsequent: %v", err)
	}
}

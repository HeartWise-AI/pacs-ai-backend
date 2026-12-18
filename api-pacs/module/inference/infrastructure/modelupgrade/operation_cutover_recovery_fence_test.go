package modelupgrade

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	"github.com/google/uuid"
)

func seedNonTerminal(
	repo *operationTestRepository,
	id string,
	stage entity.InferenceModelDeploymentOperationStage,
	status entity.InferenceModelDeploymentOperationStatus,
) entity.InferenceModelDeploymentOperation {
	now := time.UnixMilli(1000).UnixMilli()
	op := entity.InferenceModelDeploymentOperation{
		ID: id, TenantID: "tenant-1", ModelID: "registration-1", ActorUserID: "user-1",
		CatalogVersionID: "catalog-version", RequestedVersion: "2.0.0",
		RequestedImage:       "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Source:               entity.InferenceModelDeployment{ContainerID: "old-container", ImageReference: "heartwisehub/model:1.0.0"},
		Status:               status, Stage: stage, Sequence: 2, CreatedAt: now, UpdatedAt: now, StartedAt: now,
	}
	op.Normalize()
	repo.items[id] = op
	return op
}

func newFencedA5RecoveryManager(
	t *testing.T,
	gate *medlog.CutoverService,
	repo *operationTestRepository,
	recoverIngestion func(context.Context, entity.InferenceModelDeploymentOperation) (int, error),
) (*OperationManager, *gatedRecordingAudit, *atomic.Int64) {
	t.Helper()
	inner := &recordingAudit{available: true}
	audit := &gatedRecordingAudit{gate: gate, selection: medlog.WriterA5, inner: inner}
	var dockerCalls atomic.Int64
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			t.Fatal("Docker must not run during fenced recovery")
			return UpgradeResult{}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{
			RecoverIngestion:    recoverIngestion,
			OperationTimeout:    time.Minute,
			PersistenceTimeout:  time.Second,
			Admission:           gate,
			AdmissionWriterMode: medlog.WriterA5,
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(2000) }
	manager.newID = func() string { return "op-new" }
	manager.launch = func(run func()) { run() }
	return manager, audit, &dockerCalls
}

func TestReconcileInterruptedFencedA5ZeroSideEffects(t *testing.T) {
	now := time.Now().UTC()
	token := uuid.NewString()
	preflight := &deploymentaudit.MemoryPreflight{SchemaPresent: true}

	stages := []entity.InferenceModelDeploymentOperationStage{
		UpgradeStageDrain,
		UpgradeStagePrepare,
		UpgradeStageActivate,
		entity.InferenceModelDeploymentStageResolveActive, // ordinary running
	}
	gateStates := []struct {
		name  string
		setup func(store *medlog.MemoryCutoverStore, svc *medlog.CutoverService)
	}{
		{
			name: "quiescing",
			setup: func(store *medlog.MemoryCutoverStore, _ *medlog.CutoverService) {
				if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "active",
			setup: func(store *medlog.MemoryCutoverStore, _ *medlog.CutoverService) {
				activateGate(t, store, "site-a", token)
			},
		},
		{
			name: "rollback_review",
			setup: func(store *medlog.MemoryCutoverStore, _ *medlog.CutoverService) {
				activateGate(t, store, "site-a", token)
				if _, err := store.EnterRollbackReview(context.Background(), "site-a", medlog.ReasonHistorySplit, now); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "conflicting_site",
			setup: func(store *medlog.MemoryCutoverStore, _ *medlog.CutoverService) {
				activateGate(t, store, "site-a", token)
			},
		},
	}

	for _, gs := range gateStates {
		for _, stage := range stages {
			t.Run(gs.name+"/"+string(stage), func(t *testing.T) {
				store := medlog.NewMemoryCutoverStore()
				siteID := "site-a"
				if gs.name == "conflicting_site" {
					siteID = "site-b"
				}
				svc := &medlog.CutoverService{
					Store: store, A5: preflight, SiteID: siteID,
					Now: func() time.Time { return now }, QuiesceTTL: time.Minute,
				}
				gs.setup(store, svc)

				repo := newOperationTestRepository()
				opID := "op-" + string(stage) + "-" + gs.name
				status := entity.InferenceModelDeploymentOperationRunning
				if stage == entity.InferenceModelDeploymentStageResolveActive {
					status = entity.InferenceModelDeploymentOperationPending
				}
				seedNonTerminal(repo, opID, stage, status)

				var ingestionCalls atomic.Int64
				manager, audit, dockerCalls := newFencedA5RecoveryManager(t, svc, repo, func(
					context.Context, entity.InferenceModelDeploymentOperation,
				) (int, error) {
					ingestionCalls.Add(1)
					t.Fatal("RecoverIngestion must not run when A5 is fenced")
					return 0, nil
				})

				before := repo.snapshot(opID)
				if err := manager.ReconcileInterrupted(context.Background()); err != nil {
					t.Fatalf("ReconcileInterrupted: %v", err)
				}
				after := repo.snapshot(opID)
				if after.Status != before.Status || after.Sequence != before.Sequence {
					t.Fatalf("Firestore mutated: before=%+v after=%+v", before, after)
				}
				if ingestionCalls.Load() != 0 {
					t.Fatalf("ingestionCalls=%d", ingestionCalls.Load())
				}
				if dockerCalls.Load() != 0 {
					t.Fatalf("dockerCalls=%d", dockerCalls.Load())
				}
				if audit.inner.transitions != 0 {
					t.Fatalf("audit appends=%d", audit.inner.transitions)
				}

				// Deferred path must also stay inert.
				if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
					t.Fatalf("ReconcileDeferredInterrupts: %v", err)
				}
				afterDeferred := repo.snapshot(opID)
				if afterDeferred.Status != before.Status || afterDeferred.Sequence != before.Sequence {
					t.Fatalf("deferred Firestore mutate: %+v", afterDeferred)
				}
				if ingestionCalls.Load() != 0 || audit.inner.transitions != 0 {
					t.Fatalf("deferred side effects ingestion=%d audit=%d", ingestionCalls.Load(), audit.inner.transitions)
				}
			})
		}
	}
}

func TestReconcileInterruptedAuthoritativeA5StillRecovers(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	svc := &medlog.CutoverService{
		Store:  store,
		A5:     &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-a",
		Now:    func() time.Time { return time.Now().UTC() },
	}
	repo := newOperationTestRepository()
	seedNonTerminal(
		repo, "op-running",
		entity.InferenceModelDeploymentStageResolveActive,
		entity.InferenceModelDeploymentOperationRunning,
	)
	manager, audit, _ := newFencedA5RecoveryManager(t, svc, repo, nil)
	if err := manager.ReconcileInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := repo.snapshot("op-running")
	if got.Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("expected interrupt, got %+v", got)
	}
	if audit.inner.transitions == 0 {
		t.Fatal("authoritative A5 must append interrupt audit")
	}
	if err := svc.AssertWriterAllowed(context.Background(), medlog.WriterA5); err != nil {
		t.Fatal(err)
	}
}

func TestReconcileInterruptedAuthoritativeA5RecoversDrainWithIngestion(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	svc := &medlog.CutoverService{
		Store:  store,
		A5:     &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-a",
		Now:    func() time.Time { return time.Now().UTC() },
	}
	repo := newOperationTestRepository()
	seedNonTerminal(repo, "op-drain", UpgradeStageDrain, entity.InferenceModelDeploymentOperationRunning)
	var ingestionCalls atomic.Int64
	manager, audit, _ := newFencedA5RecoveryManager(t, svc, repo, func(
		context.Context, entity.InferenceModelDeploymentOperation,
	) (int, error) {
		ingestionCalls.Add(1)
		return 3, nil
	})
	if err := manager.ReconcileInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Async recoverInterrupted runs synchronously via launch=run.
	got := repo.snapshot("op-drain")
	if got.Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("expected interrupt after ingestion recovery, got %+v", got)
	}
	if ingestionCalls.Load() != 1 {
		t.Fatalf("ingestionCalls=%d", ingestionCalls.Load())
	}
	if audit.inner.transitions == 0 {
		t.Fatal("expected audit append")
	}
	_ = apiError.InferenceDeploymentInterrupted
}

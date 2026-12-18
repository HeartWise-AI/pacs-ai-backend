package modelupgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/internal/medlog"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
)

func TestOperationManagerMedLogWriterCrashBoundaries(t *testing.T) {
	logredact.SetKeyForTest("test-key-a7-2-mgr")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	writer := &medlog.DeploymentWriter{
		Store:  store,
		SiteID: "site-a",
		Now:    func() time.Time { return time.UnixMilli(1000).UTC() },
	}
	ids := 0
	writer.NewID = func() string {
		ids++
		return "aaaaaaaa-bbbb-4ccc-8ddd-" + strings.Repeat("a", 11) + string(rune('0'+ids%10))
	}
	bridge := medlogIntentBridge{writer: writer}

	var dockerCalls int
	repository := newOperationTestRepository()
	manager, err := NewOperationManagerWithAudit(
		repository,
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
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-medlog-1" }
	manager.launch = func(run func()) { run() }
	manager.sleep = func(time.Duration) {}

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1", SiteID: "site-a",
	})

	t.Run("local_db_down_zero_docker", func(t *testing.T) {
		store.SetHealthy(false)
		writer.RequireAvailable() // latch
		store.FailInsertIntent = true
		_, err := manager.Start(ctx, operationTestRequest())
		if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
			t.Fatalf("err=%v", err)
		}
		if dockerCalls != 0 {
			t.Fatalf("docker calls=%d", dockerCalls)
		}
		store.FailInsertIntent = false
		store.SetHealthy(true)
		_ = writer.RequireAvailable()
	})

	t.Run("happy_path_ordered_facts", func(t *testing.T) {
		dockerCalls = 0
		manager.newID = func() string { return "operation-medlog-2" }
		op, err := manager.Start(ctx, operationTestRequest())
		if err != nil {
			t.Fatal(err)
		}
		if dockerCalls == 0 {
			t.Fatal("expected docker during happy path")
		}
		docs := store.OutboxDocuments()
		if len(docs) == 0 {
			t.Fatal("expected medlog facts")
		}
		var seqs []int64
		for _, doc := range docs {
			if doc.Deployment != nil && doc.Deployment.OperationID == op.ID {
				seqs = append(seqs, doc.Deployment.OperationSeq)
			}
		}
		for i := 1; i < len(seqs); i++ {
			if seqs[i] != seqs[i-1]+1 {
				t.Fatalf("seqs out of order: %v", seqs)
			}
		}
	})

	t.Run("reconcile_after_append_failure", func(t *testing.T) {
		store2 := medlog.NewMemoryDeploymentStore()
		writer2 := &medlog.DeploymentWriter{Store: store2, SiteID: "site-a", Now: writer.Now, NewID: writer.NewID}
		bridge2 := medlogIntentBridge{writer: writer2}
		repo2 := newOperationTestRepository()
		manager2, err := NewOperationManagerWithAudit(
			repo2,
			operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
				return UpgradeResult{}, errors.New("should not run during prepare-only")
			}),
			nil,
			bridge2,
			OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
		)
		if err != nil {
			t.Fatal(err)
		}
		manager2.now = manager.now
		manager2.newID = func() string { return "operation-medlog-3" }
		manager2.launch = func(func()) {}

		req := operationTestRequest()
		op := entity.InferenceModelDeploymentOperation{
			ID: "operation-medlog-3", TenantID: req.TenantID, ModelID: req.ModelID,
			ActorUserID: "trusted-user", CatalogVersionID: req.Target.ID,
			RequestedVersion: req.Target.Version, RequestedImage: req.Target.ImageReference,
			RequestedImageDigest: req.Target.ImageDigest, Source: req.Source,
			Status:   entity.InferenceModelDeploymentOperationPending,
			Stage:    entity.InferenceModelDeploymentStageResolveActive,
			Sequence: 1, CreatedAt: 1000, UpdatedAt: 1000,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
		}
		if err := bridge2.PrepareTransition(context.Background(), op, attributionFromOperation(op)); err != nil {
			t.Fatal(err)
		}
		store2.FailAppendOutbox = true
		_ = repo2.CreateInferenceModelDeploymentOperation(context.Background(), op)
		if err := bridge2.RecordTransition(context.Background(), op, attributionFromOperation(op)); err == nil {
			t.Fatal("expected append failure")
		}
		store2.FailAppendOutbox = false
		writer2.Operations = repo2
		store2.ClearWriterLeases()
		if err := manager2.ReconcileAuditIntents(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(store2.OutboxDocuments()) != 1 {
			t.Fatalf("docs=%d", len(store2.OutboxDocuments()))
		}
	})
}

func TestOperationManagerMedLogCrashBoundariesWithStartupReconcile(t *testing.T) {
	logredact.SetKeyForTest("test-key-a7-2-crash")
	t.Setenv("PACS_SITE_ID", "site-a")
	now := func() time.Time { return time.UnixMilli(1700000000000).UTC() }

	newStack := func(t *testing.T, opID string) (
		*medlog.MemoryDeploymentStore,
		*medlog.DeploymentWriter,
		*operationTestRepository,
		*OperationManager,
		*int,
	) {
		t.Helper()
		store := medlog.NewMemoryDeploymentStore()
		ids := 0
		writer := &medlog.DeploymentWriter{
			Store: store, SiteID: "site-a", Now: now,
			NewID: func() string {
				ids++
				return "bbbbbbbb-bbbb-4ccc-8ddd-" + strings.Repeat("b", 11) + string(rune('0'+ids%10))
			},
		}
		bridge := medlogIntentBridge{writer: writer}
		repo := newOperationTestRepository()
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
				OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
				TerminalRetryDelays: []time.Duration{},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
		manager.newID = func() string { return opID }
		manager.launch = func(func()) {}
		manager.sleep = func(time.Duration) {}
		writer.Operations = repo
		return store, writer, repo, manager, &dockerCalls
	}

	recreateManager := func(
		store *medlog.MemoryDeploymentStore,
		repo *operationTestRepository,
		opID string,
		dockerCalls *int,
	) *OperationManager {
		ids := 100
		writer := &medlog.DeploymentWriter{
			Store: store, SiteID: "site-a", Now: now, Operations: repo,
			NewID: func() string {
				ids++
				return "cccccccc-bbbb-4ccc-8ddd-" + strings.Repeat("c", 11) + string(rune('0'+ids%10))
			},
		}
		bridge := medlogIntentBridge{writer: writer}
		manager, err := NewOperationManagerWithAudit(
			repo,
			operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
				*dockerCalls++
				return UpgradeResult{}, errors.New("docker must not run during reconcile-only recovery")
			}),
			nil,
			bridge,
			OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
		)
		if err != nil {
			t.Fatal(err)
		}
		manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
		manager.newID = func() string { return opID }
		manager.launch = func(func()) {}
		manager.sleep = func(time.Duration) {}
		return manager
	}

	startupReconcile := func(store *medlog.MemoryDeploymentStore, manager *OperationManager) error {
		store.ClearWriterLeases()
		if err := manager.ReconcileAuditIntents(context.Background()); err != nil {
			return err
		}
		return manager.ReconcileInterrupted(context.Background())
	}

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1", SiteID: "site-a",
	})

	t.Run("before_intent", func(t *testing.T) {
		store, writer, _, manager, dockerCalls := newStack(t, "operation-crash-before-intent")
		store.FailInsertIntent = true
		_ = writer.RequireAvailable()
		_, err := manager.Start(ctx, operationTestRequest())
		if err == nil {
			t.Fatal("expected prepare failure")
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}
		store.FailInsertIntent = false
		_ = writer.RequireAvailable()
		manager2 := recreateManager(store, newOperationTestRepository(), "operation-crash-before-intent", dockerCalls)
		if err := startupReconcile(store, manager2); err != nil {
			t.Fatal(err)
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker after reconcile=%d", *dockerCalls)
		}
		if len(store.OutboxDocuments()) != 0 {
			t.Fatalf("unexpected outbox docs=%d", len(store.OutboxDocuments()))
		}
	})

	t.Run("after_intent_before_firestore", func(t *testing.T) {
		store, writer, repo, _, dockerCalls := newStack(t, "operation-crash-after-intent")
		req := operationTestRequest()
		op := entity.InferenceModelDeploymentOperation{
			ID: "operation-crash-after-intent", TenantID: req.TenantID, ModelID: req.ModelID,
			ActorUserID: "trusted-user", CatalogVersionID: req.Target.ID,
			RequestedVersion: req.Target.Version, RequestedImage: req.Target.ImageReference,
			RequestedImageDigest: req.Target.ImageDigest, Source: req.Source,
			Status: entity.InferenceModelDeploymentOperationPending,
			Stage:  entity.InferenceModelDeploymentStageResolveActive,
			Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
		}
		if err := writer.PrepareTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err != nil {
			t.Fatal(err)
		}
		manager2 := recreateManager(store, repo, op.ID, dockerCalls)
		if err := startupReconcile(store, manager2); err != nil {
			t.Fatal(err)
		}
		docs := store.OutboxDocuments()
		if len(docs) != 1 || docs[0].Deployment.FactKind != medlog.FactRejected {
			t.Fatalf("expected rejected abort fact, got %+v", docs)
		}
		if docs[0].Deployment.Outcome == "COMPLETED" {
			t.Fatal("aborted must not look like success")
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}
	})

	t.Run("uncertain_firestore_timeout", func(t *testing.T) {
		store, writer, repo, manager, dockerCalls := newStack(t, "operation-crash-uncertain")
		repo.failCreate = context.DeadlineExceeded
		_, err := manager.Start(ctx, operationTestRequest())
		if err == nil {
			t.Fatal("expected create failure")
		}
		store.ClearWriterLeases()
		open, _ := store.ListActionableIntents(context.Background(), writer.SiteID, 10, time.Time{}, "", writer.Now())
		blocking := false
		for _, intent := range open {
			if intent.State == medlog.IntentFirestoreUncertain {
				blocking = true
			}
		}
		if !blocking {
			t.Fatalf("expected uncertain intent, open=%+v", open)
		}
		op2 := entity.InferenceModelDeploymentOperation{
			ID: "operation-crash-uncertain", TenantID: "tenant-1", ModelID: "registration-1",
			Sequence: 2, Status: entity.InferenceModelDeploymentOperationRunning,
			Stage: entity.InferenceModelDeploymentStageResolveActive,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
			CatalogVersionID: "cat", RequestedVersion: "2.0.0",
			RequestedImage: "heartwisehub/model:2.0.0",
			RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
			CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		}
		if err := writer.PrepareTransition(context.Background(), op2, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err == nil {
			t.Fatal("uncertain must block continuation")
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}
	})

	t.Run("after_firestore_before_medlog_append", func(t *testing.T) {
		store, writer, repo, _, dockerCalls := newStack(t, "operation-crash-before-append")
		req := operationTestRequest()
		op := entity.InferenceModelDeploymentOperation{
			ID: "operation-crash-before-append", TenantID: req.TenantID, ModelID: req.ModelID,
			ActorUserID: "trusted-user", CatalogVersionID: req.Target.ID,
			RequestedVersion: req.Target.Version, RequestedImage: req.Target.ImageReference,
			RequestedImageDigest: req.Target.ImageDigest, Source: req.Source,
			Status: entity.InferenceModelDeploymentOperationPending,
			Stage:  entity.InferenceModelDeploymentStageResolveActive,
			Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
		}
		if err := writer.PrepareTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err != nil {
			t.Fatal(err)
		}
		_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
		store.FailAppendOutbox = true
		if err := writer.RecordTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err == nil {
			t.Fatal("expected append failure")
		}
		store.FailAppendOutbox = false
		manager2 := recreateManager(store, repo, op.ID, dockerCalls)
		if err := startupReconcile(store, manager2); err != nil {
			t.Fatal(err)
		}
		seq1 := docsForSeq(store, op.ID, 1)
		if len(seq1) != 1 || seq1[0].Deployment.FactKind != medlog.FactCommitted {
			t.Fatalf("expected one seq=1 committed fact after reconcile, got %+v", seq1)
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}
	})

	t.Run("after_medlog_append_before_ack", func(t *testing.T) {
		store, writer, repo, _, dockerCalls := newStack(t, "operation-crash-before-ack")
		req := operationTestRequest()
		op := entity.InferenceModelDeploymentOperation{
			ID: "operation-crash-before-ack", TenantID: req.TenantID, ModelID: req.ModelID,
			ActorUserID: "trusted-user", CatalogVersionID: req.Target.ID,
			RequestedVersion: req.Target.Version, RequestedImage: req.Target.ImageReference,
			RequestedImageDigest: req.Target.ImageDigest, Source: req.Source,
			Status: entity.InferenceModelDeploymentOperationPending,
			Stage:  entity.InferenceModelDeploymentStageResolveActive,
			Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
		}
		if err := writer.PrepareTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err != nil {
			t.Fatal(err)
		}
		_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
		writer.FailBeforeAck = func() error { return medlog.ErrLocalDurability }
		if err := writer.RecordTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err == nil {
			t.Fatal("expected ack failure")
		}
		writer.FailBeforeAck = nil
		manager2 := recreateManager(store, repo, op.ID, dockerCalls)
		if err := startupReconcile(store, manager2); err != nil {
			t.Fatal(err)
		}
		seq1 := docsForSeq(store, op.ID, 1)
		if len(seq1) != 1 {
			t.Fatalf("expected exactly one seq=1 fact, got %d", len(seq1))
		}
		intent, err := store.GetIntentByFact(context.Background(), "site-a", op.TenantID, op.ID, 1, medlog.FactCommitted)
		if err != nil || intent.State != medlog.IntentAcknowledged {
			t.Fatalf("intent=%+v err=%v", intent, err)
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}
	})

	t.Run("terminal_retry_exhaustion", func(t *testing.T) {
		store, writer, repo, _, dockerCalls := newStack(t, "operation-crash-exhaust")
		req := operationTestRequest()
		op := entity.InferenceModelDeploymentOperation{
			ID: "operation-crash-exhaust", TenantID: req.TenantID, ModelID: req.ModelID,
			ActorUserID: "trusted-user", CatalogVersionID: req.Target.ID,
			RequestedVersion: req.Target.Version, RequestedImage: req.Target.ImageReference,
			RequestedImageDigest: req.Target.ImageDigest, Source: req.Source,
			Status: entity.InferenceModelDeploymentOperationCompleted,
			Stage:  entity.InferenceModelDeploymentStageActivate,
			Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
		}
		if err := writer.PrepareTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err != nil {
			t.Fatal(err)
		}
		_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
		store.FailAppendOutbox = true
		for i := 0; i < 3; i++ {
			if err := writer.RecordTransition(context.Background(), op, medlog.DeploymentAttributionInput{
				RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
			}); err == nil {
				t.Fatal("expected failure")
			}
		}
		store.ClearWriterLeases()
		open, _ := store.ListActionableIntents(context.Background(), writer.SiteID, 10, time.Time{}, "", writer.Now())
		if len(open) == 0 {
			t.Fatal("append failures must leave visible recovery work")
		}
		store.FailAppendOutbox = false
		manager2 := recreateManager(store, repo, op.ID, dockerCalls)
		if err := startupReconcile(store, manager2); err != nil {
			t.Fatal(err)
		}
		if len(docsForSeq(store, op.ID, 1)) != 1 {
			t.Fatalf("docs=%d", len(docsForSeq(store, op.ID, 1)))
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}
	})

	t.Run("startup_order_open_intent_before_interrupt", func(t *testing.T) {
		store, writer, repo, _, dockerCalls := newStack(t, "operation-startup-order")
		req := operationTestRequest()
		op := entity.InferenceModelDeploymentOperation{
			ID: "operation-startup-order", TenantID: req.TenantID, ModelID: req.ModelID,
			ActorUserID: "trusted-user", CatalogVersionID: req.Target.ID,
			RequestedVersion: req.Target.Version, RequestedImage: req.Target.ImageReference,
			RequestedImageDigest: req.Target.ImageDigest, Source: req.Source,
			Status: entity.InferenceModelDeploymentOperationPending,
			Stage:  entity.InferenceModelDeploymentStageResolveActive,
			Sequence: 1, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user",
			AttributionOrigin: "authenticated",
		}
		if err := writer.PrepareTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		}); err != nil {
			t.Fatal(err)
		}
		_ = repo.CreateInferenceModelDeploymentOperation(context.Background(), op)
		store.FailAppendOutbox = true
		_ = writer.RecordTransition(context.Background(), op, medlog.DeploymentAttributionInput{
			RequestingHuman: "trusted-user", EffectivePrincipal: "trusted-user", Origin: "authenticated",
		})
		store.FailAppendOutbox = false

		// Wrong order: interrupt first must skip the unsafe operation without
		// advancing sequence or inventing an INTERRUPTED fact.
		managerWrong := recreateManager(store, repo, op.ID, dockerCalls)
		if err := managerWrong.ReconcileInterrupted(context.Background()); err != nil {
			t.Fatalf("unsafe skip must not fail startup: %v", err)
		}
		snapWrong := repo.snapshot(op.ID)
		if snapWrong.Status != entity.InferenceModelDeploymentOperationPending || snapWrong.Sequence != 1 {
			t.Fatalf("interrupt must not advance unsafe op: status=%s seq=%d", snapWrong.Status, snapWrong.Sequence)
		}
		if *dockerCalls != 0 {
			t.Fatalf("docker calls=%d", *dockerCalls)
		}

		managerRight := recreateManager(store, repo, op.ID, dockerCalls)
		if err := startupReconcile(store, managerRight); err != nil {
			t.Fatalf("audit-before-interrupt must succeed: %v", err)
		}
		snap := repo.snapshot(op.ID)
		if snap.Status != entity.InferenceModelDeploymentOperationInterrupted {
			t.Fatalf("status=%s", snap.Status)
		}
		if snap.Sequence != 2 {
			t.Fatalf("sequence=%d", snap.Sequence)
		}
	})
}

func TestOperationManagerMedLogDefinitiveCreateAbort(t *testing.T) {
	logredact.SetKeyForTest("test-key-a7-2-abort")
	t.Setenv("PACS_SITE_ID", "site-a")
	store := medlog.NewMemoryDeploymentStore()
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1000).UTC() },
		NewID: func() string { return "dddddddd-bbbb-4ccc-8ddd-ffffffffffff" },
	}
	bridge := medlogIntentBridge{writer: writer}
	repo := newOperationTestRepository()
	repo.failCreate = errors.New(apiError.InferenceUpgradeConflict)
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("docker must not run")
			return UpgradeResult{}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-definitive-abort" }
	manager.launch = func(func()) {}

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1", SiteID: "site-a",
	})
	_, err = manager.Start(ctx, operationTestRequest())
	if err == nil {
		t.Fatal("expected conflict")
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 || docs[0].Deployment.FactKind != medlog.FactRejected {
		t.Fatalf("expected rejected fact from abort, got %+v", docs)
	}
}

func TestOperationManagerMedLogStartLeavesSeqOneOnAuditFailure(t *testing.T) {
	logredact.SetKeyForTest("test-key-a7-2-seq")
	t.Setenv("PACS_SITE_ID", "site-a")
	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1000).UTC() },
		NewID: func() string {
			ids++
			return fmt.Sprintf("eeeeeeee-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	bridge := medlogIntentBridge{writer: writer}
	repo := newOperationTestRepository()
	dockerCalls := 0
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls++
			return UpgradeResult{}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-seq-leave" }
	manager.launch = func(fn func()) { fn() }
	manager.sleep = func(time.Duration) {}
	writer.Operations = repo

	store.FailAppendOutbox = true
	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1", SiteID: "site-a",
	})
	_, err = manager.Start(ctx, operationTestRequest())
	if err == nil {
		t.Fatal("expected audit failure")
	}
	snap := repo.snapshot("operation-seq-leave")
	if snap.Sequence != 1 || snap.Status != entity.InferenceModelDeploymentOperationPending {
		t.Fatalf("expected seq=1 PENDING left for reconcile, got seq=%d status=%s", snap.Sequence, snap.Status)
	}
	manager.deferredMu.Lock()
	_, deferred := manager.deferredInterrupts["operation-seq-leave"]
	manager.deferredMu.Unlock()
	if !deferred {
		t.Fatal("abandoned Start must register deferred interrupt tracking")
	}
	if dockerCalls != 0 {
		t.Fatalf("docker calls=%d want 0 for abandoned operation", dockerCalls)
	}

	// MedLog becomes available again — recover without recreating the manager.
	store.FailAppendOutbox = false
	_ = writer.RequireAvailable()
	store.ClearWriterLeases()
	if err := manager.ReconcileAuditIntents(context.Background()); err != nil {
		t.Fatalf("audit reconcile: %v", err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-1", "operation-seq-leave", 1, medlog.FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if intent.State != medlog.IntentAcknowledged {
		t.Fatalf("seq 1 intent state=%s want acknowledged", intent.State)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("deferred interrupt: %v", err)
	}
	snap = repo.snapshot("operation-seq-leave")
	if !snap.Terminal() || (snap.Status != entity.InferenceModelDeploymentOperationInterrupted &&
		snap.Status != entity.InferenceModelDeploymentOperationFailed) {
		t.Fatalf("expected durable terminal after recovery, got status=%s seq=%d", snap.Status, snap.Sequence)
	}
	repo.mu.Lock()
	_, lockHeld := repo.active[operationTestKey(snap.TenantID, snap.ModelID)]
	repo.mu.Unlock()
	if lockHeld {
		t.Fatal("model lock must be released after abandoned-operation recovery")
	}
	if dockerCalls != 0 {
		t.Fatalf("docker calls=%d after recovery", dockerCalls)
	}

	manager.newID = func() string { return "operation-seq-leave-retry" }
	if _, err := manager.Start(ctx, operationTestRequest()); err != nil {
		t.Fatalf("subsequent deployment must be accepted: %v", err)
	}
	if dockerCalls != 1 {
		t.Fatalf("expected docker for new deployment only, calls=%d", dockerCalls)
	}

	// Repeated recovery against the abandoned operation remains idempotent.
	docsBefore := len(store.OutboxDocuments())
	if err := manager.ReconcileAuditIntents(context.Background()); err != nil {
		t.Fatalf("repeat audit: %v", err)
	}
	if err := manager.ReconcileDeferredInterrupts(context.Background()); err != nil {
		t.Fatalf("repeat deferred: %v", err)
	}
	abandoned := repo.snapshot("operation-seq-leave")
	if abandoned.Status != snap.Status || abandoned.Sequence != snap.Sequence {
		t.Fatalf("idempotent recovery mutated abandoned op: before=%+v after=%+v", snap, abandoned)
	}
	if len(store.OutboxDocuments()) < docsBefore {
		t.Fatal("recovery must not drop sealed audit evidence")
	}
}

func TestOperationManagerMedLogAuthorizationChangeDeniesQueuedActor(t *testing.T) {
	logredact.SetKeyForTest("test-key-a7-2-authz")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return "aaaaaaaa-bbbb-4ccc-8ddd-" + strings.Repeat("a", 11) + string(rune('0'+ids%10))
		},
	}
	bridge := medlogIntentBridge{writer: writer}
	repo := newOperationTestRepository()
	dockerCalls := 0
	manager, err := NewOperationManagerWithAudit(
		repo,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls++
			return UpgradeResult{}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{},
			AuthorizeActor: func(context.Context, entity.InferenceModelDeploymentOperation) error {
				return errors.New(apiError.ForbiddenAccess)
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.newID = func() string { return "operation-authz-deny" }
	var queued func()
	manager.launch = func(run func()) { queued = run }
	manager.sleep = func(time.Duration) {}

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1", SiteID: "site-a",
	})
	op, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if queued == nil {
		t.Fatal("expected queued run")
	}
	queued()

	if dockerCalls != 0 {
		t.Fatalf("docker calls=%d want 0", dockerCalls)
	}
	snap := repo.snapshot(op.ID)
	if snap.Status != entity.InferenceModelDeploymentOperationFailed {
		t.Fatalf("status=%s want FAILED", snap.Status)
	}

	var denial *medlog.Document
	for i := range store.OutboxDocuments() {
		doc := store.OutboxDocuments()[i]
		if doc.Deployment == nil {
			continue
		}
		if doc.Deployment.Action == medlog.ActionDenied && doc.Deployment.FactKind == medlog.FactRejected {
			denial = &doc
			break
		}
	}
	if denial == nil {
		t.Fatal("expected RecordDenied MedLog fact")
	}
	if denial.TenantID != "tenant-1" {
		t.Fatalf("denial tenant=%s", denial.TenantID)
	}
	if denial.Deployment.RegistrationID != "registration-1" {
		t.Fatalf("registration=%s", denial.Deployment.RegistrationID)
	}
	if denial.Deployment.ReasonCode != apiError.ForbiddenAccess {
		t.Fatalf("reason=%s", denial.Deployment.ReasonCode)
	}
	if denial.Deployment.Outcome != "DENIED" {
		t.Fatalf("outcome=%s", denial.Deployment.Outcome)
	}
	raw := string(mustMarshalMedlogDoc(t, denial))
	for _, marker := range []string{"password=", "Bearer ", "token="} {
		if strings.Contains(raw, marker) {
			t.Fatalf("sensitive marker in denial fact")
		}
	}

	for _, doc := range store.OutboxDocuments() {
		if doc.Deployment == nil {
			continue
		}
		switch doc.Deployment.Outcome {
		case "RUNNING", "COMPLETED":
			t.Fatalf("activation/running fact written after deny: %+v", doc.Deployment)
		}
	}

	if _, err := manager.Get(ctx, "tenant-other", op.ModelID, op.ID); err == nil || err.Error() != apiError.MissingRecord {
		t.Fatalf("cross-tenant Get err=%v", err)
	}
	got, err := manager.Get(ctx, op.TenantID, op.ModelID, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != op.ID || got.TenantID != "tenant-1" {
		t.Fatalf("same-tenant Get = %+v", got)
	}
}

func TestOperationManagerMedLogSSEReconnectReadOnlyNoDuplicateFacts(t *testing.T) {
	logredact.SetKeyForTest("test-key-a7-2-sse")
	t.Setenv("PACS_SITE_ID", "site-a")

	store := medlog.NewMemoryDeploymentStore()
	ids := 0
	writer := &medlog.DeploymentWriter{
		Store: store, SiteID: "site-a",
		Now: func() time.Time { return time.UnixMilli(1700000000000).UTC() },
		NewID: func() string {
			ids++
			return "bbbbbbbb-bbbb-4ccc-8ddd-" + strings.Repeat("b", 11) + string(rune('0'+ids%10))
		},
	}
	bridge := medlogIntentBridge{writer: writer}
	repo := newOperationTestRepository()
	publisher := &recordingDeploymentOperationPublisher{}
	dockerCalls := 0
	firestoreUpdatesBeforeReconnect := 0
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
		publisher,
		bridge,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			PublishTimeout: time.Second, TerminalRetryDelays: []time.Duration{},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1700000000000) }
	manager.newID = func() string { return "operation-sse-reconnect" }
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }
	manager.sleep = func(time.Duration) {}

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1", SiteID: "site-a",
	})
	op, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for deployment")
	}
	manager.waitForPublications()
	if dockerCalls == 0 {
		t.Fatal("expected docker during initial deployment")
	}
	initialDocker := dockerCalls
	firestoreUpdatesBeforeReconnect = repo.updateCountFor(op.ID)
	outboxBefore := len(store.OutboxDocuments())
	intentsBefore := store.IntentCount()
	if outboxBefore == 0 || intentsBefore == 0 {
		t.Fatalf("expected durable medlog state before reconnect outbox=%d intents=%d", outboxBefore, intentsBefore)
	}
	publishedBefore := len(publisher.sequences())

	// Simulate SSE client disconnect + reconnect/replay: re-publish durable
	// snapshots and re-read status. This path is read-only for MedLog/Docker.
	completed := repo.snapshot(op.ID)
	manager.publish(completed)
	manager.publish(completed)
	manager.waitForPublications()

	got, err := manager.Get(ctx, op.TenantID, op.ModelID, op.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != op.ID || got.Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatalf("status read after reconnect = %+v", got)
	}
	if _, err := manager.Get(ctx, "tenant-other", op.ModelID, op.ID); err == nil || err.Error() != apiError.MissingRecord {
		t.Fatalf("cross-tenant status read err=%v", err)
	}

	if len(store.OutboxDocuments()) != outboxBefore {
		t.Fatalf("outbox grew after SSE reconnect: before=%d after=%d", outboxBefore, len(store.OutboxDocuments()))
	}
	if store.IntentCount() != intentsBefore {
		t.Fatalf("intents grew after SSE reconnect: before=%d after=%d", intentsBefore, store.IntentCount())
	}
	if dockerCalls != initialDocker {
		t.Fatalf("docker calls after reconnect=%d want %d", dockerCalls, initialDocker)
	}
	if repo.updateCountFor(op.ID) != firestoreUpdatesBeforeReconnect {
		t.Fatalf("firestore writes after reconnect=%d want %d", repo.updateCountFor(op.ID), firestoreUpdatesBeforeReconnect)
	}
	if len(publisher.sequences()) <= publishedBefore {
		t.Fatalf("expected reconnect replay publications before=%d after=%d", publishedBefore, len(publisher.sequences()))
	}
}

func docsForSeq(store *medlog.MemoryDeploymentStore, operationID string, seq int64) []medlog.Document {
	var out []medlog.Document
	for _, doc := range store.OutboxDocuments() {
		if doc.Deployment != nil && doc.Deployment.OperationID == operationID && doc.Deployment.OperationSeq == seq {
			out = append(out, doc)
		}
	}
	return out
}

func mustMarshalMedlogDoc(t *testing.T, doc *medlog.Document) []byte {
	t.Helper()
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type medlogIntentBridge struct {
	writer *medlog.DeploymentWriter
}

func (b medlogIntentBridge) RequireAvailable() error { return b.writer.RequireAvailable() }

func (b medlogIntentBridge) PrepareTransition(ctx context.Context, op entity.InferenceModelDeploymentOperation, attr DeploymentAuditAttribution) error {
	return b.writer.PrepareTransition(ctx, op, medlog.DeploymentAttributionInput{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
}

func (b medlogIntentBridge) AbortTransition(ctx context.Context, op entity.InferenceModelDeploymentOperation) error {
	return b.writer.AbortTransition(ctx, op)
}

func (b medlogIntentBridge) MarkUncertain(ctx context.Context, op entity.InferenceModelDeploymentOperation) error {
	return b.writer.MarkUncertain(ctx, op)
}

func (b medlogIntentBridge) ReconcileInterruptedWrites(ctx context.Context) error {
	return b.writer.RecoveryPass(ctx)
}

func (b medlogIntentBridge) BlocksUnsafeContinuation(ctx context.Context, op entity.InferenceModelDeploymentOperation) (bool, error) {
	return b.writer.BlocksUnsafeContinuation(ctx, op)
}

func (b medlogIntentBridge) RecordTransition(ctx context.Context, op entity.InferenceModelDeploymentOperation, attr DeploymentAuditAttribution) error {
	return b.writer.RecordTransition(ctx, op, medlog.DeploymentAttributionInput{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
}

func (b medlogIntentBridge) RecordDenied(ctx context.Context, tenantID, registrationID, reasonCode string, attr DeploymentAuditAttribution) error {
	return b.writer.RecordDenied(ctx, tenantID, registrationID, reasonCode, medlog.DeploymentAttributionInput{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
}

func (b medlogIntentBridge) RecordUnknownHostChange(ctx context.Context, tenantID, registrationID, reasonCode string, observed entity.InferenceModelDeployment) error {
	return b.writer.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, observed)
}

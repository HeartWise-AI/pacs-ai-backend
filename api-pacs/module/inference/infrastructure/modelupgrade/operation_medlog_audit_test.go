package modelupgrade

import (
	"context"
	"errors"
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
		if err := manager2.ReconcileAuditIntents(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(store2.OutboxDocuments()) != 1 {
			t.Fatalf("docs=%d", len(store2.OutboxDocuments()))
		}
	})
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
	return b.writer.ReconcileInterruptedWrites(ctx)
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

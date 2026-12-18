package modelupgrade

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
)

// gatedRecordingAudit mirrors production FencedRecorder: AssertWriterAllowed
// runs before any Firestore create / Docker launch via RequireAvailable.
type gatedRecordingAudit struct {
	gate      *medlog.CutoverService
	selection string
	inner     *recordingAudit
	requires  atomic.Int64
}

func (a *gatedRecordingAudit) RequireAvailable() error {
	a.requires.Add(1)
	if a.gate != nil {
		if err := a.gate.AssertWriterAllowed(context.Background(), a.selection); err != nil {
			return err
		}
	}
	return a.inner.RequireAvailable()
}

func (a *gatedRecordingAudit) RecordTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAuditAttribution,
) error {
	if a.gate != nil {
		if err := a.gate.AssertWriterAllowed(ctx, a.selection); err != nil {
			return err
		}
	}
	return a.inner.RecordTransition(ctx, operation, attr)
}

func (a *gatedRecordingAudit) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAuditAttribution,
) error {
	if a.gate != nil {
		if err := a.gate.AssertWriterAllowed(ctx, a.selection); err != nil {
			return err
		}
	}
	return a.inner.RecordDenied(ctx, tenantID, registrationID, reasonCode, attr)
}

func (a *gatedRecordingAudit) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed entity.InferenceModelDeployment,
) error {
	if a.gate != nil {
		if err := a.gate.AssertWriterAllowed(ctx, a.selection); err != nil {
			return err
		}
	}
	return a.inner.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, observed)
}

func newGatedOperationManager(
	t *testing.T,
	gate *medlog.CutoverService,
	selection string,
) (*OperationManager, *operationTestRepository, *gatedRecordingAudit) {
	t.Helper()
	repository := newOperationTestRepository()
	inner := &recordingAudit{available: true}
	audit := &gatedRecordingAudit{
		gate: gate, selection: selection, inner: inner,
	}
	var dockerCalls atomic.Int64
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			dockerCalls.Add(1)
			t.Fatal("Docker executor must not run when cutover fences Start")
			return UpgradeResult{}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-fenced" }
	manager.launch = func(func()) { t.Fatal("launch must not run when cutover fences Start") }
	t.Cleanup(func() {
		if dockerCalls.Load() != 0 {
			t.Fatalf("dockerCalls=%d", dockerCalls.Load())
		}
	})
	return manager, repository, audit
}

func activateGate(t *testing.T, store *medlog.MemoryCutoverStore, site, token string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
}

func TestOperationManagerStartRefusedWhenGateQuiescingActiveRollback(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	preflight := &deploymentaudit.MemoryPreflight{SchemaPresent: true}
	now := time.Now().UTC()
	token := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	for _, state := range []string{medlog.CutoverQuiescing, medlog.CutoverActive, medlog.CutoverRollbackReview} {
		t.Run(state, func(t *testing.T) {
			*store = *medlog.NewMemoryCutoverStore()
			svc := &medlog.CutoverService{
				Store: store, A5: preflight, SiteID: "site-a",
				Now: func() time.Time { return now }, QuiesceTTL: time.Minute,
			}
			switch state {
			case medlog.CutoverQuiescing:
				if _, err := store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute); err != nil {
					t.Fatal(err)
				}
			case medlog.CutoverActive:
				activateGate(t, store, "site-a", token)
			case medlog.CutoverRollbackReview:
				activateGate(t, store, "site-a", token)
				if _, err := store.EnterRollbackReview(context.Background(), "site-a", medlog.ReasonHistorySplit, now); err != nil {
					t.Fatal(err)
				}
			}
			manager, repo, audit := newGatedOperationManager(t, svc, medlog.WriterA5)
			_, err := manager.Start(context.Background(), operationTestRequest())
			if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
				t.Fatalf("state=%s err=%v", state, err)
			}
			if len(repo.items) != 0 {
				t.Fatalf("Firestore creates=%d", len(repo.items))
			}
			if audit.inner.transitions != 0 {
				t.Fatalf("A5 writes=%d", audit.inner.transitions)
			}
		})
	}
}

func TestOperationManagerStartRefusedForStaleOtherSiteA5Replica(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	activateGate(t, store, "site-a", "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee")
	svc := &medlog.CutoverService{
		Store: store,
		A5:    &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-b",
		Now:    func() time.Time { return time.Now().UTC() },
	}
	manager, repo, audit := newGatedOperationManager(t, svc, medlog.WriterA5)
	_, err := manager.Start(context.Background(), operationTestRequest())
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("err=%v", err)
	}
	if len(repo.items) != 0 {
		t.Fatalf("Firestore creates=%d", len(repo.items))
	}
	if audit.inner.transitions != 0 {
		t.Fatalf("A5 writes=%d", audit.inner.transitions)
	}
}

func TestOperationManagerStartRefusedWhenGateSchemaErrors(t *testing.T) {
	store := medlog.NewMemoryCutoverStore()
	store.SchemaErr = errors.New("connection refused")
	svc := &medlog.CutoverService{
		Store: store,
		A5:    &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-a",
	}
	manager, repo, audit := newGatedOperationManager(t, svc, medlog.WriterA5)
	_, err := manager.Start(context.Background(), operationTestRequest())
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("err=%v", err)
	}
	if len(repo.items) != 0 {
		t.Fatalf("Firestore creates=%d", len(repo.items))
	}
	if audit.inner.transitions != 0 {
		t.Fatalf("A5 writes=%d", audit.inner.transitions)
	}
}

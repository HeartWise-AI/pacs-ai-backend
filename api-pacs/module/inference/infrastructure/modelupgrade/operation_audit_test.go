package modelupgrade

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/errdefs"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
)

type recordingAudit struct {
	mu              sync.Mutex
	available       bool
	failNext        bool
	failTransitions int
	events          []entity.InferenceModelDeploymentOperation
	attrs           []DeploymentAuditAttribution
	denied          []string
	unknownHost     []string
	deniedAttrs     []DeploymentAuditAttribution
	transitions     int
}

func (audit *recordingAudit) RequireAvailable() error {
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if !audit.available {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

func (audit *recordingAudit) RecordTransition(
	_ context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAuditAttribution,
) error {
	audit.mu.Lock()
	defer audit.mu.Unlock()
	audit.transitions++
	if audit.failNext {
		audit.failNext = false
		audit.available = false
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if audit.failTransitions > 0 && operation.Terminal() {
		audit.failTransitions--
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !audit.available {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	audit.events = append(audit.events, operation)
	audit.attrs = append(audit.attrs, attr)
	return nil
}

func (audit *recordingAudit) RecordDenied(
	_ context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAuditAttribution,
) error {
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if !audit.available {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	audit.denied = append(audit.denied, tenantID+"/"+registrationID+"/"+reasonCode)
	audit.deniedAttrs = append(audit.deniedAttrs, attr)
	return nil
}

func (audit *recordingAudit) RecordUnknownHostChange(
	_ context.Context,
	tenantID, registrationID, reasonCode string,
	_ entity.InferenceModelDeployment,
) error {
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if !audit.available {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	audit.unknownHost = append(audit.unknownHost, tenantID+"/"+registrationID+"/"+reasonCode)
	return nil
}

func TestOperationManagerRefusesWhenAuditNotConfigured(t *testing.T) {
	repository := newOperationTestRepository()
	manager, err := NewOperationManager(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("executor must not run without audit")
			return UpgradeResult{}, nil
		}),
		nil,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-unaudited" }
	manager.launch = func(func()) { t.Fatal("launch must not run without audit") }

	_, err = manager.Start(context.Background(), operationTestRequest())
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("expected audit unavailable, got %v", err)
	}
	if len(repository.items) != 0 {
		t.Fatalf("unaudited mutation was persisted: %#v", repository.items)
	}
}

func TestOperationManagerRecordsAuditFromPrincipal(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
			}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-1" }
	var queued func()
	manager.launch = func(run func()) { queued = run }

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "trusted-user", TenantID: "tenant-1",
	})
	operation, err := manager.Start(ctx, operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if queued == nil {
		t.Fatal("expected queued run")
	}
	if operation.RequestingHuman != "trusted-user" || operation.AttributionOrigin != deploymentaudit.OriginAuthenticated {
		t.Fatalf("attribution not persisted on operation: %+v", operation)
	}
	audit.mu.Lock()
	if len(audit.events) != 1 || audit.attrs[0].RequestingHuman != "trusted-user" {
		audit.mu.Unlock()
		t.Fatalf("events=%v attrs=%v", audit.events, audit.attrs)
	}
	stored := repository.snapshot(operation.ID)
	if stored.RequestingHuman != "trusted-user" {
		audit.mu.Unlock()
		t.Fatalf("repository attribution = %+v", stored)
	}
	audit.mu.Unlock()

	audit.mu.Lock()
	audit.available = false
	audit.mu.Unlock()
	if _, err := manager.Start(ctx, operationTestRequest()); err == nil {
		t.Fatal("expected audit unavailable to block start")
	}
}

func TestOperationManagerIgnoresFabricatedActorUserIDWhenPrincipalPresent(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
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
	manager.newID = func() string { return "operation-fabricated" }
	manager.launch = func(func()) {}

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindDelegated, Subject: "agent-1", ServiceID: "svc-1",
		OnBehalfOf: "trusted-human", TenantID: "tenant-1",
	})
	request := operationTestRequest()
	request.ActorUserID = "fabricated-attacker"
	operation, err := manager.Start(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if operation.RequestingHuman != "trusted-human" ||
		operation.DelegatedHuman != "trusted-human" ||
		operation.AgentID != "svc-1" ||
		operation.EffectivePrincipal != "trusted-human" ||
		operation.ApproverID != "" ||
		operation.AttributionOrigin != deploymentaudit.OriginAgent {
		t.Fatalf("fabricated actor leaked into attribution: %+v", operation)
	}
}

func TestOperationManagerAuditFailureAfterCreateReleasesLock(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true, failNext: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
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
	manager.newID = func() string { return "operation-fail-audit" }
	manager.launch = func(func()) {}

	if _, err := manager.Start(context.Background(), operationTestRequest()); err == nil {
		t.Fatal("expected audit failure")
	}
	active, err := manager.HasActiveDeployment(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if active {
		t.Fatal("lock should be released after audit failure")
	}
}

func TestOperationManagerRecordsDeniedOnAuthorizeActorFailure(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			t.Fatal("executor must not run after deny")
			return UpgradeResult{}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			AuthorizeActor: func(context.Context, entity.InferenceModelDeploymentOperation) error {
				return errors.New(apiError.ForbiddenAccess)
			},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-denied" }
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }

	ctx := identity.WithPrincipal(context.Background(), identity.Principal{
		Kind: identity.KindUser, Subject: "user-1", TenantID: "tenant-1",
	})
	if _, err := manager.Start(ctx, operationTestRequest()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for denied run")
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if len(audit.denied) != 1 || !strings.Contains(audit.denied[0], apiError.ForbiddenAccess) {
		t.Fatalf("denied=%v", audit.denied)
	}
}

func TestOperationManagerPullImageNotFoundDoesNotRecordUnknownHost(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, &UpgradeError{Stage: UpgradeStagePull, Err: errdefs.ErrNotFound}
		}),
		nil,
		audit,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-pull-404" }
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }

	if _, err := manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pull-not-found run")
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if len(audit.unknownHost) != 0 {
		t.Fatalf("pull-image not-found must not record host.unknown_change: %v", audit.unknownHost)
	}
}

func TestOperationManagerRecordsUnknownHostOnActiveContainerMissing(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, &UpgradeError{
				Stage: UpgradeStageResolveActive,
				Err:   errors.Join(ErrActiveContainerMissing, errdefs.ErrNotFound),
			}
		}),
		nil,
		audit,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-missing-active" }
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }

	if _, err := manager.Start(context.Background(), operationTestRequest()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for missing-active run")
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	if len(audit.unknownHost) != 1 {
		t.Fatalf("unknownHost=%v", audit.unknownHost)
	}
}

func TestOperationManagerTerminalAuditRetriesWithoutReUpdate(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true, failTransitions: 1}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
			}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{0},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-terminal-retry" }
	manager.sleep = func(time.Duration) {}
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }

	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for terminal audit retry")
	}

	final := repository.snapshot(operation.ID)
	if final.Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatalf("status=%s", final.Status)
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	completed := 0
	for _, event := range audit.events {
		if event.Status == entity.InferenceModelDeploymentOperationCompleted && event.Sequence == final.Sequence {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("expected exactly one terminal audit row, got %d events=%#v transitions=%d", completed, audit.events, audit.transitions)
	}
	if got := repository.updateCountFor(operation.ID); got != 1 {
		t.Fatalf("terminal update count = %d, want 1", got)
	}
}

func TestOperationManagerPersistTerminalRetriesWithFreshContexts(t *testing.T) {
	repository := newOperationTestRepository()
	repository.failUpdates = 2
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
			}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{
			OperationTimeout:    time.Minute,
			PersistenceTimeout:  40 * time.Millisecond,
			TerminalRetryDelays: []time.Duration{50 * time.Millisecond, 50 * time.Millisecond, 50 * time.Millisecond},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-fresh-ctx" }
	// Real sleeps: a shared PersistenceTimeout would expire across retries.
	manager.sleep = time.Sleep
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }

	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fresh-context terminal retries")
	}

	final := repository.snapshot(operation.ID)
	if final.Status != entity.InferenceModelDeploymentOperationCompleted {
		t.Fatalf("status=%s", final.Status)
	}
	if got := repository.updateCountFor(operation.ID); got != 1 {
		t.Fatalf("successful terminal update count = %d, want 1 (failed attempts are not counted)", got)
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	completed := 0
	for _, event := range audit.events {
		if event.Status == entity.InferenceModelDeploymentOperationCompleted {
			completed++
		}
	}
	if completed != 1 {
		t.Fatalf("expected terminal audit after update retries, got %d events=%#v", completed, audit.events)
	}
}

func TestOperationManagerReconcileInterruptedAuditReplays(t *testing.T) {
	repository := newOperationTestRepository()
	audit := &recordingAudit{available: true}
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{}, nil
		}),
		nil,
		audit,
		OperationManagerConfig{
			OperationTimeout: time.Minute, PersistenceTimeout: time.Second,
			TerminalRetryDelays: []time.Duration{0},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-reconcile-replay" }
	manager.sleep = func(time.Duration) {}
	manager.launch = func(func()) {}

	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	audit.mu.Lock()
	audit.failTransitions = 1
	audit.mu.Unlock()

	if err := manager.ReconcileInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	final := repository.snapshot(operation.ID)
	if final.Status != entity.InferenceModelDeploymentOperationInterrupted {
		t.Fatalf("status=%s", final.Status)
	}
	audit.mu.Lock()
	defer audit.mu.Unlock()
	cancelled := 0
	for _, event := range audit.events {
		if event.Status == entity.InferenceModelDeploymentOperationInterrupted {
			cancelled++
		}
	}
	if cancelled != 1 {
		t.Fatalf("expected one cancelled audit after replay, got %d events=%#v", cancelled, audit.events)
	}
}

func TestOperationManagerRecordsCancelledOnInterrupt(t *testing.T) {
	store := deploymentaudit.NewMemoryStore()
	recorder := &deploymentaudit.Recorder{Store: store, SiteID: "site-a"}
	bridge := operationAuditBridgeForTest{recorder: recorder}
	repository := newOperationTestRepository()
	manager, err := NewOperationManagerWithAudit(
		repository,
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
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-cancel" }
	manager.launch = func(func()) {}

	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.ReconcileInterrupted(context.Background()); err != nil {
		t.Fatal(err)
	}
	events, err := store.GetByOperation(context.Background(), operation.TenantID, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	foundCancelled := false
	for _, event := range events {
		if event.Kind == deploymentaudit.KindCancelled {
			foundCancelled = true
		}
	}
	if !foundCancelled {
		t.Fatalf("expected cancelled event, got %#v", events)
	}
}

func TestOperationManagerRecordsCleanupWarningKind(t *testing.T) {
	store := deploymentaudit.NewMemoryStore()
	recorder := &deploymentaudit.Recorder{Store: store, SiteID: "site-a"}
	bridge := operationAuditBridgeForTest{recorder: recorder}
	repository := newOperationTestRepository()
	manager, err := NewOperationManagerWithAudit(
		repository,
		operationTestExecutor(func(context.Context, UpgradeRequest) (UpgradeResult, error) {
			return UpgradeResult{
				Active: entity.InferenceModelDeployment{
					ContainerID: "new", ImageReference: "heartwisehub/model:2.0.0",
					ImageDigest: "sha256:" + strings.Repeat("b", 64),
				},
				CleanupWarning: "stop_failed",
			}, nil
		}),
		nil,
		bridge,
		OperationManagerConfig{OperationTimeout: time.Minute, PersistenceTimeout: time.Second},
	)
	if err != nil {
		t.Fatal(err)
	}
	manager.now = func() time.Time { return time.UnixMilli(1000) }
	manager.newID = func() string { return "operation-cleanup" }
	done := make(chan struct{})
	manager.launch = func(run func()) { go func() { defer close(done); run() }() }

	operation, err := manager.Start(context.Background(), operationTestRequest())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for cleanup run")
	}
	events, err := store.GetByOperation(context.Background(), operation.TenantID, operation.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range events {
		if event.Kind == deploymentaudit.KindCleanupWarning && event.CleanupWarning {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected cleanup warning event, got %#v", events)
	}
}

type operationAuditBridgeForTest struct {
	recorder *deploymentaudit.Recorder
}

func (bridge operationAuditBridgeForTest) RequireAvailable() error {
	return bridge.recorder.RequireAvailable()
}

func (bridge operationAuditBridgeForTest) RecordTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAuditAttribution,
) error {
	return bridge.recorder.RecordTransition(ctx, operation, deploymentaudit.Attribution{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
}

func (bridge operationAuditBridgeForTest) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAuditAttribution,
) error {
	return bridge.recorder.RecordDenied(ctx, tenantID, registrationID, reasonCode, deploymentaudit.Attribution{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
}

func (bridge operationAuditBridgeForTest) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed entity.InferenceModelDeployment,
) error {
	return bridge.recorder.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, deploymentaudit.ArtifactIdentity{
		ContainerID: observed.ContainerID, ImageReference: observed.ImageReference,
		ImageDigest: observed.ImageDigest, CatalogVersionID: observed.CatalogVersionID,
	})
}

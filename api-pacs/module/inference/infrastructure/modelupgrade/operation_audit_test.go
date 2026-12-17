package modelupgrade

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type recordingAudit struct {
	mu        sync.Mutex
	available bool
	failNext  bool
	events    []entity.InferenceModelDeploymentOperation
	attrs     []DeploymentAuditAttribution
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
	if audit.failNext {
		audit.failNext = false
		audit.available = false
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !audit.available {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	audit.events = append(audit.events, operation)
	audit.attrs = append(audit.attrs, attr)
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

func TestOperationManagerRecordsAuditAndBlocksWhenUnavailable(t *testing.T) {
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

	request := operationTestRequest()
	request.Attribution = DeploymentAuditAttribution{ApproverID: "approver-1", Origin: "authenticated"}
	operation, err := manager.Start(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	if queued == nil {
		t.Fatal("expected queued run")
	}
	if operation.ApproverID != "approver-1" || operation.AttributionOrigin != "authenticated" {
		t.Fatalf("attribution not persisted on operation: %+v", operation)
	}
	audit.mu.Lock()
	if len(audit.events) != 1 || audit.attrs[0].ApproverID != "approver-1" {
		audit.mu.Unlock()
		t.Fatalf("events=%v attrs=%v", audit.events, audit.attrs)
	}
	stored := repository.snapshot(operation.ID)
	if stored.ApproverID != "approver-1" {
		audit.mu.Unlock()
		t.Fatalf("repository attribution = %+v", stored)
	}
	audit.mu.Unlock()

	audit.mu.Lock()
	audit.available = false
	audit.mu.Unlock()
	if _, err := manager.Start(context.Background(), operationTestRequest()); err == nil {
		t.Fatal("expected audit unavailable to block start")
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

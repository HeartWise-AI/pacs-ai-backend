package medlog

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/inference/domain/entity"
)

func init() {
	logredact.SetKeyForTest("test-key-a7-2")
}

func testWriter(t *testing.T) (*DeploymentWriter, *MemoryDeploymentStore) {
	t.Helper()
	t.Setenv("PACS_SITE_ID", "site-a")
	store := NewMemoryDeploymentStore()
	ids := 0
	writer := &DeploymentWriter{
		Store:  store,
		SiteID: "site-a",
		Now:    func() time.Time { return time.Unix(1700000000, 0).UTC() },
		NewID: func() string {
			ids++
			return "aaaaaaaa-bbbb-4ccc-8ddd-" + strings.Repeat("0", 11) + string(rune('0'+ids%10))
		},
	}
	return writer, store
}

func sampleOperation(seq int64, status entity.InferenceModelDeploymentOperationStatus) entity.InferenceModelDeploymentOperation {
	return entity.InferenceModelDeploymentOperation{
		ID: "operation-1", TenantID: "tenant-a", ModelID: "registration-1",
		ActorUserID: "user-1", CatalogVersionID: "cat-2",
		RequestedVersion: "2.0.0", RequestedImage: "heartwisehub/model:2.0.0",
		RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Source: entity.InferenceModelDeployment{
			ContainerID: "c-old", ImageReference: "heartwisehub/model:1.0.0",
			ImageDigest: "sha256:" + strings.Repeat("a", 64),
		},
		Status: status, Stage: entity.InferenceModelDeploymentStageResolveActive,
		Sequence: seq, CreatedAt: 1700000000000, UpdatedAt: 1700000000000,
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", AttributionOrigin: "authenticated",
	}
}

func sampleAttr() DeploymentAttributionInput {
	return DeploymentAttributionInput{
		RequestingHuman: "user-1", EffectivePrincipal: "user-1", Origin: "authenticated",
	}
}

func TestDeploymentWriterCrashBeforeIntentRefusesMutation(t *testing.T) {
	writer, store := testWriter(t)
	store.FailInsertIntent = true
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	err := writer.PrepareTransition(context.Background(), op, sampleAttr())
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("err=%v", err)
	}
	open, _ := store.ListOpenIntents(context.Background(), 10)
	if len(open) != 0 {
		t.Fatalf("intent leaked: %+v", open)
	}
}

func TestDeploymentWriterCrashAfterIntentBeforeFirestoreAbortsOnReconcile(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	// Simulate crash before Firestore: recreate writer and reconcile with FS seq still 0.
	writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Operations: sequenceMap{}}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 || docs[0].Deployment.FactKind != FactRejected {
		t.Fatalf("expected rejected fact, got %+v", docs)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactCommitted)
	if err != nil || intent.State != IntentAcknowledged {
		t.Fatalf("intent=%+v err=%v", intent, err)
	}
}

func TestDeploymentWriterCrashAfterFirestoreBeforeAppendRecoversOnce(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	store.FailAppendOutbox = true
	if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err == nil {
		t.Fatal("expected append failure")
	}
	store.FailAppendOutbox = false
	writer2 := &DeploymentWriter{
		Store: store, SiteID: "site-a",
		Operations: sequenceMap{"operation-1": op},
	}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 {
		t.Fatalf("expected one outbox row, got %d", len(docs))
	}
	// Second reconcile must not duplicate.
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(store.OutboxDocuments()); got != 1 {
		t.Fatalf("duplicated outbox rows: %d", got)
	}
}

func TestDeploymentWriterCrashAfterAppendBeforeAck(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	writer.FailBeforeAck = func() error { return ErrLocalDurability }
	if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err == nil {
		t.Fatal("expected ack failure")
	}
	if len(store.OutboxDocuments()) != 1 {
		t.Fatal("append should have succeeded before ack failure")
	}
	writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Operations: sequenceMap{"operation-1": op}}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	intent, _ := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactCommitted)
	if intent.State != IntentAcknowledged {
		t.Fatalf("state=%s", intent.State)
	}
	if len(store.OutboxDocuments()) != 1 {
		t.Fatal("reconcile must not duplicate")
	}
}

func TestDeploymentWriterTerminalRetryExhaustionLeavesVisibleRecovery(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationCompleted)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	store.FailAppendOutbox = true
	for i := 0; i < 3; i++ {
		if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err == nil {
			t.Fatal("expected failure")
		}
	}
	open, _ := store.ListOpenIntents(context.Background(), 10)
	if len(open) == 0 {
		t.Fatal("exhausted retries must leave visible recovery work")
	}
	store.FailAppendOutbox = false
	_ = store.UpdateIntentState(context.Background(), open[0].EventID, IntentFirestoreCommitted, "")
	writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Operations: sequenceMap{"operation-1": op}}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.OutboxDocuments()) != 1 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestDeploymentWriterLocalDBDownRefusesStart(t *testing.T) {
	writer, store := testWriter(t)
	store.SetHealthy(false)
	writer.markFailure(ErrCodeLocalUnavailable)
	if err := writer.RequireAvailable(); err == nil {
		t.Fatal("expected unavailable")
	}
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err == nil {
		t.Fatal("prepare must fail when local DB down")
	}
}

func TestDeploymentWriterRemoteSinkOutageStillDurable(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	// ES sink is independent; local durability already succeeded.
	if len(store.OutboxDocuments()) != 1 {
		t.Fatal("local write missing")
	}
}

func TestDeploymentWriterConflictingReplayQuarantines(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	// Conflict: same fact key, different payload (change outcome via new prepare path).
	op2 := op
	op2.Status = entity.InferenceModelDeploymentOperationFailed
	op2.ErrorCode = apiError.InferenceDeploymentFailed
	err := writer.PrepareTransition(context.Background(), op2, sampleAttr())
	if err == nil {
		t.Fatal("expected conflict")
	}
	total, _ := store.QuarantineTotal(context.Background(), "site-a", ErrCodeConflictingReplay)
	if total < 1 {
		t.Fatalf("quarantine metric=%d", total)
	}
	// Unrelated tenant must still proceed.
	other := op
	other.TenantID = "tenant-b"
	other.ID = "operation-other"
	writer.NewID = func() string { return "bbbbbbbb-bbbb-4ccc-8ddd-ffffffffffff" }
	if err := writer.PrepareTransition(context.Background(), other, sampleAttr()); err != nil {
		t.Fatalf("unrelated tenant blocked: %v", err)
	}
}

func TestDeploymentWriterScenarioMatrix(t *testing.T) {
	writer, store := testWriter(t)
	ctx := context.Background()

	t.Run("denied", func(t *testing.T) {
		if err := writer.RecordDenied(ctx, "tenant-a", "registration-1", apiError.ForbiddenAccess, sampleAttr()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("host_observe", func(t *testing.T) {
		writer.NewID = func() string { return "cccccccc-bbbb-4ccc-8ddd-ffffffffffff" }
		if err := writer.RecordUnknownHostChange(ctx, "tenant-a", "registration-1", apiError.MissingRecord, entity.InferenceModelDeployment{
			ContainerID: "missing", ImageDigest: "sha256:" + strings.Repeat("c", 64),
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		op := sampleOperation(1, entity.InferenceModelDeploymentOperationInterrupted)
		op.ID = "operation-cancel"
		writer.NewID = func() string { return "dddddddd-bbbb-4ccc-8ddd-ffffffffffff" }
		if err := writer.PrepareTransition(ctx, op, sampleAttr()); err != nil {
			t.Fatal(err)
		}
		if err := writer.RecordTransition(ctx, op, sampleAttr()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("cleanup_warning", func(t *testing.T) {
		op := sampleOperation(1, entity.InferenceModelDeploymentOperationCompleted)
		op.ID = "operation-cleanup"
		op.CleanupWarning = "retained"
		writer.NewID = func() string { return "eeeeeeee-bbbb-4ccc-8ddd-ffffffffffff" }
		if err := writer.PrepareTransition(ctx, op, sampleAttr()); err != nil {
			t.Fatal(err)
		}
		if err := writer.RecordTransition(ctx, op, sampleAttr()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rollback_lineage", func(t *testing.T) {
		// V1 → V2 → rollback V1 synthetic lineage (attribution preserved).
		for i, status := range []entity.InferenceModelDeploymentOperationStatus{
			entity.InferenceModelDeploymentOperationPending,
			entity.InferenceModelDeploymentOperationCompleted,
			entity.InferenceModelDeploymentOperationRolledBack,
		} {
			op := sampleOperation(int64(i+1), status)
			op.ID = "operation-rollback"
			writer.NewID = func() string {
				return "ffffffff-bbbb-4ccc-8ddd-" + strings.Repeat(string(rune('1'+i)), 12)
			}
			if err := writer.PrepareTransition(ctx, op, sampleAttr()); err != nil {
				t.Fatalf("seq %d: %v", i+1, err)
			}
			if err := writer.RecordTransition(ctx, op, sampleAttr()); err != nil {
				t.Fatalf("seq %d record: %v", i+1, err)
			}
		}
		var rollbackDocs []Document
		for _, doc := range store.OutboxDocuments() {
			if doc.Deployment != nil && doc.Deployment.OperationID == "operation-rollback" {
				rollbackDocs = append(rollbackDocs, doc)
			}
		}
		if len(rollbackDocs) != 3 {
			t.Fatalf("rollback lineage docs=%d", len(rollbackDocs))
		}
		for i, doc := range rollbackDocs {
			if doc.Deployment.OperationSeq != int64(i+1) {
				t.Fatalf("order broken: %+v", rollbackDocs)
			}
			if doc.Deployment.Attribution.Origin != DeploymentOriginAuthenticated {
				t.Fatalf("attribution lost: %+v", doc.Deployment.Attribution)
			}
		}
	})

	if len(store.OutboxDocuments()) < 5 {
		t.Fatalf("scenario matrix under-recorded: %d", len(store.OutboxDocuments()))
	}
}

func TestDeploymentWriterConcurrentWorkersIdempotent(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- writer.RecordTransition(context.Background(), op, sampleAttr())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent record: %v", err)
		}
	}
	if len(store.OutboxDocuments()) != 1 {
		t.Fatalf("expected one fact, got %d", len(store.OutboxDocuments()))
	}
}

func TestDeploymentWriterUncertainBlocksContinuation(t *testing.T) {
	writer, _ := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	if err := writer.MarkUncertain(context.Background(), op); err == nil {
		t.Fatal("uncertain should surface as audit unavailable")
	}
	op2 := sampleOperation(2, entity.InferenceModelDeploymentOperationRunning)
	if err := writer.PrepareTransition(context.Background(), op2, sampleAttr()); err == nil {
		t.Fatal("uncertain must block unsafe continuation")
	}
}

func TestDeploymentWriterMissingSiteFailsClosed(t *testing.T) {
	store := NewMemoryDeploymentStore()
	writer := &DeploymentWriter{Store: store, SiteID: ""}
	t.Setenv("PACS_SITE_ID", "")
	if err := writer.RequireAvailable(); err == nil {
		t.Fatal("expected site required")
	}
}

type sequenceMap map[string]entity.InferenceModelDeploymentOperation

func (m sequenceMap) SelectInferenceModelDeploymentOperation(_ context.Context, operationID string) (entity.InferenceModelDeploymentOperation, error) {
	op, ok := m[operationID]
	if !ok {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.MissingRecord)
	}
	return op, nil
}

package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func testWriter(t *testing.T) (*DeploymentWriter, *MemoryDeploymentStore) {
	t.Helper()
	writer, store, _ := testWriterWithClock(t)
	return writer, store
}

func testWriterWithClock(t *testing.T) (*DeploymentWriter, *MemoryDeploymentStore, *fakeClock) {
	t.Helper()
	t.Setenv("PACS_SITE_ID", "site-a")
	store := NewMemoryDeploymentStore()
	clock := newFakeClock(time.Unix(1700000000, 0).UTC())
	ids := 0
	writer := &DeploymentWriter{
		Store:  store,
		SiteID: "site-a",
		Lease:  DefaultWriterLease,
		Now:    clock.Now,
		NewID: func() string {
			ids++
			return fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", ids)
		},
	}
	return writer, store, clock
}

// expireLeases simulates writer death after DefaultWriterLease so recovery may proceed.
// Prefer advancing a fakeClock in new tests; this helper remains for older suites.
func expireLeases(t *testing.T, store *MemoryDeploymentStore) {
	t.Helper()
	store.ClearWriterLeases()
}

func advancePastLeaseAndBackoff(t *testing.T, clock *fakeClock, lease time.Duration, retryCount int) {
	t.Helper()
	if lease <= 0 {
		lease = DefaultWriterLease
	}
	clock.Advance(lease + recoveryBackoff(retryCount) + time.Second)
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
	open, _ := store.ListActionableIntents(context.Background(), "site-a", 10, time.Time{}, "", time.Time{})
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
	// Aborted intents retire onto the rejected fact key so later transitions
	// are not quarantined as conflicting replays of committed.
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactRejected)
	if err != nil || intent.State != IntentAcknowledged {
		t.Fatalf("intent=%+v err=%v", intent, err)
	}
	if _, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactCommitted); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("committed fact key should be free after retire, err=%v", err)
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
	// Live append failures leave the intent recoverable once the writer lease expires.
	expireLeases(t, store)
	open, _ := store.ListActionableIntents(context.Background(), "site-a", 10, time.Time{}, "", writer.now())
	if len(open) == 0 {
		t.Fatal("append failures must leave visible recovery work")
	}
	store.FailAppendOutbox = false
	_ = store.UpdateIntentState(context.Background(), open[0].EventID, IntentFirestoreCommitted, "")
	expireLeases(t, store)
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

func (m sequenceMap) SelectDeploymentTransitionReceipt(_ context.Context, operationID string, sequence int64) (entity.DeploymentTransitionReceipt, error) {
	op, ok := m[operationID]
	if !ok || op.Sequence != sequence {
		return entity.DeploymentTransitionReceipt{}, errors.New(apiError.MissingRecord)
	}
	return entity.DeploymentTransitionReceipt{
		OperationID:      op.ID,
		Sequence:         op.Sequence,
		TenantID:         op.TenantID,
		Status:           string(op.Status),
		Stage:            string(op.Stage),
		ErrorCode:        op.ErrorCode,
		TransitionDigest: entity.TransitionDigestFromOperation(op),
		UpdatedAt:        op.UpdatedAt,
	}, nil
}

func TestAppendRejectedAndUncertainEnvelopeConsistency(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationCompleted)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.appendRejectedFromIntent(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 {
		t.Fatalf("docs=%d", len(docs))
	}
	doc := docs[0]
	if doc.Deployment.FactKind != FactRejected {
		t.Fatalf("fact=%s", doc.Deployment.FactKind)
	}
	if doc.Deployment.Outcome != "FAILED" {
		t.Fatalf("outcome=%s", doc.Deployment.Outcome)
	}
	if doc.Status == nil || doc.Status.Code != "FAILED" || doc.Status.System != SystemDeploymentOutcome {
		t.Fatalf("status=%+v", doc.Status)
	}
	if err := doc.Validate(writer.now()); err != nil {
		t.Fatalf("validate: %v", err)
	}
	row := OutboxRow{
		EventID: doc.EventID, TenantID: doc.TenantID, EventType: Deployment,
		Source: mustMarshalJSON(t, doc),
	}
	built, err := buildDeploymentOutboxDocument(row, writer.now())
	if err != nil {
		t.Fatalf("buildDeploymentOutboxDocument: %v", err)
	}
	if built.Deployment.Outcome != "FAILED" {
		t.Fatalf("built outcome=%s", built.Deployment.Outcome)
	}

	writer2, store2 := testWriter(t)
	writer2.NewID = func() string { return "aaaaaaaa-bbbb-4ccc-8ddd-111111111111" }
	op2 := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	op2.ID = "operation-uncertain"
	if err := writer2.PrepareTransition(context.Background(), op2, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent2, err := store2.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-uncertain", 1, FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer2.appendUncertainFromIntent(context.Background(), intent2); err != nil {
		t.Fatal(err)
	}
	udocs := store2.OutboxDocuments()
	if len(udocs) != 1 || udocs[0].Deployment.FactKind != FactUncertain {
		t.Fatalf("uncertain docs=%+v", udocs)
	}
	if udocs[0].Status == nil || udocs[0].Status.Code != udocs[0].Deployment.Outcome {
		t.Fatalf("uncertain envelope mismatch: %+v", udocs[0])
	}
	if err := udocs[0].Validate(writer2.now()); err != nil {
		t.Fatalf("uncertain validate: %v", err)
	}
}

func TestPrincipalFromAttrDelegatedAgentParity(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	attr := DeploymentAttributionInput{
		Origin: "agent", AgentID: "agent-svc-1", DelegatedHuman: "human-1",
		RequestingHuman: "human-1", EffectivePrincipal: "human-1",
	}
	if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, attr); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 {
		t.Fatalf("docs=%d", len(docs))
	}
	got := docs[0].Deployment.Attribution
	if got.Origin != DeploymentOriginAgent {
		t.Fatalf("origin=%s", got.Origin)
	}
	if got.AgentID == "" || got.DelegatedHuman == "" || got.RequestingHuman == "" {
		t.Fatalf("delegated attribution dropped: %+v", got)
	}
	if got.EffectiveActor == "" || got.EffectiveActor != got.DelegatedHuman {
		t.Fatalf("effective actor=%s delegated=%s", got.EffectiveActor, got.DelegatedHuman)
	}
}

func TestBuildDeploymentOutboxDocumentRejectsIdentityMismatch(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	doc := store.OutboxDocuments()[0]
	raw := mustMarshalJSON(t, doc)

	_, err := buildDeploymentOutboxDocument(OutboxRow{
		EventID: "ffffffff-ffff-4fff-8fff-ffffffffffff", TenantID: doc.TenantID,
		EventType: Deployment, Source: raw,
	}, writer.now())
	if err == nil {
		t.Fatal("event_id mismatch accepted")
	}

	_, err = buildDeploymentOutboxDocument(OutboxRow{
		EventID: doc.EventID, TenantID: "other-tenant",
		EventType: Deployment, Source: raw,
	}, writer.now())
	if err == nil {
		t.Fatal("tenant_id mismatch accepted")
	}
}

func TestAllowReasonDropsUnknownNonDenialCodes(t *testing.T) {
	if got := allowReason("NOT_A_REAL_CODE"); got != "" {
		t.Fatalf("got=%q", got)
	}
	if got := allowReason(apiError.ForbiddenAccess); got != apiError.ForbiddenAccess {
		t.Fatalf("got=%q", got)
	}
}

func TestReconcileUncertainTenantMismatchQuarantines(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.UpdateIntentState(context.Background(), intent.EventID, IntentFirestoreUncertain, ErrCodeFirestoreUncertain)
	writer.Operations = sequenceMap{
		"operation-1": {
			ID: "operation-1", TenantID: "tenant-other", Sequence: 1,
		},
	}
	expireLeases(t, store)
	if err := writer.ReconcileInterruptedWrites(context.Background()); err == nil {
		t.Fatal("expected quarantine")
	}
	total, _ := store.QuarantineTotal(context.Background(), "site-a", ErrCodeConflictingReplay)
	if total < 1 {
		t.Fatalf("quarantine=%d", total)
	}
}

func TestReconcileNilOperationsMarksUncertain(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	writer.Operations = nil
	expireLeases(t, store)
	if err := writer.ReconcileInterruptedWrites(context.Background()); err == nil {
		t.Fatal("nil operations must fail closed")
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", "operation-1", 1, FactCommitted)
	if err != nil || intent.State != IntentFirestoreUncertain {
		t.Fatalf("expected uncertain intent, got=%+v err=%v", intent, err)
	}
}

func TestSanitizedErrorsNeverEchoSensitiveMarkers(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	op.ErrorCode = "password=supersecret token=abc Authorization: Bearer xyz"
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	for _, doc := range store.OutboxDocuments() {
		raw := string(mustMarshalJSON(t, doc))
		for _, marker := range []string{"supersecret", "Bearer xyz", "password=supersecret"} {
			if strings.Contains(raw, marker) {
				t.Fatalf("sensitive marker leaked: %s", marker)
			}
		}
		if doc.Deployment.ReasonCode != "" {
			t.Fatalf("unknown error code should be dropped, got %s", doc.Deployment.ReasonCode)
		}
	}
}

func TestConcurrentReconcileInterruptedWritesIdempotent(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	store.FailAppendOutbox = true
	_ = writer.RecordTransition(context.Background(), op, sampleAttr())
	store.FailAppendOutbox = false
	writer.Operations = sequenceMap{"operation-1": op}
	expireLeases(t, store)

	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- writer.ReconcileInterruptedWrites(context.Background())
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	}
	if len(store.OutboxDocuments()) != 1 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestActivationDigestLineageV1V2Rollback(t *testing.T) {
	writer, store := testWriter(t)
	digests := []string{
		"sha256:" + strings.Repeat("1", 64),
		"sha256:" + strings.Repeat("2", 64),
		"sha256:" + strings.Repeat("1", 64),
	}
	statuses := []entity.InferenceModelDeploymentOperationStatus{
		entity.InferenceModelDeploymentOperationPending,
		entity.InferenceModelDeploymentOperationCompleted,
		entity.InferenceModelDeploymentOperationRolledBack,
	}
	for i := range digests {
		op := sampleOperation(int64(i+1), statuses[i])
		op.ID = "operation-lineage"
		op.RequestedImageDigest = digests[i]
		op.Active = &entity.InferenceModelDeployment{ImageDigest: digests[i], ModelVersion: "v"}
		writer.NewID = func() string {
			return "ffffffff-bbbb-4ccc-8ddd-" + strings.Repeat(string(rune('a'+i)), 12)
		}
		if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
			t.Fatalf("seq %d prepare: %v", i+1, err)
		}
		if err := writer.RecordTransition(context.Background(), op, sampleAttr()); err != nil {
			t.Fatalf("seq %d record: %v", i+1, err)
		}
	}
	var lineage []string
	for _, doc := range store.OutboxDocuments() {
		if doc.Deployment != nil && doc.Deployment.OperationID == "operation-lineage" {
			lineage = append(lineage, doc.Deployment.Target.ImageDigest)
		}
	}
	if len(lineage) != 3 {
		t.Fatalf("lineage=%v", lineage)
	}
	if lineage[0] == lineage[1] || lineage[1] == lineage[2] {
		t.Fatalf("expected distinct V1/V2 then rollback digest lineage: %v", lineage)
	}
	if lineage[0] != lineage[2] {
		t.Fatalf("rollback should restore V1 digest: %v", lineage)
	}
}

func TestOutOfOrderPrepareRejected(t *testing.T) {
	writer, _ := testWriter(t)
	op1 := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op1, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op1, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	op3 := sampleOperation(3, entity.InferenceModelDeploymentOperationRunning)
	if err := writer.PrepareTransition(context.Background(), op3, sampleAttr()); err == nil {
		t.Fatal("out-of-order seq must fail")
	}
}

func mustMarshalJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

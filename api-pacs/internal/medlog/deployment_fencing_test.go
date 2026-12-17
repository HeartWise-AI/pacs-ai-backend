package medlog

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

func TestCanonicalTransitionDigestNegativeMatches(t *testing.T) {
	base := sampleOperation(1, entity.InferenceModelDeploymentOperationRunning)
	baseDigest := entity.TransitionDigestFromOperation(base)

	cases := []struct {
		name string
		mut  func(*entity.InferenceModelDeploymentOperation)
	}{
		{"reason", func(op *entity.InferenceModelDeploymentOperation) { op.ErrorCode = "INFERENCE_DEPLOYMENT_FAILED" }},
		{"operation_id", func(op *entity.InferenceModelDeploymentOperation) { op.ID = "operation-other" }},
		{"registration_id", func(op *entity.InferenceModelDeploymentOperation) { op.ModelID = "registration-other" }},
		{"requested_digest", func(op *entity.InferenceModelDeploymentOperation) {
			op.RequestedImageDigest = "sha256:" + strings.Repeat("c", 64)
		}},
		{"active_digest", func(op *entity.InferenceModelDeploymentOperation) {
			op.Active = &entity.InferenceModelDeployment{ImageDigest: "sha256:" + strings.Repeat("d", 64)}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			op := base
			tc.mut(&op)
			if entity.TransitionDigestFromOperation(op) == baseDigest {
				t.Fatalf("digest collision for %s", tc.name)
			}
			// Status and stage intentionally unchanged.
			if op.Status != base.Status || op.Stage != base.Stage {
				t.Fatal("status/stage must remain identical for negative cases")
			}
		})
	}
}

func TestProveIntentTransitionRejectsContradictoryReceipt(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationRunning)
	intent := seedIntent(t, writer, store, op)
	other := op
	other.ErrorCode = "INFERENCE_DEPLOYMENT_FAILED"
	writer.Operations = provingOps{
		ops: map[string]entity.InferenceModelDeploymentOperation{op.ID: other},
		receipts: map[string]map[int64]entity.DeploymentTransitionReceipt{
			op.ID: {
				1: {
					OperationID: op.ID, Sequence: 1, TenantID: op.TenantID,
					Status: string(op.Status), Stage: string(op.Stage),
					ErrorCode: other.ErrorCode,
					TransitionDigest: entity.TransitionDigestFromOperation(other),
				},
			},
		},
	}
	store.ClearWriterLeases()
	if err := writer.ReconcileInterruptedWrites(context.Background()); err == nil {
		t.Fatal("expected quarantine on contradictory digest")
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentQuarantined {
		t.Fatalf("state=%s", got.State)
	}
}

func TestWriterLeaseBlocksPrematureAbort(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, _ := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", op.ID, 1, FactCommitted)
	if !intentLeaseHeld(intent, writer.now()) {
		t.Fatal("expected active lease after prepare")
	}
	writer.Operations = provingOps{ops: map[string]entity.InferenceModelDeploymentOperation{}}
	if err := writer.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatalf("lease skip must not fail reconcile: %v", err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentPersisted {
		t.Fatalf("must not abort while lease held, state=%s", got.State)
	}
}

func TestStaleCASCannotOverwriteAcknowledgedOrQuarantined(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	store.ClearWriterLeases()
	if _, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, IntentPersisted, IntentAcknowledged, ""); err != nil {
		t.Fatal(err)
	}
	if err := writer.MarkUncertain(context.Background(), op); err == nil {
		t.Fatal("expected refusal on acknowledged intent")
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged {
		t.Fatalf("acknowledged overwritten: %s", got.State)
	}

	opQ := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	opQ.ID = "operation-q"
	intentQ := seedIntent(t, writer, store, opQ)
	store.ClearWriterLeases()
	if _, err := store.UpdateIntentStateCAS(context.Background(), intentQ.EventID, IntentPersisted, IntentQuarantined, ErrCodeConflictingReplay); err != nil {
		t.Fatal(err)
	}
	ok, err := store.UpdateIntentStateCAS(context.Background(), intentQ.EventID, IntentPersisted, IntentFirestoreUncertain, ErrCodeFirestoreUncertain)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("CAS must not move quarantined intent")
	}
}

func TestConcurrentWriterPausedBeforeCommitAndReconciler(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	// Writer still holds lease; reconciler must not abort.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	barrier := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-barrier
		writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Now: writer.Now, NewID: writer.NewID, Operations: provingOps{}}
		errs <- writer2.ReconcileInterruptedWrites(context.Background())
	}()
	go func() {
		defer wg.Done()
		<-barrier
		// Simulate original writer completing commit after reconciler runs.
		time.Sleep(5 * time.Millisecond)
		errs <- writer.RecordTransition(context.Background(), op, sampleAttr())
	}()
	close(barrier)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 || docs[0].Deployment.FactKind != FactCommitted {
		t.Fatalf("docs=%+v", docs)
	}
}

func TestRepeatedAbortAttemptsAtSameSequence(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	attr := sampleAttr()
	for i := 0; i < 2; i++ {
		if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
			t.Fatalf("prepare attempt %d: %v last=%s", i+1, err, writer.LastErrorCode())
		}
		store.ClearWriterLeases()
		if err := writer.AbortTransition(context.Background(), op); err != nil {
			t.Fatalf("abort attempt %d: %v last=%s", i+1, err, writer.LastErrorCode())
		}
	}
	if _, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", op.ID, 1, FactCommitted); err == nil {
		t.Fatal("committed key must be free")
	}
	// Legitimate commit after two aborts.
	if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
		t.Fatal(err)
	}
	if err := writer.RecordTransition(context.Background(), op, attr); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	rejected := 0
	committed := 0
	for _, doc := range docs {
		switch doc.Deployment.FactKind {
		case FactRejected:
			rejected++
		case FactCommitted:
			committed++
		}
	}
	if rejected != 2 || committed != 1 {
		t.Fatalf("rejected=%d committed=%d", rejected, committed)
	}
}

func TestBoundedRecoveryRetriesAndExhaustion(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	store.ClearWriterLeases()
	// Force max_retries=2 on the intent.
	store.mu.Lock()
	idx := store.byEvent[intent.EventID]
	store.intents[idx].MaxRetries = 2
	store.mu.Unlock()

	writer.Operations = nil // causes uncertain / retryable failure path for non-correlation
	now := writer.now()
	for i := 0; i < 3; i++ {
		_ = writer.ReconcileInterruptedWrites(context.Background())
		// Advance clock past backoff by clearing next_retry_at for the next pass.
		store.mu.Lock()
		if idx, ok := store.byEvent[intent.EventID]; ok {
			store.intents[idx].NextRetryAt = nil
			store.intents[idx].UpdatedAt = now.Add(time.Duration(i+1) * time.Second)
		}
		store.mu.Unlock()
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentQuarantined || got.LastErrorCode != ErrCodeRetriesExhausted {
		t.Fatalf("expected exhaustion quarantine, got state=%s code=%s retry=%d", got.State, got.LastErrorCode, got.RetryCount)
	}
	open, _ := store.ListActionableIntents(context.Background(), "site-a", 10, time.Time{}, "", writer.now())
	for _, row := range open {
		if row.EventID == intent.EventID {
			t.Fatal("exhausted intent must not reappear in actionable list")
		}
	}
}

func TestResolveOutboxDuplicateSQLMock(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	store := &PostgresDeploymentStore{DB: sqlxDB}

	doc := &Document{
		EventID:  "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		TenantID: "tenant-a",
		Deployment: &DeploymentPayload{
			SiteID: "site-a", OperationID: "operation-1", OperationSeq: 1, FactKind: FactCommitted,
		},
	}
	digest := strings.Repeat("a", 64)

	t.Run("no_rows", func(t *testing.T) {
		mock.ExpectQuery("SELECT deployment_payload_digest").
			WillReturnError(sql.ErrNoRows)
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest)
		if !errors.Is(err, ErrOutboxEvidenceMissing) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"deployment_payload_digest"}).AddRow(strings.Repeat("b", 64))
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnRows(rows)
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest)
		if !errors.Is(err, ErrConflictingReplay) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("unavailable", func(t *testing.T) {
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnError(errors.New("db down"))
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest)
		if err == nil || errors.Is(err, ErrDuplicateDeploymentFact) || errors.Is(err, ErrOutboxEvidenceMissing) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("verified_duplicate", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"deployment_payload_digest"}).AddRow(digest)
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnRows(rows)
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest)
		if !errors.Is(err, ErrDuplicateDeploymentFact) {
			t.Fatalf("err=%v", err)
		}
	})
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAppendDocumentOutboxEvidenceMissingDoesNotSucceed(t *testing.T) {
	writer, _ := testWriter(t)
	doc := &Document{
		EventID:  "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		TenantID: "tenant-a",
		Deployment: &DeploymentPayload{
			SiteID: "site-a", OperationID: "operation-1", OperationSeq: 1, FactKind: FactCommitted,
			Action: ActionTransition, Outcome: "PENDING", Attribution: DeploymentAttribution{Origin: "authenticated"},
		},
	}
	// Swap store with one that returns evidence missing via AppendOutbox path.
	mem := NewMemoryDeploymentStore()
	writer.Store = mem
	// Pre-plant conflicting digest under same event id so AppendOutbox returns conflict,
	// then verify evidence-missing path via postgres mock is covered above.
	_ = mem.AppendOutbox(context.Background(), doc, strings.Repeat("f", 64), "dedupe-a")
	err := writer.appendDocument(context.Background(), doc, strings.Repeat("a", 64), "dedupe-a")
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		// Conflicting replay quarantines to audit unavailable.
		if !errors.Is(err, ErrConflictingReplay) && err.Error() != apiError.InferenceDeploymentAuditUnavailable {
			t.Fatalf("err=%v", err)
		}
	}
}

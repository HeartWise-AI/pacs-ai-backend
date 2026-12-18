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

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"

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
					ErrorCode:        other.ErrorCode,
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
	if _, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, IntentPersisted, IntentAcknowledged, "", intent.OwnerID, intent.FencingToken); err != nil {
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
	if _, err := store.UpdateIntentStateCAS(context.Background(), intentQ.EventID, IntentPersisted, IntentQuarantined, ErrCodeConflictingReplay, intentQ.OwnerID, intentQ.FencingToken); err != nil {
		t.Fatal(err)
	}
	ok, err := store.UpdateIntentStateCAS(context.Background(), intentQ.EventID, IntentPersisted, IntentFirestoreUncertain, ErrCodeFirestoreUncertain, intentQ.OwnerID, intentQ.FencingToken)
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
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "recovery-worker"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	store.mu.Lock()
	idx := store.byEvent[intent.EventID]
	store.intents[idx].MaxRetries = 2
	store.mu.Unlock()

	writer.Operations = nil
	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
	for i := 0; i < 3; i++ {
		_ = writer.RecoveryPass(context.Background())
		advancePastLeaseAndBackoff(t, clock, writer.writerLease(), i+1)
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

func TestRestartTenSecondsAfterCrashSkipsActiveLease(t *testing.T) {
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "writer-a"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	if !intentLeaseHeld(intent, clock.Now()) {
		t.Fatal("expected active lease after prepare")
	}
	// Simulate API restart 10s after crash: lease still valid for ~110s.
	clock.Advance(10 * time.Second)
	recovery := &DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "writer-b",
		Lease: writer.writerLease(), Now: clock.Now, NewID: writer.NewID,
		Operations: provingOps{},
	}
	if err := recovery.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentPersisted {
		t.Fatalf("must not recover under active lease, state=%s", got.State)
	}
	if got.FencingToken != intent.FencingToken {
		t.Fatalf("fencing must not bump under active lease: %d", got.FencingToken)
	}
}

func TestAutomaticRecoveryAfterLeaseExpiration(t *testing.T) {
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "writer-a"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	clock.Advance(10 * time.Second)
	recovery := &DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "writer-b",
		Lease: writer.writerLease(), Now: clock.Now, NewID: writer.NewID,
		Operations: provingOps{},
	}
	_ = recovery.RecoveryPass(context.Background())
	mid, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if mid.State != IntentPersisted {
		t.Fatalf("premature recovery state=%s", mid.State)
	}
	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
	if err := recovery.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("auto recovery: %v", err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged {
		t.Fatalf("expected ack after lease expiry recovery, state=%s", got.State)
	}
	if got.FencingToken <= intent.FencingToken {
		t.Fatalf("recovery takeover must bump fencing: before=%d after=%d", intent.FencingToken, got.FencingToken)
	}
}

type transientOps struct {
	err error
}

func (t transientOps) SelectInferenceModelDeploymentOperation(context.Context, string) (entity.InferenceModelDeploymentOperation, error) {
	if t.err != nil {
		return entity.InferenceModelDeploymentOperation{}, t.err
	}
	return entity.InferenceModelDeploymentOperation{}, errors.New("FIRESTORE_ERROR")
}

func TestBackoffEligibilityAndRetrySuccess(t *testing.T) {
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "recovery-worker"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	// Transient lookup failure keeps intent_persisted (no uncertain outbox) and schedules retry.
	writer.Operations = transientOps{err: errors.New("FIRESTORE_ERROR")}
	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
	if err := writer.RecoveryPass(context.Background()); err == nil {
		t.Fatal("expected retryable recovery failure")
	}
	afterFail, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if afterFail.RetryCount != 1 || afterFail.NextRetryAt == nil {
		t.Fatalf("expected scheduled retry, retry=%d next=%v", afterFail.RetryCount, afterFail.NextRetryAt)
	}
	if afterFail.State != IntentPersisted {
		t.Fatalf("transient failure must not change state, got %s", afterFail.State)
	}
	// Still inside lease+backoff window: not eligible.
	clock.Advance(time.Second)
	if err := writer.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("ineligible pass must be quiet: %v", err)
	}
	still, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if still.RetryCount != 1 {
		t.Fatalf("backoff must block retry, retry=%d", still.RetryCount)
	}
	// Become eligible and succeed without clearing NextRetryAt manually.
	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 1)
	writer.Operations = provingOps{} // MissingRecord => abort + retire
	if err := writer.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("retry success: %v", err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged {
		t.Fatalf("state=%s", got.State)
	}
}

func TestRecoveryTakeoverRejectsStaleWriter(t *testing.T) {
	original, store, clock := testWriterWithClock(t)
	original.OwnerID = "writer-original"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := original.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, _ := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", op.ID, 1, FactCommitted)
	beforeFence := intent.FencingToken

	advancePastLeaseAndBackoff(t, clock, original.writerLease(), 0)
	recovery := &DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "writer-recovery",
		Lease: original.writerLease(), Now: clock.Now, NewID: original.NewID,
		// Transient failure claims ownership without completing recovery.
		Operations: transientOps{err: errors.New("FIRESTORE_ERROR")},
	}
	_ = recovery.RecoveryPass(context.Background())
	claimed, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if claimed.OwnerID != "writer-recovery" || claimed.FencingToken <= beforeFence {
		t.Fatalf("takeover owner=%s fence=%d want> %d", claimed.OwnerID, claimed.FencingToken, beforeFence)
	}
	// Original writer resumes after takeover — all protected mutations must fail.
	if err := original.RecordTransition(context.Background(), op, sampleAttr()); err == nil {
		t.Fatal("stale record must be rejected")
	}
	if err := original.AbortTransition(context.Background(), op); err == nil {
		t.Fatal("stale abort must be rejected")
	}
	if err := original.MarkUncertain(context.Background(), op); err == nil {
		t.Fatal("stale uncertain must be rejected")
	}
	if err := store.ScheduleRetry(context.Background(), intent.EventID, clock.Now(), ErrCodeFirestoreUncertain, "writer-original", beforeFence); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("stale schedule: %v", err)
	}
	fresh, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	ok, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, fresh.State, IntentQuarantined, ErrCodeConflictingReplay, "writer-original", beforeFence)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("stale quarantine CAS must not succeed")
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
	dedupe := "deploy:site-a:tenant-a:operation-1:1:committed"

	t.Run("no_rows", func(t *testing.T) {
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnError(sql.ErrNoRows)
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnError(sql.ErrNoRows)
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest, dedupe)
		if !errors.Is(err, ErrOutboxEvidenceMissing) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("mismatch", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"deployment_payload_digest"}).AddRow(strings.Repeat("b", 64))
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnRows(rows)
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest, dedupe)
		if !errors.Is(err, ErrConflictingReplay) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("unavailable", func(t *testing.T) {
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnError(errors.New("db down"))
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest, dedupe)
		if err == nil || errors.Is(err, ErrDuplicateDeploymentFact) || errors.Is(err, ErrOutboxEvidenceMissing) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("verified_duplicate", func(t *testing.T) {
		rows := sqlmock.NewRows([]string{"deployment_payload_digest"}).AddRow(digest)
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnRows(rows)
		err := store.resolveOutboxDuplicate(context.Background(), doc, digest, dedupe)
		if !errors.Is(err, ErrDuplicateDeploymentFact) {
			t.Fatalf("err=%v", err)
		}
	})
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type evidenceMissingStore struct {
	*MemoryDeploymentStore
}

func (store evidenceMissingStore) AppendOutbox(context.Context, *Document, string, string) error {
	return ErrOutboxEvidenceMissing
}

func TestAppendDocumentOutboxEvidenceMissingDoesNotSucceed(t *testing.T) {
	writer, mem := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, err := mem.GetIntentByFact(context.Background(), "site-a", "tenant-a", op.ID, 1, FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	writer.Store = evidenceMissingStore{MemoryDeploymentStore: mem}
	doc := &Document{}
	if err := json.Unmarshal(intent.Document, doc); err != nil {
		t.Fatal(err)
	}
	err = writer.appendDocument(context.Background(), doc, intent.PayloadDigest, intent.DedupeKey, &intent)
	if !errors.Is(err, ErrOutboxEvidenceMissing) {
		t.Fatalf("err=%v", err)
	}
	if writer.LastErrorCode() != ErrCodeOutboxEvidence {
		t.Fatalf("code=%s", writer.LastErrorCode())
	}
	// Intent remains actionable recovery work (not acknowledged).
	got, err := mem.GetIntentByEventID(context.Background(), intent.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == IntentAcknowledged {
		t.Fatal("evidence-missing must not acknowledge")
	}
}

func TestAttemptScopedRejectedReplayMemoryAndSQLMock(t *testing.T) {
	writer, store := testWriter(t)
	attr := sampleAttr()
	// Advance succession so the contested sequence is 5.
	for seq := int64(1); seq <= 4; seq++ {
		prior := sampleOperation(seq, entity.InferenceModelDeploymentOperationRunning)
		if err := writer.PrepareTransition(context.Background(), prior, attr); err != nil {
			t.Fatalf("seed prepare %d: %v", seq, err)
		}
		if err := writer.RecordTransition(context.Background(), prior, attr); err != nil {
			t.Fatalf("seed record %d: %v", seq, err)
		}
	}
	op := sampleOperation(5, entity.InferenceModelDeploymentOperationRunning)

	var second rejectedFact
	for i := 0; i < 2; i++ {
		if err := writer.PrepareTransition(context.Background(), op, attr); err != nil {
			t.Fatalf("prepare %d: %v", i+1, err)
		}
		intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", op.ID, 5, FactCommitted)
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.AbortTransition(context.Background(), op); err != nil {
			t.Fatalf("abort %d: %v", i+1, err)
		}
		built, err := writer.buildRejectedFromIntent(intent)
		if err != nil {
			t.Fatal(err)
		}
		second = built
	}
	docs := store.OutboxDocuments()
	rejected := 0
	for _, doc := range docs {
		if doc.Deployment != nil && doc.Deployment.FactKind == FactRejected && doc.Deployment.OperationSeq == 5 {
			rejected++
		}
	}
	if rejected != 2 {
		t.Fatalf("rejected=%d", rejected)
	}

	// Identical replay of the second attempt is idempotent.
	if err := store.AppendOutbox(context.Background(), second.doc, second.digest, second.dedupe); !errors.Is(err, ErrDuplicateDeploymentFact) {
		t.Fatalf("replay err=%v", err)
	}
	// Conflicting digest on the same attempt dedupe quarantines.
	if err := store.AppendOutbox(context.Background(), second.doc, strings.Repeat("c", 64), second.dedupe); !errors.Is(err, ErrConflictingReplay) {
		t.Fatalf("conflict err=%v", err)
	}

	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pg := &PostgresDeploymentStore{DB: sqlx.NewDb(db, "sqlmock")}
	doc := second.doc
	digest := second.digest
	dedupe := second.dedupe

	t.Run("sqlmock_replay_second_attempt", func(t *testing.T) {
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnError(sql.ErrNoRows)
		rows := sqlmock.NewRows([]string{"deployment_payload_digest"}).AddRow(digest)
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnRows(rows)
		err := pg.resolveOutboxDuplicate(context.Background(), doc, digest, dedupe)
		if !errors.Is(err, ErrDuplicateDeploymentFact) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("sqlmock_conflict_second_attempt", func(t *testing.T) {
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnError(sql.ErrNoRows)
		rows := sqlmock.NewRows([]string{"deployment_payload_digest"}).AddRow(strings.Repeat("d", 64))
		mock.ExpectQuery("SELECT deployment_payload_digest").WillReturnRows(rows)
		err := pg.resolveOutboxDuplicate(context.Background(), doc, digest, dedupe)
		if !errors.Is(err, ErrConflictingReplay) {
			t.Fatalf("err=%v", err)
		}
	})
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRejectedOutboxCrashBeforeRetireRecoversStableIdentity(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", op.ID, 1, FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, IntentPersisted, IntentFirestoreAborted, "", intent.OwnerID, intent.FencingToken)
	if err != nil || !ok {
		t.Fatalf("cas aborted ok=%v err=%v", ok, err)
	}
	intent.State = IntentFirestoreAborted
	rejected, err := writer.buildRejectedFromIntent(intent)
	if err != nil {
		t.Fatal(err)
	}
	wantEventID := DeploymentEvidenceEventID(intent.EventID, FactRejected)
	if rejected.doc.EventID != wantEventID {
		t.Fatalf("stable rejected event identity: got=%s want=%s", rejected.doc.EventID, wantEventID)
	}
	if err := store.AppendOutbox(context.Background(), rejected.doc, rejected.digest, rejected.dedupe); err != nil {
		t.Fatal(err)
	}
	// Crash before RetireAbortedIntent: reconcileAborted must finish cleanly.
	writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Now: writer.Now, NewID: writer.NewID}
	if err := writer2.reconcileAborted(context.Background(), intent); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetIntentByEventID(context.Background(), intent.EventID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != IntentAcknowledged || got.FactKind != FactRejected {
		t.Fatalf("state=%s fact=%s", got.State, got.FactKind)
	}
	if len(store.OutboxDocuments()) != 1 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestUncertainThenProvenCommitKeepsBothFacts(t *testing.T) {
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "writer-a"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	_ = writer.MarkUncertain(context.Background(), op)
	uncertainID := DeploymentEvidenceEventID(intent.EventID, FactUncertain)
	if _, found, _ := store.GetOutboxDigest(context.Background(), uncertainID); !found {
		t.Fatal("expected durable uncertain evidence")
	}

	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
	receipt := entity.DeploymentTransitionReceipt{
		OperationID: op.ID, Sequence: op.Sequence, TenantID: op.TenantID,
		Status: string(op.Status), Stage: string(op.Stage),
		TransitionDigest: intent.TransitionDigest,
	}
	writer.Operations = provingOps{
		ops:      map[string]entity.InferenceModelDeploymentOperation{op.ID: op},
		receipts: map[string]map[int64]entity.DeploymentTransitionReceipt{op.ID: {op.Sequence: receipt}},
	}
	dockerCalls := 0
	if err := writer.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	_ = dockerCalls
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged || got.LastErrorCode == ErrCodeConflictingReplay {
		t.Fatalf("state=%s code=%s", got.State, got.LastErrorCode)
	}
	committedID := DeploymentEvidenceEventID(intent.EventID, FactCommitted)
	if _, found, _ := store.GetOutboxDigest(context.Background(), committedID); !found {
		t.Fatal("expected durable committed evidence")
	}
	if _, found, _ := store.GetOutboxDigest(context.Background(), uncertainID); !found {
		t.Fatal("uncertain evidence must remain")
	}
	kinds := map[string]int{}
	for _, doc := range store.OutboxDocuments() {
		if doc.Deployment != nil {
			kinds[doc.Deployment.FactKind]++
		}
	}
	if kinds[FactUncertain] != 1 || kinds[FactCommitted] != 1 {
		t.Fatalf("kinds=%v", kinds)
	}
	// Repeated reconciliation must not duplicate evidence.
	if err := writer.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if len(store.OutboxDocuments()) != 2 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestUncertainThenProvenRejectionKeepsBothFacts(t *testing.T) {
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "writer-a"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	_ = writer.MarkUncertain(context.Background(), op)
	uncertainID := DeploymentEvidenceEventID(intent.EventID, FactUncertain)

	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
	// MissingRecord proves abort/rejection path.
	writer.Operations = provingOps{}
	if err := writer.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged || got.FactKind != FactRejected {
		t.Fatalf("state=%s fact=%s", got.State, got.FactKind)
	}
	rejectedID := DeploymentEvidenceEventID(intent.EventID, FactRejected)
	if _, found, _ := store.GetOutboxDigest(context.Background(), rejectedID); !found {
		t.Fatal("expected durable rejected evidence")
	}
	if _, found, _ := store.GetOutboxDigest(context.Background(), uncertainID); !found {
		t.Fatal("uncertain evidence must remain")
	}
	if err := writer.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("repeat: %v", err)
	}
	if len(store.OutboxDocuments()) != 2 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestUncertainResolutionSurvivesRestart(t *testing.T) {
	writer, store, clock := testWriterWithClock(t)
	writer.OwnerID = "writer-a"
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	_ = writer.MarkUncertain(context.Background(), op)

	advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
	restarted := &DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "writer-b",
		Lease: writer.writerLease(), Now: clock.Now, NewID: writer.NewID,
		Operations: provingOps{},
	}
	if err := restarted.RecoveryPass(context.Background()); err != nil {
		t.Fatalf("restart recovery: %v", err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged {
		t.Fatalf("state=%s", got.State)
	}
	if len(store.OutboxDocuments()) != 2 {
		t.Fatalf("docs=%d", len(store.OutboxDocuments()))
	}
}

func TestStaleRecoveryWorkerCannotAdoptFencingAfterTakeover(t *testing.T) {
	clock := newFakeClock(time.Unix(1700000000, 0).UTC())
	store := NewMemoryDeploymentStore()
	ids := 0
	newID := func() string {
		ids++
		return fmt.Sprintf("aaaaaaaa-bbbb-4ccc-8ddd-%012d", ids)
	}
	workerA := &DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "worker-a",
		Lease: DefaultWriterLease, Now: clock.Now, NewID: newID,
		Operations: transientOps{err: errors.New("FIRESTORE_ERROR")},
	}
	t.Setenv("PACS_SITE_ID", "site-a")
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, workerA, store, op)

	advancePastLeaseAndBackoff(t, clock, DefaultWriterLease, 0)
	// Worker A claims then stalls after a failed recovery pass (schedules retry).
	_ = workerA.RecoveryPass(context.Background())
	afterA, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if afterA.OwnerID != "worker-a" || afterA.RetryCount != 1 {
		t.Fatalf("worker A ownership=%s retry=%d", afterA.OwnerID, afterA.RetryCount)
	}
	aFence := afterA.FencingToken
	aRetry := afterA.RetryCount
	aNext := afterA.NextRetryAt

	advancePastLeaseAndBackoff(t, clock, DefaultWriterLease, 1)
	workerB := &DeploymentWriter{
		Store: store, SiteID: "site-a", OwnerID: "worker-b",
		Lease: DefaultWriterLease, Now: clock.Now, NewID: newID,
		Operations: transientOps{err: errors.New("FIRESTORE_ERROR")},
	}
	_ = workerB.RecoveryPass(context.Background())
	afterB, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if afterB.OwnerID != "worker-b" || afterB.FencingToken <= aFence {
		t.Fatalf("takeover owner=%s fence=%d", afterB.OwnerID, afterB.FencingToken)
	}

	// Stale worker A resumes with its old claimed credentials via scheduleOrExhaustRetry path.
	staleOwned := afterA
	if err := workerA.scheduleOrExhaustRetry(context.Background(), staleOwned, clock.Now(), errors.New("stale")); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("stale schedule err=%v", err)
	}
	if err := store.MarkRetriesExhausted(context.Background(), intent.EventID, ErrCodeRetriesExhausted, staleOwned.OwnerID, staleOwned.FencingToken); !errors.Is(err, ErrStaleFencingToken) {
		t.Fatalf("stale exhaust err=%v", err)
	}
	ok, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, afterB.State, IntentQuarantined, ErrCodeConflictingReplay, staleOwned.OwnerID, staleOwned.FencingToken)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("stale quarantine must not succeed")
	}
	final, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if final.OwnerID != "worker-b" || final.FencingToken != afterB.FencingToken {
		t.Fatalf("ownership mutated: %+v", final)
	}
	if final.RetryCount < aRetry {
		t.Fatalf("retry_count regressed: %d", final.RetryCount)
	}
	if aNext != nil && final.NextRetryAt != nil && final.NextRetryAt.Before(*aNext) {
		t.Fatal("next_retry_at moved backwards by stale worker")
	}
	if final.State == IntentQuarantined && final.LastErrorCode == ErrCodeRetriesExhausted {
		t.Fatal("stale worker must not exhaust retries")
	}
}

func TestStandaloneDenialAndHostObservationRecoveryEvidenceIDs(t *testing.T) {
	t.Run("denied", func(t *testing.T) {
		writer, store, clock := testWriterWithClock(t)
		writer.OwnerID = "writer-a"
		writer.FailBeforeAppend = func() error { return errors.New("crash before append") }
		err := writer.RecordDenied(context.Background(), "tenant-a", "registration-1", "FORBIDDEN_ACCESS", sampleAttr())
		if err == nil {
			t.Fatal("expected crash before append")
		}
		writer.FailBeforeAppend = nil
		store.ClearWriterLeases()
		open, err := store.ListActionableIntents(context.Background(), "site-a", 10, time.Time{}, "", clock.Now())
		if err != nil || len(open) != 1 {
			t.Fatalf("open=%d err=%v", len(open), err)
		}
		intent := open[0]
		if intent.FactKind != FactRejected || intent.State != IntentFirestoreCommitted {
			t.Fatalf("fact_kind=%s state=%s", intent.FactKind, intent.State)
		}
		wantID := DeploymentEvidenceEventID(intent.EventID, intent.FactKind)
		normalWant := DeploymentEvidenceEventID(intent.EventID, FactRejected)
		if wantID != normalWant {
			t.Fatalf("recovery derivation mismatch: %s vs %s", wantID, normalWant)
		}
		advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
		if err := writer.RecoveryPass(context.Background()); err != nil {
			t.Fatalf("recovery: %v", err)
		}
		docs := store.OutboxDocuments()
		if len(docs) != 1 {
			t.Fatalf("docs=%d", len(docs))
		}
		if docs[0].EventID != wantID {
			t.Fatalf("evidence id=%s want=%s", docs[0].EventID, wantID)
		}
		if docs[0].Deployment == nil || docs[0].Deployment.FactKind != FactRejected {
			t.Fatalf("fact=%v", docs[0].Deployment)
		}
		// Normal writer path uses the same identity.
		if got := DeploymentEvidenceEventID(intent.EventID, FactRejected); docs[0].EventID != got {
			t.Fatalf("must match normal denial evidence id: got=%s want=%s", docs[0].EventID, got)
		}
	})

	t.Run("host_observation", func(t *testing.T) {
		writer, store, clock := testWriterWithClock(t)
		writer.OwnerID = "writer-a"
		writer.FailBeforeAppend = func() error { return errors.New("crash before append") }
		observed := entity.InferenceModelDeployment{
			CatalogVersionID: "cat", ImageReference: "heartwisehub/model:2.0.0",
			ImageDigest: "sha256:" + strings.Repeat("b", 64), ContainerID: "c1",
		}
		err := writer.RecordUnknownHostChange(context.Background(), "tenant-a", "registration-1", "UNKNOWN_HOST_CHANGE", observed)
		if err == nil {
			t.Fatal("expected crash before append")
		}
		writer.FailBeforeAppend = nil
		store.ClearWriterLeases()
		open, err := store.ListActionableIntents(context.Background(), "site-a", 10, time.Time{}, "", clock.Now())
		if err != nil || len(open) != 1 {
			t.Fatalf("open=%d err=%v", len(open), err)
		}
		intent := open[0]
		if intent.FactKind != FactUncertain || intent.State != IntentFirestoreCommitted {
			t.Fatalf("fact_kind=%s state=%s", intent.FactKind, intent.State)
		}
		wantID := DeploymentEvidenceEventID(intent.EventID, intent.FactKind)
		advancePastLeaseAndBackoff(t, clock, writer.writerLease(), 0)
		if err := writer.RecoveryPass(context.Background()); err != nil {
			t.Fatalf("recovery: %v", err)
		}
		docs := store.OutboxDocuments()
		if len(docs) != 1 {
			t.Fatalf("docs=%d", len(docs))
		}
		if docs[0].EventID != wantID {
			t.Fatalf("evidence id=%s want=%s", docs[0].EventID, wantID)
		}
		if docs[0].Deployment == nil || docs[0].Deployment.FactKind != FactUncertain {
			t.Fatalf("fact=%v", docs[0].Deployment)
		}
		if got := DeploymentEvidenceEventID(intent.EventID, FactUncertain); docs[0].EventID != got {
			t.Fatalf("must match normal host-observation evidence id: got=%s want=%s", docs[0].EventID, got)
		}
	})
}

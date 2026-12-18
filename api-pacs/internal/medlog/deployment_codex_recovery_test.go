package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type provingOps struct {
	ops      map[string]entity.InferenceModelDeploymentOperation
	receipts map[string]map[int64]entity.DeploymentTransitionReceipt
}

func (p provingOps) SelectInferenceModelDeploymentOperation(_ context.Context, operationID string) (entity.InferenceModelDeploymentOperation, error) {
	op, ok := p.ops[operationID]
	if !ok {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.MissingRecord)
	}
	return op, nil
}

func (p provingOps) SelectDeploymentTransitionReceipt(_ context.Context, operationID string, sequence int64) (entity.DeploymentTransitionReceipt, error) {
	bySeq, ok := p.receipts[operationID]
	if !ok {
		return entity.DeploymentTransitionReceipt{}, errors.New(apiError.MissingRecord)
	}
	receipt, ok := bySeq[sequence]
	if !ok {
		return entity.DeploymentTransitionReceipt{}, errors.New(apiError.MissingRecord)
	}
	return receipt, nil
}

func seedIntent(t *testing.T, writer *DeploymentWriter, store *MemoryDeploymentStore, op entity.InferenceModelDeploymentOperation) DeploymentIntent {
	t.Helper()
	if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intent, err := store.GetIntentByFact(context.Background(), "site-a", op.TenantID, op.ID, op.Sequence, FactCommitted)
	if err != nil {
		t.Fatal(err)
	}
	return intent
}

// Finding 3: sequence alone is not proof; conflicting receipt payload quarantines;
// CAS blocks stale workers after acknowledgement.
func TestRecoveryRequiresTransitionReceiptProof(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationRunning)
	intent := seedIntent(t, writer, store, op)

	// Later sequence without a receipt for seq=1 must stay uncertain.
	later := op
	later.Sequence = 2
	later.Status = entity.InferenceModelDeploymentOperationCompleted
	writer.Operations = provingOps{
		ops: map[string]entity.InferenceModelDeploymentOperation{op.ID: later},
		receipts: map[string]map[int64]entity.DeploymentTransitionReceipt{
			op.ID: {
				2: {
					OperationID: op.ID, Sequence: 2, TenantID: op.TenantID,
					Status: string(later.Status), Stage: string(later.Stage),
					TransitionDigest: entity.TransitionDigestFromOperation(later),
				},
			},
		},
	}
	expireLeases(t, store)
	if err := writer.ReconcileInterruptedWrites(context.Background()); err == nil {
		t.Fatal("expected uncertain without proof of seq=1")
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentFirestoreUncertain {
		t.Fatalf("state=%s", got.State)
	}

	// Same sequence, different committed payload → quarantine.
	writer2, store2 := testWriter(t)
	op2 := sampleOperation(1, entity.InferenceModelDeploymentOperationRunning)
	intent2 := seedIntent(t, writer2, store2, op2)
	other := op2
	other.Status = entity.InferenceModelDeploymentOperationFailed
	other.Stage = entity.InferenceModelDeploymentStageValidate
	other.ErrorCode = "INFERENCE_DEPLOYMENT_FAILED"
	writer2.Operations = provingOps{
		ops: map[string]entity.InferenceModelDeploymentOperation{op2.ID: other},
		receipts: map[string]map[int64]entity.DeploymentTransitionReceipt{
			op2.ID: {
				1: {
					OperationID: op2.ID, Sequence: 1, TenantID: op2.TenantID,
					Status: string(other.Status), Stage: string(other.Stage),
					ErrorCode:        other.ErrorCode,
					TransitionDigest: entity.TransitionDigestFromOperation(other),
				},
			},
		},
	}
	_ = store2.UpdateIntentState(context.Background(), intent2.EventID, IntentPersisted, "")
	expireLeases(t, store2)
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err == nil {
		t.Fatal("expected quarantine on conflicting payload")
	}
	got2, _ := store2.GetIntentByEventID(context.Background(), intent2.EventID)
	if got2.State != IntentQuarantined {
		t.Fatalf("state=%s", got2.State)
	}
}

func TestRecoveryConflictingOutboxDigestQuarantines(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	_ = store.UpdateIntentState(context.Background(), intent.EventID, IntentFirestoreCommitted, "")

	var doc Document
	if err := json.Unmarshal(intent.Document, &doc); err != nil {
		t.Fatal(err)
	}
	if err := store.AppendOutbox(context.Background(), &doc, strings.Repeat("f", 64), intent.DedupeKey); err != nil {
		t.Fatal(err)
	}

	writer.Operations = provingOps{ops: map[string]entity.InferenceModelDeploymentOperation{op.ID: op}}
	expireLeases(t, store)
	if err := writer.ReconcileInterruptedWrites(context.Background()); err == nil {
		t.Fatal("expected quarantine")
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentQuarantined {
		t.Fatalf("state=%s", got.State)
	}
}

func TestStaleWorkerCASAfterAcknowledge(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	_ = store.UpdateIntentState(context.Background(), intent.EventID, IntentFirestoreCommitted, "")
	writer.Operations = sequenceMap{op.ID: op}
	expireLeases(t, store)
	if err := writer.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, _ := store.GetIntentByEventID(context.Background(), intent.EventID)
	if got.State != IntentAcknowledged {
		t.Fatalf("state=%s", got.State)
	}
	ok, err := store.UpdateIntentStateCAS(context.Background(), intent.EventID, IntentFirestoreCommitted, IntentAcknowledged, "", intent.OwnerID, intent.FencingToken)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("stale CAS must fail after acknowledgement")
	}
}

func TestConcurrentWriterAndRecoveryWorker(t *testing.T) {
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	intent := seedIntent(t, writer, store, op)
	_ = store.UpdateIntentState(context.Background(), intent.EventID, IntentFirestoreCommitted, "")
	writer.Operations = sequenceMap{op.ID: op}
	expireLeases(t, store)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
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
			t.Fatal(err)
		}
	}
	if got := len(store.OutboxDocuments()); got != 1 {
		t.Fatalf("outbox=%d", got)
	}
}

// Finding 4: actionable listing is site-scoped, paginated, excludes quarantine,
// and does not starve later tenants.
func TestListActionableIntentsSiteScopedPaginatedExcludesQuarantine(t *testing.T) {
	store := NewMemoryDeploymentStore()
	now := time.Unix(1700000000, 0).UTC()
	insert := func(site, tenant, opID, state string, seq int64, updated time.Time) {
		intent := DeploymentIntent{
			IntentID: fmt.Sprintf("%s-%s-%s-%d", site, tenant, opID, seq),
			EventID:  fmt.Sprintf("evt-%s-%s-%s-%d", site, tenant, opID, seq),
			SiteID:   site, TenantID: tenant, OperationID: opID, OperationSeq: seq,
			FactKind: FactCommitted, PayloadDigest: strings.Repeat("a", 64),
			State: state, Document: []byte(`{}`), DedupeKey: fmt.Sprintf("dk-%s-%s-%s-%d", site, tenant, opID, seq),
			CreatedAt: updated, UpdatedAt: updated,
		}
		if err := store.InsertIntent(context.Background(), intent); err != nil {
			t.Fatal(err)
		}
		store.mu.Lock()
		if idx, ok := store.byEvent[intent.EventID]; ok {
			store.intents[idx].UpdatedAt = updated
			store.intents[idx].State = state
		}
		store.mu.Unlock()
	}

	// 250 actionable intents for site-a across tenants, plus quarantines and other site.
	for i := 0; i < 250; i++ {
		tenant := fmt.Sprintf("tenant-%d", i%3)
		insert("site-a", tenant, fmt.Sprintf("op-%d", i), IntentPersisted, 1, now.Add(time.Duration(i)*time.Millisecond))
	}
	for i := 0; i < 50; i++ {
		insert("site-a", "tenant-q", fmt.Sprintf("q-%d", i), IntentQuarantined, 1, now.Add(time.Duration(300+i)*time.Millisecond))
	}
	insert("site-b", "tenant-b", "op-other", IntentPersisted, 1, now)

	var (
		afterTime time.Time
		afterID   string
		total     int
		tenants   = map[string]int{}
	)
	for {
		page, err := store.ListActionableIntents(context.Background(), "site-a", 100, afterTime, afterID, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		if len(page) == 0 {
			break
		}
		for _, intent := range page {
			if intent.SiteID != "site-a" {
				t.Fatalf("leaked site %s", intent.SiteID)
			}
			if intent.State == IntentQuarantined || intent.State == IntentAcknowledged {
				t.Fatalf("operator-only state leaked: %s", intent.State)
			}
			tenants[intent.TenantID]++
			total++
		}
		last := page[len(page)-1]
		afterTime = last.UpdatedAt
		afterID = last.IntentID
		if len(page) < 100 {
			break
		}
	}
	if total != 250 {
		t.Fatalf("total=%d want 250", total)
	}
	if len(tenants) < 2 {
		t.Fatalf("expected multi-tenant progress, tenants=%v", tenants)
	}
}

func TestReconcileSkipsQuarantineAndContinuesHealthyOps(t *testing.T) {
	writer, store := testWriter(t)
	healthy := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	healthy.ID = "operation-healthy"
	if err := writer.PrepareTransition(context.Background(), healthy, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intentHealthy, _ := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", healthy.ID, 1, FactCommitted)
	_ = store.UpdateIntentState(context.Background(), intentHealthy.EventID, IntentFirestoreCommitted, "")

	unsafe := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	unsafe.ID = "operation-unsafe"
	if err := writer.PrepareTransition(context.Background(), unsafe, sampleAttr()); err != nil {
		t.Fatal(err)
	}
	intentUnsafe, _ := store.GetIntentByFact(context.Background(), "site-a", "tenant-a", unsafe.ID, 1, FactCommitted)
	_ = store.UpdateIntentState(context.Background(), intentUnsafe.EventID, IntentQuarantined, ErrCodeConflictingReplay)

	writer.Operations = sequenceMap{
		healthy.ID: healthy,
		unsafe.ID:  unsafe,
	}
	expireLeases(t, store)
	if err := writer.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	gotHealthy, _ := store.GetIntentByEventID(context.Background(), intentHealthy.EventID)
	if gotHealthy.State != IntentAcknowledged {
		t.Fatalf("healthy state=%s", gotHealthy.State)
	}
	gotUnsafe, _ := store.GetIntentByEventID(context.Background(), intentUnsafe.EventID)
	if gotUnsafe.State != IntentQuarantined {
		t.Fatalf("unsafe state=%s", gotUnsafe.State)
	}
}

// Finding 5: correlation facts recover original meaning (no invented rejection).
func TestCorrelationDenialCrashRecoversOriginalFact(t *testing.T) {
	writer, store := testWriter(t)
	// Crash after intent persist, before local "committed" marker — IntentPersisted.
	writer.FailAfterPrepare = func() error { return ErrLocalDurability }
	err := writer.RecordDenied(context.Background(), "tenant-a", "registration-1", "FORBIDDEN_ACCESS", sampleAttr())
	if err == nil {
		t.Fatal("expected crash after intent persist")
	}
	writer.FailAfterPrepare = nil
	expireLeases(t, store)
	open, _ := store.ListActionableIntents(context.Background(), "site-a", 10, time.Time{}, "", writer.now())
	if len(open) != 1 {
		t.Fatalf("open=%d", len(open))
	}
	if open[0].State != IntentPersisted {
		t.Fatalf("state=%s", open[0].State)
	}
	if open[0].FactKind != FactRejected {
		t.Fatalf("fact_kind=%s", open[0].FactKind)
	}
	var prepared Document
	_ = json.Unmarshal(open[0].Document, &prepared)
	if prepared.Deployment.Outcome != "DENIED" {
		t.Fatalf("outcome=%s", prepared.Deployment.Outcome)
	}

	expireLeases(t, store)
	writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Now: writer.Now, NewID: writer.NewID}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 {
		t.Fatalf("docs=%d", len(docs))
	}
	if docs[0].Deployment.Outcome != "DENIED" || docs[0].Deployment.FactKind != FactRejected {
		t.Fatalf("unexpected recovered fact: %+v", docs[0].Deployment)
	}
}

func TestCorrelationHostObservationCrashRecoversOriginalFact(t *testing.T) {
	writer, store := testWriter(t)
	writer.FailAfterPrepare = func() error { return ErrLocalDurability }
	observed := entity.InferenceModelDeployment{
		ContainerID: "c1", ImageReference: "heartwisehub/model:1.0.0",
		ImageDigest: "sha256:" + strings.Repeat("a", 64),
	}
	err := writer.RecordUnknownHostChange(context.Background(), "tenant-a", "registration-1", "ACTIVE_CONTAINER_MISSING", observed)
	if err == nil {
		t.Fatal("expected crash after intent persist")
	}
	writer.FailAfterPrepare = nil
	expireLeases(t, store)
	writer2 := &DeploymentWriter{Store: store, SiteID: "site-a", Now: writer.Now, NewID: writer.NewID}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := writer2.ReconcileInterruptedWrites(context.Background()); err != nil {
		t.Fatal(err)
	}
	docs := store.OutboxDocuments()
	if len(docs) != 1 {
		t.Fatalf("docs=%d", len(docs))
	}
	if docs[0].Deployment.Outcome != "OBSERVED" || docs[0].Deployment.FactKind != FactUncertain {
		t.Fatalf("unexpected recovered fact: %+v", docs[0].Deployment)
	}
}

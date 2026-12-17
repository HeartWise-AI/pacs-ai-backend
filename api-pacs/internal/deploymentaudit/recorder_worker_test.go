package deploymentaudit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"api-pacs/module/inference/domain/entity"
)

type sinkIndexer struct {
	mu       sync.Mutex
	fail     bool
	created  map[string][]byte
	attempts int
}

func (sink *sinkIndexer) CreateDocument(_ context.Context, _, id string, body []byte) (bool, error) {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	sink.attempts++
	if sink.fail {
		return false, errors.New("sink unavailable")
	}
	if sink.created == nil {
		sink.created = make(map[string][]byte)
	}
	if _, exists := sink.created[id]; exists {
		return false, nil
	}
	copied := append([]byte(nil), body...)
	sink.created[id] = copied
	return true, nil
}

func testOperation(seq int64, status entity.InferenceModelDeploymentOperationStatus) entity.InferenceModelDeploymentOperation {
	return entity.InferenceModelDeploymentOperation{
		ID: "operation-1", TenantID: "tenant-a", ModelID: "registration-1", ActorUserID: "user-1",
		CatalogVersionID: "catalog-v2", RequestedVersion: "2.0.0",
		RequestedImage: "heartwisehub/model:2.0.0", RequestedImageDigest: "sha256:" + strings.Repeat("b", 64),
		Source: entity.InferenceModelDeployment{
			ContainerID: "c-old", ImageReference: "heartwisehub/model:1.0.0",
			ImageDigest: "sha256:" + strings.Repeat("a", 64),
		},
		Status: status, Stage: entity.InferenceModelDeploymentStageResolveActive,
		Sequence: seq, CreatedAt: 1000, UpdatedAt: 1000 + seq,
	}
}

func TestRecorderCapturesTransitionAndBlocksWhenUnavailable(t *testing.T) {
	store := NewMemoryStore()
	recorder := &Recorder{Store: store, SiteID: "site-a", Now: func() time.Time { return time.Unix(1700000000, 0).UTC() }}
	op := testOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := recorder.RecordTransition(context.Background(), op, Attribution{}); err != nil {
		t.Fatal(err)
	}
	events, err := store.GetByOperation(context.Background(), "tenant-a", "operation-1")
	if err != nil || len(events) != 1 {
		t.Fatalf("events=%v err=%v", events, err)
	}
	if events[0].Attribution.Origin != OriginAuthenticated {
		t.Fatalf("origin=%s", events[0].Attribution.Origin)
	}
	if events[0].Attribution.RequestingHuman != "user-1" {
		t.Fatalf("human=%s", events[0].Attribution.RequestingHuman)
	}

	failing := &Recorder{Store: &failingStore{err: errors.New("disk full")}, SiteID: "site-a"}
	if err := failing.RecordTransition(context.Background(), op, Attribution{}); err == nil {
		t.Fatal("expected failure")
	}
	if failing.Available() {
		t.Fatal("recorder should be unavailable after local persist failure")
	}
	if err := failing.RequireAvailable(); err == nil {
		t.Fatal("mutations should be blocked")
	}
}

func TestRecorderFailOnceThenRecoverClearsLatch(t *testing.T) {
	inner := NewMemoryStore()
	store := &flakyAppendStore{MemoryStore: inner, failRemaining: 1}
	recorder := &Recorder{Store: store, SiteID: "site-a"}
	op := testOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := recorder.RecordTransition(context.Background(), op, Attribution{}); err == nil {
		t.Fatal("expected first append failure")
	}
	if recorder.Available() {
		t.Fatal("latch should be set after failure")
	}
	if err := recorder.RequireAvailable(); err != nil {
		t.Fatalf("healthy probe should clear Start gate: %v", err)
	}
	if !recorder.Available() {
		t.Fatal("probe should clear unavailable latch")
	}

	// A second outage: in-flight RecordTransition must still attempt Append and clear the latch on success.
	store.failRemaining = 1
	op.Sequence = 2
	op.Status = entity.InferenceModelDeploymentOperationRunning
	if err := recorder.RecordTransition(context.Background(), op, Attribution{}); err == nil {
		t.Fatal("expected second append failure")
	}
	op.Sequence = 3
	op.Status = entity.InferenceModelDeploymentOperationCompleted
	if err := recorder.RecordTransition(context.Background(), op, Attribution{}); err != nil {
		t.Fatalf("in-flight append after recovery: %v", err)
	}
	if !recorder.Available() {
		t.Fatal("successful in-flight append should clear latch")
	}
	events, err := inner.GetByOperation(context.Background(), "tenant-a", "operation-1")
	if err != nil || len(events) != 1 {
		t.Fatalf("events=%v err=%v", events, err)
	}
}

func TestRecorderDedupesLogicalEventOnReplay(t *testing.T) {
	store := NewMemoryStore()
	recorder := &Recorder{
		Store: store, SiteID: "site-a",
		NewID: func() string { return "11111111-1111-4111-8111-111111111111" },
	}
	op := testOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := recorder.RecordTransition(context.Background(), op, Attribution{Origin: OriginAuthenticated}); err != nil {
		t.Fatal(err)
	}
	if err := recorder.RecordTransition(context.Background(), op, Attribution{Origin: OriginAuthenticated}); err != nil {
		t.Fatal(err)
	}
	events, err := store.GetByOperation(context.Background(), "tenant-a", "operation-1")
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one logical event, got %d err=%v", len(events), err)
	}
}

func TestWorkerRetriesAfterSinkOutageWithoutDuplicating(t *testing.T) {
	store := NewMemoryStore()
	recorder := &Recorder{Store: store, SiteID: "site-a"}
	op := testOperation(1, entity.InferenceModelDeploymentOperationPending)
	if err := recorder.RecordTransition(context.Background(), op, Attribution{Origin: OriginAuthenticated}); err != nil {
		t.Fatal(err)
	}
	sink := &sinkIndexer{fail: true}
	worker := &Worker{Store: store, Indexer: sink, Index: "deployment-audit-events"}
	if _, err := worker.Step(context.Background()); err == nil {
		t.Fatal("expected sink failure")
	}
	unshipped, _ := store.ListUnshipped(context.Background(), 10)
	if len(unshipped) != 1 || unshipped[0].Attempts != 1 {
		t.Fatalf("outage retain = %+v", unshipped)
	}
	sink.fail = false
	shipped, err := worker.Step(context.Background())
	if err != nil || shipped != 1 {
		t.Fatalf("shipped=%d err=%v", shipped, err)
	}
	shipped, err = worker.Step(context.Background())
	if err != nil || shipped != 0 {
		t.Fatalf("second ship shipped=%d err=%v", shipped, err)
	}
	if len(sink.created) != 1 {
		t.Fatalf("created=%d", len(sink.created))
	}
}

func TestUnknownHostChangeRecordsUnknownOrigin(t *testing.T) {
	store := NewMemoryStore()
	recorder := &Recorder{Store: store, SiteID: "site-a"}
	if err := recorder.RecordUnknownHostChange(context.Background(), "tenant-a", "registration-1", "unregistered_container", ArtifactIdentity{
		ContainerID: "unexpected",
	}); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil || len(page.Events) != 1 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	if page.Events[0].Kind != KindUnknownHostChange || page.Events[0].Attribution.Origin != OriginUnknown {
		t.Fatalf("event=%+v", page.Events[0])
	}
}

type failingStore struct{ err error }

func (store *failingStore) Append(context.Context, Document) (StoredEvent, error) {
	return StoredEvent{}, store.err
}
func (store *failingStore) ListUnshipped(context.Context, int) ([]StoredEvent, error) {
	return nil, store.err
}
func (store *failingStore) MarkShipped(context.Context, int64) error { return store.err }
func (store *failingStore) MarkShipAttempt(context.Context, int64, string) error {
	return store.err
}
func (store *failingStore) ListByTenant(context.Context, string, string, int) (HistoryPage, error) {
	return HistoryPage{}, store.err
}
func (store *failingStore) GetByOperation(context.Context, string, string) ([]Document, error) {
	return nil, store.err
}
func (store *failingStore) Healthy(context.Context) error { return store.err }

// flakyAppendStore fails the next N Append calls, then delegates. Healthy always succeeds.
type flakyAppendStore struct {
	*MemoryStore
	failRemaining int
}

func (store *flakyAppendStore) Append(ctx context.Context, doc Document) (StoredEvent, error) {
	if store.failRemaining > 0 {
		store.failRemaining--
		return StoredEvent{}, errors.New("temporary append failure")
	}
	return store.MemoryStore.Append(ctx, doc)
}

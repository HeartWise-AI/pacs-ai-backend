package deploymentaudit

import (
	"context"
	"testing"
)

func TestMemoryStoreAppendOnlyAndDuplicateGuard(t *testing.T) {
	store := NewMemoryStore()
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.Append(context.Background(), doc)
	if err != nil {
		t.Fatal(err)
	}
	if first.Hash == "" || first.ChainSeq != 1 {
		t.Fatalf("first = %+v", first)
	}
	if _, err := store.Append(context.Background(), doc); err != ErrDuplicateEvent {
		t.Fatalf("duplicate = %v", err)
	}
	if err := store.MutateDocumentForTest(doc.EventID, []byte(`{"tampered":true}`)); err != ErrAppendOnly {
		t.Fatalf("mutate = %v", err)
	}

	secondDraft := testDraft()
	secondDraft.EventID = "22222222-2222-4222-8222-222222222222"
	secondDraft.OperationSeq = 2
	secondDraft.Outcome = "RUNNING"
	second, err := BuildDocument(secondDraft)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Append(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	if stored.PrevHash != first.Hash || stored.ChainSeq != 2 {
		t.Fatalf("chain broken: first=%+v second=%+v", first, stored)
	}
}

func TestMemoryStoreHistoryIsTenantScoped(t *testing.T) {
	store := NewMemoryStore()
	a, _ := BuildDocument(testDraft())
	if _, err := store.Append(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	other := testDraft()
	other.EventID = "33333333-3333-4333-8333-333333333333"
	other.TenantID = "tenant-b"
	other.OperationID = "operation-b"
	b, _ := BuildDocument(other)
	if _, err := store.Append(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	page, err := store.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 || page.Events[0].TenantID != "tenant-a" {
		t.Fatalf("page = %+v", page)
	}
	cross, err := store.GetByOperation(context.Background(), "tenant-b", "operation-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(cross) != 0 {
		t.Fatalf("cross-tenant read returned %d events", len(cross))
	}
}

func TestMemoryStoreRetainsEventsIndependentlyOfShipping(t *testing.T) {
	store := NewMemoryStore()
	doc, _ := BuildDocument(testDraft())
	row, err := store.Append(context.Background(), doc)
	if err != nil {
		t.Fatal(err)
	}
	unshipped, err := store.ListUnshipped(context.Background(), 10)
	if err != nil || len(unshipped) != 1 {
		t.Fatalf("unshipped = %v err=%v", unshipped, err)
	}
	if err := store.MarkShipped(context.Background(), row.Seq); err != nil {
		t.Fatal(err)
	}
	events, err := store.GetByOperation(context.Background(), "tenant-a", "operation-1")
	if err != nil || len(events) != 1 {
		t.Fatalf("retained = %v err=%v", events, err)
	}
	unshipped, err = store.ListUnshipped(context.Background(), 10)
	if err != nil || len(unshipped) != 0 {
		t.Fatalf("after ship unshipped=%v err=%v", unshipped, err)
	}
}

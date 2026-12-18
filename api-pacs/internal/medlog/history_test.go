package medlog

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	"api-pacs/internal/logredact"
	"api-pacs/module/access/identity"
)

func sealedDeploymentRaw(t *testing.T, actionKind string, seq int64) []byte {
	t.Helper()
	logredact.SetKeyForTest("history-test-key")
	draft := a5Draft(actionKind)
	doc, err := BuildDeployment(draft, userPrincipal(), draft.OccurredAt)
	if err != nil {
		t.Fatal(err)
	}
	doc.Chain = Chain{
		Seq:      seq,
		PrevHash: GenesisHash,
		Hash:     strings.Repeat("ab", 32),
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestDeploymentHistoryProjectsA5ContractAndPagination(t *testing.T) {
	v1 := sealedDeploymentRaw(t, A5KindTransition, 1)
	v2Draft := a5Draft(A5KindTransition)
	v2Draft.EventID = "bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	v2Draft.OperationID = "operation-2"
	v2Draft.OperationSeq = 1
	v2Draft.Outcome = "COMPLETED"
	logredact.SetKeyForTest("history-test-key")
	v2Doc, err := BuildDeployment(v2Draft, userPrincipal(), v2Draft.OccurredAt)
	if err != nil {
		t.Fatal(err)
	}
	v2Doc.Chain = Chain{Seq: 2, PrevHash: strings.Repeat("ab", 32), Hash: strings.Repeat("cd", 32)}
	v2, _ := json.Marshal(v2Doc)

	restoreDraft := a5Draft(A5KindTransition)
	restoreDraft.EventID = "cccccccc-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	restoreDraft.OperationID = "operation-3"
	restoreDraft.OperationSeq = 1
	restoreDraft.Outcome = "COMPLETED"
	restoreDoc, err := BuildDeployment(restoreDraft, identity.Principal{
		Subject: "user-1", Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "site-a",
	}, restoreDraft.OccurredAt)
	if err != nil {
		t.Fatal(err)
	}
	restoreDoc.Chain = Chain{Seq: 3, PrevHash: strings.Repeat("cd", 32), Hash: strings.Repeat("ef", 32)}
	restore, _ := json.Marshal(restoreDoc)

	otherTenant := sealedDeploymentRaw(t, A5KindTransition, 1)
	// Force other tenant id in document for isolation.
	var otherDoc Document
	_ = json.Unmarshal(otherTenant, &otherDoc)
	otherDoc.TenantID = "tenant-b"
	otherTenant, _ = json.Marshal(otherDoc)

	history := &MemoryDeploymentHistory{Rows: []struct {
		Seq      int64
		TenantID string
		Raw      []byte
	}{
		{1, "tenant-a", v1},
		{2, "tenant-a", v2},
		{3, "tenant-a", restore},
		{4, "tenant-b", otherTenant},
	}}

	page, err := history.ListByTenant(context.Background(), "tenant-a", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 2 || page.NextCursor != "2" {
		t.Fatalf("page=%+v", page)
	}
	if page.Events[0].Kind != A5KindTransition || page.Events[0].OperationID != "operation-1" {
		t.Fatalf("event0=%+v", page.Events[0])
	}
	page2, err := history.ListByTenant(context.Background(), "tenant-a", page.NextCursor, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Events) != 1 || page2.Events[0].OperationID != "operation-3" || page2.NextCursor != "" {
		t.Fatalf("page2=%+v", page2)
	}

	wrong, err := history.ListByTenant(context.Background(), "tenant-other", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(wrong.Events) != 0 {
		t.Fatalf("cross-tenant leak: %+v", wrong)
	}
}

func TestModeHistoryStoreSwitchesAuthoritativeSource(t *testing.T) {
	a5Store := deploymentaudit.NewMemoryStore()
	_, err := a5Store.Append(context.Background(), deploymentaudit.Document{
		SchemaVersion: deploymentaudit.SchemaVersion,
		EventID:       "11111111-1111-4111-8111-111111111111",
		SiteID:        "site-a",
		TenantID:      "tenant-a",
		OperationID:   "a5-op",
		OperationSeq:  1,
		Kind:          deploymentaudit.KindTransition,
		OccurredAt:    time.Unix(1700000000, 0).UTC(),
		Attribution:   deploymentaudit.Attribution{Origin: deploymentaudit.OriginUnknown},
	})
	if err != nil {
		t.Fatal(err)
	}
	med := &MemoryDeploymentHistory{Rows: []struct {
		Seq      int64
		TenantID string
		Raw      []byte
	}{
		{10, "tenant-a", sealedDeploymentRaw(t, A5KindTransition, 1)},
	}}
	active := false
	mode := &deploymentaudit.ModeHistoryStore{
		Mode:   "a5",
		A5:     a5Store,
		MedLog: med,
		GateActive: func(context.Context) (bool, error) {
			return active, nil
		},
	}
	before, err := mode.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Events) != 1 || before.Events[0].OperationID != "a5-op" {
		t.Fatalf("before=%+v", before)
	}
	active = true
	after, err := mode.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Events) != 1 || after.Events[0].OperationID != "operation-1" {
		t.Fatalf("after=%+v", after)
	}
}

func TestDocumentToAuditHistoryRejectsClinical(t *testing.T) {
	clinical := []byte(`{"schema_version":"pacs-ai-medlog/2","event_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","event_type":"inference-start","run_id":"job-1","event_time":"2026-12-17T20:00:00.000000Z","received_time":"2026-12-17T20:00:00.000000Z","tenant_id":"tenant-a","actor":{"type":{"system":"https://pacs-ai.co/medlog/actor-type","code":"system"}},"chain":{"seq":1,"prev_hash":"0000000000000000000000000000000000000000000000000000000000000000","hash":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}}`)
	if _, err := DocumentToAuditHistory(clinical); err == nil {
		t.Fatal("expected clinical rejection")
	}
}

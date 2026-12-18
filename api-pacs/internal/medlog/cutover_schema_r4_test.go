package medlog

import (
	"context"
	"errors"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
)

func boolPtr(v bool) *bool { return &v }

func TestInspectCutoverSchemaLegacyAbsent(t *testing.T) {
	store := NewMemoryCutoverStore()
	store.SchemaOK = false
	insp, err := store.InspectCutoverSchema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !insp.LegacyAbsent() || insp.Ready() || insp.Partial() {
		t.Fatalf("insp=%+v", insp)
	}
	ok, err := store.SchemaReady(context.Background())
	if err != nil || ok {
		t.Fatalf("legacy SchemaReady ok=%v err=%v", ok, err)
	}
}

func TestInspectCutoverSchemaPartialFailsClosed(t *testing.T) {
	store := NewMemoryCutoverStore()
	store.CutoverPresent = boolPtr(true)
	store.AdmissionPresent = boolPtr(false)
	insp, err := store.InspectCutoverSchema(context.Background())
	if err != nil || !insp.Partial() || !insp.CutoverPresent {
		t.Fatalf("insp=%+v err=%v", insp, err)
	}
	ok, err := store.SchemaReady(context.Background())
	if ok || err == nil || err.Error() != ReasonCutoverSchemaInconsistent {
		t.Fatalf("partial SchemaReady ok=%v err=%v", ok, err)
	}

	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-a", Now: func() time.Time { return time.Now().UTC() },
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("A5 must fail closed on partial schema")
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err == nil {
		t.Fatal("MedLog must fail closed on partial schema")
	}
	if _, err := svc.BeginQuiesce(context.Background(), "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"); err == nil ||
		err.Error() != ReasonCutoverSchemaInconsistent {
		t.Fatalf("BeginQuiesce: %v", err)
	}
}

func TestPartialSchemaActiveGatePreservesMedLogHistory(t *testing.T) {
	store := NewMemoryCutoverStore()
	store.CutoverPresent = boolPtr(true)
	store.AdmissionPresent = boolPtr(false)
	now := time.Now().UTC()
	store.GateBySite["site-a"] = CutoverGate{
		SiteID: "site-a", State: CutoverActive, Generation: 1, ActivatedAt: &now, UpdatedAt: now,
	}
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-a", Now: func() time.Time { return now },
	}
	useMedLog, err := svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || !useMedLog {
		t.Fatalf("active gate with missing admission must keep MedLog history: use=%v err=%v", useMedLog, err)
	}
	retired, err := svc.A5ForwarderRetired(context.Background())
	if err != nil || !retired {
		t.Fatalf("forwarder must retire: retired=%v err=%v", retired, err)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("mutations must stay blocked")
	}
}

func TestPartialSchemaRollbackReviewPreservesMedLogHistory(t *testing.T) {
	store := NewMemoryCutoverStore()
	store.CutoverPresent = boolPtr(true)
	store.AdmissionPresent = boolPtr(false)
	now := time.Now().UTC()
	store.GateBySite["site-a"] = CutoverGate{
		SiteID: "site-a", State: CutoverRollbackReview, Generation: 2, UpdatedAt: now,
		LastReasonCode: ReasonHistorySplit,
	}
	svc := &CutoverService{Store: store, SiteID: "site-a", Now: func() time.Time { return now }}
	useMedLog, err := svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || !useMedLog {
		t.Fatalf("rollback_review history: use=%v err=%v", useMedLog, err)
	}
}

func TestSchemaReadyFailsClosedOnDBError(t *testing.T) {
	store := NewMemoryCutoverStore()
	store.SchemaErr = errors.New("connection refused")
	if _, err := store.InspectCutoverSchema(context.Background()); err == nil {
		t.Fatal("expected inspect error")
	}
	ok, err := store.SchemaReady(context.Background())
	if ok || err == nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	svc := &CutoverService{Store: store, SiteID: "site-a"}
	allowErr := svc.AssertWriterAllowed(context.Background(), WriterA5)
	if allowErr == nil {
		t.Fatal("A5 must fail closed on DB error")
	}
	if allowErr.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("err=%v", allowErr)
	}
}

func TestUncertainAdmissionNeverTTLExpires(t *testing.T) {
	store := NewMemoryCutoverStore()
	now := time.Now().UTC()
	if err := store.AdmitDeploymentStart(context.Background(), "op-u", WriterA5, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmDeploymentStart(context.Background(), "op-u", WriterA5, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	later := now.Add(24 * time.Hour)
	open, err := store.HasOpenAdmission(context.Background(), later)
	if err != nil || !open {
		t.Fatalf("uncertain must survive TTL: open=%v err=%v", open, err)
	}
	adm, err := store.GetAdmission(context.Background(), "op-u")
	if err != nil || adm.Outcome != AdmissionOutcomeFirestoreUncertain || adm.CompletedAt != nil {
		t.Fatalf("adm=%+v err=%v", adm, err)
	}
}

func TestAbortDoesNotReleaseUncertainAdmission(t *testing.T) {
	store := NewMemoryCutoverStore()
	now := time.Now().UTC()
	if err := store.AdmitDeploymentStart(context.Background(), "op-a", WriterA5, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmDeploymentStart(context.Background(), "op-a", WriterA5, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.AbortDeploymentStart(context.Background(), "op-a", now); err != nil {
		t.Fatal(err)
	}
	adm, err := store.GetAdmission(context.Background(), "op-a")
	if err != nil || adm.CompletedAt != nil || adm.Outcome != AdmissionOutcomeFirestoreUncertain {
		t.Fatalf("abort must leave uncertain open: %+v err=%v", adm, err)
	}
}

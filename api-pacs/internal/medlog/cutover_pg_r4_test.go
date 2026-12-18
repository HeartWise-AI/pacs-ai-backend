//go:build cutover_pg

package medlog

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
)

func restoreCutover000030(t *testing.T, db *sqlx.DB) {
	t.Helper()
	upSQL, err := os.ReadFile(migrationPath(t, "000030_deployment_audit_cutover.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(upSQL)); err != nil {
		t.Fatalf("restore 000030: %v", err)
	}
}

func TestCutoverPGSchemaLegacyBothAbsent(t *testing.T) {
	db := openCutoverPG(t)
	requireEmptyGates(t, db)
	requireEmptyA5(t, db)
	t.Cleanup(func() { restoreCutover000030(t, db) })
	if _, err := db.Exec(`DROP TABLE IF EXISTS deployment_audit_admission CASCADE`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE IF EXISTS deployment_audit_cutover CASCADE`); err != nil {
		t.Fatal(err)
	}
	store := &PostgresCutoverStore{DB: db}
	insp, err := store.InspectCutoverSchema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !insp.LegacyAbsent() {
		t.Fatalf("insp=%+v", insp)
	}
	ok, err := store.SchemaReady(context.Background())
	if err != nil || ok {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	svc := &CutoverService{Store: store, SiteID: "site-a"}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err != nil {
		t.Fatalf("legacy A5 must remain available: %v", err)
	}
}

func TestCutoverPGSchemaPartialCutoverOnly(t *testing.T) {
	db := openCutoverPG(t)
	requireEmptyGates(t, db)
	requireEmptyA5(t, db)
	t.Cleanup(func() { restoreCutover000030(t, db) })
	if _, err := db.Exec(`DROP TABLE IF EXISTS deployment_audit_admission CASCADE`); err != nil {
		t.Fatal(err)
	}
	store := &PostgresCutoverStore{DB: db}
	insp, err := store.InspectCutoverSchema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !insp.Partial() || !insp.CutoverPresent || insp.AdmissionPresent {
		t.Fatalf("insp=%+v", insp)
	}
	ok, err := store.SchemaReady(context.Background())
	if ok || err == nil || err.Error() != ReasonCutoverSchemaInconsistent {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: "site-partial-c", Now: func() time.Time { return time.Now().UTC() },
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("A5 must fail closed on partial schema")
	}
}

func TestCutoverPGSchemaPartialAdmissionOnly(t *testing.T) {
	db := openCutoverPG(t)
	requireEmptyGates(t, db)
	requireEmptyA5(t, db)
	t.Cleanup(func() { restoreCutover000030(t, db) })
	if _, err := db.Exec(`DROP TABLE IF EXISTS deployment_audit_cutover CASCADE`); err != nil {
		t.Fatal(err)
	}
	store := &PostgresCutoverStore{DB: db}
	insp, err := store.InspectCutoverSchema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !insp.Partial() || insp.CutoverPresent || !insp.AdmissionPresent {
		t.Fatalf("insp=%+v", insp)
	}
	ok, err := store.SchemaReady(context.Background())
	if ok || err == nil || err.Error() != ReasonCutoverSchemaInconsistent {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestCutoverPGPartialActiveGatePreservesMedLogHistory(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r43-active-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		restoreCutover000030(t, db)
		cleanCutoverSite(t, db, site)
		requireEmptyGates(t, db)
	})
	if _, err := db.Exec(`DROP TABLE IF EXISTS deployment_audit_admission CASCADE`); err != nil {
		t.Fatal(err)
	}

	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return time.Now().UTC() },
	}
	useMedLog, err := svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || !useMedLog {
		t.Fatalf("MedLog history must remain authoritative: use=%v err=%v", useMedLog, err)
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("A5 mutations blocked")
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterMedLog); err == nil {
		t.Fatal("MedLog mutations blocked without complete schema")
	}
	if _, err := svc.BeginQuiesce(context.Background(), uuid.NewString()); err == nil {
		t.Fatal("BeginQuiesce must refuse partial schema")
	}
}

func TestCutoverPGPartialRollbackReviewPreservesMedLogHistory(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r43-rr-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.EnterRollbackReview(context.Background(), site, ReasonHistorySplit, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		restoreCutover000030(t, db)
		cleanCutoverSite(t, db, site)
		requireEmptyGates(t, db)
	})
	if _, err := db.Exec(`DROP TABLE IF EXISTS deployment_audit_admission CASCADE`); err != nil {
		t.Fatal(err)
	}
	svc := &CutoverService{Store: store, SiteID: site, Now: func() time.Time { return time.Now().UTC() }}
	useMedLog, err := svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || !useMedLog {
		t.Fatalf("rollback_review history: use=%v err=%v", useMedLog, err)
	}
}

func TestCutoverPGSchemaReadFailureFailsClosed(t *testing.T) {
	db := openCutoverPG(t)
	store := &PostgresCutoverStore{DB: db}
	_ = db.Close()
	_, err := store.InspectCutoverSchema(context.Background())
	if err == nil {
		t.Fatal("closed DB must fail inspect")
	}
	ok, err := store.SchemaReady(context.Background())
	if ok || err == nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	svc := &CutoverService{Store: store, SiteID: "site-a"}
	allowErr := svc.AssertWriterAllowed(context.Background(), WriterA5)
	if allowErr == nil {
		t.Fatal("A5 must fail closed on read failure")
	}
	if allowErr.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("err=%v", allowErr)
	}
}

func TestCutoverPGUncertainAdmissionBlocksDowngradeAndQuiesce(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r41-unc-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	if err := store.AdmitDeploymentStart(context.Background(), "op-unc-pg", WriterA5, now, AdmissionLeaseTTL); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ConfirmDeploymentStart(context.Background(), "op-unc-pg", WriterA5, now, AdmissionLeaseTTL); err != nil {
		t.Fatal(err)
	}
	// Advance wall clock past lease — uncertain must remain open.
	later := now.Add(AdmissionLeaseTTL + time.Hour)
	open, err := store.HasOpenAdmission(context.Background(), later)
	if err != nil || !open {
		t.Fatalf("uncertain open=%v err=%v", open, err)
	}
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return later }, QuiesceTTL: time.Minute,
	}
	if _, err := svc.BeginQuiesce(context.Background(), uuid.NewString()); err == nil ||
		err.Error() != ReasonAdmissionInFlight {
		t.Fatalf("BeginQuiesce: %v", err)
	}
	downSQL, err := os.ReadFile(migrationPath(t, "000030_deployment_audit_cutover.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(downSQL)); err == nil {
		t.Fatal("downgrade must refuse open uncertain admission")
	} else if !strings.Contains(err.Error(), "open deployment admissions") {
		t.Fatalf("unexpected downgrade error: %v", err)
	}
	if err := store.ResolveAdmission(context.Background(), "op-unc-pg", later); err != nil {
		t.Fatal(err)
	}
	open, err = store.HasOpenAdmission(context.Background(), later)
	if err != nil || open {
		t.Fatalf("after resolve open=%v err=%v", open, err)
	}
}

//go:build cutover_pg

package medlog

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
)

func TestCutoverPGExpiredQuiesceAllowsA5StartAndAppend(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r33-a5-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	any, err := store.AnyNonInactiveGate(context.Background())
	if err != nil || any {
		t.Fatalf("expired quiesce must not fence AnyNonInactiveGate: any=%v err=%v", any, err)
	}

	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return time.Now().UTC() },
	}
	if err := svc.AssertWriterAllowed(context.Background(), WriterA5); err != nil {
		t.Fatalf("A5 must be allowed after expired quiesce: %v", err)
	}
	if err := store.AdmitDeploymentStart(context.Background(), "op-expired-a5", WriterA5, time.Now().UTC(), AdmissionLeaseTTL); err != nil {
		t.Fatal(err)
	}
	if err := store.CompleteDeploymentStart(context.Background(), "op-expired-a5", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// Direct A5 insert must succeed (trigger treats expired quiesce as inactive).
	_, err = db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), site, "op-expired-append-"+uuid.NewString()[:8],
		strings.Repeat("0", 64), strings.Repeat("a", 64),
	)
	if err != nil {
		t.Fatalf("A5 append after expired quiesce: %v", err)
	}
}

func TestCutoverPGExpiredQuiesceFreshBeginQuiesce(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r33-fq-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	oldToken := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, oldToken, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return time.Now().UTC() }, QuiesceTTL: time.Minute,
	}
	newToken := uuid.NewString()
	gate, err := svc.BeginQuiesce(context.Background(), newToken)
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverQuiescing || gate.QuiesceToken != newToken {
		t.Fatalf("fresh quiesce=%+v", gate)
	}
}

func TestCutoverPGPreflightExpiredNoSiteConflict(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r33-pf-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return now },
	}
	writesBefore := countCutoverWrites(t, db, site)
	report, err := svc.Preflight(context.Background(), WriterA5)
	if err != nil {
		t.Fatal(err)
	}
	if report.GateState != CutoverInactive {
		t.Fatalf("gateState=%s", report.GateState)
	}
	for _, code := range report.ReasonCodes {
		if code == ReasonSiteCutoverConflict {
			t.Fatalf("unexpected SITE_CUTOVER_CONFLICT: %+v", report.ReasonCodes)
		}
	}
	writesAfter := countCutoverWrites(t, db, site)
	if writesAfter != writesBefore {
		t.Fatalf("preflight mutated cutover row updated_at/state")
	}
	var state string
	if err := db.Get(&state, `SELECT state FROM deployment_audit_cutover WHERE site_id=$1`, site); err != nil {
		t.Fatal(err)
	}
	if state != CutoverQuiescing {
		t.Fatalf("persisted state must stay quiescing, got %s", state)
	}
}

func countCutoverWrites(t *testing.T, db *sqlx.DB, site string) time.Time {
	t.Helper()
	var updated time.Time
	if err := db.Get(&updated, `SELECT updated_at FROM deployment_audit_cutover WHERE site_id=$1`, site); err != nil {
		t.Fatal(err)
	}
	return updated
}

func TestCutoverPGTokenlessAbortExpiredAndUnexpired(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r33-ab-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}

	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return now },
	}
	_, err := svc.AbortQuiesce(context.Background(), "")
	if err == nil || err.Error() != ReasonQuiesceConflict {
		t.Fatalf("unexpired tokenless abort must fail, err=%v", err)
	}

	if _, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	// GetGate durably expires; tokenless AbortQuiesce then succeeds (inactive).
	aborted, err := svc.AbortQuiesce(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if aborted.State != CutoverInactive {
		t.Fatalf("aborted=%+v", aborted)
	}
}

func TestCutoverPGActivateBlockedPastExpiryWhileWaitingLock(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r33-act-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	holder, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, cutoverSitesLockKey); err != nil {
		t.Fatal(err)
	}

	var activateErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		store2 := &PostgresCutoverStore{DB: openSecondCutoverPG(t)}
		_, activateErr = store2.Activate(context.Background(), site, token, time.Now().UTC())
	}()

	time.Sleep(800 * time.Millisecond)
	_ = holder.Rollback()
	wg.Wait()
	if activateErr == nil || activateErr.Error() != ReasonQuiesceExpired {
		t.Fatalf("Activate after expiry while waiting lock: %v", activateErr)
	}
}

func TestCutoverPGActiveAndRollbackReviewNeverExpire(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r33-ne-" + uuid.NewString()[:8]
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
	if _, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	any, err := store.AnyNonInactiveGate(context.Background())
	if err != nil || !any {
		t.Fatalf("active must never expire: any=%v err=%v", any, err)
	}
	if err := (&CutoverService{Store: store, SiteID: site}).AssertWriterAllowed(context.Background(), WriterA5); err == nil {
		t.Fatal("A5 must stay fenced while active")
	}

	if _, err := store.EnterRollbackReview(context.Background(), site, ReasonHistorySplit, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	any, err = store.AnyNonInactiveGate(context.Background())
	if err != nil || !any {
		t.Fatalf("rollback_review must never expire: any=%v err=%v", any, err)
	}
}

func TestCutoverPGAdmissionStartBlocksQuiesceAndQuiesceBlocksStart(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r32-adm-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return time.Now().UTC() }, QuiesceTTL: time.Minute,
	}

	// Ordering 1: Admit first → BeginQuiesce/Activate refuse.
	if err := svc.AdmitDeploymentStart(context.Background(), "op-pg-admit", WriterA5); err != nil {
		t.Fatal(err)
	}
	token := uuid.NewString()
	_, err := svc.BeginQuiesce(context.Background(), token)
	if err == nil || err.Error() != ReasonAdmissionInFlight {
		t.Fatalf("BeginQuiesce: %v", err)
	}
	// Force quiescing while admission remains open; Activate must also refuse.
	now := time.Now().UTC()
	if _, err := db.Exec(`
		INSERT INTO deployment_audit_cutover (site_id, generation, state, quiesce_token, quiesce_expires_at, updated_at)
		VALUES ($1, 0, 'quiescing', CAST($2 AS uuid), $3, $4)
		ON CONFLICT (site_id) DO UPDATE
		   SET state = 'quiescing',
		       quiesce_token = EXCLUDED.quiesce_token,
		       quiesce_expires_at = EXCLUDED.quiesce_expires_at,
		       updated_at = EXCLUDED.updated_at`,
		site, token, now.Add(time.Minute), now,
	); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Activate(context.Background(), token)
	if err == nil || err.Error() != ReasonAdmissionInFlight {
		t.Fatalf("Activate with open admission: %v", err)
	}
	if err := svc.CompleteDeploymentStart(context.Background(), "op-pg-admit"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AbortQuiesce(context.Background(), site, token, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// Ordering 2: Quiesce first → Admit refused.
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	err = svc.AdmitDeploymentStart(context.Background(), "op-pg-refused", WriterA5)
	if err == nil || err.Error() != apiError.InferenceDeploymentAuditUnavailable {
		t.Fatalf("Admit after quiesce: %v", err)
	}
	open, err := store.HasOpenAdmission(context.Background(), time.Now().UTC())
	if err != nil || open {
		t.Fatalf("open=%v err=%v", open, err)
	}
}

func TestCutoverPGConfirmFailsAfterExpiredAdmission(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-r32-cnf-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site, Now: func() time.Time { return time.Now().UTC() }, QuiesceTTL: 10 * time.Minute,
	}
	opID := "op-pg-confirm-" + uuid.NewString()[:8]
	if err := svc.AdmitDeploymentStart(context.Background(), opID, WriterA5); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		UPDATE deployment_audit_admission
		   SET expires_at = clock_timestamp() - interval '1 second'
		 WHERE operation_id = $1 AND completed_at IS NULL`, opID); err != nil {
		t.Fatal(err)
	}
	_, err := svc.ConfirmDeploymentStart(context.Background(), opID, WriterA5)
	if err == nil || err.Error() != ReasonAdmissionExpired {
		t.Fatalf("Confirm after expiry: %v", err)
	}
	token := uuid.NewString()
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
}

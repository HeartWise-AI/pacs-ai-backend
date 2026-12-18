//go:build cutover_pg

package medlog

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/deploymentaudit"
)

func cutoverPGDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv(EnvCutoverPGDSN)
	if dsn == "" {
		t.Fatal("MEDLOG_IT_PG_DSN must be set for cutover_pg tests (CI / cutover_pg.sh)")
	}
	if err := ValidateDisposableCutoverDSN(dsn); err != nil {
		t.Fatal(err)
	}
	return dsn
}

func openCutoverPG(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := cutoverPGDSN(t)
	_ = stdlib.GetDefaultDriver()
	db, err := sqlx.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := RequireDisposableCutoverDB(context.Background(), db, dsn); err != nil {
		t.Fatal(err)
	}
	return db
}

func openSecondCutoverPG(t *testing.T) *sqlx.DB {
	t.Helper()
	return openCutoverPG(t)
}

func cleanCutoverSite(t *testing.T, db *sqlx.DB, siteID string) {
	t.Helper()
	requireDisposableDB(t, db)
	_, _ = db.Exec(`DELETE FROM medlog_deployment_intents WHERE site_id = $1`, siteID)
	_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE site_id = $1 AND event_type = 'deployment'`, siteID)
	// A5 outbox is append-only (BEFORE DELETE trigger); disable for synthetic cleanup.
	_, err := db.Exec(`ALTER TABLE deployment_audit_outbox DISABLE TRIGGER USER`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`DELETE FROM deployment_audit_outbox WHERE site_id = $1`, siteID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`ALTER TABLE deployment_audit_outbox ENABLE TRIGGER USER`)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`DELETE FROM deployment_audit_chain WHERE site_id = $1`, siteID)
	_, _ = db.Exec(`DELETE FROM deployment_audit_cutover WHERE site_id = $1`, siteID)
	_, _ = db.Exec(`DELETE FROM deployment_audit_admission`)
}

func requireDisposableDB(t *testing.T, db *sqlx.DB) {
	t.Helper()
	if err := RequireDisposableCutoverDB(context.Background(), db, cutoverPGDSN(t)); err != nil {
		t.Fatal(err)
	}
}

// requireEmptyA5 clears every A5 outbox/chain row so locked BeginQuiesce/Activate
// rechecks (which count all sites) can succeed.
func requireEmptyA5(t *testing.T, db *sqlx.DB) {
	t.Helper()
	resetA5Tables(t, db)
}

// requireEmptyGates clears every cutover gate so the single-non-inactive index
// and A5 global fence start from a clean inactive database.
func requireEmptyGates(t *testing.T, db *sqlx.DB) {
	t.Helper()
	requireDisposableDB(t, db)
	if _, err := db.Exec(`DELETE FROM deployment_audit_admission`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM deployment_audit_cutover`); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverPGSchemaAndStores(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-site-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	ok, err := store.SchemaReady(context.Background())
	if err != nil || !ok {
		t.Fatalf("cutover schema ready=%v err=%v", ok, err)
	}
	medOK, err := store.MedLogSchemaReady(context.Background())
	if err != nil || !medOK {
		t.Fatalf("medlog schema ready=%v err=%v", medOK, err)
	}

	now := time.Now().UTC()
	token := uuid.NewString()
	gate, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverQuiescing {
		t.Fatalf("gate=%+v", gate)
	}

	// Concurrent activate with wrong token fails (conditional UPDATE).
	db2 := openSecondCutoverPG(t)
	store2 := &PostgresCutoverStore{DB: db2}
	if _, err := store2.Activate(context.Background(), site, uuid.NewString(), now); err == nil {
		t.Fatal("expected activate conflict")
	}
	activated, err := store.Activate(context.Background(), site, token, now)
	if err != nil {
		t.Fatal(err)
	}
	if activated.State != CutoverActive || activated.Generation != 1 {
		t.Fatalf("activated=%+v", activated)
	}

	history := &DeploymentHistoryStore{DB: db, SiteID: site}
	page, err := history.ListByTenant(context.Background(), "tenant-none", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 0 {
		t.Fatalf("page=%+v", page)
	}
}

func TestCutoverPGA5TriggerFenceAcrossConnections(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-fence-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}

	// Stale/pre-A7.4 writer path: raw INSERT on a second connection must hit the trigger.
	_, err := db2.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), site, "op-1-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("a", 64),
	)
	if err == nil || !strings.Contains(err.Error(), "A5_WRITER_FENCED") {
		t.Fatalf("expected A5_WRITER_FENCED, got %v", err)
	}

	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	_, err = db2.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), site, "op-2-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("b", 64),
	)
	if err == nil || !strings.Contains(err.Error(), "A5_WRITER_FENCED") {
		t.Fatalf("expected A5_WRITER_FENCED after activate, got %v", err)
	}
}

func TestCutoverPGConcurrentQuiesceOnlyOneWins(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-q-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()

	conns := make([]*sqlx.DB, 8)
	for i := range conns {
		conns[i] = openSecondCutoverPG(t)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(conn *sqlx.DB) {
			defer wg.Done()
			store := &PostgresCutoverStore{DB: conn}
			_, err := store.BeginQuiesce(context.Background(), site, uuid.NewString(), now, time.Minute)
			errs <- err
		}(conns[i])
	}
	wg.Wait()
	close(errs)
	ok, fail := 0, 0
	for err := range errs {
		if err == nil {
			ok++
		} else {
			fail++
		}
	}
	if ok != 1 || fail != 7 {
		t.Fatalf("ok=%d fail=%d", ok, fail)
	}
}

func TestCutoverPGAtomicRollbackVsConcurrentMedLogWrite(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-rb-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	requireEmptyDeploymentEvidence(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()

	store := &PostgresCutoverStore{DB: db}
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}

	// Concurrent MedLog deployment insert on second connection while rollback clears.
	var insertErr, clearErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, insertErr = db2.Exec(`
			INSERT INTO medlog_outbox (
				event_id, tenant_id, event_type, run_id, event_time, producer,
				site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
				source, dedupe_key, request_digest
			) VALUES (
				$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
				$3, 'op-rb', 1, 'committed', $4,
				'{}'::jsonb, $5, $4
			)`,
			uuid.NewString(), "deploy:op:op-rb", site, strings.Repeat("c", 64), "dedupe-"+uuid.NewString(),
		)
	}()
	go func() {
		defer wg.Done()
		_, clearErr = store.ClearActiveWhenEmpty(context.Background(), site, now)
	}()
	wg.Wait()

	gate, err := store.GetGate(context.Background(), site)
	if err != nil {
		t.Fatal(err)
	}
	var outboxCount int
	if err := db.Get(&outboxCount, `SELECT COUNT(*) FROM medlog_outbox WHERE site_id=$1 AND event_type='deployment'`, site); err != nil {
		t.Fatal(err)
	}

	// Either MedLog write won (gate stays active/rollback_review path) or clear won with empty outbox.
	if insertErr == nil && outboxCount > 0 {
		if gate.State == CutoverInactive {
			t.Fatal("history split: MedLog row present but gate returned to inactive")
		}
		if clearErr == nil {
			t.Fatal("clear must not succeed when MedLog row exists")
		}
	}
	if clearErr == nil && gate.State == CutoverInactive && outboxCount != 0 {
		t.Fatal("clear succeeded with leftover MedLog rows")
	}
	_ = insertErr
}

func TestCutoverPGIntegrityIntentsBlockRollback(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-int-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	requireEmptyDeploymentEvidence(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		state string
		code  string
	}{
		{name: "quarantined", state: "quarantined", code: ""},
		{name: "retries_exhausted", state: "intent_persisted", code: "RETRIES_EXHAUSTED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _ = db.Exec(`DELETE FROM medlog_deployment_intents WHERE site_id=$1`, site)
			_, err := db.Exec(`
				INSERT INTO medlog_deployment_intents (
					intent_id, event_id, site_id, tenant_id, operation_id, operation_seq,
					fact_kind, payload_digest, state, document, dedupe_key, last_error_code
				) VALUES (
					$1, $2, $3, 'tenant-a', $4, 1, 'committed', $5, $6, '{}'::jsonb, $7, NULLIF($8, '')
				)`,
				uuid.NewString(), uuid.NewString(), site, "op-"+tc.name,
				strings.Repeat("d", 64), tc.state, "dedupe-"+tc.name, tc.code,
			)
			if err != nil {
				t.Fatal(err)
			}
			count, err := store.CountIntegrityConflictIntents(context.Background(), site)
			if err != nil || count < 1 {
				t.Fatalf("count=%d err=%v", count, err)
			}
			_, err = store.ClearActiveWhenEmpty(context.Background(), site, now)
			if err == nil || err.Error() != ReasonHistorySplit {
				t.Fatalf("clear err=%v", err)
			}
			gate, err := store.GetGate(context.Background(), site)
			if err != nil {
				t.Fatal(err)
			}
			if gate.State != CutoverActive {
				t.Fatalf("gate must stay active, got %+v", gate)
			}
		})
	}
}

func TestCutoverPGInactiveAllowsA5Insert(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-a5-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyGates(t, db)
	op := "op-ok-" + uuid.NewString()
	_, err := db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), site, op, strings.Repeat("0", 64), strings.Repeat("e", 64),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func insertA5OutboxTx(t *testing.T, tx *sqlx.Tx, siteID, opID string) {
	t.Helper()
	_, err := tx.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), siteID, opID, strings.Repeat("0", 64), strings.Repeat("a", 64),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCutoverPGOverlappingUnknownA5InsertBlocksBeginQuiesce(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-ov-unk-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	cleanCutoverSite(t, db, "unknown")
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	if _, err := db.Exec(`DELETE FROM deployment_audit_cutover`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := uuid.NewString()

	tx1, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx1.Rollback() }()
	insertA5OutboxTx(t, tx1, "unknown", "op-unk-ov-"+uuid.NewString())

	store2 := &PostgresCutoverStore{DB: db2}
	done := make(chan error, 1)
	go func() {
		_, err := store2.BeginQuiesce(context.Background(), site, token, now, time.Minute)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("BeginQuiesce must block on in-flight unknown A5 insert, returned early: %v", err)
	case <-time.After(400 * time.Millisecond):
	}

	if err := tx1.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if err == nil || err.Error() != ReasonA5NotReady {
		t.Fatalf("after unknown commit BeginQuiesce must reject, err=%v", err)
	}

	var state string
	err = db.Get(&state, `SELECT COALESCE(state, '') FROM deployment_audit_cutover WHERE site_id=$1`, site)
	if err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if state == CutoverActive || state == CutoverQuiescing {
		t.Fatalf("must not quiesce/activate with unknown A5 evidence, state=%q", state)
	}
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM deployment_audit_outbox WHERE site_id='unknown'`); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("unknown outbox count=%d", n)
	}
}

func TestCutoverPGOverlappingA5InsertBlocksBeginQuiesce(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-ov-a5-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()

	tx1, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx1.Rollback() }()
	insertA5OutboxTx(t, tx1, site, "op-ov-"+uuid.NewString())

	store2 := &PostgresCutoverStore{DB: db2}
	done := make(chan error, 1)
	go func() {
		_, err := store2.BeginQuiesce(context.Background(), site, token, now, time.Minute)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("BeginQuiesce must block on in-flight A5 insert, returned early: %v", err)
	case <-time.After(400 * time.Millisecond):
	}

	if err := tx1.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if err == nil || err.Error() != ReasonA5NotReady {
		t.Fatalf("after commit BeginQuiesce must see A5 row, err=%v", err)
	}

	var state string
	if err := db.Get(&state, `SELECT COALESCE(state, '') FROM deployment_audit_cutover WHERE site_id=$1`, site); err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	if state == CutoverActive {
		t.Fatal("must never activate with unverified A5 row")
	}
	var n int
	if err := db.Get(&n, `SELECT COUNT(*) FROM deployment_audit_outbox WHERE site_id=$1`, site); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("outbox count=%d", n)
	}
}

func TestCutoverPGOverlappingMedLogInsertBlocksClear(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-ov-ml-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}

	tx1, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx1.Rollback() }()
	_, err = tx1.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-ov-ml', 1, 'committed', $4,
			'{}'::jsonb, $5, $4
		)`,
		uuid.NewString(), "deploy:op:op-ov-ml", site, strings.Repeat("c", 64), "dedupe-"+uuid.NewString(),
	)
	if err != nil {
		t.Fatal(err)
	}

	store2 := &PostgresCutoverStore{DB: db2}
	done := make(chan error, 1)
	go func() {
		_, err := store2.ClearActiveWhenEmpty(context.Background(), site, now)
		done <- err
	}()

	select {
	case err := <-done:
		t.Fatalf("ClearActiveWhenEmpty must block on in-flight MedLog insert, returned early: %v", err)
	case <-time.After(400 * time.Millisecond):
	}

	if err := tx1.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if err == nil || err.Error() != ReasonHistorySplit {
		t.Fatalf("clear must return HistorySplit after seeing MedLog row, err=%v", err)
	}
	gate, err := store.GetGate(context.Background(), site)
	if err != nil {
		t.Fatal(err)
	}
	if gate.State == CutoverInactive {
		t.Fatal("must not clear to inactive while MedLog deployment row commits")
	}
}

func TestCutoverPGUnknownSiteFencedWhenAnyGateNonInactive(t *testing.T) {
	db := openCutoverPG(t)
	site := "site-a-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	cleanCutoverSite(t, db, "unknown")
	// Unknown/blank fence looks at ANY non-inactive gate, so clear leftovers
	// from earlier parallel-safe but sequential cutover_pg cases.
	if _, err := db.Exec(`DELETE FROM deployment_audit_cutover`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}

	_, err := db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, 'unknown', 'tenant-a', $2, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $3, $4
		)`,
		uuid.NewString(), "op-unk-ok-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("e", 64),
	)
	if err != nil {
		t.Fatalf("unknown site must insert while all gates inactive: %v", err)
	}
	// Locked A5 recheck counts every outbox row; clear before quiescing site-a.
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)

	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, 'unknown', 'tenant-a', $2, 1, 'deployment.transition',
			now(), '{}'::jsonb, 2, $3, $4
		)`,
		uuid.NewString(), "op-unk-fence-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("f", 64),
	)
	if err == nil || !strings.Contains(err.Error(), "A5_WRITER_FENCED") {
		t.Fatalf("expected A5_WRITER_FENCED for unknown during quiesce, got %v", err)
	}

	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, '   ', 'tenant-a', $2, 1, 'deployment.transition',
			now(), '{}'::jsonb, 3, $3, $4
		)`,
		uuid.NewString(), "op-blank-fence-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("g", 64),
	)
	if err == nil || !strings.Contains(err.Error(), "A5_WRITER_FENCED") {
		t.Fatalf("expected A5_WRITER_FENCED for blank site_id while active, got %v", err)
	}
}

func TestCutoverPGPreflightExpiredQuiesceZeroWrites(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-pf-ro-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(`
		UPDATE deployment_audit_cutover
		   SET quiesce_expires_at = $2
		 WHERE site_id = $1`, site, now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	svc := &CutoverService{
		Store: store,
		A5:    &deploymentaudit.PreflightInspector{DB: db},
		SiteID: site,
		Now:    func() time.Time { return now },
	}
	report, err := svc.Preflight(context.Background(), WriterA5)
	if err != nil {
		t.Fatal(err)
	}
	if report.GateState != CutoverInactive {
		t.Fatalf("effective gate=%s", report.GateState)
	}

	var persisted string
	if err := db.Get(&persisted, `SELECT state FROM deployment_audit_cutover WHERE site_id=$1`, site); err != nil {
		t.Fatal(err)
	}
	if persisted != CutoverQuiescing {
		t.Fatalf("Preflight must not expire gate in DB, persisted=%s", persisted)
	}

	snap, err := svc.GateSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.State != CutoverInactive {
		t.Fatalf("snapshot=%+v", snap)
	}
	if err := db.Get(&persisted, `SELECT state FROM deployment_audit_cutover WHERE site_id=$1`, site); err != nil {
		t.Fatal(err)
	}
	if persisted != CutoverQuiescing {
		t.Fatalf("GateSnapshot must not write, persisted=%s", persisted)
	}
}

func resetA5Tables(t *testing.T, db *sqlx.DB) {
	t.Helper()
	requireDisposableDB(t, db)
	if _, err := db.Exec(`ALTER TABLE deployment_audit_outbox DISABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`TRUNCATE deployment_audit_outbox RESTART IDENTITY`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE deployment_audit_outbox ENABLE TRIGGER USER`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`TRUNCATE deployment_audit_chain`); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightPGOtherSiteAndRepeatableRead(t *testing.T) {
	db := openCutoverPG(t)
	resetA5Tables(t, db)
	requireEmptyGates(t, db)
	selected := "pg-pf-" + uuid.NewString()[:8]
	other := "pg-other-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, selected)
	cleanCutoverSite(t, db, other)

	_, err := db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), other, "op-other-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("f", 64),
	)
	if err != nil {
		t.Fatal(err)
	}

	inspector := &deploymentaudit.PreflightInspector{DB: db}
	report, err := inspector.InspectSite(context.Background(), selected)
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready {
		t.Fatal("other-site evidence must block")
	}
	found := false
	for _, code := range report.ReasonCodes {
		if code == deploymentaudit.ReasonOtherSiteEvidence {
			found = true
		}
	}
	if !found {
		t.Fatalf("codes=%v", report.ReasonCodes)
	}

	// Empty selected site with no other evidence → ready.
	resetA5Tables(t, db)
	report, err = inspector.InspectSite(context.Background(), selected)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Ready {
		t.Fatalf("report=%+v", report)
	}

	// Advanced chain head with empty outbox blocks.
	_, err = db.Exec(`
		INSERT INTO deployment_audit_chain (site_id, last_seq, last_hash, updated_at)
		VALUES ($1, 3, $2, now())`, selected, strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	report, err = inspector.InspectSite(context.Background(), selected)
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready {
		t.Fatal("advanced chain must block")
	}

	// Tx options: open a REPEATABLE READ read-only tx the same way production does.
	tx, err := db.BeginTxx(context.Background(), &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
}

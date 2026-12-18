//go:build cutover_pg

package medlog

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/deploymentaudit"
)

func migrationPath(t *testing.T, name string) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	return filepath.Join(filepath.Dir(file), "../../infrastructures/database/postgresql/migrations", name)
}

func TestCutoverPGRejectsMissingDestructiveOptIn(t *testing.T) {
	dsn := os.Getenv(EnvCutoverPGDSN)
	if dsn == "" {
		t.Fatal("MEDLOG_IT_PG_DSN must be set")
	}
	prev := os.Getenv(EnvAllowDestructiveCutoverPG)
	t.Cleanup(func() { _ = os.Setenv(EnvAllowDestructiveCutoverPG, prev) })
	_ = os.Setenv(EnvAllowDestructiveCutoverPG, "")

	// Real entry path used by openCutoverPG / cutoverPGDSN before any SQL.
	if err := ValidateDisposableCutoverDSN(dsn); err == nil {
		t.Fatal("missing opt-in must fail before open")
	}
	_ = os.Setenv(EnvAllowDestructiveCutoverPG, "1")
	_ = stdlib.GetDefaultDriver()
	db, err := sqlx.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	_ = os.Setenv(EnvAllowDestructiveCutoverPG, "")
	if err := RequireDisposableCutoverDB(context.Background(), db, dsn); err == nil {
		t.Fatal("RequireDisposableCutoverDB without opt-in must fail")
	}
	if err := AssertSafeToBootstrapCutoverPG(context.Background(), db, dsn); err == nil {
		t.Fatal("AssertSafeToBootstrapCutoverPG without opt-in must fail")
	}
}

func TestCutoverPGRejectsUnmarkedRealDatabase(t *testing.T) {
	admin := openCutoverPG(t)
	suffix := uuid.NewString()[:8]
	dbName := "cutover_pg_u" + suffix
	for _, r := range dbName {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			t.Fatalf("unsafe temp db name %s", dbName)
		}
	}
	if _, err := admin.Exec("CREATE DATABASE " + dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)")
	})

	base := cutoverPGDSN(t)
	unmarkedDSN := rewritePostgresDBName(t, base, dbName)
	_ = stdlib.GetDefaultDriver()
	db, err := sqlx.Open("pgx", unmarkedDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE public.keep_out (id int)`); err != nil {
		t.Fatal(err)
	}
	if err := RequireDisposableCutoverDB(context.Background(), db, unmarkedDSN); err == nil {
		t.Fatal("unmarked database must fail RequireDisposableCutoverDB")
	}
	t.Setenv(EnvProvisionDisposableMarker, "1")
	if err := AssertSafeToBootstrapCutoverPG(context.Background(), db, unmarkedDSN); err == nil {
		t.Fatal("non-empty unmarked database must refuse bootstrap")
	}
}

func TestCutoverPGRejectsEmptyPublicWithOtherSchemaTables(t *testing.T) {
	admin := openCutoverPG(t)
	dbName := "cutover_pg_o" + uuid.NewString()[:8]
	for _, r := range dbName {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			t.Fatalf("unsafe temp db name %s", dbName)
		}
	}
	if _, err := admin.Exec("CREATE DATABASE " + dbName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)")
	})
	unmarkedDSN := rewritePostgresDBName(t, cutoverPGDSN(t), dbName)
	_ = stdlib.GetDefaultDriver()
	db, err := sqlx.Open("pgx", unmarkedDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE SCHEMA app_data; CREATE TABLE app_data.patients (id int)`); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvProvisionDisposableMarker, "1")
	if err := AssertSafeToBootstrapCutoverPG(context.Background(), db, unmarkedDSN); err == nil {
		t.Fatal("empty public with other-schema tables must refuse bootstrap")
	}
	t.Setenv(EnvProvisionDisposableMarker, "")
	if err := AssertSafeToBootstrapCutoverPG(context.Background(), db, unmarkedDSN); err == nil {
		t.Fatal("inherited unmarked DB must refuse without PROVISION_MARKER")
	}
	var publicTables, markerTables int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public'`).Scan(&publicTables); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema='public' AND table_name=$1`, disposableMarkerTable).Scan(&markerTables); err != nil {
		t.Fatal(err)
	}
	if publicTables != 0 || markerTables != 0 {
		t.Fatalf("bootstrap must leave DB unmodified public=%d marker=%d", publicTables, markerTables)
	}
	var patients int
	if err := db.QueryRow(`SELECT COUNT(*) FROM app_data.patients`).Scan(&patients); err != nil {
		t.Fatal(err)
	}
	if patients != 0 {
		t.Fatal("app_data.patients must remain untouched")
	}
}

func rewritePostgresDBName(t *testing.T, dsn, dbName string) string {
	t.Helper()
	if strings.Contains(dsn, "://") {
		before, after, ok := strings.Cut(dsn, "?")
		path := before
		query := ""
		if ok {
			query = "?" + after
		}
		idx := strings.LastIndex(path, "/")
		if idx < 0 {
			t.Fatal("dsn missing database path")
		}
		return path[:idx+1] + dbName + query
	}
	parts := strings.Fields(dsn)
	out := make([]string, 0, len(parts))
	replaced := false
	for _, part := range parts {
		if strings.HasPrefix(part, "dbname=") {
			out = append(out, "dbname="+dbName)
			replaced = true
			continue
		}
		out = append(out, part)
	}
	if !replaced {
		out = append(out, "dbname="+dbName)
	}
	return strings.Join(out, " ")
}

func TestCutoverPGWrongSiteA5FencedWhenAnyGateNonInactive(t *testing.T) {
	db := openCutoverPG(t)
	site := "site-a-" + uuid.NewString()[:8]
	other := "site-b-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	cleanCutoverSite(t, db, other)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, siteID := range []string{other, "UNKNOWN", " unknown "} {
		_, err := db.Exec(`
			INSERT INTO deployment_audit_outbox (
				event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
				occurred_at, document, chain_seq, prev_hash, hash
			) VALUES (
				$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
				now(), '{}'::jsonb, 1, $4, $5
			)`,
			uuid.NewString(), siteID, "op-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("a", 64),
		)
		if err == nil || !strings.Contains(err.Error(), "A5_WRITER_FENCED") {
			t.Fatalf("site_id=%s expected A5_WRITER_FENCED, got %v", siteID, err)
		}
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	_, err := db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), other, "op-"+uuid.NewString(), strings.Repeat("0", 64), strings.Repeat("b", 64),
	)
	if err == nil || !strings.Contains(err.Error(), "A5_WRITER_FENCED") {
		t.Fatalf("wrong site during active: %v", err)
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-wrong-site', 1, 'committed', $4,
			'{}'::jsonb, $5, $4
		)`,
		uuid.NewString(), "deploy:op:op-wrong-site", other, strings.Repeat("c", 64), "dedupe-"+uuid.NewString(),
	)
	if err == nil || !strings.Contains(err.Error(), "MEDLOG_WRITER_FENCED") {
		t.Fatalf("MedLog wrong site must fence, err=%v", err)
	}
}

func requireEmptyDeploymentEvidence(t *testing.T, db *sqlx.DB) {
	t.Helper()
	requireDisposableDB(t, db)
	if _, err := db.Exec(`DELETE FROM medlog_deployment_intents`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM medlog_outbox WHERE event_type = 'deployment'`); err != nil {
		t.Fatal(err)
	}
}

func TestCutoverPGOverlappingIntentVsRollbackBothOrderings(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-intent-" + uuid.NewString()[:8]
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

	t.Run("intent_first", func(t *testing.T) {
		tx1, err := db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx1.Rollback() }()
		_, err = tx1.Exec(`
			INSERT INTO medlog_deployment_intents (
				intent_id, event_id, site_id, tenant_id, operation_id, operation_seq,
				fact_kind, payload_digest, state, document, dedupe_key
			) VALUES (
				$1, $2, $3, 'tenant-a', 'op-intent-first', 1, 'committed', $4, 'intent_persisted', '{}'::jsonb, $5
			)`,
			uuid.NewString(), uuid.NewString(), site, strings.Repeat("d", 64), "dedupe-"+uuid.NewString(),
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
			t.Fatalf("rollback must block on open intent tx: %v", err)
		case <-time.After(400 * time.Millisecond):
		}
		if err := tx1.Commit(); err != nil {
			t.Fatal(err)
		}
		err = <-done
		if err == nil || err.Error() != ReasonHistorySplit {
			t.Fatalf("rollback must see intent, err=%v", err)
		}
		gate, err := store.GetGate(context.Background(), site)
		if err != nil {
			t.Fatal(err)
		}
		if gate.State == CutoverInactive {
			t.Fatal("gate must not clear to inactive with intent evidence")
		}
	})

	t.Run("rollback_first", func(t *testing.T) {
		cleanCutoverSite(t, db, site)
		requireEmptyA5(t, db)
		requireEmptyGates(t, db)
		requireEmptyDeploymentEvidence(t, db)
		token2 := uuid.NewString()
		if _, err := store.BeginQuiesce(context.Background(), site, token2, now, time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Activate(context.Background(), site, token2, now); err != nil {
			t.Fatal(err)
		}

		txClear, err := db2.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = txClear.Rollback() }()
		if _, err := txClear.ExecContext(context.Background(), sqlCutoverAdvisoryLock, cutoverSitesLockKey); err != nil {
			t.Fatal(err)
		}
		if _, err := txClear.ExecContext(context.Background(), sqlCutoverAdvisoryLock, cutoverSiteLockKey(site)); err != nil {
			t.Fatal(err)
		}
		clearCompiled, clearArgs, err := sqlx.Named(sqlCutoverClearActiveEmpty, map[string]interface{}{
			"site_id": site, "now": now,
		})
		if err != nil {
			t.Fatal(err)
		}
		clearCompiled = db2.Rebind(clearCompiled)
		rows, err := txClear.QueryxContext(context.Background(), clearCompiled, clearArgs...)
		if err != nil {
			t.Fatalf("clear under lock: %v", err)
		}
		if !rows.Next() {
			_ = rows.Close()
			t.Fatal("expected clear to return a row while holding locks")
		}
		_ = rows.Close()

		done := make(chan error, 1)
		go func() {
			_, err := db.Exec(`
				INSERT INTO medlog_deployment_intents (
					intent_id, event_id, site_id, tenant_id, operation_id, operation_seq,
					fact_kind, payload_digest, state, document, dedupe_key
				) VALUES (
					$1, $2, $3, 'tenant-a', 'op-intent-second', 1, 'committed', $4, 'intent_persisted', '{}'::jsonb, $5
				)`,
				uuid.NewString(), uuid.NewString(), site, strings.Repeat("e", 64), "dedupe-"+uuid.NewString(),
			)
			done <- err
		}()
		select {
		case err := <-done:
			t.Fatalf("intent insert must block while rollback holds locks: %v", err)
		case <-time.After(400 * time.Millisecond):
		}
		if err := txClear.Commit(); err != nil {
			t.Fatal(err)
		}
		err = <-done
		if err == nil || !strings.Contains(err.Error(), "MEDLOG_WRITER_FENCED") {
			t.Fatalf("intent after inactive must fence, err=%v", err)
		}
		var n int
		if err := db.Get(&n, `SELECT COUNT(*) FROM medlog_deployment_intents WHERE site_id=$1`, site); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("no intent row may commit after rollback, n=%d", n)
		}
	})
}

func TestCutoverPGHistorySkipsUnsealedAndRejected(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-hist-" + uuid.NewString()[:8]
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

	raw1 := sealedDeploymentRaw(t, A5KindTransition, 1)
	raw3 := sealedDeploymentRaw(t, A5KindTransition, 3)
	rawPending := sealedDeploymentRaw(t, A5KindTransition, 2)
	var seqSealed1, seqRejected, seqPending, seqSealedAfter int64
	err := db.QueryRow(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-1', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, CAST($6 AS jsonb), $7, 1, $8
		) RETURNING seq`,
		uuid.NewString(), "deploy:op:op-hist-1", site, strings.Repeat("c", 64),
		"dedupe-1", string(raw1), strings.Repeat("ab", 32), GenesisHash,
	).Scan(&seqSealed1)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRow(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash, rejected_at
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-2', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, NULL, NULL, NULL, NULL, now()
		) RETURNING seq`,
		uuid.NewString(), "deploy:op:op-hist-2", site, strings.Repeat("c", 64), "dedupe-2",
	).Scan(&seqRejected)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRow(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-pending', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, NULL, NULL, NULL, NULL
		) RETURNING seq`,
		uuid.NewString(), "deploy:op:op-hist-pending", site, strings.Repeat("c", 64), "dedupe-pending",
	).Scan(&seqPending)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRow(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-3', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, CAST($6 AS jsonb), $7, 3, $8
		) RETURNING seq`,
		uuid.NewString(), "deploy:op:op-hist-3", site, strings.Repeat("c", 64),
		"dedupe-3", string(raw3), strings.Repeat("cd", 32), GenesisHash,
	).Scan(&seqSealedAfter)
	if err != nil {
		t.Fatal(err)
	}
	if !(seqSealed1 < seqRejected && seqRejected < seqPending && seqPending < seqSealedAfter) {
		t.Fatalf("unexpected seq order %d %d %d %d", seqSealed1, seqRejected, seqPending, seqSealedAfter)
	}

	hist := &DeploymentHistoryStore{DB: db, SiteID: site}
	page, err := hist.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	// Horizon caps below pending: sealed-after-pending must not appear yet;
	// rejected never blocks; cursor must not advance past pending.
	if len(page.Events) != 1 {
		t.Fatalf("events=%d want 1 (horizon before pending)", len(page.Events))
	}
	if page.NextCursor != "" && page.NextCursor >= fmt.Sprintf("%d", seqPending) {
		t.Fatalf("cursor %q must stay below pending seq %d", page.NextCursor, seqPending)
	}
	cursor := page.NextCursor
	if cursor == "" {
		cursor = fmt.Sprintf("%d", seqSealed1)
	}
	page2, err := hist.ListByTenant(context.Background(), "tenant-a", cursor, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Events) != 0 {
		t.Fatalf("page after cursor must wait for pending seal, got %d", len(page2.Events))
	}

	_, err = db.Exec(`
		UPDATE medlog_outbox
		   SET document = CAST($1 AS jsonb), hash = $2, chain_seq = 2, prev_hash = $3
		 WHERE seq = $4`,
		string(rawPending), strings.Repeat("ef", 32), GenesisHash, seqPending,
	)
	if err != nil {
		t.Fatal(err)
	}
	page3, err := hist.ListByTenant(context.Background(), "tenant-a", cursor, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page3.Events) != 2 {
		t.Fatalf("after seal expect pending+later sealed, got %d", len(page3.Events))
	}
	full, err := hist.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Events) != 3 {
		t.Fatalf("full page expect 3 sealed rows, got %d", len(full.Events))
	}
	cleanCutoverSite(t, db, site)
}

func TestCutoverPGMixedCaseSiteIDHistory(t *testing.T) {
	db := openCutoverPG(t)
	mixed := "Site-Mixed-01"
	normalized, err := NormalizeCutoverSiteID(mixed)
	if err != nil {
		t.Fatal(err)
	}
	cleanCutoverSite(t, db, normalized)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	if _, err := db.Exec(`DELETE FROM medlog_deployment_intents`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM medlog_outbox WHERE event_type='deployment'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM medlog_chain`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := uuid.NewString()
	svc := &CutoverService{
		Store:  &PostgresCutoverStore{DB: db},
		A5:     &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: mixed,
		Now:    func() time.Time { return now },
	}
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Activate(context.Background(), token); err != nil {
		t.Fatal(err)
	}
	raw := sealedDeploymentRaw(t, A5KindTransition, 1)
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-mixed', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, CAST($6 AS jsonb), $7, 1, $8
		)`,
		uuid.NewString(), "deploy:op:op-mixed", normalized, strings.Repeat("c", 64),
		"dedupe-mixed", string(raw), strings.Repeat("ab", 32), GenesisHash,
	)
	if err != nil {
		t.Fatal(err)
	}
	hist := &DeploymentHistoryStore{DB: db, SiteID: mixed}
	page, err := hist.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 {
		t.Fatalf("mixed-case site history empty: events=%d", len(page.Events))
	}
	wrong := &DeploymentHistoryStore{DB: db, SiteID: "Other-Site-99"}
	miss, err := wrong.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(miss.Events) != 0 {
		t.Fatalf("wrong site must not see events, got %d", len(miss.Events))
	}
}

func TestCutoverPGUnsetSiteHistoryAndForwarder(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-unset-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	svc := &CutoverService{Store: store, A5: &deploymentaudit.MemoryPreflight{SchemaPresent: true}, SiteID: ""}

	useMedLog, err := svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || useMedLog {
		t.Fatalf("inactive DB must keep A5 history, useMedLog=%v err=%v", useMedLog, err)
	}
	retired, err := svc.A5ForwarderRetired(context.Background())
	if err != nil || retired {
		t.Fatalf("forwarder must stay when gate inactive, retired=%v err=%v", retired, err)
	}

	mode := &deploymentaudit.ModeHistoryStore{
		Mode: WriterMedLog,
		GateActive: func(ctx context.Context) (bool, error) {
			return svc.AuthoritativeMedLogHistory(ctx)
		},
	}
	active, err := mode.GateActive(context.Background())
	if err != nil || active {
		t.Fatalf("env=medlog + inactive must use A5, active=%v err=%v", active, err)
	}

	now := time.Now().UTC()
	token := uuid.NewString()
	svc.SiteID = site
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	svc.SiteID = ""
	useMedLog, err = svc.AuthoritativeMedLogHistory(context.Background())
	if err != nil || !useMedLog {
		t.Fatalf("unset site with active gate must route MedLog, useMedLog=%v err=%v", useMedLog, err)
	}
	retired, err = svc.A5ForwarderRetired(context.Background())
	if err != nil || !retired {
		t.Fatalf("forwarder must retire after durable active, retired=%v err=%v", retired, err)
	}
}

func TestCutoverPGChainVerifyBothDirectionsAndManyTenants(t *testing.T) {
	db := openCutoverPG(t)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	_, _ = db.Exec(`DELETE FROM medlog_chain`)
	_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE event_type='deployment'`)

	tenantMissing := "tenant-missing-" + uuid.NewString()[:8]
	_, err := db.Exec(`INSERT INTO medlog_chain (tenant_id, last_seq, last_hash) VALUES ($1, 3, $2)`,
		tenantMissing, strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err == nil {
		t.Fatal("advanced chain without docs must fail")
	}
	_, _ = db.Exec(`DELETE FROM medlog_chain WHERE tenant_id=$1`, tenantMissing)

	tenantOrphan := "tenant-orphan-" + uuid.NewString()[:8]
	raw := sealedDeploymentRaw(t, A5KindTransition, 1)
	site := "pg-chain-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, $2, 'deployment', $3, now(), 'api-pacs',
			$4, 'op-orphan', 1, 'committed', $5,
			'{}'::jsonb, $6, $5, CAST($7 AS jsonb), $8, 1, $9
		)`,
		uuid.NewString(), tenantOrphan, "deploy:op:op-orphan", site, strings.Repeat("c", 64),
		"dedupe-orphan", string(raw), strings.Repeat("ab", 32), GenesisHash,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err == nil {
		t.Fatal("outbox without chain head must fail")
	}
	_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE tenant_id=$1`, tenantOrphan)
	_, _ = db.Exec(`DELETE FROM medlog_chain`)

	for i := 0; i < 40; i++ {
		tenant := fmt.Sprintf("tenant-bulk-%02d-%s", i, uuid.NewString()[:4])
		if i == 37 {
			_, err := db.Exec(`INSERT INTO medlog_chain (tenant_id, last_seq, last_hash) VALUES ($1, 2, $2)`,
				tenant, strings.Repeat("cd", 32))
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		_, err := db.Exec(`INSERT INTO medlog_chain (tenant_id, last_seq, last_hash) VALUES ($1, 0, $2)`,
			tenant, GenesisHash)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err == nil {
		t.Fatal("corruption on tenant #38 must fail readiness")
	}
	_, _ = db.Exec(`DELETE FROM medlog_chain`)
}

func TestCutoverPGDisabledFenceTriggerBlocksActivation(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-trig-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	now := time.Now().UTC()
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: site, Now: func() time.Time { return now },
	}
	token := uuid.NewString()
	if _, err := svc.BeginQuiesce(context.Background(), token); err != nil {
		t.Fatalf("BeginQuiesce with fences enabled: %v", err)
	}

	_, err := db.Exec(`ALTER TABLE medlog_deployment_intents DISABLE TRIGGER trigger_medlog_deployment_intents_cutover_gate`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`ALTER TABLE medlog_deployment_intents ENABLE TRIGGER trigger_medlog_deployment_intents_cutover_gate`)
		cleanCutoverSite(t, db, site)
		requireEmptyGates(t, db)
	})
	ok, err := store.FenceTriggersReady(context.Background())
	if err != nil || ok {
		t.Fatalf("disabled trigger must fail readiness ok=%v err=%v", ok, err)
	}
	_, err = svc.Activate(context.Background(), token)
	if err == nil || err.Error() != ReasonFenceTriggersMissing {
		t.Fatalf("Activate with disabled fence must fail, err=%v", err)
	}

	_, err = store.AbortQuiesce(context.Background(), site, token, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.BeginQuiesce(context.Background(), uuid.NewString())
	if err == nil || err.Error() != ReasonFenceTriggersMissing {
		t.Fatalf("BeginQuiesce with disabled fence must fail, err=%v", err)
	}
}

func TestCutoverPGDowngradeGuardedAndReapply(t *testing.T) {
	db := openCutoverPG(t)
	site := "pg-down-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}
	downSQL, err := os.ReadFile(migrationPath(t, "000030_deployment_audit_cutover.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	upSQL, err := os.ReadFile(migrationPath(t, "000030_deployment_audit_cutover.up.sql"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(downSQL)); err == nil {
		t.Fatal("downgrade must refuse while quiescing")
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(downSQL)); err == nil {
		t.Fatal("downgrade must refuse while active")
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-down', 1, 'committed', $4,
			'{}'::jsonb, $5, $4
		)`,
		uuid.NewString(), "deploy:op:op-down", site, strings.Repeat("c", 64), "dedupe-down",
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(downSQL)); err == nil {
		t.Fatal("downgrade must refuse with MedLog evidence")
	}
	_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE site_id=$1 AND event_type='deployment'`, site)
	_, err = store.EnterRollbackReview(context.Background(), site, ReasonHistorySplit, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(downSQL)); err == nil {
		t.Fatal("downgrade must refuse while rollback_review")
	}

	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	if _, err := db.Exec(`DELETE FROM medlog_deployment_intents`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM medlog_outbox WHERE event_type='deployment'`); err != nil {
		t.Fatal(err)
	}
	// Clinical-only medlog_chain must not block cutover downgrade.
	if _, err := db.Exec(`DELETE FROM medlog_chain`); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO medlog_chain (tenant_id, last_seq, last_hash) VALUES ($1, 9, $2)`,
		"tenant-clinical-only", strings.Repeat("c", 64))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM medlog_chain WHERE tenant_id=$1`, "tenant-clinical-only")
	})
	if _, err := db.Exec(string(downSQL)); err != nil {
		t.Fatalf("downgrade must succeed with clinical-only chain: %v", err)
	}
	if _, err := db.Exec(string(upSQL)); err != nil {
		t.Fatalf("reapply up: %v", err)
	}
	ok, err := store.FenceTriggersReady(context.Background())
	if err != nil || !ok {
		t.Fatalf("fences must return after reapply ok=%v err=%v", ok, err)
	}
	_, err = db.Exec(`
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1, $2, 'tenant-a', $3, 1, 'deployment.transition',
			now(), '{}'::jsonb, 1, $4, $5
		)`,
		uuid.NewString(), site, "op-reapply", strings.Repeat("0", 64), strings.Repeat("f", 64),
	)
	if err != nil {
		t.Fatal(err)
	}
}

func TestCutoverPGRejectsNoncanonicalSiteIDsAndRollbackIgnoresSpelling(t *testing.T) {
	db := openCutoverPG(t)
	site := "mhi"
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	if _, err := db.Exec(`DELETE FROM medlog_outbox WHERE event_type='deployment'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM medlog_deployment_intents`); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := uuid.NewString()
	store := &PostgresCutoverStore{DB: db}
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}

	for _, badSite := range []string{"MHI", " mhi ", "Mhi"} {
		_, err := db.Exec(`
			INSERT INTO medlog_outbox (
				event_id, tenant_id, event_type, run_id, event_time, producer,
				site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
				source, dedupe_key, request_digest
			) VALUES (
				$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
				$3, 'op-canon', 1, 'committed', $4,
				'{}'::jsonb, $5, $4
			)`,
			uuid.NewString(), "deploy:op:op-canon-"+uuid.NewString()[:8], badSite,
			strings.Repeat("c", 64), "dedupe-canon-"+uuid.NewString(),
		)
		if err == nil || !strings.Contains(err.Error(), "MEDLOG_WRITER_FENCED") {
			t.Fatalf("outbox site_id=%q must be rejected, err=%v", badSite, err)
		}
		_, err = db.Exec(`
			INSERT INTO medlog_deployment_intents (
				event_id, site_id, tenant_id, operation_id, operation_seq, fact_kind,
				payload_digest, state, document, dedupe_key
			) VALUES (
				$1, $2, 'tenant-a', 'op-canon-intent', 1, 'committed',
				$3, 'intent_persisted', '{}'::jsonb, $4
			)`,
			uuid.NewString(), badSite, strings.Repeat("c", 64), "dedupe-intent-"+uuid.NewString(),
		)
		if err == nil || !strings.Contains(err.Error(), "MEDLOG_WRITER_FENCED") {
			t.Fatalf("intent site_id=%q must be rejected, err=%v", badSite, err)
		}
	}

	_, err := db.Exec(`ALTER TABLE medlog_outbox DISABLE TRIGGER trigger_medlog_outbox_deployment_cutover_gate`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			'MHI', 'op-legacy', 1, 'committed', $3,
			'{}'::jsonb, $4, $3
		)`,
		uuid.NewString(), "deploy:op:op-legacy", strings.Repeat("c", 64), "dedupe-legacy",
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(`ALTER TABLE medlog_outbox ENABLE TRIGGER trigger_medlog_outbox_deployment_cutover_gate`)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE operation_id='op-legacy'`)
		_, _ = db.Exec(`ALTER TABLE medlog_outbox ENABLE TRIGGER trigger_medlog_outbox_deployment_cutover_gate`)
	})

	_, err = store.ClearActiveWhenEmpty(context.Background(), site, now)
	if err == nil || err.Error() != ReasonHistorySplit {
		t.Fatalf("ClearActiveWhenEmpty must see differently-spelled deployment row, err=%v", err)
	}
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: site, Now: func() time.Time { return now },
	}
	gate, err := svc.Rollback(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gate.State != CutoverRollbackReview {
		t.Fatalf("rollback must enter review when any deployment evidence exists, state=%s", gate.State)
	}
}

func TestCutoverPGClinicalTenantDiscovery(t *testing.T) {
	db := openCutoverPG(t)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	store := &PostgresCutoverStore{DB: db}
	_, _ = db.Exec(`DELETE FROM medlog_chain`)
	_, _ = db.Exec(`DELETE FROM medlog_outbox`)

	missing := "tenant-clin-missing-" + uuid.NewString()[:8]
	_, err := db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			document, hash, chain_seq, prev_hash, received_time
		) VALUES (
			$1, $2, 'human-output', $3, now(), 'api-pacs',
			'{}'::jsonb, $4, 1, $5, now()
		)`,
		uuid.NewString(), missing, "run-missing", strings.Repeat("ab", 32), GenesisHash,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err == nil {
		t.Fatal("clinical-only sealed history without chain head must fail readiness")
	}
	_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE tenant_id=$1`, missing)

	valid := "tenant-clin-valid-" + uuid.NewString()[:8]
	_, err = db.Exec(`INSERT INTO medlog_chain (tenant_id, last_seq, last_hash) VALUES ($1, 0, $2)`,
		valid, GenesisHash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err != nil {
		t.Fatalf("valid clinical-only genesis chain must pass: %v", err)
	}
	_, _ = db.Exec(`DELETE FROM medlog_chain WHERE tenant_id=$1`, valid)

	site := "pg-clin-mix-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyGates(t, db)
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := store.BeginQuiesce(context.Background(), site, token, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Activate(context.Background(), site, token, now); err != nil {
		t.Fatal(err)
	}
	mixed := "tenant-clin-mix-" + uuid.NewString()[:8]
	raw := sealedDeploymentRaw(t, A5KindTransition, 1)
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, $2, 'deployment', $3, now(), 'api-pacs',
			$4, 'op-mix', 1, 'committed', $5,
			'{}'::jsonb, $6, $5, CAST($7 AS jsonb), $8, 1, $9
		)`,
		uuid.NewString(), mixed, "deploy:op:op-mix", site, strings.Repeat("c", 64),
		"dedupe-mix", string(raw), strings.Repeat("ab", 32), GenesisHash,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			document, hash, chain_seq, prev_hash, received_time
		) VALUES (
			$1, $2, 'human-output', $3, now(), 'api-pacs',
			'{}'::jsonb, $4, 2, $5, now()
		)`,
		uuid.NewString(), mixed, "run-mix-clin", strings.Repeat("cd", 32), strings.Repeat("ab", 32),
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err == nil {
		t.Fatal("mixed clinical+deployment without matching chain head must fail")
	}
	_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE tenant_id=$1`, mixed)
	cleanCutoverSite(t, db, site)
	requireEmptyGates(t, db)

	_, _ = db.Exec(`DELETE FROM medlog_chain`)
	_, _ = db.Exec(`DELETE FROM medlog_outbox`)
	for i := 0; i < 40; i++ {
		tenant := fmt.Sprintf("tenant-clin-bulk-%02d-%s", i, uuid.NewString()[:4])
		if i == 37 {
			_, err := db.Exec(`
				INSERT INTO medlog_outbox (
					event_id, tenant_id, event_type, run_id, event_time, producer,
					document, hash, chain_seq, prev_hash, received_time
				) VALUES (
					$1, $2, 'human-output', $3, now(), 'api-pacs',
					'{}'::jsonb, $4, 1, $5, now()
				)`,
				uuid.NewString(), tenant, "run-bulk", strings.Repeat("ef", 32), GenesisHash,
			)
			if err != nil {
				t.Fatal(err)
			}
			continue
		}
		_, err := db.Exec(`INSERT INTO medlog_chain (tenant_id, last_seq, last_hash) VALUES ($1, 0, $2)`,
			tenant, GenesisHash)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.VerifyAllLocalChains(context.Background()); err == nil {
		t.Fatal("corrupted clinical-only tenant #38 must fail readiness")
	}
	_, _ = db.Exec(`DELETE FROM medlog_outbox`)
	_, _ = db.Exec(`DELETE FROM medlog_chain`)
}

func TestCutoverPGDowngradeBlocksBehindSitesAdvisoryLock(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-down-lock-" + uuid.NewString()[:8]
	cleanCutoverSite(t, db, site)
	requireEmptyA5(t, db)
	requireEmptyGates(t, db)
	if _, err := db.Exec(`DELETE FROM medlog_outbox WHERE event_type='deployment'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM medlog_deployment_intents`); err != nil {
		t.Fatal(err)
	}

	downSQL, err := os.ReadFile(migrationPath(t, "000030_deployment_audit_cutover.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	tx1, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx1.Rollback() }()
	if _, err := tx1.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, "deployment_audit_cutover:__sites__"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	token := uuid.NewString()
	if _, err := tx1.Exec(`
		INSERT INTO deployment_audit_cutover (site_id, generation, state, quiesce_token, quiesce_expires_at, updated_at)
		VALUES ($1, 0, 'quiescing', CAST($2 AS uuid), $3, $4)
		ON CONFLICT (site_id) DO UPDATE
		   SET state = 'quiescing', quiesce_token = EXCLUDED.quiesce_token,
		       quiesce_expires_at = EXCLUDED.quiesce_expires_at, updated_at = EXCLUDED.updated_at`,
		site, token, now.Add(time.Minute), now,
	); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := db2.Exec(string(downSQL))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("downgrade must block on __sites__ advisory lock, returned early: %v", err)
	case <-time.After(400 * time.Millisecond):
	}
	if err := tx1.Commit(); err != nil {
		t.Fatal(err)
	}
	err = <-done
	if err == nil {
		t.Fatal("downgrade must refuse after seeing non-inactive gate")
	}
	if !strings.Contains(err.Error(), "refusing 000030 downgrade") {
		t.Fatalf("unexpected downgrade err=%v", err)
	}
	ok, err := (&PostgresCutoverStore{DB: db}).FenceTriggersReady(context.Background())
	if err != nil || !ok {
		t.Fatalf("triggers must remain after refused downgrade ok=%v err=%v", ok, err)
	}
	var state string
	if err := db.Get(&state, `SELECT state FROM deployment_audit_cutover WHERE site_id=$1`, site); err != nil {
		t.Fatal(err)
	}
	if state != CutoverQuiescing {
		t.Fatalf("gate state=%s", state)
	}
	cleanCutoverSite(t, db, site)
	requireEmptyGates(t, db)
}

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
	if err := ValidateDisposableCutoverDSN(dsn); err == nil {
		t.Fatal("missing opt-in must fail before open")
	}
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

func TestCutoverPGOverlappingIntentVsRollbackBothOrderings(t *testing.T) {
	db := openCutoverPG(t)
	db2 := openSecondCutoverPG(t)
	site := "pg-intent-" + uuid.NewString()[:8]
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

	raw := sealedDeploymentRaw(t, A5KindTransition, 1)
	_, err := db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-1', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, CAST($6 AS jsonb), $7, 1, $8
		)`,
		uuid.NewString(), "deploy:op:op-hist-1", site, strings.Repeat("c", 64),
		"dedupe-1", string(raw), strings.Repeat("ab", 32), GenesisHash,
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash, rejected_at
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-2', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, NULL, NULL, NULL, NULL, now()
		)`,
		uuid.NewString(), "deploy:op:op-hist-2", site, strings.Repeat("c", 64), "dedupe-2",
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest, document, hash, chain_seq, prev_hash
		) VALUES (
			$1, 'tenant-a', 'deployment', $2, now(), 'api-pacs',
			$3, 'op-hist-3', 1, 'committed', $4,
			'{}'::jsonb, $5, $4, NULL, NULL, NULL, NULL
		)`,
		uuid.NewString(), "deploy:op:op-hist-3", site, strings.Repeat("c", 64), "dedupe-3",
	)
	if err != nil {
		t.Fatal(err)
	}

	hist := &DeploymentHistoryStore{DB: db, SiteID: site}
	page, err := hist.ListByTenant(context.Background(), "tenant-a", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 {
		t.Fatalf("events=%d", len(page.Events))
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
	svc := &CutoverService{
		Store: store, A5: &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: site, Now: func() time.Time { return time.Now().UTC() },
	}
	_, err := db.Exec(`ALTER TABLE medlog_deployment_intents DISABLE TRIGGER trigger_medlog_deployment_intents_cutover_gate`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`ALTER TABLE medlog_deployment_intents ENABLE TRIGGER trigger_medlog_deployment_intents_cutover_gate`)
	})
	ok, err := store.FenceTriggersReady(context.Background())
	if err != nil || ok {
		t.Fatalf("disabled trigger must fail readiness ok=%v err=%v", ok, err)
	}
	_, err = svc.BeginQuiesce(context.Background(), uuid.NewString())
	if err == nil || err.Error() != ReasonFenceTriggersMissing {
		t.Fatalf("BeginQuiesce err=%v", err)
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
	if _, err := db.Exec(`DELETE FROM medlog_chain`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(downSQL)); err != nil {
		t.Fatalf("downgrade must succeed when inactive/empty: %v", err)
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

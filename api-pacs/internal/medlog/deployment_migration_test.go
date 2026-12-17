package medlog

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

func migrationRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "infrastructures", "database", "postgresql", "migrations"))
}

func TestMigration000025IsAdditiveAndForwardCompatible(t *testing.T) {
	root := migrationRoot(t)
	up, err := os.ReadFile(filepath.Join(root, "000025_medlog_deployment_events.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile(filepath.Join(root, "000025_medlog_deployment_events.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(up)
	for _, want := range []string{
		"ADD COLUMN IF NOT EXISTS site_id",
		"ADD COLUMN IF NOT EXISTS operation_id",
		"ADD COLUMN IF NOT EXISTS operation_seq",
		"ADD COLUMN IF NOT EXISTS fact_kind",
		"ADD COLUMN IF NOT EXISTS deployment_payload_digest",
		"'deployment'",
		"medlog_outbox_deployment_dedupe_idx",
		"site_id, tenant_id, operation_id, operation_seq, fact_kind",
		"fact_kind IN ('committed', 'rejected', 'uncertain')",
		"run_id LIKE 'deploy:%'",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("up migration missing %q", want)
		}
	}
	if strings.Contains(text, "DROP TABLE") || strings.Contains(text, "ALTER COLUMN") && strings.Contains(text, "DROP") {
		t.Fatal("up migration must stay additive")
	}
	downText := string(down)
	if !strings.Contains(downText, "Data-preserving") {
		t.Fatal("down migration must document data-preserving downgrade")
	}
	if strings.Contains(downText, "DELETE FROM medlog_outbox") {
		t.Fatal("down migration must not delete outbox rows")
	}
}

func TestDeploymentDedupeSQLSurvivesNamedQueryCompilation(t *testing.T) {
	// A7.2 will insert with named parameters. AGENTS.md forbids :: casts in
	// named SQL; compile a representative fragment the way production will.
	const statement = `
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			document, dedupe_key, request_digest
		) VALUES (
			CAST(:event_id AS uuid), :tenant_id, :event_type, :run_id, :event_time, :producer,
			:site_id, :operation_id, :operation_seq, :fact_kind, :deployment_payload_digest,
			CAST(:document AS jsonb), :dedupe_key, :request_digest
		)
		ON CONFLICT (event_id) DO NOTHING
		RETURNING seq`
	compiled, args, err := sqlx.Named(statement, map[string]interface{}{
		"event_id":                  "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"tenant_id":                 "tenant-a",
		"event_type":                Deployment,
		"run_id":                    "deploy:op:operation-1",
		"event_time":                testNow,
		"producer":                  ProducerAPIPacs,
		"site_id":                   "site-a",
		"operation_id":              "operation-1",
		"operation_seq":             int64(1),
		"fact_kind":                 FactCommitted,
		"deployment_payload_digest": strings.Repeat("a", 64),
		"document":                  `{}`,
		"dedupe_key":                "deploy:site-a:tenant-a:operation-1:1:committed",
		"request_digest":            strings.Repeat("b", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(compiled, "::") {
		t.Fatalf("named compilation left :: cast: %s", compiled)
	}
	if !strings.Contains(compiled, "CAST(? AS uuid)") || !strings.Contains(compiled, "CAST(? AS jsonb)") {
		t.Fatalf("expected CAST placeholders, got %s", compiled)
	}
	if len(args) < 10 {
		t.Fatalf("args=%d", len(args))
	}
}

func TestDeploymentDatabaseConstraintCoverageSkippedWithoutHarness(t *testing.T) {
	// Unit CI has no disposable PostgreSQL harness for medlog migrations
	// (integration coverage lives behind //go:build integration and
	// internal/medlog/integration.sh). Constraint/duplicate detection against
	// a live database is therefore skipped here and must be exercised when
	// A7.2 wires the writer through the integration suite.
	t.Log("SKIPPED_DB_COVERAGE: medlog deployment constraints require integration Postgres; unit tests cover SQL text, sqlx.Named compilation, and Go-side dedupe digests only")
}

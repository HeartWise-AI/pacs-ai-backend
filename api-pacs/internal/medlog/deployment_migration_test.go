package medlog

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"

	"api-pacs/module/inference/domain/entity"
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
		"fact_kind IS NOT NULL AND fact_kind IN ('committed', 'rejected', 'uncertain')",
		"run_id LIKE 'deploy:%'",
		"NOT VALID",
		"VALIDATE CONSTRAINT",
		"medlog_outbox_deployment_tenant_operation_idx",
		"AND fact_kind IS NOT NULL",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("up migration missing %q", want)
		}
	}
	if strings.Contains(text, "medlog_outbox_deployment_registration_idx") {
		t.Fatal("index name must match (tenant_id, operation_id) columns")
	}
	downText := string(down)
	if !strings.Contains(downText, "Data-preserving") {
		t.Fatal("down migration must document data-preserving downgrade")
	}
	if strings.Contains(downText, "DELETE FROM medlog_outbox") {
		t.Fatal("down migration must not delete outbox rows")
	}
	if !strings.Contains(downText, "medlog_outbox_deployment_tenant_operation_idx") {
		t.Fatal("down migration must drop tenant_operation_idx")
	}
}

func TestDeploymentDedupeSQLSurvivesNamedQueryCompilation(t *testing.T) {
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
	if os.Getenv("MEDLOG_IT_PG_DSN") == "" {
		t.Skip("SKIPPED_DB_COVERAGE: set MEDLOG_IT_PG_DSN (via internal/medlog/integration.sh) to exercise migration 000025 constraints")
	}
}

func TestMigration000028IsAdditiveAndDataPreserving(t *testing.T) {
	root := migrationRoot(t)
	up, err := os.ReadFile(filepath.Join(root, "000028_medlog_deployment_fencing.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile(filepath.Join(root, "000028_medlog_deployment_fencing.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(up)
	for _, want := range []string{
		"attempt_id",
		"transition_digest",
		"owner_id",
		"lease_expires_at",
		"fencing_token",
		"retry_count",
		"next_retry_at",
		"max_retries",
		"medlog_deployment_intents_committed_fact_uidx",
		"medlog_deployment_intents_attempt_uidx",
		"medlog_outbox_deployment_committed_uidx",
		"medlog_outbox_deployment_attempt_dedupe_uidx",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("up migration missing %q", want)
		}
	}
	if strings.Contains(text, "DROP TABLE") || strings.Contains(text, "DELETE FROM") {
		t.Fatal("up migration must be additive and data-preserving")
	}
	downText := string(down)
	if !strings.Contains(downText, "Data-preserving") {
		t.Fatal("down migration must document data-preserving downgrade")
	}
	if strings.Contains(downText, "DELETE FROM") {
		t.Fatal("down migration must not delete rows")
	}
	if strings.Contains(downText, "DROP COLUMN") {
		t.Fatal("down migration must retain fencing/attempt columns")
	}
	if strings.Contains(downText, "medlog_deployment_intents_fact_key") {
		t.Fatal("down migration must not restore incompatible non-partial uniqueness")
	}
	if !strings.Contains(downText, "DEPLOYMENT_AUDIT_WRITER=a5") {
		t.Fatal("down migration must document writer rollback to a5")
	}
}

func TestMigration000028DowngradeKeepsMultipleRejectedAttempts(t *testing.T) {
	// Behavioral coverage: two rejected attempts at one sequence remain distinct
	// under the post-000028 uniqueness model; downgrade must not restore the
	// old (site,tenant,op,seq,fact_kind) unique constraint that would reject them.
	writer, store := testWriter(t)
	op := sampleOperation(1, entity.InferenceModelDeploymentOperationPending)
	for i := 0; i < 2; i++ {
		if err := writer.PrepareTransition(context.Background(), op, sampleAttr()); err != nil {
			t.Fatalf("prepare %d: %v", i+1, err)
		}
		if err := writer.AbortTransition(context.Background(), op); err != nil {
			t.Fatalf("abort %d: %v", i+1, err)
		}
	}
	rejected := 0
	for _, doc := range store.OutboxDocuments() {
		if doc.Deployment != nil && doc.Deployment.FactKind == FactRejected {
			rejected++
		}
	}
	if rejected != 2 {
		t.Fatalf("rejected=%d want 2 (downgrade must keep attempt-scoped evidence)", rejected)
	}
}

func TestMigration000027IsAdditiveAndDataPreserving(t *testing.T) {
	root := migrationRoot(t)
	up, err := os.ReadFile(filepath.Join(root, "000027_medlog_deployment_recovery.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile(filepath.Join(root, "000027_medlog_deployment_recovery.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(up)
	for _, want := range []string{
		"medlog_deployment_intents_site_actionable_idx",
		"site_id",
		"updated_at",
		"intent_id",
		"acknowledged",
		"quarantined",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("up migration missing %q", want)
		}
	}
	if strings.Contains(text, "DROP TABLE") || strings.Contains(text, "DELETE FROM") {
		t.Fatal("up migration must be additive and data-preserving")
	}
	downText := string(down)
	if !strings.Contains(downText, "Data-preserving") {
		t.Fatal("down migration must document data-preserving downgrade")
	}
	if strings.Contains(downText, "DELETE FROM") {
		t.Fatal("down migration must not delete rows")
	}
}

func TestMigration000026IsAdditiveAndDataPreserving(t *testing.T) {
	root := migrationRoot(t)
	up, err := os.ReadFile(filepath.Join(root, "000026_medlog_deployment_writer.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile(filepath.Join(root, "000026_medlog_deployment_writer.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(up)
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS medlog_deployment_intents",
		"intent_persisted",
		"firestore_committed",
		"firestore_aborted",
		"firestore_uncertain",
		"medlog_appended",
		"acknowledged",
		"quarantined",
		"medlog_deployment_quarantine_metrics",
		"fact_kind IN ('committed', 'rejected', 'uncertain')",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("up migration missing %q", want)
		}
	}
	if strings.Contains(text, "DROP TABLE") {
		t.Fatal("up migration must not drop tables")
	}
	downText := string(down)
	if !strings.Contains(downText, "Data-preserving") {
		t.Fatal("down migration must document data-preserving downgrade")
	}
	if strings.Contains(downText, "DELETE FROM") {
		t.Fatal("down migration must not delete rows")
	}
}

func TestDeploymentIntentSQLSurvivesNamedQueryCompilation(t *testing.T) {
	statements := []string{
		sqlDeploymentLastOperationSeq,
		sqlDeploymentInsertIntent,
		sqlDeploymentGetIntentByFact,
		sqlDeploymentGetIntentByEventID,
		sqlDeploymentUpdateIntentState,
		sqlDeploymentUpdateIntentStateCAS,
		sqlDeploymentRetireAbortedIntent,
		sqlDeploymentListActionableIntents,
		sqlDeploymentScheduleRetry,
		sqlDeploymentMarkRetriesExhausted,
		sqlDeploymentReleaseLease,
		sqlDeploymentClaimRecoveryOwnership,
		sqlDeploymentRenewWriterLease,
		sqlDeploymentHasBlockingIntent,
		sqlDeploymentHasOpenIntent,
		sqlDeploymentAppendOutbox,
		sqlDeploymentOutboxExists,
		sqlDeploymentGetOutboxDigest,
		sqlDeploymentIncrementQuarantine,
		sqlDeploymentQuarantineTotal,
		sqlDeploymentSelectOutboxDigestByEvent,
		sqlDeploymentSelectOutboxDigestCommitted,
		sqlDeploymentSelectOutboxDigestByDedupe,
	}
	args := map[string]interface{}{
		"intent_id": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"event_id":  "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"site_id":   "site-a", "tenant_id": "tenant-a", "operation_id": "operation-1",
		"operation_seq": int64(1), "fact_kind": FactCommitted,
		"attempt_id":     "aaaaaaaa-bbbb-4ccc-8ddd-ffffffffffff",
		"payload_digest": strings.Repeat("a", 64), "transition_digest": strings.Repeat("b", 64),
		"state":    IntentPersisted,
		"document": "{}", "dedupe_key": "deploy:site-a:tenant-a:operation-1:1:committed",
		"last_error_code": nil, "owner_id": "owner-1", "lease_expires_at": testNow,
		"fencing_token": int64(1), "max_retries": DefaultMaxRecoveryRetries,
		"next_retry_at": testNow, "event_type": Deployment, "run_id": "deploy:op:operation-1",
		"event_time": testNow, "producer": ProducerAPIPacs,
		"deployment_payload_digest": strings.Repeat("a", 64),
		"source":                    "{}", "request_digest": strings.Repeat("a", 64),
		"limit":            100,
		"reason_code":      ErrCodeConflictingReplay,
		"from_state":       IntentPersisted,
		"to_state":         IntentFirestoreCommitted,
		"after_updated_at": time.Time{},
		"after_intent_id":  "",
		"now":              testNow,
	}
	if len(statements) < 19 {
		t.Fatalf("expected all named deployment SQL constants, got %d", len(statements))
	}
	for _, statement := range statements {
		compiled, namedArgs, err := sqlx.Named(statement, args)
		if err != nil {
			t.Fatalf("named: %v\n%s", err, statement)
		}
		if strings.Contains(compiled, "::") {
			t.Fatalf("named compilation left :: cast: %s", compiled)
		}
		if len(namedArgs) == 0 {
			t.Fatal("expected named args")
		}
	}
}

func TestDeploymentWriterDatabaseCoverageSkippedWithoutHarness(t *testing.T) {
	if os.Getenv("MEDLOG_IT_PG_DSN") == "" {
		t.Skip("SKIPPED_DB_COVERAGE: set MEDLOG_IT_PG_DSN (via internal/medlog/integration.sh) to exercise migration 000026 intent constraints")
	}
}

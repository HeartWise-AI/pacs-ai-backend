package deploymentaudit

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

func TestMemoryPreflightFreshSiteReady(t *testing.T) {
	inspector := &MemoryPreflight{SchemaPresent: true}
	report, err := inspector.InspectSite(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if !report.Ready || report.ReasonCodes[0] != ReasonReady {
		t.Fatalf("report=%+v", report)
	}
	if inspector.Writes != 0 {
		t.Fatalf("preflight wrote %d times", inspector.Writes)
	}
}

func TestMemoryPreflightBlocksSingleOutboxEvent(t *testing.T) {
	inspector := &MemoryPreflight{
		SchemaPresent: true,
		OutboxBySite:  map[string]int64{"site-a": 1},
	}
	report, err := inspector.InspectSite(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready || !contains(report.ReasonCodes, ReasonOutboxNonempty) {
		t.Fatalf("report=%+v", report)
	}
}

func TestMemoryPreflightBlocksAdvancedChainWithEmptyOutbox(t *testing.T) {
	inspector := &MemoryPreflight{
		SchemaPresent: true,
		ChainBySite: map[string]struct {
			LastSeq  int64
			LastHash string
		}{
			"site-a": {LastSeq: 3, LastHash: strings.Repeat("ab", 32)},
		},
	}
	report, err := inspector.InspectSite(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready {
		t.Fatal("expected blocker for advanced chain")
	}
	if !contains(report.ReasonCodes, ReasonChainEvidence) {
		t.Fatalf("codes=%v", report.ReasonCodes)
	}
	if !contains(report.ReasonCodes, ReasonChainInconsistent) {
		t.Fatalf("expected inconsistent chain code, got %v", report.ReasonCodes)
	}
}

func TestMemoryPreflightMissingSchemaAndSite(t *testing.T) {
	missing := &MemoryPreflight{SchemaPresent: false}
	report, _ := missing.InspectSite(context.Background(), "site-a")
	if report.Ready || !contains(report.ReasonCodes, ReasonSchemaMissing) {
		t.Fatalf("report=%+v", report)
	}
	emptySite := &MemoryPreflight{SchemaPresent: true}
	report, _ = emptySite.InspectSite(context.Background(), "  ")
	if report.Ready || !contains(report.ReasonCodes, ReasonSiteRequired) {
		t.Fatalf("report=%+v", report)
	}
	failing := &MemoryPreflight{SchemaPresent: true, FailStore: true}
	report, _ = failing.InspectSite(context.Background(), "site-a")
	if report.Ready || !contains(report.ReasonCodes, ReasonStoreInaccessible) {
		t.Fatalf("report=%+v", report)
	}
}

func TestMemoryPreflightBlocksOtherSiteEvidence(t *testing.T) {
	inspector := &MemoryPreflight{
		SchemaPresent: true,
		OutboxBySite:  map[string]int64{"other-site": 1},
	}
	report, err := inspector.InspectSite(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready {
		t.Fatal("expected other-site A5 evidence to block")
	}
	if !contains(report.ReasonCodes, ReasonOtherSiteEvidence) {
		t.Fatalf("codes=%v", report.ReasonCodes)
	}
}

func TestPreflightNamedSQLSurvivesCompilation(t *testing.T) {
	statements := []string{
		sqlPreflightOutboxCounts,
		sqlPreflightChainCounts,
		sqlPreflightChainConsistency,
		sqlPreflightOtherSiteEvidence,
	}
	args := map[string]interface{}{
		"site_id":      "site-a",
		"genesis_hash": genesisHash,
	}
	for _, statement := range statements {
		compiled, namedArgs, err := sqlx.Named(statement, args)
		if err != nil {
			t.Fatalf("named: %v\n%s", err, statement)
		}
		if strings.Contains(compiled, "::") {
			t.Fatalf("named compilation left :: cast: %s", compiled)
		}
		if strings.Contains(compiled, " IS NULL") && !strings.Contains(compiled, "CAST(") {
			t.Fatalf("bare IS NULL without CAST: %s", compiled)
		}
		if len(namedArgs) == 0 {
			t.Fatal("expected named args")
		}
	}
}

func TestMigration000030IsAdditiveCutoverOnly(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("caller")
	}
	root := filepath.Join(filepath.Dir(file), "../../infrastructures/database/postgresql/migrations")
	up, err := os.ReadFile(filepath.Join(root, "000030_deployment_audit_cutover.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile(filepath.Join(root, "000030_deployment_audit_cutover.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(up)
	for _, want := range []string{
		"deployment_audit_cutover",
		"quiescing",
		"active",
		"rollback_review",
		"generation",
		"deployment_audit_outbox_cutover_gate",
		"medlog_outbox_deployment_cutover_gate",
		"medlog_deployment_intents_cutover_gate",
		"BEFORE INSERT ON deployment_audit_outbox",
		"BEFORE INSERT ON medlog_outbox",
		"BEFORE INSERT ON medlog_deployment_intents",
		"A5_WRITER_FENCED",
		"MEDLOG_WRITER_FENCED",
		"FOR SHARE",
		"pg_advisory_xact_lock",
		"deployment_audit_cutover:__sites__",
		"unknown",
		"deployment_audit_cutover_single_non_inactive_idx",
		"medlog_cutover_require_active_site",
		"deployment_audit_cutover_site_id_canonical_check",
		"IS DISTINCT FROM site_key",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("up migration missing %q", want)
		}
	}
	if !strings.Contains(text, "state <> 'inactive'") {
		t.Fatal("up migration must fence A5 against any non-inactive gate")
	}
	upper := strings.ToUpper(text)
	if strings.Contains(upper, "DROP TABLE") || strings.Contains(upper, "DELETE FROM") || strings.Contains(upper, "TRUNCATE") {
		t.Fatal("up migration must be additive (no drop/delete/truncate)")
	}
	if strings.Contains(upper, "ALTER TABLE DEPLOYMENT_AUDIT_OUTBOX") || strings.Contains(upper, "ALTER TABLE MEDLOG_OUTBOX") {
		t.Fatal("up migration must not alter A5/MedLog outbox columns")
	}
	downText := string(down)
	if !strings.Contains(downText, "Data-preserving") {
		t.Fatal("down migration must document data-preserving downgrade")
	}
	if strings.Contains(downText, "DELETE FROM deployment_audit") ||
		strings.Contains(downText, "DELETE FROM medlog_") {
		t.Fatal("down migration must not delete evidence rows")
	}
	for _, want := range []string{
		"trigger_deployment_audit_outbox_cutover_gate",
		"trigger_medlog_outbox_deployment_cutover_gate",
		"trigger_medlog_deployment_intents_cutover_gate",
		"deployment_audit_cutover",
		"refusing 000030 downgrade",
		"state <> 'inactive'",
	} {
		if !strings.Contains(downText, want) {
			t.Fatalf("down migration missing %q", want)
		}
	}
}

func contains(codes []string, want string) bool {
	for _, code := range codes {
		if code == want {
			return true
		}
	}
	return false
}

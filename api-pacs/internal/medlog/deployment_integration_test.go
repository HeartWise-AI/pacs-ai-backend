//go:build integration

package medlog

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestMedLogDeploymentMigration025Constraints exercises additive 000025
// constraints against the disposable Postgres harness from integration.sh.
func TestMedLogDeploymentMigration025Constraints(t *testing.T) {
	db := itDB(t)
	tenant := "it-deploy-tenant"
	site := "it-site"
	op := "operation-it-1"
	digestA := strings.Repeat("a", 64)
	digestB := strings.Repeat("b", 64)
	eventA := uuid.NewString()
	eventB := uuid.NewString()

	_, err := db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 1, 'committed', $7)`,
		eventA, tenant, "deploy:op:"+op, time.Now().UTC(), site, op, digestA)
	if err != nil {
		t.Fatalf("insert deployment: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 1, 'committed', $7)`,
		eventB, tenant, "deploy:op:"+op, time.Now().UTC(), site, op, digestB)
	if err == nil {
		t.Fatal("duplicate dedupe key accepted")
	}

	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			tenant_id, event_type, run_id, site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, 'inference-start', 'job-1', $2, $3, 1, 'committed', $4)`,
		tenant, site, op, digestA)
	if err == nil {
		t.Fatal("clinical row with deployment columns accepted")
	}

	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', 'job-1', $3, 'api-pacs', $4, $5, 2, 'committed', $6)`,
		uuid.NewString(), tenant, time.Now().UTC(), site, op+"-b", digestA)
	if err == nil {
		t.Fatal("deployment without deploy: run_id accepted")
	}

	// Identical digest on a different event_id but same dedupe key is still a
	// unique violation at the DB layer; payload-equality for replay is an
	// application concern once A7.2 looks up by dedupe key.
	sameDigestEvent := uuid.NewString()
	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 1, 'committed', $7)`,
		sameDigestEvent, tenant, "deploy:op:"+op, time.Now().UTC(), site, op, digestA)
	if err == nil {
		t.Fatal("identical dedupe key with matching digest still violates unique index (expected)")
	}

	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 2, 'committed', $7)`,
		uuid.NewString(), tenant, "deploy:op:"+op, time.Now().UTC(), site, op, digestB)
	if err != nil {
		t.Fatalf("successor sequence insert: %v", err)
	}
}

// TestMedLogJobCoverageExcludesEarlyDeploymentSinceWindow proves the production
// jobCoverageQuery (used by Verify) ignores deployment rows when computing
// since, so an early deployment cannot widen JobsWithoutStart.
func TestMedLogJobCoverageExcludesEarlyDeploymentSinceWindow(t *testing.T) {
	db := itDB(t)
	tenant := "it-coverage-tenant"
	site := "it-site"
	digest := strings.Repeat("c", 64)
	now := time.Now().UTC()
	deployAt := now.Add(-2 * time.Hour)
	jobAt := now.Add(-90 * time.Minute)
	clinicalAt := now.Add(-time.Hour)

	_, err := db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer, created_at,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $4, $5, $6, 1, 'committed', $7)`,
		uuid.NewString(), tenant, "deploy:op:coverage-op", deployAt, site, "coverage-op", digest)
	if err != nil {
		t.Fatalf("early deployment: %v", err)
	}

	seedJob(t, db, "coverage-job-1", "pending")
	if _, err := db.Exec(`UPDATE ingestion_processing_jobs SET tenant_id = $1, created_at = $2 WHERE id = 'coverage-job-1'`,
		tenant, jobAt); err != nil {
		t.Fatalf("backdate job: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer, created_at
		) VALUES ($1, $2, 'inference-start', 'other-run', $3, 'api-pacs', $3)`,
		uuid.NewString(), tenant, clinicalAt)
	if err != nil {
		t.Fatalf("clinical start: %v", err)
	}

	var withoutStart, withoutOutput int
	if err := db.QueryRowx(jobCoverageQuery, tenant).Scan(&withoutStart, &withoutOutput); err != nil {
		t.Fatalf("jobCoverageQuery: %v", err)
	}
	if withoutStart != 0 {
		t.Fatalf("JobsWithoutStart=%d: early deployment widened the since window", withoutStart)
	}

	// Control: move clinical before the job so the job enters the window.
	if _, err := db.Exec(`UPDATE medlog_outbox SET created_at = $1 WHERE tenant_id = $2 AND event_type = 'inference-start'`,
		jobAt.Add(-time.Minute), tenant); err != nil {
		t.Fatalf("move clinical earlier: %v", err)
	}
	if err := db.QueryRowx(jobCoverageQuery, tenant).Scan(&withoutStart, &withoutOutput); err != nil {
		t.Fatalf("jobCoverageQuery control: %v", err)
	}
	if withoutStart != 1 {
		t.Fatalf("control JobsWithoutStart=%d want 1", withoutStart)
	}
}

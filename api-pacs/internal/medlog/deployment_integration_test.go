//go:build integration

package medlog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func cleanupTenantMedlog(t *testing.T, tenant string) {
	t.Helper()
	db := itDB(t)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM medlog_outbox WHERE tenant_id = $1`, tenant)
		_, _ = db.Exec(`DELETE FROM ingestion_processing_jobs WHERE tenant_id = $1`, tenant)
		_, _ = db.Exec(`DELETE FROM ingestion_processing_runs WHERE tenant_id = $1`, tenant)
		_, _ = db.Exec(`DELETE FROM ingestion_candidates WHERE tenant_id = $1`, tenant)
		_, _ = db.Exec(`DELETE FROM ingestion_jobs WHERE tenant_id = $1`, tenant)
	})
}

// TestMedLogDeploymentMigration025Constraints exercises additive 000025
// constraints against the disposable Postgres harness from integration.sh.
func TestMedLogDeploymentMigration025Constraints(t *testing.T) {
	db := itDB(t)
	tenant := "it-deploy-" + uuid.NewString()[:8]
	cleanupTenantMedlog(t, tenant)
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

	// NULL / omitted required fields must fail (fact_kind IN (...) alone is not enough).
	for _, name := range []string{"omit fact_kind", "null fact_kind", "null site_id", "null operation_seq", "null digest"} {
		var qerr error
		switch name {
		case "omit fact_kind":
			_, qerr = db.Exec(`
				INSERT INTO medlog_outbox (
					event_id, tenant_id, event_type, run_id, event_time, producer,
					site_id, operation_id, operation_seq, deployment_payload_digest
				) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 9, $7)`,
				uuid.NewString(), tenant, "deploy:op:"+op+"-null", time.Now().UTC(), site, op+"-null-omit", digestA)
		case "null fact_kind":
			_, qerr = db.Exec(`
				INSERT INTO medlog_outbox (
					event_id, tenant_id, event_type, run_id, event_time, producer,
					site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
				) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 9, NULL, $7)`,
				uuid.NewString(), tenant, "deploy:op:"+op+"-null", time.Now().UTC(), site, op+"-null-fk", digestA)
		case "null site_id":
			_, qerr = db.Exec(`
				INSERT INTO medlog_outbox (
					event_id, tenant_id, event_type, run_id, event_time, producer,
					site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
				) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', NULL, $5, 9, 'committed', $6)`,
				uuid.NewString(), tenant, "deploy:op:"+op+"-null", time.Now().UTC(), op+"-null-site", digestA)
		case "null operation_seq":
			_, qerr = db.Exec(`
				INSERT INTO medlog_outbox (
					event_id, tenant_id, event_type, run_id, event_time, producer,
					site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
				) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, NULL, 'committed', $7)`,
				uuid.NewString(), tenant, "deploy:op:"+op+"-null", time.Now().UTC(), site, op+"-null-seq", digestA)
		case "null digest":
			_, qerr = db.Exec(`
				INSERT INTO medlog_outbox (
					event_id, tenant_id, event_type, run_id, event_time, producer,
					site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
				) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 9, 'committed', NULL)`,
				uuid.NewString(), tenant, "deploy:op:"+op+"-null", time.Now().UTC(), site, op+"-null-digest")
		}
		if qerr == nil {
			t.Fatalf("%s accepted", name)
		}
	}
}

// TestMedLogJobCoverageExcludesEarlyDeploymentSinceWindow proves the production
// jobCoverageQuery (used by Verify) ignores deployment rows when computing
// since, so an early deployment cannot widen JobsWithoutStart.
func TestMedLogJobCoverageExcludesEarlyDeploymentSinceWindow(t *testing.T) {
	db := itDB(t)
	tenant := "it-cov-" + uuid.NewString()[:8]
	cleanupTenantMedlog(t, tenant)
	site := "it-site"
	digest := strings.Repeat("c", 64)
	now := time.Now().UTC()
	deployAt := now.Add(-2 * time.Hour)
	jobAt := now.Add(-90 * time.Minute)
	clinicalAt := now.Add(-time.Hour)
	jobID := "cov-job-" + uuid.NewString()[:8]

	_, err := db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer, created_at,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $4, $5, $6, 1, 'committed', $7)`,
		uuid.NewString(), tenant, "deploy:op:coverage-op", deployAt, site, "coverage-op", digest)
	if err != nil {
		t.Fatalf("early deployment: %v", err)
	}

	ij := "ij-" + tenant
	cand := "cand-" + tenant
	run := "run-" + tenant
	if _, err := db.Exec(`INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version, modalities,
		schedule_start_timestamp, schedule_end_timestamp, status)
		VALUES ($1, $2, 'XA', 'c', 'm', 'DeepCORO-SCAD', '1.1.0', '{XA}', now(), now(), 'RUNNING')`, ij, tenant); err != nil {
		t.Fatalf("ingestion_jobs: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status)
		VALUES ($1, $2, $3, $4, now(), now(), now(), 'RETRIEVED')`, cand, tenant, ij, "1.2.826.0.1.3680043.8.498."+uuid.NewString()[:6]); err != nil {
		t.Fatalf("candidates: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, requested_by_user_id)
		VALUES ($1, $2, $3, 1, 'VIEWER_REQUEST', 'PROCESSING', $4)`, run, tenant, "1.2.826.0.1.3680043.8.498."+uuid.NewString()[:6], "user-it"); err != nil {
		t.Fatalf("runs: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO ingestion_processing_jobs (id, candidate_id, tenant_id, model_name, model_version, modality, status, processing_run_id, created_at)
		VALUES ($1, $2, $3, 'DeepCORO-SCAD', '1.1.0', 'XA', 'pending', $4, $5)`, jobID, cand, tenant, run, jobAt); err != nil {
		t.Fatalf("jobs: %v", err)
	}
	// Remove trigger-generated clinical rows so the job is intentionally unlogged.
	if _, err := db.Exec(`DELETE FROM medlog_outbox WHERE tenant_id = $1 AND run_id = $2`, tenant, jobID); err != nil {
		t.Fatalf("clear trigger rows: %v", err)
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

	if _, err := db.Exec(`UPDATE medlog_outbox SET created_at = $1 WHERE tenant_id = $2 AND event_type = 'inference-start' AND run_id = 'other-run'`,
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

// TestMedLogDeploymentMigration026Constraints exercises intent uniqueness and
// conflicting-replay digest lookup for migration 000026 without touching the
// shared tenants used by TestMedLogEndToEnd.
func TestMedLogDeploymentMigration026Constraints(t *testing.T) {
	db := itDB(t)
	tenant := "it-intent-" + uuid.NewString()[:8]
	cleanupTenantMedlog(t, tenant)
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM medlog_deployment_intents WHERE tenant_id = $1`, tenant)
		_, _ = db.Exec(`DELETE FROM medlog_deployment_quarantine_metrics WHERE site_id = $1`, "it-site-026")
	})
	site := "it-site-026"
	op := "operation-it-026"
	digestA := strings.Repeat("a", 64)
	digestB := strings.Repeat("b", 64)
	eventA := uuid.NewString()
	eventB := uuid.NewString()
	now := time.Now().UTC()

	_, err := db.Exec(`
		INSERT INTO medlog_deployment_intents (
			intent_id, event_id, site_id, tenant_id, operation_id, operation_seq,
			fact_kind, payload_digest, state, document, dedupe_key
		) VALUES ($1, $2, $3, $4, $5, 1, 'committed', $6, 'intent_persisted', '{}'::jsonb, $7)`,
		uuid.NewString(), eventA, site, tenant, op, digestA,
		"deploy:"+site+":"+tenant+":"+op+":1:committed")
	if err != nil {
		t.Fatalf("insert intent: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO medlog_deployment_intents (
			intent_id, event_id, site_id, tenant_id, operation_id, operation_seq,
			fact_kind, payload_digest, state, document, dedupe_key
		) VALUES ($1, $2, $3, $4, $5, 1, 'committed', $6, 'intent_persisted', '{}'::jsonb, $7)`,
		uuid.NewString(), eventB, site, tenant, op, digestB,
		"deploy:"+site+":"+tenant+":"+op+":1:committed")
	if err == nil {
		t.Fatal("duplicate intent fact key accepted")
	}

	_, err = db.Exec(`
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest
		) VALUES ($1, $2, 'deployment', $3, $4, 'api-pacs', $5, $6, 1, 'committed', $7)`,
		eventA, tenant, "deploy:op:"+op, now, site, op, digestA)
	if err != nil {
		t.Fatalf("insert outbox: %v", err)
	}

	store := &PostgresDeploymentStore{DB: db}
	doc := &Document{
		EventID: uuid.NewString(), TenantID: tenant, EventType: Deployment,
		RunID: "deploy:op:" + op, EventTime: now.Format(time.RFC3339Nano),
		Deployment: &DeploymentPayload{
			SiteID: site, OperationID: op, OperationSeq: 1, FactKind: FactCommitted,
		},
	}
	err = store.AppendOutbox(context.Background(), doc, digestB, "deploy:"+site+":"+tenant+":"+op+":1:committed")
	if !errors.Is(err, ErrConflictingReplay) {
		t.Fatalf("conflicting digest: err=%v", err)
	}
	err = store.AppendOutbox(context.Background(), doc, digestA, "deploy:"+site+":"+tenant+":"+op+":1:committed")
	if !errors.Is(err, ErrDuplicateDeploymentFact) {
		t.Fatalf("identical digest replay: err=%v", err)
	}
}

//go:build integration

// Integration test against a real Postgres (inference_db schema with
// migration 000019) and Elasticsearch 8.7.1 set up by
// elasticsearch/setup-security.sh. Run with internal/medlog/integration.sh.
package medlog

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"

	"api-pacs/infrastructures/database/elasticsearch"
	esTypes "api-pacs/infrastructures/database/elasticsearch/types"
	"api-pacs/internal/logredact"
)

const (
	itTenant = "it-tenant"
	itStudy  = "1.2.826.0.1.3680043.8.498.777001"
	itUser   = "firebase-it-user"
)

func itEnv(t *testing.T, name string) string {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		t.Skipf("%s not set", name)
	}
	return value
}

func itDB(t *testing.T) *sqlx.DB {
	db, err := sqlx.Open("pgx", itEnv(t, "MEDLOG_IT_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	_ = stdlib.GetDefaultDriver()
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	return db
}

func itES(t *testing.T) (*elasticsearch.ElasticsearchDBHandler, string, string, string) {
	url := itEnv(t, "MEDLOG_IT_ES_URL")
	user, password := os.Getenv("MEDLOG_IT_ES_USER"), os.Getenv("MEDLOG_IT_ES_PASSWORD")
	handler, err := elasticsearch.NewTypedClient(esTypes.Config{ElasticsearchURL: url, Username: user, Password: password})
	if err != nil {
		t.Fatal(err)
	}
	return handler, url, user, password
}

func esGet(t *testing.T, method, url, user, password, body string) (int, string) {
	t.Helper()
	request, _ := http.NewRequest(method, url, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.SetBasicAuth(user, password)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	return response.StatusCode, string(data)
}

// refresh makes new documents searchable; the api_pacs role may not refresh.
func refresh(t *testing.T, url string) {
	t.Helper()
	status, body := esGet(t, "POST", url+"/"+IndexName(itTenant)+"/_refresh", "elastic", itEnv(t, "MEDLOG_IT_ES_ADMIN_PASSWORD"), "")
	if status != 200 {
		t.Fatalf("refresh: %d %s", status, body)
	}
}

func seedJob(t *testing.T, db *sqlx.DB, id, status string) {
	t.Helper()
	exec(t, db, `INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version, modalities,
		schedule_start_timestamp, schedule_end_timestamp, status)
		VALUES ('ij-1', $1, 'XA', 'c', 'm', 'DeepCORO-SCAD', '1.1.0', '{XA}', now(), now(), 'RUNNING') ON CONFLICT DO NOTHING`, itTenant)
	exec(t, db, `INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status)
		VALUES ('cand-1', $1, 'ij-1', $2, now(), now(), now(), 'RETRIEVED') ON CONFLICT DO NOTHING`, itTenant, itStudy)
	exec(t, db, `INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, requested_by_user_id)
		VALUES ('run-1', $1, $2, 1, 'VIEWER_REQUEST', 'PROCESSING', $3) ON CONFLICT DO NOTHING`, itTenant, itStudy, itUser)
	exec(t, db, `INSERT INTO ingestion_processing_jobs (id, candidate_id, tenant_id, model_name, model_version, modality, status, processing_run_id)
		VALUES ($1::text, 'cand-1', $2, 'DeepCORO-SCAD-' || $1::text, '1.1.0', 'XA', $3, 'run-1')`, id, itTenant, status)
}

func exec(t *testing.T, db *sqlx.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatalf("%v\n%s", err, query)
	}
}

func count(t *testing.T, db *sqlx.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.Get(&n, query, args...); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMedLogEndToEnd(t *testing.T) {
	logredact.SetKeyForTest("integration-key")
	db := itDB(t)
	es, url, user, password := itES(t)
	ctx := context.Background()

	// 1. Every job write is logged in the same transaction.
	seedJob(t, db, "job-1", "pending")
	exec(t, db, `UPDATE ingestion_processing_jobs SET status = 'queued', study_service_job_id = 'ss-1' WHERE id = 'job-1'`)
	exec(t, db, `UPDATE ingestion_processing_jobs SET status = 'running' WHERE id = 'job-1'`)
	// A rolled back job write leaves no event.
	tx := db.MustBegin()
	tx.MustExec(`UPDATE ingestion_processing_jobs SET status = 'cancelled' WHERE id = 'job-1'`)
	_ = tx.Rollback()
	exec(t, db, `UPDATE ingestion_processing_jobs SET status = 'completed' WHERE id = 'job-1'`)
	seedJob(t, db, "job-2", "skipped")
	// A failed job is final: the model runs again as another execution.
	seedJob(t, db, "job-3", "pending")
	exec(t, db, `UPDATE ingestion_processing_jobs SET status = 'failed' WHERE id = 'job-3'`)
	if _, err := db.Exec(`UPDATE ingestion_processing_jobs SET status = 'pending' WHERE id = 'job-3'`); err == nil {
		t.Fatal("a failed job was reopened")
	}
	seedJob(t, db, "job-3-again", "pending")
	exec(t, db, `UPDATE ingestion_processing_jobs SET status = 'completed' WHERE id = 'job-3-again'`)

	if got := count(t, db, `SELECT COUNT(*) FROM medlog_outbox WHERE event_type = 'inference-start'`); got != 4 {
		t.Fatalf("inference-start events = %d, want 4 (job-1, job-2, job-3, job-3-again)", got)
	}
	if got := count(t, db, `SELECT COUNT(*) FROM medlog_outbox WHERE event_type = 'human-output'`); got != 4 {
		t.Fatalf("human-output events = %d, want 4", got)
	}
	if got := count(t, db, `SELECT COUNT(*) FROM medlog_outbox o JOIN medlog_outbox p ON p.event_id = o.parent_event_id
		WHERE o.event_type = 'human-output' AND p.event_type = 'inference-start' AND p.run_id = o.run_id`); got != 4 {
		t.Fatalf("outputs linked to their run's start = %d, want 4", got)
	}

	// 2. The database refuses orphan feedback and outcomes.
	if _, err := db.Exec(`INSERT INTO medlog_outbox (tenant_id, event_type, run_id) VALUES ($1, 'user-feedback', 'job-1')`, itTenant); err == nil {
		t.Fatal("feedback without a parent accepted")
	}
	if _, err := db.Exec(`INSERT INTO medlog_outbox (tenant_id, event_type, run_id, parent_event_id) VALUES ($1, 'outcome', 'job-1', gen_random_uuid())`, itTenant); err == nil {
		t.Fatal("outcome pointing at no event accepted")
	}
	if _, err := db.Exec(`INSERT INTO medlog_outbox (tenant_id, event_type, run_id) VALUES ($1, 'inference-start', '')`, itTenant); err == nil {
		t.Fatal("event without run_id accepted")
	}

	// 3. A direct /predict call.
	recorder := &Recorder{DB: db}
	runID, err := recorder.RecordExecution(ctx, itTenant, Source{
		Source: SourceDirectPredict, ModelName: "CathEF-CLIP", ContainerName: "CathEF-CLIP",
		StudyInstanceUID: itStudy, SeriesInstanceUIDs: []string{itStudy + ".1"}, UserID: itUser, Status: "completed",
	}, time.Now().Add(-2*time.Second), time.Now())
	if err != nil || !strings.HasPrefix(runID, "predict-") {
		t.Fatalf("direct prediction: %q %v", runID, err)
	}

	// 4. Chain and ship.
	archiveDir := t.TempDir()
	worker := &Worker{DB: db, Indexer: es, Archive: &Archive{Dir: archiveDir}}
	chained, shipped, err := worker.Step(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if chained != 10 || shipped != 10 {
		t.Fatalf("chained %d shipped %d, want 10 and 10", chained, shipped)
	}
	if got := count(t, db, `SELECT COUNT(*) FROM medlog_outbox WHERE source IS NOT NULL`); got != 0 {
		t.Fatalf("%d events still hold their raw source after chaining", got)
	}
	refresh(t, url)

	// 5. A resend is accepted without a duplicate.
	exec(t, db, `UPDATE medlog_outbox SET shipped_at = NULL`)
	if _, shipped, err := worker.Step(ctx); err != nil || shipped != 10 {
		t.Fatalf("resend: shipped %d, %v", shipped, err)
	}
	refresh(t, url)
	status, body := esGet(t, "GET", url+"/"+IndexName(itTenant)+"/_count", user, password, "")
	if status != 200 || !strings.Contains(body, `"count":10`) {
		t.Fatalf("after a resend: %d %s", status, body)
	}

	// 6. Nothing identifying in clear.
	_, all := esGet(t, "POST", url+"/"+IndexName(itTenant)+"/_search?size=100", user, password, `{"query":{"match_all":{}}}`)
	for _, secret := range []string{itStudy, itUser} {
		if strings.Contains(all, secret) {
			t.Fatalf("Elasticsearch holds %q in clear", secret)
		}
	}
	if !strings.Contains(all, logredact.Pseudonym(itTenant, logredact.KindStudy, itStudy)) {
		t.Fatal("study pseudonym not found")
	}

	// 7. The mapping is strict.
	status, body = esGet(t, "POST", url+"/"+IndexName(itTenant)+"/_doc?op_type=create", user, password,
		fmt.Sprintf(`{"@timestamp":"%s","run_id":"r","patient_name":"DOE^JANE"}`, FormatTime(time.Now())))
	if status != 400 || !strings.Contains(body, "strict_dynamic_mapping_exception") {
		t.Fatalf("unknown field accepted by Elasticsearch: %d %s", status, body)
	}

	// 8. The chain verifies from Elasticsearch and matches the database head.
	source := &ElasticsearchSource{URL: url, Username: user, Password: password, TenantID: itTenant, PageSize: 3}
	report, err := Verify(ctx, db, itTenant, source)
	if err != nil || !report.OK || report.Events != 10 || report.LastSeq != 10 {
		t.Fatalf("verify: %+v %v", report, err)
	}

	// 8a. The admin log view finds the events as the api_pacs user, by
	// tenant and by the study UID typed in clear.
	from, to := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	docs, err := es.SearchRaw(ctx, IndexName(itTenant), SearchQuery(itTenant, itTenant, from, to, 100))
	if err != nil || len(docs) != 10 {
		t.Fatalf("admin view: %d events, %v", len(docs), err)
	}
	docs, err = es.SearchRaw(ctx, IndexName(itTenant), SearchQuery(itTenant, itStudy, from, to, 100))
	if err != nil || len(docs) != 10 {
		t.Fatalf("admin view by study UID: %d events, %v", len(docs), err)
	}
	if row, err := RowOf(docs[0]); err != nil || row.Model == "" || row.StudyID == "" {
		t.Fatalf("admin row: %+v %v", row, err)
	}
	if docs, err := es.SearchRaw(ctx, IndexName("other-tenant"), SearchQuery("other-tenant", "other-tenant", from, to, 100)); err != nil || len(docs) != 0 {
		t.Fatalf("a tenant without events: %d %v", len(docs), err)
	}

	// 8b. Events chained during or after the walk are not an error.
	seedJob(t, db, "job-race", "pending")
	if _, err := worker.Chain(ctx); err != nil {
		t.Fatal(err)
	}
	report, err = Verify(ctx, db, itTenant, &ElasticsearchSource{URL: url, Username: user, Password: password, TenantID: itTenant})
	if err != nil || !report.OK || report.HeadSeq != 11 || report.LastSeq != 10 {
		t.Fatalf("verify with a newer database head: %+v %v", report, err)
	}
	if _, err := worker.Ship(ctx); err != nil {
		t.Fatal(err)
	}
	refresh(t, url)

	// 9. A changed event is found. (Data streams refuse updates through the
	// stream; an attacker with write access to the backing index could.)
	elastic := os.Getenv("MEDLOG_IT_ES_ADMIN_PASSWORD")
	if elastic != "" {
		status, body := esGet(t, "POST", url+"/"+IndexName(itTenant)+"/_update_by_query?refresh=true", "elastic", elastic,
			`{"query":{"term":{"chain.seq":5}},"script":{"source":"ctx._source.run_id = 'another-run'"}}`)
		if status != 200 || !strings.Contains(body, `"updated":1`) {
			t.Fatalf("tamper: %d %s", status, body)
		}
		report, err := Verify(ctx, db, itTenant, &ElasticsearchSource{URL: url, Username: user, Password: password, TenantID: itTenant})
		if err != nil || report.OK || !strings.Contains(report.Problem, "seq 5") {
			t.Fatalf("tampered event not found: %+v %v", report, err)
		}
	}

	// 10. Archive: a finished day is written once, read-only.
	if err := worker.Archive.Run(ctx, db, time.Now().Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(archiveDir, "*", "*.ndjson"))
	if len(files) != 1 {
		t.Fatalf("archive files = %v", files)
	}
	info, _ := os.Stat(files[0])
	if info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("archive file is writable: %v", info.Mode())
	}
	data, _ := os.ReadFile(files[0])
	verifier := NewVerifier(0, GenesisHash)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if err := verifier.Add([]byte(line)); err != nil {
			t.Fatalf("archived chain: %v", err)
		}
	}
	if verifier.Report().Events != 11 {
		t.Fatalf("archived %d events", verifier.Report().Events)
	}
	if err := worker.Archive.Run(ctx, db, time.Now().Add(48*time.Hour)); err != nil {
		t.Fatalf("second archive run: %v", err)
	}
	if got := count(t, db, `SELECT COUNT(*) FROM medlog_archive_days`); got != 1 {
		t.Fatalf("archive days = %d", got)
	}

	// 11. Events after the first batch continue the chain.
	seedJob(t, db, "job-4", "pending")
	if _, _, err := worker.Step(ctx); err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err := db.Get(&seq, `SELECT last_seq FROM medlog_chain WHERE tenant_id = $1`, itTenant); err != nil || seq != 12 {
		t.Fatalf("chain head = %d %v", seq, err)
	}
}

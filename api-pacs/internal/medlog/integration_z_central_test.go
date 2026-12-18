//go:build integration

package medlog

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/logredact"
)

const centralTenant = "it-central"

// Every way a run starts, model votes, chat turns and chat votes land in the
// one log, chained and shipped, and verify.
func TestMedLogCentralIntake(t *testing.T) {
	logredact.SetKeyForTest("integration-key")
	db := itDB(t)
	es, url, user, password := itES(t)
	ctx := context.Background()
	now := time.Now()

	// A viewer run started by an upload: the origin is recorded.
	exec(t, db, `INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version, modalities,
		schedule_start_timestamp, schedule_end_timestamp, status)
		VALUES ('ij-c', $1, 'US', 'c', 'm', 'PanEcho', '1.1.5', '{US}', now(), now(), 'STOPPED')`, centralTenant)
	exec(t, db, `INSERT INTO ingestion_candidates (id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at, last_changed_at, status)
		VALUES ('cand-c', $1, 'ij-c', '1.2.826.0.1.3680043.8.498.900', now(), now(), now(), 'RETRIEVED')`, centralTenant)
	exec(t, db, `INSERT INTO ingestion_processing_runs (id, tenant_id, study_instance_uid, run_number, run_trigger, phase, requested_by_user_id)
		VALUES ('run-c', $1, '1.2.826.0.1.3680043.8.498.900', 1, 'VIEWER_REQUEST', 'PROCESSING', 'uid-c')`, centralTenant)
	exec(t, db, `INSERT INTO ingestion_processing_run_origins (run_id, origin) VALUES ('run-c', 'upload-autorun')`)
	exec(t, db, `INSERT INTO ingestion_processing_jobs (id, candidate_id, tenant_id, model_name, model_version, modality, status, processing_run_id, study_service_job_id)
		VALUES ('job-c', 'cand-c', $1, 'PanEcho', '1.1.5', 'US', 'pending', 'run-c', 'ss-job-known')`, centralTenant)
	exec(t, db, `UPDATE ingestion_processing_jobs SET status = 'completed' WHERE id = 'job-c'`)

	// A model vote on that output, then the same vote again (a retry).
	recorder := &Recorder{DB: db}
	voteAt := now.Add(time.Second)
	draft := FeedbackDraft{FeedbackID: "fb-c", ExecutionID: "job-c", ProcessingRunID: "run-c", UserID: "uid-c",
		RaterRole: "cardiologist", Rating: "down", Action: "set", ReasonCodes: []string{"q1:wrong_view"}, HasComment: true, At: voteAt}
	if inserted, err := recorder.RecordFeedback(ctx, centralTenant, draft); err != nil || !inserted {
		t.Fatalf("vote: %v %v", inserted, err)
	}
	if inserted, err := recorder.RecordFeedback(ctx, centralTenant, draft); err != nil || inserted {
		t.Fatalf("retried vote logged twice: %v %v", inserted, err)
	}
	if _, err := recorder.RecordFeedback(ctx, centralTenant, FeedbackDraft{FeedbackID: "fb-x", ExecutionID: "nope", Rating: "up", Action: "set"}); !errors.Is(err, ErrNoRun) {
		t.Fatalf("vote on an unknown execution: %v", err)
	}

	// A chat turn and its vote, sent by cardio-agent through the intake.
	intake := &Intake{DB: db}
	at := func(d time.Duration) string { return now.Add(d).UTC().Format(time.RFC3339Nano) }
	start := IntakeEvent{EventID: "11111111-1111-4111-8111-111111111111", EventType: InferenceStart, RunID: "chat-msg-1",
		EventTime: at(2 * time.Second), TenantID: centralTenant, UserID: "uid-c", StudyInstanceUID: "1.2.826.0.1.3680043.8.498.900",
		Model: &Model{Name: "claude-haiku-5-5", Kind: "llm"}, X: map[string]any{"x-skill": "echo"}}
	tool := IntakeEvent{EventID: "22222222-2222-4222-8222-222222222222", EventType: InternalArtifact, RunID: "chat-msg-1",
		Parent: &IntakeParent{EventID: start.EventID}, EventTime: at(3 * time.Second), TenantID: centralTenant,
		Model: &Model{Name: "panecho", Kind: "tool"}, Status: &Code{System: SystemToolStatus, Code: "ok"},
		OutputRef: &Ref{System: SystemOutputRef, ID: "ss-job-known"}, X: map[string]any{"x-linked_run_id": "job-c"}}
	answer := IntakeEvent{EventID: "33333333-3333-4333-8333-333333333333", EventType: HumanOutput, RunID: "chat-msg-1",
		Parent: &IntakeParent{EventID: start.EventID}, EventTime: at(4 * time.Second), TenantID: centralTenant,
		Model: &Model{Name: "claude-haiku-5-5", Kind: "llm"}, Status: &Code{System: SystemJobStatus, Code: "completed"},
		OutputRef: &Ref{System: SystemChatMessage, ID: "msg-1"}}
	vote := IntakeEvent{EventID: "44444444-4444-4444-8444-444444444444", EventType: UserFeedback, RunID: "chat-msg-1",
		Parent: &IntakeParent{RunID: "chat-msg-1", EventType: HumanOutput}, EventTime: at(5 * time.Second), TenantID: centralTenant,
		UserID: "uid-c", Feedback: &IntakeFeedback{Rating: "up", Action: "set", Reasons: []string{"helpful"}}}
	results, err := intake.Accept(ctx, "cardio-agent", []IntakeEvent{start, tool, answer, vote})
	if err != nil || len(results) != 4 || results[3].Outcome != "created" {
		t.Fatalf("chat batch: %+v %v", results, err)
	}
	if results, err := intake.Accept(ctx, "cardio-agent", []IntakeEvent{start}); err != nil || results[0].Outcome != "replayed" {
		t.Fatalf("resend: %+v %v", results, err)
	}
	changed := start
	changed.UserID = "someone-else"
	if _, err := intake.Accept(ctx, "cardio-agent", []IntakeEvent{changed}); !errors.Is(err, ErrIntakeConflict) {
		t.Fatalf("same event_id, other content: %v", err)
	}
	orphan := vote
	orphan.EventID, orphan.RunID, orphan.Parent = "55555555-5555-4555-8555-555555555555", "chat-msg-404", &IntakeParent{RunID: "chat-msg-404", EventType: HumanOutput}
	if _, err := intake.Accept(ctx, "cardio-agent", []IntakeEvent{orphan}); !errors.Is(err, ErrParentPending) {
		t.Fatalf("vote before its answer: %v", err)
	}
	foreign := start
	foreign.EventID, foreign.RunID = "66666666-6666-4666-8666-666666666666", "ss:job-1"
	if _, err := intake.Accept(ctx, "cardio-agent", []IntakeEvent{foreign}); !errors.Is(err, ErrIntakeForbidden) {
		t.Fatalf("cardio-agent creating a study-service run: %v", err)
	}

	// study-service: a job api-pacs already logs is skipped, its own job is logged.
	ssKnown := IntakeEvent{EventID: "77777777-7777-4777-8777-777777777777", EventType: InferenceStart, RunID: "ss:ss-job-known",
		EventTime: at(6 * time.Second), TenantID: centralTenant, StudyServiceJobID: "ss-job-known", Model: &Model{Name: "PanEcho"}}
	ssOwn := IntakeEvent{EventID: "88888888-8888-4888-8888-888888888888", EventType: InferenceStart, RunID: "ss:ss-job-2",
		EventTime: at(7 * time.Second), TenantID: centralTenant, StudyServiceJobID: "ss-job-2", Model: &Model{Name: "echo-sr-measurements", Kind: "measurement"},
		Trigger: "chat-agent", UserID: "uid-c"}
	results, err = intake.Accept(ctx, "study-service", []IntakeEvent{ssKnown, ssOwn})
	if err != nil || results[0].Outcome != "skipped" || results[1].Outcome != "created" {
		t.Fatalf("study-service batch: %+v %v", results, err)
	}

	// Write to Study of job-c's result, then the same store retried.
	acceptance := AcceptanceDraft{ExecutionID: "job-c", ProcessingRunID: "run-c", ModelName: "PanEcho", ModelVersion: "1.1.5",
		StudyInstanceUID: "1.2.826.0.1.3680043.8.498.900", Destination: "PACS_STORE", UserID: "uid-c", At: now.Add(8 * time.Second)}
	if inserted, err := recorder.RecordAcceptance(ctx, centralTenant, acceptance); err != nil || !inserted {
		t.Fatalf("acceptance: %v %v", inserted, err)
	}
	if inserted, err := recorder.RecordAcceptance(ctx, centralTenant, acceptance); err != nil || inserted {
		t.Fatalf("retried acceptance logged twice: %v %v", inserted, err)
	}
	// A user label on job-c's run, sent by study-service (parent named by run).
	label := IntakeEvent{EventID: "99999999-9999-4999-8999-999999999999", EventType: UserFeedback, RunID: "job-c",
		EventTime: at(9 * time.Second), TenantID: centralTenant, UserID: "uid-c",
		Parent:   &IntakeParent{RunID: "job-c", EventType: HumanOutput},
		Feedback: &IntakeFeedback{Rating: "none", Action: "label-set", Reasons: []string{"post pci"}}}
	if results, err := intake.Accept(ctx, "study-service", []IntakeEvent{label}); err != nil || results[0].Outcome != "created" {
		t.Fatalf("label: %+v %v", results, err)
	}

	// An old vote with no execution is a vote on the model.
	if inserted, err := recorder.RecordFeedback(ctx, centralTenant, FeedbackDraft{FeedbackID: "fb-old", ModelID: "PanEcho",
		UserID: "uid-c", Rating: "up", Action: "set", At: now}); err != nil || !inserted {
		t.Fatalf("model vote: %v %v", inserted, err)
	}

	// Chain, ship and verify the tenant.
	worker := &Worker{DB: db, Indexer: es}
	if _, _, err := worker.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `SELECT COUNT(*) FROM medlog_outbox WHERE tenant_id = $1 AND (rejected_at IS NOT NULL OR shipped_at IS NULL)`, centralTenant); n != 0 {
		var why string
		_ = db.Get(&why, `SELECT COALESCE(last_error,'') FROM medlog_outbox WHERE tenant_id = $1 AND (rejected_at IS NOT NULL OR shipped_at IS NULL) LIMIT 1`, centralTenant)
		t.Fatalf("%d events not shipped: %s", n, why)
	}
	refreshTenant(t, url, centralTenant)
	report, err := Verify(ctx, db, centralTenant, &ElasticsearchSource{URL: url, Username: user, Password: password, TenantID: centralTenant})
	if err != nil || !report.OK || report.Events != 11 {
		t.Fatalf("verify: %+v %v", report, err)
	}
	_, all := esGet(t, "POST", url+"/"+IndexName(centralTenant)+"/_search?size=100", user, password, `{"query":{"match_all":{}}}`)
	for _, want := range []string{`"code":"upload-autorun"`, `"code":"chat-agent"`, `"code":"chat-turn"`, `"rating":{"code":"down"`, `"producer":"cardio-agent"`, `"kind":"llm"`, `"producer":"api-pacs"`, `"action":"accepted"`, `"action":"label-set"`} {
		if !strings.Contains(strings.ReplaceAll(all, " ", ""), want) {
			t.Errorf("Elasticsearch has no %s", want)
		}
	}
	// Events without a trigger field get an annotation stating it.
	annotated, err := AnnotateTriggers(ctx, db, centralTenant)
	if err != nil || annotated.Annotated != annotated.Missing || annotated.Unknown != 0 {
		t.Fatalf("annotate: %+v %v", annotated, err)
	}
	if again, _ := AnnotateTriggers(ctx, db, centralTenant); again.Annotated != 0 {
		t.Fatalf("annotating twice added %d", again.Annotated)
	}
	if _, _, err := worker.Step(ctx); err != nil {
		t.Fatal(err)
	}
	refreshTenant(t, url, centralTenant)
	report, err = Verify(ctx, db, centralTenant, &ElasticsearchSource{URL: url, Username: user, Password: password, TenantID: centralTenant})
	if err != nil || !report.OK || report.Events != 11+annotated.Annotated {
		t.Fatalf("verify after annotations: %+v %v", report, err)
	}
	for _, secret := range []string{"uid-c", "1.2.826.0.1.3680043.8.498.900"} {
		if strings.Contains(all, secret) {
			t.Errorf("Elasticsearch holds %q in clear", secret)
		}
	}
}

func refreshTenant(t *testing.T, url, tenant string) {
	t.Helper()
	status, body := esGet(t, "POST", url+"/"+IndexName(tenant)+"/_refresh", "elastic", itEnv(t, "MEDLOG_IT_ES_ADMIN_PASSWORD"), "")
	if status != 200 {
		t.Fatalf("refresh: %d %s", status, body)
	}
}

package medlog

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/logredact"
)

const testStart = "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"

func TestStartExecutionWritesTheStartBeforeTheOutputAndLinksTheParent(t *testing.T) {
	recorder, mock := mockRecorder(t)
	var prefix, parent, source any
	mock.ExpectQuery(regexp.QuoteMeta("VALUES ($1, 'inference-start', $2 || gen_random_uuid()::text, $3::uuid, $4, $5::jsonb)")).
		WithArgs("tenant-a", capture{&prefix}, capture{&parent}, sqlmock.AnyArg(), capture{&source}).
		WillReturnRows(sqlmock.NewRows([]string{"run_id", "event_id"}).AddRow("gw-1", "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11"))

	execution, err := recorder.StartExecution(context.Background(), " tenant-a ", RunPrefixGateway, testStart,
		Source{Source: SourceInferenceGateway, RunOrigin: OriginGatewayCall, ModelName: "echo", Status: "completed"}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if execution.RunID != "gw-1" || execution.TenantID != "tenant-a" || prefix != RunPrefixGateway {
		t.Fatalf("execution = %+v prefix %v", execution, prefix)
	}
	if parent != testStart {
		t.Fatalf("parent = %#v", parent)
	}
	if strings.Contains(source.(string), `"status"`) {
		t.Fatalf("a start has no status: %s", source)
	}

	var outputSource any
	mock.ExpectExec(regexp.QuoteMeta("VALUES ($1, 'human-output', $2, $3::uuid, $4, $5::jsonb)")).
		WithArgs("tenant-a", "gw-1", execution.StartEventID, sqlmock.AnyArg(), capture{&outputSource}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := recorder.FinishExecution(context.Background(), execution, Source{Source: SourceInferenceGateway, Status: "failed"}, testNow); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outputSource.(string), `"status":"failed"`) {
		t.Fatalf("output source %s", outputSource)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestStartExecutionRejectsUnknownPrefixAndFinishNeedsAStart(t *testing.T) {
	recorder, mock := mockRecorder(t)
	if _, err := recorder.StartExecution(context.Background(), "tenant-a", "ss:", "", Source{}, testNow); err == nil {
		t.Fatal("ss: runs belong to study-service")
	}
	if err := recorder.FinishExecution(context.Background(), Execution{TenantID: "tenant-a"}, Source{}, testNow); err == nil {
		t.Fatal("an output needs its start")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayEventsBuildAsChildCallsWithTheGatewayTrigger(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	parent := testStart
	source := Source{Source: SourceInferenceGateway, RunOrigin: OriginGatewayCall, ModelName: "echo", ModelVersion: "1.0.0",
		StudyServiceJobID: "job-7", Status: "completed", Local: map[string]any{"x-parent_run": "ss:job-7"}}
	raw, _ := json.Marshal(source)
	document, err := Build(OutboxRow{EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a", EventType: HumanOutput,
		RunID: "gw-1", ParentEventID: &parent, EventTime: testNow, Source: raw}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Trigger == nil || document.Trigger.Code != OriginGatewayCall {
		t.Fatalf("trigger = %+v", document.Trigger)
	}
	if document.Model.Kind != "vision" || document.ParentEventID != parent || document.X["x-parent_run"] != "ss:job-7" {
		t.Fatalf("document = %+v", document)
	}
	if document.OutputRef == nil || document.OutputRef.ID != "job-7" {
		t.Fatalf("output_ref = %+v", document.OutputRef)
	}
}

func TestStudyServiceRunFindsTheJobsStart(t *testing.T) {
	recorder, mock := mockRecorder(t)
	mock.ExpectQuery(regexp.QuoteMeta("UNION ALL SELECT 'ss:' || $2::text")).WithArgs("tenant-a", "job-7").
		WillReturnRows(sqlmock.NewRows([]string{"run_id", "event_id"}).AddRow("ss:job-7", testStart))
	run, start, err := recorder.StudyServiceRun(context.Background(), "tenant-a", "job-7")
	if err != nil || run != "ss:job-7" || start != testStart {
		t.Fatalf("run=%q start=%q err=%v", run, start, err)
	}
	mock.ExpectQuery(regexp.QuoteMeta("UNION ALL SELECT 'ss:' || $2::text")).WithArgs("tenant-a", "job-8").
		WillReturnRows(sqlmock.NewRows([]string{"run_id", "event_id"}))
	run, start, err = recorder.StudyServiceRun(context.Background(), "tenant-a", "job-8")
	if err != nil || run != "" || start != "" {
		t.Fatalf("not yet logged: run=%q start=%q err=%v", run, start, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestVoteWithoutExecutionJoinsTheStudyServiceRun(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var runID, parentArg, source any
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs\n\t\t WHERE tenant_id = $1 AND study_service_job_id = $2")).
		WithArgs("tenant-a", "job-7").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT EXISTS")).WithArgs("tenant-a", "ss:job-7").
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(true))
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j")).WithArgs("tenant-a", "ss:job-7").
		WillReturnRows(sqlmock.NewRows([]string{"model_name", "model_version", "modality", "study_instance_uid"}))
	mock.ExpectQuery(regexp.QuoteMeta("document#>>'{model,name}'")).WithArgs("tenant-a", "ss:job-7").
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d", "e"}).AddRow("PanEcho", "1.1.4", "vision", "US", ""))
	mock.ExpectQuery(regexp.QuoteMeta("event_type = 'human-output' AND rejected_at IS NULL")).WithArgs("tenant-a", "ss:job-7", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"event_id"}).AddRow(testStart))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("tenant-a", capture{&runID}, capture{&parentArg}, sqlmock.AnyArg(), capture{&source}, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	inserted, err := recorder.RecordFeedback(context.Background(), "tenant-a", FeedbackDraft{
		FeedbackID: "fb-1", StudyServiceJobID: "job-7", ModelID: "panecho-1.1.4", UserID: "u", Rating: "up", Action: "set",
		At: testNow.Add(-1),
	})
	if err != nil || !inserted {
		t.Fatalf("inserted=%v err=%v", inserted, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if runID != "ss:job-7" || parentArg != testStart {
		t.Fatalf("run_id=%v parent=%v", runID, parentArg)
	}
	document := buildInserted(t, "tenant-a", "ss:job-7", testStart, source)
	if document.Feedback.Scope != "" || document.Model == nil || document.Model.Name != "PanEcho" || document.Model.Kind != "vision" {
		t.Fatalf("document = %+v model %+v", document.Feedback, document.Model)
	}
}

func TestVoteWithoutExecutionUsesTheApiPacsExecutionOfTheJob(t *testing.T) {
	recorder, mock := mockRecorder(t)
	var runID any
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("study_service_job_id = $2")).WithArgs("tenant-a", "job-7").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("exec-1"))
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j")).WithArgs("tenant-a", "exec-1").
		WillReturnRows(sqlmock.NewRows([]string{"model_name", "model_version", "modality", "study_instance_uid"}).AddRow("PanEcho", "1.1.4", "US", nil))
	mock.ExpectQuery(regexp.QuoteMeta("event_type = 'human-output'")).
		WillReturnRows(sqlmock.NewRows([]string{"event_id"}).AddRow(testStart))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("tenant-a", capture{&runID}, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if _, err := recorder.RecordFeedback(context.Background(), "tenant-a", FeedbackDraft{
		FeedbackID: "fb-1", StudyServiceJobID: "job-7", ModelID: "panecho-1.1.4", Rating: "down", Action: "set", At: testNow.Add(-1),
	}); err != nil {
		t.Fatal(err)
	}
	if runID != "exec-1" {
		t.Fatalf("run_id = %v", runID)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestVoteOnAnUnloggedStudyServiceJobFallsBackToTheModel(t *testing.T) {
	recorder, mock := mockRecorder(t)
	var runID any
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("study_service_job_id = $2")).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectQuery(regexp.QuoteMeta("SELECT EXISTS")).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectRollback()
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("tenant-a", capture{&runID}, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if _, err := recorder.RecordFeedback(context.Background(), "tenant-a", FeedbackDraft{
		FeedbackID: "fb-1", StudyServiceJobID: "job-old", ModelID: "panecho-1.1.4", Rating: "up", Action: "set", At: testNow.Add(-1),
	}); err != nil {
		t.Fatal(err)
	}
	if runID != "model:panecho-1.1.4" {
		t.Fatalf("run_id = %v", runID)
	}
}

func TestVoteOnADirectPredictionRun(t *testing.T) {
	recorder, mock := mockRecorder(t)
	var runID, parentArg any
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j")).WithArgs("tenant-a", "predict-1").
		WillReturnRows(sqlmock.NewRows([]string{"model_name", "model_version", "modality", "study_instance_uid"}))
	mock.ExpectQuery(regexp.QuoteMeta("document#>>'{model,name}'")).WithArgs("tenant-a", "predict-1").
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d", "e"}).AddRow("echo-model", "", "vision", "", "1.2.3"))
	mock.ExpectQuery(regexp.QuoteMeta("event_type = 'human-output'")).
		WillReturnRows(sqlmock.NewRows([]string{"event_id"}).AddRow(testStart))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("tenant-a", capture{&runID}, capture{&parentArg}, sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	if _, err := recorder.RecordFeedback(context.Background(), "tenant-a", FeedbackDraft{
		FeedbackID: "fb-2", ExecutionID: "predict-1", Rating: "up", Action: "set", At: testNow.Add(-1),
	}); err != nil {
		t.Fatal(err)
	}
	if runID != "predict-1" || parentArg != testStart {
		t.Fatalf("run_id=%v parent=%v", runID, parentArg)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

type emptySource struct{}

func (emptySource) Next(context.Context) ([]byte, error) { return nil, nil }

func mockVerify(t *testing.T, setAside, acknowledged, noStart, noOutput int) VerifyReport {
	t.Helper()
	return mockVerifyMissing(t, 0, 0, setAside, acknowledged, noStart, noOutput)
}

func mockVerifyMissing(t *testing.T, missing, pending, setAside, acknowledged, noStart, noOutput int) VerifyReport {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery(regexp.QuoteMeta("SELECT last_seq FROM medlog_chain")).WillReturnRows(sqlmock.NewRows([]string{"last_seq"}).AddRow(0))
	mock.ExpectQuery(regexp.QuoteMeta("FROM medlog_outbox WHERE tenant_id = $1")).
		WillReturnRows(sqlmock.NewRows([]string{"a", "b", "c", "d", "e", "f"}).AddRow(0, setAside, acknowledged, missing, pending, ""))
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j, since")).WithArgs("tenant-a").
		WillReturnRows(sqlmock.NewRows([]string{"a", "b"}).AddRow(noStart, noOutput))
	report, err := Verify(context.Background(), sqlx.NewDb(db, "sqlmock"), "tenant-a", emptySource{})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestVerifyFailsOnSetAsideEvents(t *testing.T) {
	report := mockVerify(t, 2, 0, 0, 0)
	if report.OK || report.SetAside != 2 || !strings.Contains(report.Problem, "set aside") {
		t.Fatalf("report = %+v", report)
	}
}

func TestVerifyReportsJobsTheTriggerDidNotLog(t *testing.T) {
	report := mockVerify(t, 0, 0, 1, 3)
	if report.OK || report.JobsWithoutStart != 1 || report.FinishedJobsWithoutOutput != 3 || !strings.Contains(report.Problem, "no inference-start") {
		t.Fatalf("report = %+v", report)
	}
	raw, _ := json.Marshal(report)
	if !strings.Contains(string(raw), `"jobs_without_start":1`) || !strings.Contains(string(raw), `"finished_jobs_without_output":3`) {
		t.Fatalf("json = %s", raw)
	}
	if report := mockVerify(t, 0, 0, 0, 0); !report.OK {
		t.Fatalf("clean log: %+v", report)
	}
}

func TestStudyServiceJobExecutionFindsTheDispatchingExecution(t *testing.T) {
	recorder, mock := mockRecorder(t)
	mock.ExpectQuery(regexp.QuoteMeta("WHERE tenant_id = $1 AND study_service_job_id = $2")).WithArgs("tenant-a", "job-7").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("exec-1"))
	mock.ExpectQuery(regexp.QuoteMeta("WHERE tenant_id = $1 AND study_service_job_id = $2")).WithArgs("tenant-a", "job-8").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))
	if id, err := recorder.StudyServiceJobExecution(context.Background(), " tenant-a ", "job-7"); err != nil || id != "exec-1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if id, err := recorder.StudyServiceJobExecution(context.Background(), "tenant-a", "job-8"); err != nil || id != "" {
		t.Fatalf("a study-service run has no execution: id=%q err=%v", id, err)
	}
	if id, err := recorder.StudyServiceJobExecution(context.Background(), "tenant-a", " "); err != nil || id != "" {
		t.Fatalf("no job: id=%q err=%v", id, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

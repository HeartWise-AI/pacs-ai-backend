package medlog

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"

	"api-pacs/internal/logredact"
)

func mockRecorder(t *testing.T) (*Recorder, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Recorder{DB: sqlx.NewDb(db, "sqlmock")}, mock
}

// capture records the argument it is matched against.
type capture struct{ into *any }

func (c capture) Match(value driver.Value) bool { *c.into = value; return true }

func buildInserted(t *testing.T, tenant, runID string, parent any, source any) *Document {
	t.Helper()
	var parentID *string
	if p, ok := parent.(string); ok && p != "" {
		parentID = &p
	}
	document, err := Build(OutboxRow{
		EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: tenant, EventType: UserFeedback,
		RunID: runID, ParentEventID: parentID, EventTime: testNow.Add(-time.Second), Source: []byte(source.(string)),
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func TestRecordAcceptanceParentsOnTheWrittenOutput(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	parent := "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"
	study := "1.2.826.0.1.3680043.8.498.42"
	var runID, parentArg, source, key any
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j")).WithArgs("tenant-a", "exec-1").
		WillReturnRows(sqlmock.NewRows([]string{"model_name", "model_version", "modality", "study_instance_uid"}).
			AddRow("DeepCORO-JEPA", "2.2.6", "XA", study))
	mock.ExpectQuery(regexp.QuoteMeta("event_type = 'human-output'")).WithArgs("tenant-a", "exec-1", sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"event_id"}).AddRow(parent))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("tenant-a", capture{&runID}, capture{&parentArg}, sqlmock.AnyArg(), capture{&source}, capture{&key}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	inserted, err := recorder.RecordAcceptance(context.Background(), "tenant-a", AcceptanceDraft{
		ExecutionID: "exec-1", ProcessingRunID: "run-1", ModelName: "ignored", StudyInstanceUID: study,
		Destination: "PACS-MAIN", UserID: "firebase-uid-7", RaterRole: "cardiologist", At: testNow.Add(-time.Second),
	})
	if err != nil || !inserted {
		t.Fatalf("inserted=%v err=%v", inserted, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if runID != "exec-1" || parentArg != parent {
		t.Fatalf("run_id=%v parent=%v", runID, parentArg)
	}
	if k := key.(string); !strings.HasPrefix(k, "accepted:") || strings.Contains(k, "exec-1") || strings.Contains(k, "PACS-MAIN") {
		t.Fatalf("dedupe key %q", k)
	}
	document := buildInserted(t, "tenant-a", "exec-1", parent, source)
	raw := string(mustJSON(t, document))
	for _, secret := range []string{study, "firebase-uid-7", "PACS-MAIN"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("document holds %q in clear: %s", secret, raw)
		}
	}
	if document.Feedback.Action != FeedbackAccepted || document.Feedback.Rating.Code != "none" || document.Feedback.Scope != "" {
		t.Fatalf("feedback = %+v", document.Feedback)
	}
	if document.Actor.ID != logredact.Pseudonym("tenant-a", logredact.KindUser, "firebase-uid-7") {
		t.Fatal("actor is not the user's pseudonym")
	}
	if document.Model.Name != "DeepCORO-JEPA" || document.Target.ID != logredact.Pseudonym("tenant-a", logredact.KindStudy, study) {
		t.Fatalf("model=%+v target=%+v", document.Model, document.Target)
	}
	if document.X["x-source"] != SourceWriteToStudy {
		t.Fatalf("x = %v", document.X)
	}
}

func TestRecordAcceptanceWithoutLoggedOutputIsAModelEvent(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var runID, parentArg, source any
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j")).WithArgs("tenant-a", "exec-old").
		WillReturnRows(sqlmock.NewRows([]string{"model_name", "model_version", "modality", "study_instance_uid"}).
			AddRow("DeepCORO-SCAD", nil, nil, nil))
	mock.ExpectQuery(regexp.QuoteMeta("event_type = 'human-output'")).
		WillReturnRows(sqlmock.NewRows([]string{"event_id"}))
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("tenant-a", capture{&runID}, capture{&parentArg}, sqlmock.AnyArg(), capture{&source}, sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	if _, err := recorder.RecordAcceptance(context.Background(), "tenant-a", AcceptanceDraft{
		ExecutionID: "exec-old", ModelName: "DeepCORO-SCAD", ModelVersion: "1.1.0",
		StudyInstanceUID: "1.2.3.4", Destination: "PACS", UserID: "u", At: testNow.Add(-time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if runID != "model:DeepCORO-SCAD" || parentArg != nil {
		t.Fatalf("run_id=%v parent=%v", runID, parentArg)
	}
	document := buildInserted(t, "tenant-a", "model:DeepCORO-SCAD", nil, source)
	if document.Feedback.Scope != "model" || document.Feedback.Action != FeedbackAccepted || document.Target == nil {
		t.Fatalf("document = %s", mustJSON(t, document))
	}
}

func TestRecordAcceptanceIsIdempotent(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var keys []string
	for i := 0; i < 2; i++ {
		var key any
		mock.ExpectBegin()
		mock.ExpectQuery(regexp.QuoteMeta("FROM ingestion_processing_jobs j")).WillReturnRows(
			sqlmock.NewRows([]string{"model_name", "model_version", "modality", "study_instance_uid"}).AddRow("m", "1", nil, nil))
		mock.ExpectQuery(regexp.QuoteMeta("event_type = 'human-output'")).WillReturnRows(
			sqlmock.NewRows([]string{"event_id"}).AddRow("0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"))
		mock.ExpectExec(regexp.QuoteMeta("ON CONFLICT (tenant_id, dedupe_key)")).
			WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), capture{&key}).
			WillReturnResult(sqlmock.NewResult(0, int64(1-i)))
		mock.ExpectCommit()
		inserted, err := recorder.RecordAcceptance(context.Background(), "tenant-a", AcceptanceDraft{
			ExecutionID: "exec-1", Destination: "PACS", UserID: "u", At: testNow.Add(time.Duration(-i-1) * time.Minute),
		})
		if err != nil || inserted != (i == 0) {
			t.Fatalf("attempt %d inserted=%v err=%v", i, inserted, err)
		}
		keys = append(keys, key.(string))
	}
	if keys[0] != keys[1] {
		t.Fatal("a retry of the same write has another dedupe key")
	}
}

func TestBuildNamesApiPacsAsProducerOfItsOwnEvents(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	build := func(source string) *Document {
		document, err := Build(OutboxRow{
			EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a",
			EventType: InferenceStart, RunID: "job-1", EventTime: testNow, Source: []byte(source),
		}, testNow)
		if err != nil {
			t.Fatal(err)
		}
		return document
	}
	if got := build(`{"source":"ingestion-job","model_name":"m"}`).Producer; got != "api-pacs" {
		t.Fatalf("producer = %q", got)
	}
	if got := build(`{"source":"chat","producer":"cardio-agent","model_name":"m"}`).Producer; got != "cardio-agent" {
		t.Fatalf("producer = %q", got)
	}
}

func TestVerifyKeepsEventsStoredWithoutProducer(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	// An event chained before producer was set: its stored bytes still verify.
	document := validDocument()
	document.Producer = ""
	raw, err := Seal(&document, 1, GenesisHash)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"producer"`) {
		t.Fatal("test document should have no producer")
	}
	verifier := NewVerifier(0, GenesisHash)
	if err := verifier.Add(raw); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(raw, farFuture); err != nil {
		t.Fatal(err)
	}
}

func TestBuildMarksClientClaimedViewerOrigins(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	build := func(origin string) *Document {
		document, err := Build(OutboxRow{
			EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a", EventType: InferenceStart,
			RunID: "job-1", EventTime: testNow,
			Source: mustJSON(t, Source{Source: SourceIngestionJob, ModelName: "m", RunTrigger: "VIEWER_REQUEST", RunOrigin: origin}),
		}, testNow)
		if err != nil {
			t.Fatal(err)
		}
		return document
	}
	cases := []struct {
		origin, trigger, source, client string
	}{
		{"", "viewer-request", "", ""},
		{OriginUploadAutorun, "upload-autorun", "", ""},
		{OriginWakeRun, "wake-run", "client", ""},
		{OriginClaimedUploadAutorun, "viewer-request", "client", "upload-autorun"},
		{"reprocess-batch", "reprocess-batch", "", ""},
	}
	for _, c := range cases {
		document := build(c.origin)
		raw, _ := json.Marshal(document.X)
		if document.Trigger == nil || document.Trigger.Code != c.trigger {
			t.Fatalf("%q: trigger = %+v", c.origin, document.Trigger)
		}
		if got, _ := document.X["x-origin_source"].(string); got != c.source {
			t.Fatalf("%q: x = %s", c.origin, raw)
		}
		if got, _ := document.X["x-client_origin"].(string); got != c.client {
			t.Fatalf("%q: x = %s", c.origin, raw)
		}
	}
}

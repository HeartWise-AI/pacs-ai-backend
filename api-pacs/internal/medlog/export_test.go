package medlog

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"api-pacs/internal/logredact"
)

const testExportStart = "4b2a7f0e-1c3d-4e5f-8a9b-0c1d2e3f4a5b"

func testExportEvent() ExportEvent {
	return ExportEvent{
		UserID: "user-a", Format: "jsonl", SearchUsed: true, IncludeResults: true,
		Filters: map[string]string{"view": "all", "model": "DeepCORO-JEPA", "launched_by": "user", "status": ""},
	}
}

func TestExportEventsAreLoggedAsAStartAndItsEnd(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var startSource any
	mock.ExpectQuery(regexp.QuoteMeta("VALUES ($1, 'internal-artifact', $2 || gen_random_uuid()::text, $3, $4::jsonb)")).
		WithArgs("tenant-a", RunPrefixDataExport, sqlmock.AnyArg(), capture{&startSource}).
		WillReturnRows(sqlmock.NewRows([]string{"run_id", "event_id"}).AddRow("export-1", testExportStart))

	execution, err := recorder.StartExport(context.Background(), " tenant-a ", testExportEvent(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if execution.RunID != "export-1" || execution.StartEventID != testExportStart || execution.TenantID != "tenant-a" {
		t.Fatalf("execution = %+v", execution)
	}
	if strings.Contains(startSource.(string), "x-row_count") {
		t.Fatalf("a start has no counts yet: %s", startSource)
	}

	event := testExportEvent()
	event.Rows, event.Exams, event.Truncated = 42, 7, true
	var endSource any
	mock.ExpectExec(regexp.QuoteMeta("VALUES ($1, 'internal-artifact', $2, $3::uuid, $4, $5::jsonb)")).
		WithArgs("tenant-a", "export-1", testExportStart, sqlmock.AnyArg(), capture{&endSource}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := recorder.FinishExport(context.Background(), execution, event, ExportCompleted, testNow); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}

	parent := testExportStart
	document, err := Build(OutboxRow{EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a", EventType: InternalArtifact,
		RunID: "export-1", ParentEventID: &parent, EventTime: testNow, Source: []byte(endSource.(string))}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Actor.Type.Code != "user" || document.Actor.ID != logredact.Pseudonym("tenant-a", logredact.KindUser, "user-a") {
		t.Fatalf("actor = %+v", document.Actor)
	}
	if document.Trigger == nil || document.Trigger.Code != OriginDataExport {
		t.Fatalf("trigger = %+v", document.Trigger)
	}
	if document.Status == nil || document.Status.System != SystemDataExport || document.Status.Code != ExportCompleted {
		t.Fatalf("status = %+v", document.Status)
	}
	if document.Target != nil || document.Model != nil {
		t.Fatalf("an export names no study or model: %+v %+v", document.Target, document.Model)
	}
	for key, want := range map[string]any{
		"x-format": "jsonl", "x-row_count": float64(42), "x-exam_count": float64(7), "x-truncated": true,
		"x-search_used": true, "x-include_results": true, "x-filter_view": "all", "x-filter_model": "DeepCORO-JEPA",
		"x-filter_launched_by": "user", "x-source": SourceDataExport,
	} {
		raw, _ := json.Marshal(document.X[key])
		wanted, _ := json.Marshal(want)
		if string(raw) != string(wanted) {
			t.Fatalf("%s = %s, want %s", key, raw, wanted)
		}
	}
	if _, ok := document.X["x-filter_status"]; ok {
		t.Fatal("an empty filter is left out")
	}
	encoded, _ := json.Marshal(document)
	if strings.Contains(string(encoded), "user-a") {
		t.Fatalf("the user is only named by pseudonym: %s", encoded)
	}
}

func TestExportEventsNeedAStartAndAKnownEndStatus(t *testing.T) {
	recorder, mock := mockRecorder(t)
	if _, err := recorder.StartExport(context.Background(), " ", testExportEvent(), testNow); err == nil {
		t.Fatal("a tenant is required")
	}
	if err := recorder.FinishExport(context.Background(), Execution{TenantID: "tenant-a"}, testExportEvent(), ExportCompleted, testNow); err == nil {
		t.Fatal("an end needs its start")
	}
	started := Execution{TenantID: "tenant-a", RunID: "export-1", StartEventID: testExportStart}
	if err := recorder.FinishExport(context.Background(), started, testExportEvent(), ExportStarted, testNow); err == nil {
		t.Fatal("an end is completed or failed")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

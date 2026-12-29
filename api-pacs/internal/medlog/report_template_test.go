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

func TestReportTemplateEventsNameTheTemplateAndNoUser(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var source any
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("t1", RunPrefixReportTemplate+testCohortID, sqlmock.AnyArg(), capture{&source}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	event := ReportTemplateEvent{UserID: "user-a", TemplateID: testCohortID, Action: TemplateShared, Version: 3}
	if err := recorder.LogReportTemplateIn(context.Background(), recorder.DB, "t1", event, testNow); err != nil {
		t.Fatal(err)
	}
	document, err := Build(OutboxRow{EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "t1", EventType: InternalArtifact,
		RunID: RunPrefixReportTemplate + testCohortID, EventTime: testNow, Source: []byte(source.(string))}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Status == nil || document.Status.System != SystemReportTemplate || document.Status.Code != TemplateShared {
		t.Fatalf("status = %+v", document.Status)
	}
	if encoded, _ := json.Marshal(document); strings.Contains(string(encoded), "user-a") {
		t.Fatalf("the user is only named by pseudonym: %s", encoded)
	}
	for _, bad := range []ReportTemplateEvent{{UserID: "a", TemplateID: "x", Action: "read"}, {UserID: "a", Action: TemplateShared}} {
		if recorder.LogReportTemplateIn(context.Background(), recorder.DB, "t1", bad, testNow) == nil {
			t.Fatalf("%+v must be refused", bad)
		}
	}
	if recorder.LogReportTemplateIn(context.Background(), nil, "t1", event, testNow) == nil {
		t.Fatal("no database must be refused")
	}
}

func TestAnAIFieldUseIsLoggedWithCountsAndNoText(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var source any
	mock.ExpectExec(regexp.QuoteMeta("INSERT INTO medlog_outbox")).
		WithArgs("t1", RunPrefixReportTemplate+testCohortID, sqlmock.AnyArg(), capture{&source}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	event := ReportTemplateEvent{UserID: "user-a", TemplateID: testCohortID, Action: TemplateAIField, Version: 2,
		AIFieldOutcome: "refused", AIFieldInputs: 4, AIFieldLanguage: "fr", AIFieldRules: "1"}
	if err := recorder.LogReportTemplateIn(context.Background(), recorder.DB, "t1", event, testNow); err != nil {
		t.Fatal(err)
	}
	stored := source.(string)
	for _, want := range []string{`"x-ai_field_outcome":"refused"`, `"x-ai_field_inputs":4`, `"x-ai_field_language":"fr"`, `"x-ai_field_rules":"1"`} {
		if !strings.Contains(stored, want) {
			t.Fatalf("%s is not in %s", want, stored)
		}
	}
	document, err := Build(OutboxRow{EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "t1", EventType: InternalArtifact,
		RunID: RunPrefixReportTemplate + testCohortID, EventTime: testNow, Source: []byte(stored)}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Status == nil || document.Status.Code != TemplateAIField {
		t.Fatalf("status = %+v", document.Status)
	}
	if encoded, _ := json.Marshal(document); strings.Contains(string(encoded), "user-a") {
		t.Fatalf("the user is only named by pseudonym: %s", encoded)
	}
	event.AIFieldOutcome = "invented"
	if recorder.LogReportTemplateIn(context.Background(), recorder.DB, "t1", event, testNow) == nil {
		t.Fatal("an unknown outcome must be refused")
	}
}

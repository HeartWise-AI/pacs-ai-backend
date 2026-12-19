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

const testCohortID = "0b6f8f0a-7c11-4a51-9a1e-6f1c1b7e8d4e"

func TestCohortEventsAreLoggedWithoutIdentifiers(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	recorder, mock := mockRecorder(t)
	var source any
	mock.ExpectExec(regexp.QuoteMeta("VALUES ($1, 'internal-artifact', $2, $3, $4::jsonb)")).
		WithArgs("tenant-a", RunPrefixResearchCohort+testCohortID, sqlmock.AnyArg(), capture{&source}).
		WillReturnResult(sqlmock.NewResult(0, 1))
	event := CohortEvent{
		UserID: "user-a", CohortID: testCohortID, Kind: "filters", Action: CohortFrozen, Version: 3,
		StudyCount: 42, Truncated: true, Filters: map[string]string{"view": "all", "model": "DeepCORO-JEPA", "status": ""},
	}
	if err := recorder.LogCohort(context.Background(), " tenant-a ", event, testNow); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	document, err := Build(OutboxRow{EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a", EventType: InternalArtifact,
		RunID: RunPrefixResearchCohort + testCohortID, EventTime: testNow, Source: []byte(source.(string))}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Trigger == nil || document.Trigger.Code != OriginResearchCohort {
		t.Fatalf("trigger = %+v", document.Trigger)
	}
	if document.Status == nil || document.Status.System != SystemResearchCohort || document.Status.Code != CohortFrozen {
		t.Fatalf("status = %+v", document.Status)
	}
	if document.Target != nil || document.Model != nil {
		t.Fatalf("a cohort event names no study or model: %+v %+v", document.Target, document.Model)
	}
	for key, want := range map[string]any{
		"x-cohort_id": testCohortID, "x-cohort_kind": "filters", "x-cohort_version": float64(3),
		"x-study_count": float64(42), "x-truncated": true, "x-filter_view": "all", "x-filter_model": "DeepCORO-JEPA",
		"x-source": SourceResearchCohort,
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
	if encoded, _ := json.Marshal(document); strings.Contains(string(encoded), "user-a") {
		t.Fatalf("the user is only named by pseudonym: %s", encoded)
	}
}

func TestCohortEventsNeedATenantACohortAndAKnownAction(t *testing.T) {
	recorder, mock := mockRecorder(t)
	valid := CohortEvent{UserID: "user-a", CohortID: testCohortID, Kind: "studies", Action: CohortCreated}
	for name, tc := range map[string]struct {
		tenant string
		event  CohortEvent
	}{
		"tenant": {" ", valid},
		"cohort": {"tenant-a", CohortEvent{Action: CohortCreated}},
		"action": {"tenant-a", CohortEvent{CohortID: testCohortID, Action: "renamed"}},
	} {
		if err := recorder.LogCohort(context.Background(), tc.tenant, tc.event, testNow); err == nil {
			t.Fatalf("%s: want an error", name)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCohortExportsNameTheCohort(t *testing.T) {
	event := testExportEvent()
	event.CohortID, event.CohortKind, event.CohortVersion = testCohortID, "studies", 2
	local := event.source(ExportStarted).Local
	if local["x-cohort_id"] != testCohortID || local["x-cohort_kind"] != "studies" || local["x-cohort_version"] != 2 {
		t.Fatalf("local = %+v", local)
	}
	if _, ok := testExportEvent().source(ExportStarted).Local["x-cohort_id"]; ok {
		t.Fatal("a predictions export names no cohort")
	}
}

func TestLogCohortInNeedsAnExecutor(t *testing.T) {
	err := (&Recorder{}).LogCohortIn(context.Background(), nil, "tenant-a",
		CohortEvent{CohortID: testCohortID, Action: CohortCreated}, testNow)
	if err == nil {
		t.Fatal("no executor, no event")
	}
}

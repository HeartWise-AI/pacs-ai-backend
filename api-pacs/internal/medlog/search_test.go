package medlog

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/logredact"
)

func TestSearchQueryIsTenantScopedAndMatchesPseudonyms(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	from, to := testNow.Add(-24*time.Hour), testNow
	all := string(SearchQuery("tenant-a", "tenant-a", from, to, 50))
	if !strings.Contains(all, `{"term":{"tenant_id":"tenant-a"}}`) || strings.Contains(all, "should") {
		t.Fatalf("default view query: %s", all)
	}
	if !strings.Contains(all, `"event_type":"deployment"`) || !strings.Contains(all, "must_not") {
		t.Fatalf("clinical usage search must exclude deployment: %s", all)
	}
	study := "1.2.826.0.1.3680043.8.498.31"
	byStudy := string(SearchQuery("tenant-a", study, from, to, 50))
	if !strings.Contains(byStudy, logredact.Pseudonym("tenant-a", logredact.KindStudy, study)) {
		t.Fatal("a typed study UID does not search its pseudonym")
	}
	if strings.Contains(byStudy, logredact.Pseudonym("tenant-b", logredact.KindStudy, study)) {
		t.Fatal("searched another tenant's pseudonym")
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(byStudy), &parsed); err != nil {
		t.Fatal(err)
	}
}

func TestRowOfFlattensAStoredEvent(t *testing.T) {
	document := validDocument()
	raw, err := Seal(&document, 7, GenesisHash)
	if err != nil {
		t.Fatal(err)
	}
	row, err := RowOf(raw)
	if err != nil {
		t.Fatal(err)
	}
	if row.EventType != HumanOutput || row.Model != "DeepCORO-SCAD" || row.Status != "completed" || row.ChainSeq != 7 ||
		row.StudyID != document.Target.StudyID || row.Source != SourceIngestionJob || row.Timestamp == 0 {
		t.Fatalf("row = %+v", row)
	}
}

func TestAdminLogShowsRunOriginWithLegacyFallback(t *testing.T) {
	for _, tc := range []struct {
		name, code, legacy, want string
	}{
		{"upload started automatically", "upload-autorun", "VIEWER_REQUEST", "upload-autorun"},
		{"coded event only", "wake-run", "", "wake-run"},
		{"legacy job", "", "AUTO", "AUTO"},
		{"no recorded origin", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := validDocument()
			if tc.code != "" {
				doc.Trigger = &Code{System: SystemTrigger, Code: tc.code}
			}
			if tc.legacy != "" {
				doc.X["x-run_trigger"] = tc.legacy
			}
			row, err := RowOf(mustJSON(t, doc))
			if err != nil || row.Trigger != tc.want {
				t.Fatalf("admin trigger = %q, want %q (err %v)", row.Trigger, tc.want, err)
			}
		})
	}
}

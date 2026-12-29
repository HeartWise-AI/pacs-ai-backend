package medlog

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/logredact"
)

var testNow = time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)

func validDocument() Document {
	logredact.SetKeyForTest("test-key")
	at := FormatTime(testNow.Add(-time.Minute))
	study := logredact.Pseudonym("tenant-a", logredact.KindStudy, "1.2.3.4.5.6")
	return Document{
		Timestamp:     at,
		SchemaVersion: SchemaVersion,
		EventID:       "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11",
		EventType:     HumanOutput,
		RunID:         "job-1",
		ParentEventID: "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22",
		EventTime:     at,
		ReceivedTime:  FormatTime(testNow),
		TenantID:      "tenant-a",
		Actor:         Actor{Type: Code{System: SystemActorType, Code: "user"}, ID: logredact.Pseudonym("tenant-a", logredact.KindUser, "uid-1")},
		Model:         &Model{Name: "DeepCORO-SCAD", Version: "1.1.0"},
		Target:        &Target{Type: TargetStudy, ID: study, StudyID: study},
		Status:        &Code{System: SystemJobStatus, Code: "completed"},
		X:             map[string]any{"x-source": SourceIngestionJob},
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestParseAcceptsAValidEvent(t *testing.T) {
	document := validDocument()
	if _, err := Parse(mustJSON(t, document), testNow); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
}

func TestParseRejectsUnknownFields(t *testing.T) {
	raw := mustJSON(t, validDocument())
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	value["patient_name"] = "DOE^JANE"
	_, err := Parse(mustJSON(t, value), testNow)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "patient_name") {
		t.Fatalf("unknown top-level field accepted: %v", err)
	}

	value = map[string]any{}
	_ = json.Unmarshal(raw, &value)
	value["target"].(map[string]any)["mrn"] = "123"
	if _, err := Parse(mustJSON(t, value), testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown nested field accepted: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	cases := map[string]func(*Document){
		"missing run_id":          func(d *Document) { d.RunID = " " },
		"feedback without parent": func(d *Document) { d.EventType = UserFeedback; d.ParentEventID = "" },
		"outcome without parent":  func(d *Document) { d.EventType = Outcome; d.ParentEventID = "" },
		"own parent":              func(d *Document) { d.ParentEventID = d.EventID },
		"unknown event type":      func(d *Document) { d.EventType = "inference" },
		"wrong schema version":    func(d *Document) { d.SchemaVersion = "banana" },
		"event id not a uuid":     func(d *Document) { d.EventID = "evt-1" },
		"event in year 2999": func(d *Document) {
			d.EventTime = "2999-01-01T00:00:00.000000Z"
			d.Timestamp = d.EventTime
		},
		"timestamp not event time": func(d *Document) { d.Timestamp = FormatTime(testNow.Add(-time.Hour)) },
		"plain user id":            func(d *Document) { d.Actor.ID = "uid-1" },
		"plain study uid":          func(d *Document) { d.Target.ID = "1.2.3.4.5.6" },
		"unknown target type":      func(d *Document) { d.Target.Type = "patient" },
		"free text status":         func(d *Document) { d.Status = &Code{System: SystemJobStatus, Code: "it went fine"} },
		"status without system":    func(d *Document) { d.Status = &Code{Code: "completed"} },
		"local field without x-":   func(d *Document) { d.X = map[string]any{"note": "x"} },
		"missing tenant":           func(d *Document) { d.TenantID = "" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			document := validDocument()
			change(&document)
			if err := document.Validate(testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

func TestBuildPseudonymisesEveryIdentifier(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	parent := "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"
	source := mustJSON(t, Source{
		Source:            SourceIngestionJob,
		JobID:             "job-1",
		ProcessingRunID:   "run-1",
		ModelName:         "DeepCORO-SCAD",
		ModelVersion:      "1.1.0",
		Modality:          "XA",
		Status:            "completed",
		StudyServiceJobID: "ss-1",
		StudyInstanceUID:  "1.2.826.0.1.3680043.8.498.1",
		RequestedByUserID: "firebase-uid-9",
		RunTrigger:        "VIEWER_REQUEST",
	})
	document, err := Build(OutboxRow{
		Seq: 1, EventID: "6F1C1B7E-8D4E-4A51-9A1E-0B6F8F0A7C11", TenantID: "tenant-a",
		EventType: HumanOutput, RunID: "job-1", ParentEventID: &parent,
		EventTime: testNow.Add(-time.Second), Source: source,
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(mustJSON(t, document))
	for _, secret := range []string{"1.2.826.0.1.3680043.8.498.1", "firebase-uid-9"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("document holds %q in clear: %s", secret, raw)
		}
	}
	if document.Target.ID != logredact.Pseudonym("tenant-a", logredact.KindStudy, "1.2.826.0.1.3680043.8.498.1") {
		t.Fatal("target is not the tenant study pseudonym the audit logs use")
	}
	if document.Actor.Type.Code != "user" || document.Actor.ID != logredact.Pseudonym("tenant-a", logredact.KindUser, "firebase-uid-9") {
		t.Fatalf("actor = %+v", document.Actor)
	}
	if document.EventID != "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11" {
		t.Fatal("event id not lower-cased")
	}
	if document.OutputRef == nil || document.OutputRef.ID != "ss-1" {
		t.Fatal("completed output does not reference its result")
	}
	if document.X["x-processing_run_id"] != "run-1" || document.X["x-run_trigger"] != "VIEWER_REQUEST" {
		t.Fatalf("x = %v", document.X)
	}
}

// A run of another procedure phase is sealed with its phase; a diagnostic one
// is the document of before.
func TestBuildNamesTheProcedurePhaseOfAnotherPhase(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	build := func(phase string) *Document {
		source := mustJSON(t, Source{
			Source: SourceIngestionJob, JobID: "job-1", ProcessingRunID: "run-1",
			ModelName: "DeepCORO-JEPA", ModelVersion: "2.2.6", Modality: "XA", Status: "pending",
			StudyInstanceUID: "1.2.826.0.1.3680043.8.498.1", RequestedByUserID: "firebase-uid-9",
			RunTrigger: "VIEWER_REQUEST", ProcedurePhase: phase,
		})
		document, err := Build(OutboxRow{
			Seq: 1, EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a",
			EventType: InferenceStart, RunID: "job-1",
			EventTime: testNow.Add(-time.Second), Source: source,
		}, testNow)
		if err != nil {
			t.Fatal(err)
		}
		return document
	}

	postPci := build("post_pci")
	if postPci.X["x-procedure_phase"] != "post_pci" {
		t.Fatalf("x = %v", postPci.X)
	}
	if !strings.Contains(string(mustJSON(t, postPci)), `"x-procedure_phase":"post_pci"`) {
		t.Fatal("the sealed document does not name the phase")
	}
	if _, named := build("").X["x-procedure_phase"]; named {
		t.Fatal("a diagnostic run names a phase")
	}
}

func TestBuildWithoutUserIsASystemEvent(t *testing.T) {
	document, err := Build(OutboxRow{
		EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "tenant-a",
		EventType: InferenceStart, RunID: "job-1", EventTime: testNow,
		Source: []byte(`{"source":"ingestion-job","model_name":"m","status":"pending"}`),
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Actor.Type.Code != "system" || document.Actor.ID != "" || document.Target != nil {
		t.Fatalf("document = %+v", document)
	}
}

func TestIndexName(t *testing.T) {
	if got := IndexName("MHI1-ygu02"); got != "medlog-events-mhi1-ygu02" {
		t.Fatal(got)
	}
	if got := IndexName("a/b c*"); got != "medlog-events-a-b-c" {
		t.Fatal(got)
	}
}

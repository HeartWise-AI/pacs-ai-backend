package medlog

import (
	"errors"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/logredact"
)

func TestTriggerCodeCoversEveryWayARunStarts(t *testing.T) {
	cases := []struct{ trigger, origin, source, want string }{
		{"AUTO", "", SourceIngestionJob, "auto-screening"},
		{"MANUAL_REPROCESS", "", SourceIngestionJob, "reprocess"},
		{"MANUAL_REPROCESS", "reprocess-batch", SourceIngestionJob, "reprocess-batch"},
		{"VIEWER_REQUEST", "", SourceIngestionJob, "viewer-request"},
		{"VIEWER_REQUEST", "upload-autorun", SourceIngestionJob, "upload-autorun"},
		{"VIEWER_REQUEST", "wake-run", SourceIngestionJob, "wake-run"},
		{"LEGACY_IMPORT", "", SourceIngestionJob, "legacy-import"},
		{"", "", SourceDirectPredict, "direct-predict"},
		{"", "", SourceChat, "chat-turn"},
		{"", "chat-agent", SourceStudyService, "chat-agent"},
	}
	for _, c := range cases {
		if got := TriggerCode(c.trigger, c.origin, c.source); got != c.want {
			t.Errorf("TriggerCode(%q,%q,%q) = %q, want %q", c.trigger, c.origin, c.source, got, c.want)
		}
	}
}

func TestBuildPutsTheTriggerInACodedField(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	document, err := Build(OutboxRow{
		EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "t", EventType: InferenceStart, RunID: "job-1", EventTime: testNow,
		Source: []byte(`{"source":"ingestion-job","model_name":"PanEcho","status":"pending","run_trigger":"VIEWER_REQUEST","run_origin":"upload-autorun"}`),
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if document.Trigger == nil || document.Trigger.Code != "upload-autorun" || document.Trigger.System != SystemTrigger {
		t.Fatalf("trigger = %+v", document.Trigger)
	}
	if document.Model.Kind != "vision" || document.SchemaVersion != SchemaVersion {
		t.Fatalf("document = %+v", document)
	}
}

func TestBuildAModelVoteHoldsCodesOnly(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	parent := "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"
	source := Source{
		Source: SourceModelFeedback, ModelName: "DeepCORO-SCAD", UserID: "uid-7", Rating: "down",
		ReasonCodes: []string{"q1:wrong_vessel", "Le segment est faux"}, FeedbackAction: "changed",
		RaterRole: "cardiologist", HasComment: true, OutputRefSystem: SystemModelFeedback, OutputRefID: "fb-1",
		StudyInstanceUID: "1.2.3.4.5.6",
	}
	document, err := Build(OutboxRow{
		EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "t", EventType: UserFeedback, RunID: "job-1",
		ParentEventID: &parent, EventTime: testNow, Source: encodeJSON(source),
	}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	f := document.Feedback
	if f == nil || f.Rating.Code != "down" || f.Action != "changed" || !f.HasComment || len(f.Reasons) != 2 || f.Reasons[0].Code != "q1:wrong_vessel" {
		t.Fatalf("feedback = %+v", f)
	}
	if !strings.HasPrefix(f.Reasons[1].Code, "h-") {
		t.Fatalf("free text reason not hashed: %q", f.Reasons[1].Code)
	}
	raw := string(encodeJSON(document))
	for _, secret := range []string{"Le segment", "uid-7", "1.2.3.4.5.6"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("vote holds %q in clear", secret)
		}
	}
	if document.Status != nil || document.Trigger != nil {
		t.Fatal("a vote has no job status or run trigger")
	}
}

func TestValidateFeedbackRules(t *testing.T) {
	vote := func() Document {
		d := validDocument()
		d.EventType, d.Status = UserFeedback, nil
		d.Feedback = &Feedback{Rating: Code{System: SystemFeedbackRating, Code: "up"}, Action: "set"}
		return d
	}
	ok := vote()
	if err := ok.Validate(testNow); err != nil {
		t.Fatalf("valid vote rejected: %v", err)
	}
	cases := map[string]func(*Document){
		"vote without feedback":      func(d *Document) { d.Feedback = nil },
		"feedback on an output":      func(d *Document) { d.EventType = HumanOutput },
		"unknown rating":             func(d *Document) { d.Feedback.Rating.Code = "5-stars" },
		"rating from another system": func(d *Document) { d.Feedback.Rating.System = SystemJobStatus },
		"unknown action":             func(d *Document) { d.Feedback.Action = "deleted" },
		"free text reason": func(d *Document) {
			d.Feedback.Reasons = []Code{{System: SystemFeedbackReason, Code: "the vessel is wrong"}}
		},
		"unknown model kind": func(d *Document) { d.Model.Kind = "oracle" },
		"trigger from another system": func(d *Document) {
			d.EventType, d.Feedback = HumanOutput, nil
			d.Trigger = &Code{System: SystemJobStatus, Code: "auto-screening"}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			d := vote()
			change(&d)
			if err := d.Validate(testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
	v1 := validDocument()
	v1.SchemaVersion = SchemaVersion1
	if err := v1.Validate(testNow); err != nil {
		t.Fatalf("a version 1 document must stay valid: %v", err)
	}
}

func TestDecodeIntakeRejectsUnknownFieldsAndText(t *testing.T) {
	if _, err := DecodeIntake([]byte(`{"events":[{"event_id":"x","comment":"hello"}]}`)); err == nil {
		t.Fatal("an unknown field (free text) was accepted")
	}
	if _, err := DecodeIntake([]byte(`{"events":[]} {}`)); err == nil {
		t.Fatal("trailing data accepted")
	}
	if _, err := intakeLocal(map[string]any{"x-skill": "echo", "x-tool_count": 3.0, "x-ok": true}); err != nil {
		t.Fatal(err)
	}
	for name, fields := range map[string]map[string]any{
		"no x- prefix":  {"skill": "echo"},
		"x-source":      {"x-source": "fake"},
		"nested object": {"x-args": map[string]any{"q": "text"}},
		"long string":   {"x-note": strings.Repeat("a", 201)},
	} {
		if _, err := intakeLocal(fields); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	_ = time.Now
}

func TestAnAnnotationStatesTheTriggerOfAnEarlierEvent(t *testing.T) {
	parent := "0d5e0c39-2f0c-4c2f-8f0e-6a8a3b1d9e22"
	document, err := Build(OutboxRow{
		EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "t", EventType: Annotation, RunID: "job-1",
		ParentEventID: &parent, EventTime: testNow,
		Source: encodeJSON(Source{Source: SourceAnnotation, RunOrigin: "auto-screening", Local: map[string]any{"x-annotates": "trigger"}}),
	}, testNow)
	if err != nil || document.Trigger == nil || document.Trigger.Code != "auto-screening" {
		t.Fatalf("annotation: %+v %v", document, err)
	}
	orphan := *document
	orphan.ParentEventID = ""
	if err := orphan.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatal("an annotation without the event it annotates was accepted")
	}
	if got := annotationTrigger("api-pacs", []byte(`{"x":{"x-run_trigger":"AUTO"}}`)); got != "auto-screening" {
		t.Fatal(got)
	}
	if got := annotationTrigger("study-service", []byte(`{"x":{}}`)); got != "by-study" {
		t.Fatal(got)
	}
}

func TestAVoteOnAWholeModelHasNoParent(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	document, err := Build(OutboxRow{
		EventID: "6f1c1b7e-8d4e-4a51-9a1e-0b6f8f0a7c11", TenantID: "t", EventType: UserFeedback, RunID: "model:DeepCORO-SCAD",
		EventTime: testNow, Source: encodeJSON(Source{Source: SourceModelFeedback, ModelName: "DeepCORO-SCAD", UserID: "u",
			Rating: "up", FeedbackAction: "set", FeedbackScope: "model"}),
	}, testNow)
	if err != nil || document.Feedback.Scope != "model" {
		t.Fatalf("model vote: %+v %v", document, err)
	}
	bad := *document
	bad.RunID = "job-1"
	if err := bad.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatal("a model vote outside model:<model> was accepted")
	}
	bad = *document
	feedback := *document.Feedback
	feedback.Scope = ""
	bad.Feedback = &feedback
	if err := bad.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatal("a result vote without a parent was accepted")
	}
}

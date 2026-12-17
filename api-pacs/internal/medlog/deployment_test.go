package medlog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/logredact"
	"api-pacs/module/access/identity"
)

func digest64(ch byte) string {
	return "sha256:" + strings.Repeat(string(ch), 64)
}

func a5Draft(actionKind string) DeploymentDraft {
	return DeploymentDraft{
		EventID:        "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		SiteID:         "site-a",
		TenantID:       "tenant-a",
		OperationID:    "operation-1",
		OperationSeq:   1,
		RegistrationID: "registration-1",
		A5Kind:         actionKind,
		Stage:          "resolve_active",
		Outcome:        "PENDING",
		OccurredAt:     testNow.Add(-time.Minute),
		ModelName:      "DeepCORO-SCAD",
		ModelVersion:   "1.2.0",
		Source:         DeploymentArtifact{ImageDigest: digest64('a'), ContainerID: "c-old"},
		Target:         DeploymentArtifact{ImageDigest: digest64('b'), CatalogVersionID: "cat-2", ModelVersion: "1.2.0"},
	}
}

func userPrincipal() identity.Principal {
	return identity.Principal{
		Subject:  "user-1",
		Kind:     identity.KindUser,
		TenantID: "tenant-a",
		SiteID:   "site-a",
	}
}

func TestBuildDeploymentRoundTripsEveryA5Outcome(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	cases := []struct {
		kind   string
		action string
		fact   string
	}{
		{A5KindTransition, ActionTransition, FactCommitted},
		{A5KindDenied, ActionDenied, FactRejected},
		{A5KindCancelled, ActionCancelled, FactCommitted},
		{A5KindCleanupWarning, ActionCleanupWarning, FactCommitted},
		{A5KindUnknownHostChange, ActionHostObserve, FactUncertain},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			draft := a5Draft(tc.kind)
			if tc.kind == A5KindDenied {
				draft.OperationID = ""
				draft.CorrelationID = "corr-denied-1"
				draft.Outcome = "DENIED"
				draft.ReasonCode = "FORBIDDEN_ACCESS"
				draft.Stage = ""
			}
			if tc.kind == A5KindUnknownHostChange {
				draft.OperationID = ""
				draft.CorrelationID = "corr-host-1"
				draft.Outcome = "OBSERVED"
				draft.ActivationID = ""
				draft.ActivationSeq = 0
			}
			if tc.kind == A5KindCleanupWarning {
				draft.CleanupWarning = true
				draft.Outcome = "SUCCEEDED"
			}
			if tc.kind == A5KindCancelled {
				draft.Outcome = "INTERRUPTED"
			}
			doc, err := BuildDeployment(draft, userPrincipal(), draft.OccurredAt)
			if err != nil {
				t.Fatal(err)
			}
			if doc.EventType != Deployment || doc.Deployment.Action != tc.action || doc.Deployment.FactKind != tc.fact {
				t.Fatalf("doc=%+v payload=%+v", doc, doc.Deployment)
			}
			raw, err := Seal(doc, 1, GenesisHash)
			if err != nil {
				t.Fatal(err)
			}
			parsed, err := Parse(raw, draft.OccurredAt.Add(time.Minute))
			if err != nil {
				t.Fatalf("parse sealed: %v", err)
			}
			if parsed.Deployment.Action != tc.action {
				t.Fatalf("action=%s", parsed.Deployment.Action)
			}
			if err := NewVerifier(0, GenesisHash).Add(raw); err != nil {
				t.Fatal(err)
			}
			round, err := json.Marshal(parsed)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Parse(round, draft.OccurredAt.Add(time.Minute)); err != nil {
				t.Fatalf("re-serialize: %v", err)
			}
		})
	}
}

func TestBuildDeploymentRejectsNegativeFixtures(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	cases := map[string]func(*DeploymentDraft){
		"unknown action":     func(d *DeploymentDraft) { d.A5Kind = ""; d.Action = "explode" },
		"malformed event id": func(d *DeploymentDraft) { d.EventID = "not-a-uuid" },
		"invalid digest":     func(d *DeploymentDraft) { d.Target.ImageDigest = "sha256:zzzz" },
		"overlong reason": func(d *DeploymentDraft) {
			d.ReasonCode = strings.Repeat("R", 200)
		},
		"forbidden patient target via digest field": func(d *DeploymentDraft) {
			d.Target.ImageReference = "1.2.840.10008.1.2.1.99999"
		},
		"secret in identity": func(d *DeploymentDraft) {
			d.Source.ImageReference = "registry/token=leak:tag"
		},
		"denied with invented activation": func(d *DeploymentDraft) {
			d.A5Kind = A5KindDenied
			d.OperationID = ""
			d.CorrelationID = "corr-1"
			d.ActivationID = "activation-1"
			d.ActivationSeq = 1
		},
		"missing occurrence time": func(d *DeploymentDraft) { d.OccurredAt = time.Time{} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			draft := a5Draft(A5KindTransition)
			mutate(&draft)
			if _, err := BuildDeployment(draft, userPrincipal(), testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

func TestBuildDeploymentNeverInventsApprover(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	doc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Deployment.Attribution.ApproverID != "" {
		t.Fatalf("invented approver %q", doc.Deployment.Attribution.ApproverID)
	}
	draft := a5Draft(A5KindTransition)
	draft.ApproverSubject = "approver-9"
	withApprover, err := BuildDeployment(draft, userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	want := logredact.Pseudonym("tenant-a", logredact.KindUser, "approver-9")
	if withApprover.Deployment.Attribution.ApproverID != want {
		t.Fatalf("approver=%q want %q", withApprover.Deployment.Attribution.ApproverID, want)
	}
}

func TestBuildDeploymentRecordsUnknownOriginHonestly(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	doc, err := BuildDeployment(a5Draft(A5KindTransition), identity.Principal{}, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Deployment.Attribution.Origin != DeploymentOriginUnknown || doc.Deployment.Attribution.OriginAuthenticated {
		t.Fatalf("attr=%+v", doc.Deployment.Attribution)
	}
}

func TestBuildDeploymentIsolatesTenantsAndPseudonyms(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	draftA := a5Draft(A5KindTransition)
	draftB := a5Draft(A5KindTransition)
	draftB.TenantID = "tenant-b"
	draftB.EventID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	principal := userPrincipal()
	docA, err := BuildDeployment(draftA, principal, testNow)
	if err != nil {
		t.Fatal(err)
	}
	principal.TenantID = "tenant-b"
	docB, err := BuildDeployment(draftB, principal, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if docA.Deployment.Attribution.RequestingHuman == docB.Deployment.Attribution.RequestingHuman {
		t.Fatal("identical human subject produced the same pseudonym across tenants")
	}
	if docA.TenantID == docB.TenantID {
		t.Fatal("tenants not isolated")
	}
}

func TestDeploymentOmitemptyPreservesCanonicalHash(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	draft := a5Draft(A5KindTransition)
	draft.Generation = 0
	draft.ActivationSeq = 0
	doc, err := BuildDeployment(draft, userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"generation":0`) || strings.Contains(string(raw), `"activation_seq":0`) {
		t.Fatalf("zero values serialized: %s", raw)
	}
}

func TestDeploymentDedupeKeyAndPayloadEquality(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	doc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	key := DeploymentDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, doc.Deployment.FactKind)
	if !strings.HasPrefix(key, "deploy:site-a:tenant-a:operation-1:1:") {
		t.Fatalf("key=%q", key)
	}
	identical, err := CompareDeploymentPayloads(doc.Deployment, doc.Deployment)
	if err != nil || !identical {
		t.Fatalf("identical=%v err=%v", identical, err)
	}
	other := *doc.Deployment
	other.Outcome = "FAILED"
	identical, err = CompareDeploymentPayloads(doc.Deployment, &other)
	if err != nil || identical {
		t.Fatalf("conflict not detected identical=%v err=%v", identical, err)
	}
	d1, _ := DeploymentPayloadDigest(doc.Deployment)
	d2, _ := DeploymentPayloadDigest(&other)
	if d1 == d2 {
		t.Fatal("conflicting payloads share digest")
	}
}

func TestMapA5KindAndProducerTable(t *testing.T) {
	for kind, want := range map[string]string{
		A5KindTransition: ActionTransition, A5KindDenied: ActionDenied,
		A5KindCancelled: ActionCancelled, A5KindCleanupWarning: ActionCleanupWarning,
		A5KindUnknownHostChange: ActionHostObserve,
	} {
		got, ok := MapA5Kind(kind)
		if !ok || got != want {
			t.Fatalf("%s -> %s ok=%v", kind, got, ok)
		}
	}
	if _, ok := MapA5Kind("deployment.unknown"); ok {
		t.Fatal("unknown kind accepted")
	}
	table := DeploymentProducerTable()
	if len(table) < 10 {
		t.Fatalf("producer table too short: %d", len(table))
	}
	existing := 0
	for _, row := range table {
		if row.Exists {
			existing++
			if row.Producer == "" {
				t.Fatalf("existing action %s missing producer", row.Action)
			}
		}
	}
	if existing < 5 {
		t.Fatalf("expected A5 producers, got %d", existing)
	}
}

func TestIntakeRejectsForgedDeploymentFacts(t *testing.T) {
	if _, err := DecodeIntake([]byte(`{"events":[{"event_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","event_type":"inference-start","run_id":"chat-1","event_time":"2026-12-17T15:00:00.000000Z","tenant_id":"t","deployment":{"action":"transition"}}]}`)); err == nil {
		t.Fatal("deployment payload attached to clinical intake event was accepted")
	}
	if err := rejectDeploymentIntake(IntakeEvent{EventType: Deployment, RunID: "chat-1"}); !errors.Is(err, ErrIntakeForbidden) {
		t.Fatalf("deployment event_type: %v", err)
	}
	if err := rejectDeploymentIntake(IntakeEvent{EventType: InferenceStart, RunID: "deploy:op:x"}); !errors.Is(err, ErrIntakeForbidden) {
		t.Fatalf("deploy run_id: %v", err)
	}
	if err := rejectDeploymentIntake(IntakeEvent{EventType: InferenceStart, RunID: "chat-1"}); err != nil {
		t.Fatalf("clinical event rejected: %v", err)
	}
	if _, err := intakeLocal(map[string]any{"x-deployment_action": "transition"}); err == nil {
		t.Fatal("x-deployment_* accepted")
	}
	if _, err := intakeLocal(map[string]any{"x-operation_id": "op-1"}); err == nil {
		t.Fatal("x-operation_id accepted")
	}
}

func TestClinicalProducersStillValidate(t *testing.T) {
	doc := validDocument()
	if err := doc.Validate(testNow); err != nil {
		t.Fatal(err)
	}
	if !IsClinicalEventType(HumanOutput) || IsClinicalEventType(Deployment) {
		t.Fatal("clinical classification wrong")
	}
}

func TestMixedClinicalAndDeploymentChainPreservesClinicalTotals(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	clinical := validDocument()
	clinical.EventID = "11111111-1111-4111-8111-111111111111"
	clinical.EventType = InferenceStart
	clinical.ParentEventID = ""
	clinical.Status = &Code{System: SystemJobStatus, Code: "pending"}
	clinicalRaw, err := Seal(&clinical, 1, GenesisHash)
	if err != nil {
		t.Fatal(err)
	}
	deployDoc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	deployDoc.EventID = "22222222-2222-4222-8222-222222222222"
	deployRaw, err := Seal(deployDoc, 2, clinical.Chain.Hash)
	if err != nil {
		t.Fatal(err)
	}
	child := validDocument()
	child.EventID = "33333333-3333-4333-8333-333333333333"
	child.ParentEventID = clinical.EventID
	child.EventType = HumanOutput
	childRaw, err := Seal(&child, 3, deployDoc.Chain.Hash)
	if err != nil {
		t.Fatal(err)
	}
	verifier := NewVerifier(0, GenesisHash)
	for _, raw := range [][]byte{clinicalRaw, deployRaw, childRaw} {
		if err := verifier.Add(raw); err != nil {
			t.Fatal(err)
		}
	}
	clinicalCount := 0
	for _, raw := range [][]byte{clinicalRaw, deployRaw, childRaw} {
		var d Document
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		if IsClinicalEventType(d.EventType) {
			clinicalCount++
		}
	}
	var childDoc Document
	if err := json.Unmarshal(childRaw, &childDoc); err != nil {
		t.Fatal(err)
	}
	if childDoc.ParentEventID != clinical.EventID {
		t.Fatalf("parent link changed: %s", childDoc.ParentEventID)
	}
	if clinicalCount != 2 {
		t.Fatalf("clinical totals=%d", clinicalCount)
	}
}

func TestFixedPreChangeV1V2ChainFixturesByteForByte(t *testing.T) {
	dir := filepath.Join("testdata", "chain_fixtures")
	v1, err := os.ReadFile(filepath.Join(dir, "v1_event.json"))
	if err != nil {
		t.Fatal(err)
	}
	v2, err := os.ReadFile(filepath.Join(dir, "v2_event.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Fixtures are stored without trailing newline; verify exact sealed bytes
	// still hash-verify with the unchanged Seal/HashDocument algorithm.
	verifier := NewVerifier(0, GenesisHash)
	if err := verifier.Add(v1); err != nil {
		t.Fatalf("v1 fixture: %v", err)
	}
	if err := verifier.Add(v2); err != nil {
		t.Fatalf("v2 fixture: %v", err)
	}
	if _, err := Parse(v1, farFuture); err != nil {
		t.Fatalf("v1 parse: %v", err)
	}
	if _, err := Parse(v2, farFuture); err != nil {
		t.Fatalf("v2 parse: %v", err)
	}
	tampered := append([]byte(nil), v2...)
	tampered = []byte(strings.Replace(string(tampered), `"completed"`, `"failed"`, 1))
	bad := NewVerifier(0, GenesisHash)
	_ = bad.Add(v1)
	if err := bad.Add(tampered); err == nil {
		t.Fatal("tampered v2 fixture verified")
	}
}

func TestDeploymentRunIDBoundedRepresentation(t *testing.T) {
	op, err := DeploymentRunID("operation-1", "")
	if err != nil || op != RunIDPrefixOperation+"operation-1" {
		t.Fatalf("op=%q err=%v", op, err)
	}
	corr, err := DeploymentRunID("", "corr-1")
	if err != nil || corr != RunIDPrefixCorrelation+"corr-1" {
		t.Fatalf("corr=%q err=%v", corr, err)
	}
	denied, err := DeploymentRunID("denied:abc", "")
	if err != nil || !strings.HasPrefix(denied, RunIDPrefixCorrelation) {
		t.Fatalf("denied=%q err=%v", denied, err)
	}
}

package medlog

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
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
		ModelKind:      "vision",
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
		kind              string
		action            string
		fact              string
		wantRunPrefix     string
		wantOperationPref string
	}{
		{A5KindTransition, ActionTransition, FactCommitted, RunIDPrefixOperation, ""},
		{A5KindDenied, ActionDenied, FactRejected, RunIDPrefixCorrelation, OperationIDPrefixDenied},
		{A5KindCancelled, ActionCancelled, FactCommitted, RunIDPrefixOperation, ""},
		{A5KindCleanupWarning, ActionCleanupWarning, FactCommitted, RunIDPrefixOperation, ""},
		{A5KindUnknownHostChange, ActionHostObserve, FactUncertain, RunIDPrefixCorrelation, OperationIDPrefixHost},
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
				draft.Stage = ""
				draft.ActivationID = ""
				draft.ActivationSeq = 0
			}
			if tc.kind == A5KindCleanupWarning {
				draft.CleanupWarning = true
				draft.Outcome = "COMPLETED"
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
			if !strings.HasPrefix(doc.RunID, tc.wantRunPrefix) {
				t.Fatalf("run_id=%q want prefix %q", doc.RunID, tc.wantRunPrefix)
			}
			if tc.wantOperationPref != "" {
				wantOp := tc.wantOperationPref + doc.Deployment.CorrelationID
				if doc.Deployment.OperationID != wantOp {
					t.Fatalf("operation_id=%q want %q", doc.Deployment.OperationID, wantOp)
				}
				if doc.RunID != RunIDPrefixCorrelation+wantOp {
					t.Fatalf("run_id=%q want %q", doc.RunID, RunIDPrefixCorrelation+wantOp)
				}
				if doc.Deployment.ActivationID != "" || doc.Deployment.ActivationSeq != 0 {
					t.Fatalf("activation invented: %+v", doc.Deployment)
				}
				if doc.Deployment.CorrelationID == "" {
					t.Fatal("correlation_id missing")
				}
			} else if doc.RunID != RunIDPrefixOperation+doc.Deployment.OperationID {
				t.Fatalf("run_id=%q want %q", doc.RunID, RunIDPrefixOperation+doc.Deployment.OperationID)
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
		"unknown action": func(d *DeploymentDraft) { d.A5Kind = ""; d.Action = "explode" },
		"unknown reason": func(d *DeploymentDraft) { d.ReasonCode = "TOTALLY_MADE_UP" },
		"unknown stage":  func(d *DeploymentDraft) { d.Stage = "do_magic" },
		"unknown outcome": func(d *DeploymentDraft) {
			d.Outcome = "SUCCEEDED"
		},
		"free-text error": func(d *DeploymentDraft) {
			d.ReasonCode = "unexpected free text denial"
		},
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
		"missing site":            func(d *DeploymentDraft) { d.SiteID = "" },
		"legacy import without legacy": func(d *DeploymentDraft) {
			d.LegacyImport = true
			d.Legacy = nil
		},
		"legacy without legacy import": func(d *DeploymentDraft) {
			d.LegacyImport = false
			d.Legacy = &LegacyProvenance{OriginalTime: FormatTime(testNow)}
		},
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
	t.Run("overlong site_id", func(t *testing.T) {
		draft := a5Draft(A5KindTransition)
		draft.SiteID = strings.Repeat("s", maxDeploymentSiteID+1)
		principal := userPrincipal()
		principal.SiteID = draft.SiteID
		if _, err := BuildDeployment(draft, principal, testNow); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted: %v", err)
		}
	})
	t.Run("overlong operation_id", func(t *testing.T) {
		draft := a5Draft(A5KindTransition)
		draft.OperationID = strings.Repeat("o", maxDeploymentOperation+1)
		if _, err := BuildDeployment(draft, userPrincipal(), testNow); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted: %v", err)
		}
	})
}

func TestBuildDeploymentRejectsCrossTenantPrincipal(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	principal := userPrincipal()
	principal.TenantID = "other-tenant"
	if _, err := BuildDeployment(a5Draft(A5KindTransition), principal, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cross-tenant accepted: %v", err)
	}
	principal = userPrincipal()
	principal.SiteID = "other-site"
	if _, err := BuildDeployment(a5Draft(A5KindTransition), principal, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cross-site accepted: %v", err)
	}
}

func TestBuildDeploymentRejectsAuthenticatedPrincipalMissingScope(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	emptyTenant := userPrincipal()
	emptyTenant.TenantID = ""
	if _, err := BuildDeployment(a5Draft(A5KindTransition), emptyTenant, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty principal tenant accepted: %v", err)
	}
	emptySite := userPrincipal()
	emptySite.SiteID = ""
	if _, err := BuildDeployment(a5Draft(A5KindTransition), emptySite, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty principal site accepted: %v", err)
	}
	machine := identity.Principal{
		Subject: "svc-1", Kind: identity.KindMachine, ServiceID: "deployer",
		TenantID: "tenant-a", SiteID: "",
	}
	if _, err := BuildDeployment(a5Draft(A5KindTransition), machine, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("machine with empty site accepted: %v", err)
	}
	systemNoID := identity.Principal{
		Kind: identity.KindSystem, TenantID: "tenant-a", SiteID: "site-a",
	}
	if _, err := BuildDeployment(a5Draft(A5KindTransition), systemNoID, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("KindSystem without identity accepted: %v", err)
	}
	legacy := a5Draft(A5KindTransition)
	legacy.LegacyImport = true
	legacy.Legacy = &LegacyProvenance{OriginalTime: FormatTime(testNow.Add(-time.Hour))}
	legacy.ImportedAttribution = ImportedAttribution{RequestingHuman: "legacy-user", Origin: DeploymentOriginImported}
	if _, err := BuildDeployment(legacy, emptyTenant, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("legacy import with empty principal tenant accepted: %v", err)
	}
	if _, err := BuildDeployment(legacy, identity.Principal{}, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("legacy import with vacant principal accepted: %v", err)
	}
}

func TestDeploymentDedupeKeyRejectsOverlong(t *testing.T) {
	_, err := DeploymentDedupeKey(strings.Repeat("s", 80), strings.Repeat("t", 80), strings.Repeat("o", 80), 1, FactCommitted)
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("overlong dedupe key accepted: %v", err)
	}
}

func TestValidateRejectsSchemaVersionMismatches(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	doc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	doc.SchemaVersion = SchemaVersion
	if err := doc.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("v2 deployment accepted: %v", err)
	}
	clinical := validDocument()
	clinical.SchemaVersion = SchemaVersion3
	if err := clinical.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("v3 clinical accepted: %v", err)
	}
	doc, err = BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	doc.X = map[string]any{"x-note": "nope"}
	if err := doc.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("deployment x fields accepted: %v", err)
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
	docA, err := BuildDeployment(draftA, userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	principalB := userPrincipal()
	principalB.TenantID = "tenant-b"
	docB, err := BuildDeployment(draftB, principalB, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if docA.Deployment.Attribution.RequestingHuman == docB.Deployment.Attribution.RequestingHuman {
		t.Fatal("identical human subject produced the same pseudonym across tenants")
	}
}

func TestBuildDeploymentLegacyImportAttribution(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	draft := a5Draft(A5KindTransition)
	draft.LegacyImport = true
	draft.ImportedAttribution = ImportedAttribution{
		RequestingHuman: "legacy-user",
		EffectiveActor:  "legacy-user",
		Origin:          DeploymentOriginImported,
	}
	draft.Legacy = &LegacyProvenance{
		OriginalTime:      FormatTime(testNow.Add(-time.Hour)),
		OriginalOperation: "legacy-op-1",
		OriginalSequence:  3,
		LegacyEventID:     "cccccccc-cccc-4ccc-8ccc-cccccccccccc",
		LegacyHash:        strings.Repeat("a", 64),
		LegacySchema:      "pacs-ai-deployment-audit/1",
	}
	operator := userPrincipal()
	doc, err := BuildDeployment(draft, operator, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Deployment.Attribution.Origin != DeploymentOriginImported {
		t.Fatalf("origin=%s", doc.Deployment.Attribution.Origin)
	}
	want := logredact.Pseudonym("tenant-a", logredact.KindUser, "legacy-user")
	if doc.Deployment.Attribution.RequestingHuman != want {
		t.Fatalf("imported human=%q", doc.Deployment.Attribution.RequestingHuman)
	}
	operatorPseudo := logredact.Pseudonym("tenant-a", logredact.KindUser, "user-1")
	if doc.Deployment.Attribution.RequestingHuman == operatorPseudo {
		t.Fatal("legacy import attributed to the importing operator")
	}
	bad := a5Draft(A5KindTransition)
	bad.LegacyImport = true
	bad.Legacy = &LegacyProvenance{OriginalTime: "not-a-time"}
	if _, err := BuildDeployment(bad, operator, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad legacy time accepted: %v", err)
	}
	authOrigin := a5Draft(A5KindTransition)
	authOrigin.LegacyImport = true
	authOrigin.Legacy = &LegacyProvenance{OriginalTime: FormatTime(testNow.Add(-time.Hour))}
	authOrigin.ImportedAttribution = ImportedAttribution{
		RequestingHuman: "legacy-user", Origin: DeploymentOriginAuthenticated,
	}
	if _, err := BuildDeployment(authOrigin, operator, testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("imported authenticated origin accepted: %v", err)
	}
	if doc.Deployment.Attribution.OriginAuthenticated {
		t.Fatal("imported attribution marked origin_authenticated")
	}
}

func TestDeploymentOmitemptyPreservesCanonicalHash(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	draft := a5Draft(A5KindTransition)
	draft.Generation = 0
	draft.ActivationSeq = 0
	draft.Source = DeploymentArtifact{}
	doc, err := BuildDeployment(draft, userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"generation":0`) || strings.Contains(string(raw), `"activation_seq":0`) ||
		strings.Contains(string(raw), `"source":{}`) {
		t.Fatalf("zero values serialized: %s", raw)
	}
}

func TestDeploymentDedupeKeyAndPayloadEquality(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	doc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	key, err := DeploymentDedupeKey(doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID, doc.Deployment.OperationSeq, doc.Deployment.FactKind)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, "deploy:site-a:tenant-a:operation-1:1:") || len(key) > maxDedupeKeyLen {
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
}

func TestValidateOperationOrder(t *testing.T) {
	if err := ValidateOperationOrder(0, 1); err != nil {
		t.Fatal(err)
	}
	if err := ValidateOperationOrder(3, 4); err != nil {
		t.Fatal(err)
	}
	if err := ValidateOperationOrder(3, 5); !errors.Is(err, ErrInvalid) {
		t.Fatalf("gap accepted: %v", err)
	}
	if err := ValidateOperationOrder(3, 3); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate seq accepted: %v", err)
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
	table := DeploymentProducerTable()
	for _, row := range table {
		if row.Action == ActionExecute || row.Action == ActionRollback {
			if row.Exists {
				t.Fatalf("%s must remain reserved", row.Action)
			}
		}
	}
}

func TestActorFromAttributionLabelsAgentsAsSystem(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	draft := a5Draft(A5KindTransition)
	principal := identity.Principal{
		Subject: "svc-1", Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a", ServiceID: "deployer",
	}
	doc, err := BuildDeployment(draft, principal, testNow)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Actor.Type.Code != "system" {
		t.Fatalf("agent actor type=%q", doc.Actor.Type.Code)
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
	for _, key := range []string{
		"x-operation_seq", "x-correlation_id", "x-registration_id", "x-activation_seq",
		"x-activation_id", "x-activation_provenance", "x-image_digest", "x-generation",
		"x-catalog_version_id", "x-restored_from_activation_id", "x-operation_id",
	} {
		if _, err := intakeLocal(map[string]any{key: "x"}); err == nil {
			t.Fatalf("%s accepted", key)
		}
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

func TestJobCoverageQueryExcludesDeploymentFromSinceWindow(t *testing.T) {
	// jobCoverageQuery is the SQL Verify executes; it must be built from
	// ClinicalOutboxSincePredicate (not a duplicate hard-coded filter).
	if !strings.Contains(jobCoverageQuery, ClinicalOutboxSincePredicate) {
		t.Fatalf("Verify jobCoverageQuery missing ClinicalOutboxSincePredicate: %s", jobCoverageQuery)
	}
	if !strings.Contains(jobCoverageQuery, "event_type <> 'deployment'") {
		t.Fatal("production coverage query does not exclude deployment from since")
	}
	if strings.Contains(jobCoverageQuery, "::") {
		t.Fatal("jobCoverageQuery still uses :: casts")
	}
	if IsClinicalEventType(Deployment) {
		t.Fatal("deployment counted as clinical")
	}
}

func TestMixedClinicalAndDeploymentChainKeepsParentLinks(t *testing.T) {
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
		_ = json.Unmarshal(raw, &d)
		if IsClinicalEventType(d.EventType) {
			clinicalCount++
		}
	}
	var childDoc Document
	_ = json.Unmarshal(childRaw, &childDoc)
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
	tampered := []byte(strings.Replace(string(v2), `"completed"`, `"failed"`, 1))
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
	denied, err := DeploymentRunID("denied:abc", "")
	if err != nil || denied != RunIDPrefixCorrelation+"denied:abc" {
		t.Fatalf("denied=%q err=%v", denied, err)
	}
	host, err := DeploymentRunID("host:abc", "")
	if err != nil || host != RunIDPrefixCorrelation+"host:abc" {
		t.Fatalf("host=%q err=%v", host, err)
	}
}

func TestElasticsearchDeploymentMappingMatchesPayloadTags(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(root, "elasticsearch", "setup-security.sh"))
	if err != nil {
		t.Fatal(err)
	}
	props := deploymentMappingProperties(t, string(script))
	assertESMappingCoversType(t, props, reflect.TypeOf(DeploymentPayload{}), "deployment")
}

func deploymentMappingProperties(t *testing.T, script string) map[string]any {
	t.Helper()
	script = strings.ReplaceAll(script, "__MEDLOG_TRIGGER_OVERRIDES__", "{}")
	marker := `"index_patterns": ["medlog-events-*"]`
	at := strings.Index(script, marker)
	if at < 0 {
		t.Fatal("medlog-events index template not found in setup-security.sh")
	}
	start := strings.LastIndex(script[:at], "{")
	if start < 0 {
		t.Fatal("template JSON start not found")
	}
	raw, err := extractJSONObject(script[start:])
	if err != nil {
		t.Fatal(err)
	}
	var template map[string]any
	if err := json.Unmarshal(raw, &template); err != nil {
		t.Fatalf("parse template: %v", err)
	}
	deployment, err := digMap(template, "template", "mappings", "properties", "deployment")
	if err != nil {
		t.Fatal(err)
	}
	if dyn, _ := deployment["dynamic"].(string); dyn != "strict" {
		t.Fatalf("deployment.dynamic=%v want strict", deployment["dynamic"])
	}
	props, ok := deployment["properties"].(map[string]any)
	if !ok {
		t.Fatal("deployment.properties missing")
	}
	return props
}

func extractJSONObject(s string) ([]byte, error) {
	depth := 0
	inString := false
	escape := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inString {
			if escape {
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return []byte(s[:i+1]), nil
			}
		}
	}
	return nil, errors.New("unbalanced JSON object")
}

func digMap(root map[string]any, path ...string) (map[string]any, error) {
	cur := root
	for _, key := range path {
		next, ok := cur[key].(map[string]any)
		if !ok {
			return nil, errors.New("missing path " + strings.Join(path, "."))
		}
		cur = next
	}
	return cur, nil
}

func assertESMappingCoversType(t *testing.T, props map[string]any, typ reflect.Type, path string) {
	t.Helper()
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		t.Fatalf("%s is not a struct", path)
	}
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		tag := field.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		entry, ok := props[name]
		if !ok {
			t.Fatalf("ES mapping missing %s.%s", path, name)
		}
		ft := field.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		obj, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("%s.%s is not an object mapping", path, name)
		}
		nested, ok := obj["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s.%s.properties missing", path, name)
		}
		assertESMappingCoversType(t, nested, ft, path+"."+name)
	}
}

func TestBuildDeploymentAcceptsA5ProducerReasonCodes(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	cases := []struct {
		name, kind, outcome, reason string
		cleanup                     bool
	}{
		{"disabled candidate", A5KindTransition, "FAILED", apiError.InferenceCandidateDeploymentDisabled, false},
		{"failure", A5KindTransition, "FAILED", apiError.InferenceDeploymentFailed, false},
		{"interruption", A5KindCancelled, "INTERRUPTED", apiError.InferenceDeploymentInterrupted, false},
		{"rollback", A5KindTransition, "ROLLED_BACK", apiError.InferenceUpgradeConflict, false},
		{"denial", A5KindDenied, "DENIED", apiError.ForbiddenAccess, false},
		{"cleanup warning", A5KindCleanupWarning, "COMPLETED", apiError.InferenceDeploymentFailed, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			draft := a5Draft(tc.kind)
			draft.Outcome = tc.outcome
			draft.ReasonCode = tc.reason
			draft.CleanupWarning = tc.cleanup
			if tc.kind == A5KindDenied {
				draft.OperationID = ""
				draft.CorrelationID = "corr-deny-prod"
				draft.Stage = ""
			}
			if tc.kind == A5KindCleanupWarning {
				draft.Stage = "activate_candidate"
			}
			doc, err := BuildDeployment(draft, userPrincipal(), testNow)
			if err != nil {
				t.Fatal(err)
			}
			if doc.Deployment.ReasonCode != tc.reason {
				t.Fatalf("reason=%s", doc.Deployment.ReasonCode)
			}
		})
	}
}

func TestBuildDeploymentAcceptsAuthDenialReasonCodesFromA5(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	// Real authorize_actor / identity.Authorize / RecordDenied producers.
	for _, raw := range []string{
		apiError.AccessUnavailable,
		apiError.ForbiddenAccess,
		apiError.UnauthorizedAccess,
		apiError.MissingRecord,
		apiError.InvalidPayload,
	} {
		t.Run(raw, func(t *testing.T) {
			reason := deploymentaudit.ReasonCode(raw)
			draft := a5Draft(A5KindDenied)
			draft.OperationID = ""
			draft.CorrelationID = "corr-auth-" + strings.ToLower(raw)
			draft.Stage = ""
			draft.Outcome = "DENIED"
			draft.ReasonCode = reason
			doc, err := BuildDeployment(draft, userPrincipal(), testNow)
			if err != nil {
				t.Fatal(err)
			}
			if doc.Deployment.ReasonCode != reason {
				t.Fatalf("reason=%s want %s", doc.Deployment.ReasonCode, reason)
			}
		})
	}
}

func TestBuildDeploymentDelegatedAttributionParity(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	principal := identity.Principal{
		Subject: "agent-token", Kind: identity.KindDelegated,
		TenantID: "tenant-a", SiteID: "site-a",
		ServiceID: "deploy-svc", OnBehalfOf: "human-9",
	}
	doc, err := BuildDeployment(a5Draft(A5KindTransition), principal, testNow)
	if err != nil {
		t.Fatal(err)
	}
	attr := doc.Deployment.Attribution
	wantHuman := logredact.Pseudonym("tenant-a", logredact.KindUser, "human-9")
	wantAgent := logredact.Pseudonym("tenant-a", kindAgent, "deploy-svc")
	if attr.RequestingHuman != wantHuman || attr.DelegatedHuman != wantHuman {
		t.Fatalf("human fields=%+v", attr)
	}
	if attr.AgentID != wantAgent || attr.EffectiveActor != wantHuman {
		t.Fatalf("agent/effective=%+v", attr)
	}
	if attr.Origin != DeploymentOriginAgent || !attr.OriginAuthenticated {
		t.Fatalf("origin=%+v", attr)
	}
}

func TestBuildDeploymentValidationErrorsOmitSensitiveInput(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	markers := []string{"SENSITIVE_MARKER_PATIENT_12345", "SECRET_TOKEN_XYZ"}
	cases := []func(*DeploymentDraft){
		func(d *DeploymentDraft) { d.ReasonCode = markers[0] },
		func(d *DeploymentDraft) { d.Stage = markers[1] },
		func(d *DeploymentDraft) { d.Outcome = markers[0] },
		func(d *DeploymentDraft) { d.A5Kind = ""; d.Action = markers[1] },
		func(d *DeploymentDraft) {
			d.A5Kind = A5KindDenied
			d.OperationID = ""
			d.CorrelationID = markers[0]
			d.ActivationID = markers[1]
			d.Stage = ""
			d.Outcome = "DENIED"
			d.ReasonCode = apiError.ForbiddenAccess
		},
		func(d *DeploymentDraft) { d.Target.ImageDigest = "sha256:" + markers[1] },
		func(d *DeploymentDraft) {
			d.LegacyImport = true
			d.Legacy = &LegacyProvenance{OriginalTime: markers[0], OriginalOperation: markers[1]}
		},
	}
	for i, mutate := range cases {
		draft := a5Draft(A5KindTransition)
		mutate(&draft)
		_, err := BuildDeployment(draft, userPrincipal(), testNow)
		if err == nil {
			t.Fatalf("case %d accepted", i)
		}
		msg := err.Error()
		for _, marker := range markers {
			if strings.Contains(msg, marker) {
				t.Fatalf("case %d leaked %q in %q", i, marker, msg)
			}
		}
	}

	doc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	parseCases := []struct {
		name string
		mut  func(*Document)
	}{
		{"actor.type", func(d *Document) {
			// Invalid code shape (fails codePattern) that still embeds the marker.
			d.Actor.Type.Code = markers[0] + "!"
		}},
		{"schema_version", func(d *Document) {
			d.SchemaVersion = markers[1]
		}},
		{"event_type", func(d *Document) {
			d.EventType = markers[0]
		}},
	}
	for _, tc := range parseCases {
		t.Run("validate_"+tc.name, func(t *testing.T) {
			clone := *doc
			payload := *doc.Deployment
			clone.Deployment = &payload
			tc.mut(&clone)
			err := clone.Validate(testNow)
			if err == nil {
				t.Fatal("accepted")
			}
			for _, marker := range markers {
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("Validate leaked %q in %q", marker, err.Error())
				}
			}
		})
		t.Run("parse_"+tc.name, func(t *testing.T) {
			clone := *doc
			payload := *doc.Deployment
			clone.Deployment = &payload
			tc.mut(&clone)
			raw, err := json.Marshal(&clone)
			if err != nil {
				t.Fatal(err)
			}
			_, err = Parse(raw, testNow)
			if err == nil {
				t.Fatal("accepted")
			}
			for _, marker := range markers {
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("Parse leaked %q in %q", marker, err.Error())
				}
			}
		})
	}
}

func TestDeploymentPayloadDigestPreservesInt64AboveFloat53(t *testing.T) {
	base := &DeploymentPayload{
		SiteID: "site-a", OperationID: "op-1", OperationSeq: 1,
		Action: ActionTransition, FactKind: FactCommitted,
		Attribution: DeploymentAttribution{Origin: DeploymentOriginUnknown},
		Generation:  9007199254740992,
	}
	other := *base
	other.Generation = 9007199254740993
	da, err := DeploymentPayloadDigest(base)
	if err != nil {
		t.Fatal(err)
	}
	db, err := DeploymentPayloadDigest(&other)
	if err != nil {
		t.Fatal(err)
	}
	if da == db {
		t.Fatalf("int64 values above 2^53 produced identical digests")
	}
	again, err := DeploymentPayloadDigest(base)
	if err != nil || again != da {
		t.Fatalf("digest not deterministic: %v", err)
	}
}

func TestValidateRejectsContradictoryDeploymentEnvelope(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	doc, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	doc.RunID = RunIDPrefixCorrelation + "denied:x"
	if err := doc.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("mismatched run_id accepted: %v", err)
	}
	denied, err := BuildDeployment(func() DeploymentDraft {
		d := a5Draft(A5KindDenied)
		d.OperationID = ""
		d.CorrelationID = "corr-env"
		d.Outcome = "DENIED"
		d.ReasonCode = apiError.ForbiddenAccess
		d.Stage = ""
		return d
	}(), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	denied.Deployment.ActivationID = "activation-x"
	denied.Deployment.ActivationSeq = 1
	if err := denied.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("pre-op denial with activation accepted: %v", err)
	}
	denied.Deployment.ActivationID = ""
	denied.Deployment.ActivationSeq = 0
	denied.RunID = RunIDPrefixOperation + denied.Deployment.OperationID
	if err := denied.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("corr operation with deploy:op run_id accepted: %v", err)
	}
	doc, err = BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	doc.Deployment.Attribution.OriginAuthenticated = false
	if err := doc.Validate(testNow); !errors.Is(err, ErrInvalid) {
		t.Fatalf("authenticated origin without origin_authenticated accepted: %v", err)
	}
}

func legacyImportDraft() DeploymentDraft {
	draft := a5Draft(A5KindTransition)
	draft.LegacyImport = true
	draft.Legacy = &LegacyProvenance{
		OriginalTime:      FormatTime(testNow.Add(-time.Hour)),
		OriginalOperation: "legacy-op-1",
	}
	draft.ImportedAttribution = ImportedAttribution{
		RequestingHuman: "legacy-user",
		EffectiveActor:  "legacy-user",
		Origin:          DeploymentOriginImported,
	}
	return draft
}

func TestBuildDeploymentLegacyImportOperatorValidation(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	legacyHuman := logredact.Pseudonym("tenant-a", logredact.KindUser, "legacy-user")

	valid := map[string]identity.Principal{
		"user": userPrincipal(),
		"machine": {
			Subject: "svc-subject", Kind: identity.KindMachine, ServiceID: "deployer",
			TenantID: "tenant-a", SiteID: "site-a",
		},
		"machine_subject_only": {
			Subject: "svc-subject", Kind: identity.KindMachine,
			TenantID: "tenant-a", SiteID: "site-a",
		},
		"delegated": {
			Subject: "agent-token", Kind: identity.KindDelegated, ServiceID: "deploy-svc",
			OnBehalfOf: "human-9", TenantID: "tenant-a", SiteID: "site-a",
		},
		"system": {
			Subject: "system:auto-place", Kind: identity.KindSystem,
			TenantID: "tenant-a", SiteID: "site-a",
		},
	}
	for name, principal := range valid {
		t.Run("accept_"+name, func(t *testing.T) {
			doc, err := BuildDeployment(legacyImportDraft(), principal, testNow)
			if err != nil {
				t.Fatal(err)
			}
			if doc.Deployment.Attribution.RequestingHuman != legacyHuman {
				t.Fatalf("operator leaked into historical actor: %+v", doc.Deployment.Attribution)
			}
			if doc.Deployment.Attribution.Origin != DeploymentOriginImported {
				t.Fatalf("origin=%s", doc.Deployment.Attribution.Origin)
			}
		})
	}

	invalidOps := map[string]identity.Principal{
		"vacant":               {},
		"empty_kind":           {Subject: "user-1", TenantID: "tenant-a", SiteID: "site-a"},
		"unknown_kind":         {Subject: "user-1", Kind: "robot", TenantID: "tenant-a", SiteID: "site-a"},
		"on_behalf_only":       {OnBehalfOf: "human-9", TenantID: "tenant-a", SiteID: "site-a"},
		"on_behalf_empty_kind": {OnBehalfOf: "human-9", Kind: "", TenantID: "tenant-a", SiteID: "site-a"},
		"user_missing_subject": {Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "site-a"},
		"machine_incomplete":   {Kind: identity.KindMachine, TenantID: "tenant-a", SiteID: "site-a"},
		"delegated_no_service": {Kind: identity.KindDelegated, OnBehalfOf: "human-9", TenantID: "tenant-a", SiteID: "site-a"},
		"delegated_no_human":   {Kind: identity.KindDelegated, ServiceID: "deploy-svc", TenantID: "tenant-a", SiteID: "site-a"},
		"system_incomplete":    {Kind: identity.KindSystem, TenantID: "tenant-a", SiteID: "site-a"},
		"mismatched_tenant": {
			Subject: "user-1", Kind: identity.KindUser, TenantID: "other-tenant", SiteID: "site-a",
		},
		"mismatched_site": {
			Subject: "user-1", Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "other-site",
		},
		"missing_tenant": {
			Subject: "user-1", Kind: identity.KindUser, TenantID: "", SiteID: "site-a",
		},
		"missing_site": {
			Subject: "user-1", Kind: identity.KindUser, TenantID: "tenant-a", SiteID: "",
		},
	}
	for name, principal := range invalidOps {
		t.Run("reject_"+name, func(t *testing.T) {
			if _, err := BuildDeployment(legacyImportDraft(), principal, testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

func TestBuildDeploymentCorrelationNamespaceConsistency(t *testing.T) {
	logredact.SetKeyForTest("test-key")

	t.Run("denied_derive_operation_from_correlation", func(t *testing.T) {
		draft := a5Draft(A5KindDenied)
		draft.OperationID = ""
		draft.CorrelationID = "corr-deny-a"
		draft.Outcome = "DENIED"
		draft.ReasonCode = apiError.ForbiddenAccess
		draft.Stage = ""
		doc, err := BuildDeployment(draft, userPrincipal(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Deployment.OperationID != OperationIDPrefixDenied+"corr-deny-a" {
			t.Fatalf("operation_id=%q", doc.Deployment.OperationID)
		}
	})
	t.Run("denied_derive_correlation_from_operation", func(t *testing.T) {
		draft := a5Draft(A5KindDenied)
		draft.OperationID = OperationIDPrefixDenied + "corr-deny-b"
		draft.CorrelationID = ""
		draft.Outcome = "DENIED"
		draft.ReasonCode = apiError.ForbiddenAccess
		draft.Stage = ""
		doc, err := BuildDeployment(draft, userPrincipal(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Deployment.CorrelationID != "corr-deny-b" || doc.Deployment.OperationID != OperationIDPrefixDenied+"corr-deny-b" {
			t.Fatalf("payload=%+v", doc.Deployment)
		}
	})
	t.Run("denied_consistent_pair_unchanged", func(t *testing.T) {
		draft := a5Draft(A5KindDenied)
		draft.OperationID = OperationIDPrefixDenied + "corr-deny-c"
		draft.CorrelationID = "corr-deny-c"
		draft.Outcome = "DENIED"
		draft.ReasonCode = apiError.ForbiddenAccess
		draft.Stage = ""
		doc, err := BuildDeployment(draft, userPrincipal(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Deployment.OperationID != OperationIDPrefixDenied+"corr-deny-c" || doc.Deployment.CorrelationID != "corr-deny-c" {
			t.Fatalf("mutated consistent pair: %+v", doc.Deployment)
		}
	})
	t.Run("denied_existing_operation_preserved", func(t *testing.T) {
		draft := a5Draft(A5KindDenied)
		draft.OperationID = "real-operation-9"
		draft.CorrelationID = "ignored-corr"
		draft.Outcome = "DENIED"
		draft.ReasonCode = apiError.ForbiddenAccess
		draft.Stage = ""
		doc, err := BuildDeployment(draft, userPrincipal(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Deployment.OperationID != "real-operation-9" {
			t.Fatalf("existing operation overwritten: %q", doc.Deployment.OperationID)
		}
	})
	t.Run("host_derive_and_consistent", func(t *testing.T) {
		draft := a5Draft(A5KindUnknownHostChange)
		draft.OperationID = ""
		draft.CorrelationID = "corr-host-a"
		draft.Outcome = "OBSERVED"
		draft.Stage = ""
		doc, err := BuildDeployment(draft, userPrincipal(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Deployment.OperationID != OperationIDPrefixHost+"corr-host-a" {
			t.Fatalf("operation_id=%q", doc.Deployment.OperationID)
		}
		draft.OperationID = OperationIDPrefixHost + "corr-host-b"
		draft.CorrelationID = "corr-host-b"
		doc, err = BuildDeployment(draft, userPrincipal(), testNow)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Deployment.OperationID != OperationIDPrefixHost+"corr-host-b" {
			t.Fatalf("mutated: %q", doc.Deployment.OperationID)
		}
	})

	negatives := []struct {
		name string
		mut  func(*DeploymentDraft)
	}{
		{"denied_contradictory_correlation", func(d *DeploymentDraft) {
			d.A5Kind = A5KindDenied
			d.OperationID = OperationIDPrefixDenied + "corr-1"
			d.CorrelationID = "corr-2"
			d.Outcome = "DENIED"
			d.ReasonCode = apiError.ForbiddenAccess
			d.Stage = ""
		}},
		{"denied_wrong_namespace", func(d *DeploymentDraft) {
			d.A5Kind = A5KindDenied
			d.OperationID = OperationIDPrefixHost + "corr-1"
			d.CorrelationID = "corr-1"
			d.Outcome = "DENIED"
			d.ReasonCode = apiError.ForbiddenAccess
			d.Stage = ""
		}},
		{"denied_empty_suffix", func(d *DeploymentDraft) {
			d.A5Kind = A5KindDenied
			d.OperationID = OperationIDPrefixDenied
			d.CorrelationID = ""
			d.Outcome = "DENIED"
			d.ReasonCode = apiError.ForbiddenAccess
			d.Stage = ""
		}},
		{"host_contradictory_correlation", func(d *DeploymentDraft) {
			d.A5Kind = A5KindUnknownHostChange
			d.OperationID = OperationIDPrefixHost + "corr-1"
			d.CorrelationID = "corr-2"
			d.Outcome = "OBSERVED"
			d.Stage = ""
		}},
		{"host_wrong_namespace", func(d *DeploymentDraft) {
			d.A5Kind = A5KindUnknownHostChange
			d.OperationID = OperationIDPrefixDenied + "corr-1"
			d.CorrelationID = "corr-1"
			d.Outcome = "OBSERVED"
			d.Stage = ""
		}},
		{"host_empty_suffix", func(d *DeploymentDraft) {
			d.A5Kind = A5KindUnknownHostChange
			d.OperationID = OperationIDPrefixHost
			d.CorrelationID = ""
			d.Outcome = "OBSERVED"
			d.Stage = ""
		}},
	}
	for _, tc := range negatives {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			draft := a5Draft(A5KindTransition)
			tc.mut(&draft)
			if _, err := BuildDeployment(draft, userPrincipal(), testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

func TestDeploymentEnvelopeReasonStatusConsistency(t *testing.T) {
	logredact.SetKeyForTest("test-key")
	base, err := BuildDeployment(a5Draft(A5KindTransition), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	withReason, err := BuildDeployment(func() DeploymentDraft {
		d := a5Draft(A5KindTransition)
		d.Outcome = "FAILED"
		d.ReasonCode = apiError.InferenceDeploymentFailed
		return d
	}(), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}
	denied, err := BuildDeployment(func() DeploymentDraft {
		d := a5Draft(A5KindDenied)
		d.OperationID = ""
		d.CorrelationID = "corr-env-reason"
		d.Outcome = "DENIED"
		d.ReasonCode = apiError.ForbiddenAccess
		d.Stage = ""
		return d
	}(), userPrincipal(), testNow)
	if err != nil {
		t.Fatal(err)
	}

	cloneDoc := func(src *Document) *Document {
		copyDoc := *src
		payload := *src.Deployment
		copyDoc.Deployment = &payload
		if src.Reason != nil {
			reason := *src.Reason
			copyDoc.Reason = &reason
		}
		if src.Status != nil {
			status := *src.Status
			copyDoc.Status = &status
		}
		return &copyDoc
	}

	t.Run("valid_both_present", func(t *testing.T) {
		if err := withReason.Validate(testNow); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(withReason)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(raw, testNow); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("valid_reason_absent", func(t *testing.T) {
		if base.Reason != nil || base.Deployment.ReasonCode != "" {
			t.Fatalf("expected absent reason, got envelope=%v payload=%q", base.Reason, base.Deployment.ReasonCode)
		}
		if err := base.Validate(testNow); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("valid_denied_both_present", func(t *testing.T) {
		if err := denied.Validate(testNow); err != nil {
			t.Fatal(err)
		}
	})

	cases := []struct {
		name string
		mut  func(*Document)
	}{
		{"reason_envelope_only", func(d *Document) {
			d.Reason = &Code{System: SystemDeploymentReason, Code: apiError.ForbiddenAccess}
			d.Deployment.ReasonCode = ""
		}},
		{"reason_payload_only", func(d *Document) {
			d.Reason = nil
			d.Deployment.ReasonCode = apiError.ForbiddenAccess
		}},
		{"reason_contradictory", func(d *Document) {
			d.Reason = &Code{System: SystemDeploymentReason, Code: apiError.ForbiddenAccess}
			d.Deployment.ReasonCode = apiError.UnauthorizedAccess
		}},
		{"reason_wrong_system", func(d *Document) {
			d.Reason = &Code{System: "https://example.invalid/reason", Code: d.Deployment.ReasonCode}
		}},
		{"status_envelope_only", func(d *Document) {
			d.Status = &Code{System: SystemDeploymentOutcome, Code: "FAILED"}
			d.Deployment.Outcome = ""
		}},
		{"status_payload_only", func(d *Document) {
			d.Status = nil
			d.Deployment.Outcome = "FAILED"
		}},
		{"status_contradictory", func(d *Document) {
			d.Status = &Code{System: SystemDeploymentOutcome, Code: "FAILED"}
			d.Deployment.Outcome = "COMPLETED"
		}},
		{"status_wrong_system", func(d *Document) {
			d.Status = &Code{System: "https://example.invalid/outcome", Code: d.Deployment.Outcome}
		}},
	}
	for _, tc := range cases {
		t.Run("validate_"+tc.name, func(t *testing.T) {
			doc := cloneDoc(withReason)
			tc.mut(doc)
			if err := doc.Validate(testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
		t.Run("parse_"+tc.name, func(t *testing.T) {
			doc := cloneDoc(withReason)
			tc.mut(doc)
			raw, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Parse(raw, testNow); !errors.Is(err, ErrInvalid) {
				t.Fatalf("accepted: %v", err)
			}
		})
	}
}

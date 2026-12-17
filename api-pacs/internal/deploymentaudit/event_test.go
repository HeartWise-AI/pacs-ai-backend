package deploymentaudit

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func testDraft() Draft {
	return Draft{
		EventID:        "11111111-1111-4111-8111-111111111111",
		SiteID:         "site-a",
		TenantID:       "tenant-a",
		OperationID:    "operation-1",
		RegistrationID: "registration-1",
		OperationSeq:   1,
		Kind:           KindTransition,
		Stage:          "resolve_active",
		Outcome:        "PENDING",
		OccurredAt:     time.Unix(1700000000, 0).UTC(),
		Attribution: Attribution{
			RequestingHuman:    "user-1",
			EffectivePrincipal: "user-1",
			Origin:             OriginAuthenticated,
		},
		Source: ArtifactIdentity{ContainerID: "c-old", ImageDigest: "sha256:" + strings.Repeat("a", 64)},
		Target: ArtifactIdentity{CatalogVersionID: "v2", ImageDigest: "sha256:" + strings.Repeat("b", 64)},
	}
}

func TestBuildDocumentAllowlistsAndSeals(t *testing.T) {
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := Seal(&doc, 1, strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	var sealed Document
	if err := json.Unmarshal(raw, &sealed); err != nil {
		t.Fatal(err)
	}
	if sealed.SchemaVersion != SchemaVersion || sealed.Chain.Hash == "" || sealed.Chain.Seq != 1 {
		t.Fatalf("sealed = %+v", sealed)
	}
	if sealed.Attribution.Origin != OriginAuthenticated {
		t.Fatalf("origin = %s", sealed.Attribution.Origin)
	}
}

func TestBuildDocumentRecordsUnknownOriginHonestly(t *testing.T) {
	draft := testDraft()
	draft.Attribution = Attribution{}
	doc, err := BuildDocument(draft)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Attribution.Origin != OriginUnknown {
		t.Fatalf("origin = %s", doc.Attribution.Origin)
	}
}

func TestBuildDocumentRedactsSecretAndDICOMLikeCodes(t *testing.T) {
	draft := testDraft()
	draft.ReasonCode = "token=super-secret-value"
	doc, err := BuildDocument(draft)
	if err != nil {
		t.Fatal(err)
	}
	if doc.ReasonCode != "redacted" {
		t.Fatalf("reason = %q", doc.ReasonCode)
	}

	draft = testDraft()
	draft.ReasonCode = "1.2.840.10008.1.2.1.99999"
	doc, err = BuildDocument(draft)
	if err != nil {
		t.Fatal(err)
	}
	if doc.ReasonCode != "redacted" {
		t.Fatalf("dicom reason = %q", doc.ReasonCode)
	}
}

func TestBuildDocumentAllowsDottedVersionStrings(t *testing.T) {
	draft := testDraft()
	draft.Target.ModelVersion = "2026.12.17.10.30"
	doc, err := BuildDocument(draft)
	if err != nil {
		t.Fatalf("dotted version blocked mutation: %v", err)
	}
	if doc.Target.ModelVersion != "2026.12.17.10.30" {
		t.Fatalf("version = %q", doc.Target.ModelVersion)
	}
}

func TestBuildDocumentRedactsUUIDRootDICOMUIDs(t *testing.T) {
	draft := testDraft()
	draft.ReasonCode = "2.25.123456789012345678901234567890123456"
	doc, err := BuildDocument(draft)
	if err != nil {
		t.Fatal(err)
	}
	if doc.ReasonCode != "redacted" {
		t.Fatalf("2.25 UID reason = %q", doc.ReasonCode)
	}
}

func TestReasonCodeAllowlistsAPIErrors(t *testing.T) {
	if ReasonCode("FORBIDDEN_ACCESS") != "FORBIDDEN_ACCESS" {
		t.Fatal("forbidden")
	}
	if ReasonCode("unexpected free text denial") != "DENIED" {
		t.Fatal("free text")
	}
	if ReasonCode("token=secret") != "redacted" {
		t.Fatal("secret")
	}
}

func TestBuildDocumentRejectsSensitivePayload(t *testing.T) {
	draft := testDraft()
	draft.Target.ImageReference = "registry/token=leak:tag"
	if _, err := BuildDocument(draft); err == nil {
		t.Fatal("expected rejection of secret-like identity")
	}
}

func TestNormalizeAttributionPrefersAgentOrigin(t *testing.T) {
	attr := NormalizeAttribution(Attribution{AgentID: "agent-1", DelegatedHuman: "human-1"}, "", false)
	if attr.Origin != OriginAgent || attr.DelegatedHuman != "human-1" {
		t.Fatalf("attr = %+v", attr)
	}
}

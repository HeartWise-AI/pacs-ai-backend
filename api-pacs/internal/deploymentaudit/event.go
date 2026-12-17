// Package deploymentaudit persists append-only model-deployment evidence and
// forwards it to an independently protected site log (A5 / #822).
//
// Local durability is a Postgres outbox. Shipping to Elasticsearch is best-effort
// with idempotent replay. Progress SSE snapshots remain separate and must never
// create duplicate audit rows on reconnect.
package deploymentaudit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// SchemaVersion names the sealed document format.
const SchemaVersion = "pacs-ai-deployment-audit/1"

// Elasticsearch index for the independently protected site log.
const IndexName = "deployment-audit-events"

// SiteIDEnv names the trusted site identity written on every event.
const SiteIDEnv = "PACS_SITE_ID"

// Origin kinds. Unknown is recorded honestly when attribution cannot be derived.
const (
	OriginAuthenticated = "authenticated"
	OriginAgent         = "agent"
	OriginAutomatic     = "automatic"
	OriginExternal      = "external"
	OriginUnknown       = "unknown"
)

// Event kinds recorded by the audit trail.
const (
	KindTransition        = "deployment.transition"
	KindDenied            = "deployment.denied"
	KindCancelled         = "deployment.cancelled"
	KindCleanupWarning    = "deployment.cleanup_warning"
	KindUnknownHostChange = "host.unknown_change"
)

// ArtifactIdentity is a digests-and-IDs snapshot with no patient data.
type ArtifactIdentity struct {
	CatalogVersionID string `json:"catalogVersionId,omitempty"`
	ImageReference   string `json:"imageReference,omitempty"`
	ImageDigest      string `json:"imageDigest,omitempty"`
	LocalImageID     string `json:"localImageId,omitempty"`
	ContainerID      string `json:"containerId,omitempty"`
	ModelVersion     string `json:"modelVersion,omitempty"`
	Generation       int64  `json:"generation,omitempty"`
}

// Attribution is who requested, approved and executed the action.
// Empty fields mean the value was unavailable; Origin records that honestly.
type Attribution struct {
	RequestingHuman    string `json:"requestingHuman,omitempty"`
	AgentID            string `json:"agentId,omitempty"`
	EffectivePrincipal string `json:"effectivePrincipal,omitempty"`
	ApproverID         string `json:"approverId,omitempty"`
	DelegatedHuman     string `json:"delegatedHuman,omitempty"`
	Origin             string `json:"origin"`
}

// Draft is one logical audit event before sealing and persistence.
type Draft struct {
	EventID        string
	SiteID         string
	TenantID       string
	OperationID    string
	RegistrationID string
	OperationSeq   int64
	Kind           string
	ReasonCode     string
	Stage          string
	Outcome        string
	OccurredAt     time.Time
	Attribution    Attribution
	Source         ArtifactIdentity
	Target         ArtifactIdentity
	CleanupWarning bool
}

// Document is the sealed, allowlisted payload stored and forwarded.
type Document struct {
	SchemaVersion  string           `json:"schemaVersion"`
	EventID        string           `json:"eventId"`
	SiteID         string           `json:"siteId"`
	TenantID       string           `json:"tenantId"`
	OperationID    string           `json:"operationId"`
	RegistrationID string           `json:"registrationId,omitempty"`
	OperationSeq   int64            `json:"operationSeq"`
	Kind           string           `json:"kind"`
	ReasonCode     string           `json:"reasonCode,omitempty"`
	Stage          string           `json:"stage,omitempty"`
	Outcome        string           `json:"outcome,omitempty"`
	OccurredAt     time.Time        `json:"occurredAt"`
	Attribution    Attribution      `json:"attribution"`
	Source         ArtifactIdentity `json:"source,omitempty"`
	Target         ArtifactIdentity `json:"target,omitempty"`
	CleanupWarning bool             `json:"cleanupWarning,omitempty"`
	Chain          Chain            `json:"chain"`
}

// Chain is the per-site hash-chain evidence.
type Chain struct {
	Seq      int64  `json:"seq"`
	PrevHash string `json:"prevHash"`
	Hash     string `json:"hash,omitempty"`
}

var (
	errIncomplete = errors.New("deployment audit event is incomplete")
	secretLike    = regexp.MustCompile(`(?i)(password|secret|token|authorization|bearer|api[_-]?key)\s*[:=]\s*\S+`)
	// DICOM UIDs are ISO OIDs with root 0–2. UUID-based UIDs are exactly
	// 2.25.<decimal>; longer OIDs need ≥4 arcs after the root. Dotted version
	// strings such as 2026.12.17.10.30 must not match or BuildDocument blocks
	// mutations ({2,} would false-positive on the trailing 1.17.10.30).
	dicomUIDLike = regexp.MustCompile(`\b(?:2\.25\.\d+|[0-2](?:\.\d+){4,})\b`)
)

// ReasonCode maps free-text or API errors onto an allowlisted audit reason code.
func ReasonCode(value string) string {
	value = strings.TrimSpace(value)
	switch value {
	case "", "DENIED":
		return "DENIED"
	case "FORBIDDEN_ACCESS", "UNAUTHORIZED_ACCESS", "INVALID_PAYLOAD", "MISSING_RECORD",
		"INFERENCE_UPGRADE_CONFLICT", "INFERENCE_UPGRADE_UNAVAILABLE",
		"INFERENCE_DEPLOYMENT_INTERRUPTED", "INFERENCE_DEPLOYMENT_FAILED",
		"INFERENCE_DEPLOYMENT_AUDIT_UNAVAILABLE":
		return value
	default:
		if secretLike.MatchString(value) || dicomUIDLike.MatchString(value) {
			return "redacted"
		}
		if len(value) > 64 || strings.ContainsAny(value, " \t\n") {
			return "DENIED"
		}
		return sanitizeCode(value)
	}
}

// SiteID returns the configured site identity, or "unknown" when unset.
func SiteID() string {
	if value := strings.TrimSpace(os.Getenv(SiteIDEnv)); value != "" {
		return value
	}
	return OriginUnknown
}

// NormalizeAttribution fills defaults and records unknown origin honestly.
func NormalizeAttribution(attr Attribution, actorUserID string, automatic bool) Attribution {
	attr.RequestingHuman = strings.TrimSpace(attr.RequestingHuman)
	attr.AgentID = strings.TrimSpace(attr.AgentID)
	attr.EffectivePrincipal = strings.TrimSpace(attr.EffectivePrincipal)
	attr.ApproverID = strings.TrimSpace(attr.ApproverID)
	attr.DelegatedHuman = strings.TrimSpace(attr.DelegatedHuman)
	attr.Origin = strings.TrimSpace(attr.Origin)
	actorUserID = strings.TrimSpace(actorUserID)

	if attr.EffectivePrincipal == "" {
		attr.EffectivePrincipal = actorUserID
	}
	if attr.RequestingHuman == "" && attr.AgentID == "" && attr.DelegatedHuman == "" && actorUserID != "" && !automatic {
		attr.RequestingHuman = actorUserID
	}
	if attr.Origin != "" {
		return attr
	}
	switch {
	case automatic:
		attr.Origin = OriginAutomatic
	case attr.AgentID != "":
		attr.Origin = OriginAgent
	case attr.RequestingHuman != "" || actorUserID != "":
		attr.Origin = OriginAuthenticated
	default:
		attr.Origin = OriginUnknown
	}
	return attr
}

// BuildDocument allowlists fields and rejects incomplete drafts.
func BuildDocument(draft Draft) (Document, error) {
	draft.EventID = strings.TrimSpace(draft.EventID)
	draft.SiteID = strings.TrimSpace(draft.SiteID)
	draft.TenantID = strings.TrimSpace(draft.TenantID)
	draft.OperationID = strings.TrimSpace(draft.OperationID)
	draft.RegistrationID = strings.TrimSpace(draft.RegistrationID)
	draft.Kind = strings.TrimSpace(draft.Kind)
	draft.ReasonCode = sanitizeCode(draft.ReasonCode)
	draft.Stage = sanitizeCode(draft.Stage)
	draft.Outcome = sanitizeCode(draft.Outcome)
	if draft.OccurredAt.IsZero() {
		return Document{}, errIncomplete
	}
	draft.OccurredAt = draft.OccurredAt.UTC()
	if draft.SiteID == "" || draft.TenantID == "" || draft.OperationID == "" || draft.Kind == "" || draft.OperationSeq <= 0 {
		return Document{}, errIncomplete
	}
	if draft.EventID == "" {
		return Document{}, errIncomplete
	}
	draft.Attribution = NormalizeAttribution(draft.Attribution, draft.Attribution.EffectivePrincipal, draft.Attribution.Origin == OriginAutomatic)
	if draft.Attribution.Origin == "" {
		draft.Attribution.Origin = OriginUnknown
	}
	doc := Document{
		SchemaVersion:  SchemaVersion,
		EventID:        draft.EventID,
		SiteID:         draft.SiteID,
		TenantID:       draft.TenantID,
		OperationID:    draft.OperationID,
		RegistrationID: draft.RegistrationID,
		OperationSeq:   draft.OperationSeq,
		Kind:           draft.Kind,
		ReasonCode:     draft.ReasonCode,
		Stage:          draft.Stage,
		Outcome:        draft.Outcome,
		OccurredAt:     draft.OccurredAt,
		Attribution:    draft.Attribution,
		Source:         sanitizeIdentity(draft.Source),
		Target:         sanitizeIdentity(draft.Target),
		CleanupWarning: draft.CleanupWarning,
	}
	if err := assertNoSensitive(doc); err != nil {
		return Document{}, err
	}
	return doc, nil
}

func sanitizeIdentity(identity ArtifactIdentity) ArtifactIdentity {
	identity.CatalogVersionID = strings.TrimSpace(identity.CatalogVersionID)
	identity.ImageReference = strings.TrimSpace(identity.ImageReference)
	identity.ImageDigest = strings.TrimSpace(identity.ImageDigest)
	identity.LocalImageID = strings.TrimSpace(identity.LocalImageID)
	identity.ContainerID = strings.TrimSpace(identity.ContainerID)
	identity.ModelVersion = strings.TrimSpace(identity.ModelVersion)
	return identity
}

func sanitizeCode(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if secretLike.MatchString(value) || dicomUIDLike.MatchString(value) {
		return "redacted"
	}
	if len(value) > 128 {
		return value[:128]
	}
	return value
}

func assertNoSensitive(doc Document) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	text := string(raw)
	if secretLike.MatchString(text) {
		return fmt.Errorf("deployment audit document contains a secret-like field")
	}
	if dicomUIDLike.MatchString(text) {
		return fmt.Errorf("deployment audit document contains a DICOM-like identifier")
	}
	return nil
}

// Seal attaches chain fields and returns the stored JSON with hash.
func Seal(doc *Document, seq int64, prevHash string) ([]byte, error) {
	if prevHash == "" {
		prevHash = strings.Repeat("0", 64)
	}
	doc.Chain = Chain{Seq: seq, PrevHash: prevHash}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	hash, err := HashDocument(raw)
	if err != nil {
		return nil, err
	}
	doc.Chain.Hash = hash
	return json.Marshal(doc)
}

// HashDocument computes chain.hash over prev_hash + canonical JSON without hash.
func HashDocument(raw []byte) (string, error) {
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", err
	}
	chain, ok := value["chain"].(map[string]any)
	if !ok {
		return "", fmt.Errorf("deployment audit document has no chain")
	}
	prev, _ := chain["prevHash"].(string)
	delete(chain, "hash")
	body, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	sum.Write([]byte(prev))
	sum.Write([]byte("\n"))
	sum.Write(body)
	return hex.EncodeToString(sum.Sum(nil)), nil
}

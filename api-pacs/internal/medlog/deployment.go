package medlog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/access/identity"
)

// SchemaVersion3 is used if and only if event_type is deployment. Clinical
// writers keep emitting SchemaVersion (v2). Verify/Parse accept v1, v2 and v3.
const SchemaVersion3 = "pacs-ai-medlog/3"

// Deployment is the MedLog event_type for model-deployment facts. It is not a
// clinical usage event: clinical totals and job-coverage checks exclude it.
const Deployment = "deployment"

// Fact kinds distinguish committed, rejected and uncertain outcomes.
const (
	FactCommitted = "committed"
	FactRejected  = "rejected"
	FactUncertain = "uncertain"
)

// Deployment actions. Existing A5 outcomes map onto the first block; later
// blocks are reserved vocabulary with no producer in this repository yet.
const (
	ActionTransition     = "transition"
	ActionDenied         = "denied"
	ActionCancelled      = "cancelled"
	ActionCleanupWarning = "cleanup_warning"
	ActionHostObserve    = "host_observe"
	ActionPlanCreate     = "plan_create"
	ActionPlanApprove    = "plan_approve"
	ActionExecute        = "execute"
	ActionRollback       = "rollback"
	ActionDrift          = "drift"
	ActionReconcile      = "reconcile"
	ActionRetire         = "retire"
	ActionEmergency      = "emergency"
)

// A5 kind strings (deploymentaudit) mapped into MedLog actions.
const (
	A5KindTransition        = "deployment.transition"
	A5KindDenied            = "deployment.denied"
	A5KindCancelled         = "deployment.cancelled"
	A5KindCleanupWarning    = "deployment.cleanup_warning"
	A5KindUnknownHostChange = "host.unknown_change"
)

// Code systems for deployment-coded fields exposed on the clinical envelope.
const (
	SystemDeploymentReason  = "https://pacs-ai.co/medlog/deployment-reason"
	SystemDeploymentOutcome = "https://pacs-ai.co/medlog/deployment-outcome"
	SystemDeploymentAction  = "https://pacs-ai.co/medlog/deployment-action"
)

// RunID prefixes keep deployment correlation out of inference run space.
const (
	RunIDPrefixOperation   = "deploy:op:"
	RunIDPrefixCorrelation = "deploy:corr:"
)

// Synthetic operation_id prefixes for pre-operation facts (match A5 recorder).
const (
	OperationIDPrefixDenied = "denied:"
	OperationIDPrefixHost   = "host:"
)

// Origin values. Imported is for A7.4 legacy A5 evidence, not the operator.
const (
	DeploymentOriginAuthenticated = "authenticated"
	DeploymentOriginAgent         = "agent"
	DeploymentOriginAutomatic     = "automatic"
	DeploymentOriginExternal      = "external"
	DeploymentOriginImported      = "imported"
	DeploymentOriginUnknown       = "unknown"
)

const (
	kindAgent              = "agent"
	maxDeploymentSiteID    = 128
	maxDeploymentOperation = 128
	maxDeploymentField     = 64
	maxLegacyString        = 128
	maxDedupeKeyLen        = 200
)

var (
	deploymentActions = map[string]bool{
		ActionTransition: true, ActionDenied: true, ActionCancelled: true,
		ActionCleanupWarning: true, ActionHostObserve: true,
		ActionPlanCreate: true, ActionPlanApprove: true, ActionExecute: true,
		ActionRollback: true, ActionDrift: true, ActionReconcile: true,
		ActionRetire: true, ActionEmergency: true,
	}
	deploymentFactKinds = map[string]bool{
		FactCommitted: true, FactRejected: true, FactUncertain: true,
	}
	deploymentOrigins = map[string]bool{
		DeploymentOriginAuthenticated: true, DeploymentOriginAgent: true,
		DeploymentOriginAutomatic: true, DeploymentOriginExternal: true,
		DeploymentOriginImported: true, DeploymentOriginUnknown: true,
	}
	// Closed reason vocabulary from A5 / public deployment producers
	// (deploymentaudit.ReasonCode, deploymentPublicErrorCode, operation ErrorCode).
	// Never accept arbitrary strings or hash free text into codes.
	deploymentReasonCodes = map[string]bool{
		"DENIED":                                      true,
		apiError.ForbiddenAccess:                      true,
		apiError.UnauthorizedAccess:                   true,
		apiError.AccessUnavailable:                    true,
		apiError.InvalidPayload:                       true,
		apiError.MissingRecord:                        true,
		apiError.InferenceUpgradeConflict:             true,
		apiError.InferenceUpgradeUnavailable:          true,
		apiError.InferenceDeploymentInterrupted:       true,
		apiError.InferenceDeploymentFailed:            true,
		apiError.InferenceDeploymentAuditUnavailable:  true,
		apiError.InferenceCandidateDeploymentDisabled: true,
	}
	// Closed stage vocabulary from InferenceModelDeploymentOperationStage.
	deploymentStages = map[string]bool{
		"resolve_active": true, "resolve_version": true, "pull": true,
		"create_candidate": true, "validate_candidate": true, "drain_active": true,
		"prepare_candidate": true, "activate_candidate": true,
	}
	// Closed outcome vocabulary: operation statuses plus audit-only codes.
	deploymentOutcomes = map[string]bool{
		"PENDING": true, "RUNNING": true, "COMPLETED": true, "FAILED": true,
		"ROLLED_BACK": true, "INTERRUPTED": true,
		"DENIED": true, "OBSERVED": true,
	}
	a5KindToAction = map[string]string{
		A5KindTransition:        ActionTransition,
		A5KindDenied:            ActionDenied,
		A5KindCancelled:         ActionCancelled,
		A5KindCleanupWarning:    ActionCleanupWarning,
		A5KindUnknownHostChange: ActionHostObserve,
	}
	digestPattern = regexp.MustCompile(`^(sha256:)?[0-9a-f]{64}$`)
	secretLike    = regexp.MustCompile(`(?i)(password|secret|token|authorization|bearer|api[_-]?key)\s*[:=]\s*\S+`)
	dicomUIDLike  = regexp.MustCompile(`\b(?:[0-2](?:\.\d+){4,}|2\.25\.\d{6,})\b`)
)

// DeploymentProducerStatus documents whether a real producer exists today for
// each vocabulary action. A7.2 may only emit actions marked existing.
type DeploymentProducerStatus struct {
	Action   string
	Producer string // empty = reserved / no producer yet
	Exists   bool
}

// DeploymentProducerTable is the producer-existence mapping A7.1 requires.
// execute and rollback stay reserved until a deterministic A5 mapping emits them.
func DeploymentProducerTable() []DeploymentProducerStatus {
	return []DeploymentProducerStatus{
		{Action: ActionTransition, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition|medlog.DeploymentWriter", Exists: true},
		{Action: ActionDenied, Producer: "api-pacs/deploymentaudit.Recorder.RecordDenied|medlog.DeploymentWriter", Exists: true},
		{Action: ActionCancelled, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition (interrupted)|medlog.DeploymentWriter", Exists: true},
		{Action: ActionCleanupWarning, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition (cleanup)|medlog.DeploymentWriter", Exists: true},
		{Action: ActionHostObserve, Producer: "api-pacs/deploymentaudit.Recorder.RecordUnknownHostChange|medlog.DeploymentWriter", Exists: true},
		{Action: ActionExecute, Exists: false},
		{Action: ActionRollback, Exists: false},
		{Action: ActionPlanCreate, Exists: false},
		{Action: ActionPlanApprove, Exists: false},
		{Action: ActionDrift, Exists: false},
		{Action: ActionReconcile, Exists: false},
		{Action: ActionRetire, Exists: false},
		{Action: ActionEmergency, Exists: false},
	}
}

// MapA5Kind translates an A5 sealed kind into a MedLog deployment action.
func MapA5Kind(kind string) (string, bool) {
	action, ok := a5KindToAction[strings.TrimSpace(kind)]
	return action, ok
}

// DeploymentAttribution is who requested, approved and executed the action.
// Empty fields mean unavailable; Origin records that honestly. Approver is
// never invented.
type DeploymentAttribution struct {
	RequestingHuman     string `json:"requesting_human,omitempty"`
	AgentID             string `json:"agent_id,omitempty"`
	EffectiveActor      string `json:"effective_actor,omitempty"`
	ApproverID          string `json:"approver_id,omitempty"`
	DelegatedHuman      string `json:"delegated_human,omitempty"`
	Origin              string `json:"origin"`
	OriginAuthenticated bool   `json:"origin_authenticated,omitempty"`
}

// DeploymentArtifact is digests-and-ids only — no patient or DICOM study data.
type DeploymentArtifact struct {
	CatalogVersionID string `json:"catalog_version_id,omitempty"`
	ImageReference   string `json:"image_reference,omitempty"`
	ImageDigest      string `json:"image_digest,omitempty"`
	LocalImageID     string `json:"local_image_id,omitempty"`
	ContainerID      string `json:"container_id,omitempty"`
	ModelVersion     string `json:"model_version,omitempty"`
	Generation       int64  `json:"generation,omitempty"`
}

// LegacyProvenance carries A7.4 cross-reference fields for imported A5 evidence.
type LegacyProvenance struct {
	OriginalTime      string `json:"original_time,omitempty"`
	OriginalOperation string `json:"original_operation,omitempty"`
	OriginalSequence  int64  `json:"original_sequence,omitempty"`
	LegacyEventID     string `json:"legacy_event_id,omitempty"`
	LegacyHash        string `json:"legacy_hash,omitempty"`
	LegacySchema      string `json:"legacy_schema,omitempty"`
	LegacyChainSeq    int64  `json:"legacy_chain_seq,omitempty"`
	LegacyPrevHash    string `json:"legacy_prev_hash,omitempty"`
}

// DeploymentPayload is the typed deployment object on a MedLog document.
type DeploymentPayload struct {
	SiteID         string                `json:"site_id"`
	OperationID    string                `json:"operation_id"`
	OperationSeq   int64                 `json:"operation_seq"`
	ActivationID   string                `json:"activation_id,omitempty"`
	ActivationSeq  int64                 `json:"activation_seq,omitempty"`
	CorrelationID  string                `json:"correlation_id,omitempty"`
	RegistrationID string                `json:"registration_id,omitempty"`
	Action         string                `json:"action"`
	Stage          string                `json:"stage,omitempty"`
	Outcome        string                `json:"outcome,omitempty"`
	FactKind       string                `json:"fact_kind"`
	ReasonCode     string                `json:"reason_code,omitempty"`
	ModelName      string                `json:"model_name,omitempty"`
	ModelVersion   string                `json:"model_version,omitempty"`
	Generation     int64                 `json:"generation,omitempty"`
	Source         *DeploymentArtifact   `json:"source,omitempty"`
	Target         *DeploymentArtifact   `json:"target,omitempty"`
	Attribution    DeploymentAttribution `json:"attribution"`
	Legacy         *LegacyProvenance     `json:"legacy,omitempty"`
	CleanupWarning bool                  `json:"cleanup_warning,omitempty"`
}

// ImportedAttribution holds raw A5 actor subjects to pseudonymize for legacy
// import. It must not be confused with the operator running the import.
type ImportedAttribution struct {
	RequestingHuman string
	AgentID         string
	EffectiveActor  string
	ApproverID      string
	DelegatedHuman  string
	Origin          string // optional; defaults to imported
}

// DeploymentDraft is the internal acceptance-time input for BuildDeployment.
// Actor fields come from Principal unless LegacyImport is set.
type DeploymentDraft struct {
	EventID        string
	SiteID         string
	TenantID       string
	OperationID    string
	OperationSeq   int64
	ActivationID   string
	ActivationSeq  int64
	CorrelationID  string
	RegistrationID string
	Action         string
	A5Kind         string // optional; mapped when Action is empty
	Stage          string
	Outcome        string
	FactKind       string
	ReasonCode     string
	ModelName      string
	ModelVersion   string
	ModelKind      string
	Generation     int64
	OccurredAt     time.Time
	Source         DeploymentArtifact
	Target         DeploymentArtifact
	Legacy         *LegacyProvenance
	CleanupWarning bool
	// ApproverSubject is a verified approver identity from an authenticated
	// approval path. Empty means no approver; never invent one.
	ApproverSubject string
	// LegacyImport attributes the fact to ImportedAttribution (pseudonymized),
	// not to the operator principal. Principal is still checked for tenant/site.
	LegacyImport        bool
	ImportedAttribution ImportedAttribution
}

// IsClinicalEventType reports whether eventType counts toward clinical usage.
func IsClinicalEventType(eventType string) bool {
	return eventType != Deployment
}

// ClinicalEventTypes are the MedLog types included in clinical usage totals.
func ClinicalEventTypes() []string {
	return []string{InferenceStart, InternalArtifact, HumanOutput, UserFeedback, Outcome, Annotation}
}

// ClinicalOutboxSincePredicate is the SQL fragment that bounds job-coverage to
// clinical events so deployment rows cannot widen the coverage window.
const ClinicalOutboxSincePredicate = `tenant_id = $1 AND event_type <> 'deployment'`

// IsCorrelationOperationID reports a synthetic pre-operation operation_id.
func IsCorrelationOperationID(operationID string) bool {
	operationID = strings.TrimSpace(operationID)
	return strings.HasPrefix(operationID, OperationIDPrefixDenied) ||
		strings.HasPrefix(operationID, OperationIDPrefixHost)
}

// DeploymentRunID returns the bounded run_id representation for a draft.
// Real operations use deploy:op:<operation_id>. Correlation-only facts
// (denied:/host: operation ids) use deploy:corr:<operation_id>.
func DeploymentRunID(operationID, correlationID string) (string, error) {
	operationID = strings.TrimSpace(operationID)
	correlationID = strings.TrimSpace(correlationID)
	switch {
	case IsCorrelationOperationID(operationID):
		if len(operationID) > maxDeploymentOperation {
			return "", invalid("operation_id too long")
		}
		return RunIDPrefixCorrelation + operationID, nil
	case operationID != "":
		if len(operationID) > maxDeploymentOperation {
			return "", invalid("operation_id too long")
		}
		return RunIDPrefixOperation + operationID, nil
	case correlationID != "":
		if len(correlationID) > maxDeploymentField {
			return "", invalid("correlation_id too long")
		}
		return RunIDPrefixCorrelation + correlationID, nil
	default:
		return "", invalid("deployment needs operation_id or correlation_id")
	}
}

// DeploymentDedupeKey is the durable uniqueness key for one logical committed fact.
// It must fit medlog_outbox.dedupe_key varchar(200).
func DeploymentDedupeKey(siteID, tenantID, operationID string, operationSeq int64, factKind string) (string, error) {
	key := fmt.Sprintf("deploy:%s:%s:%s:%d:%s",
		strings.TrimSpace(siteID), strings.TrimSpace(tenantID),
		strings.TrimSpace(operationID), operationSeq, strings.TrimSpace(factKind))
	if len(key) > maxDedupeKeyLen {
		return "", invalid("dedupe key exceeds %d bytes", maxDedupeKeyLen)
	}
	return key, nil
}

// DeploymentAttemptDedupeKey uniquely identifies one rejected/uncertain attempt
// so multiple aborts at the same sequence preserve distinct outbox evidence.
func DeploymentAttemptDedupeKey(siteID, tenantID, operationID string, operationSeq int64, factKind, attemptID string) (string, error) {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return "", invalid("attempt_id is required for non-committed deployment facts")
	}
	key := fmt.Sprintf("deploy:%s:%s:%s:%d:%s:%s",
		strings.TrimSpace(siteID), strings.TrimSpace(tenantID),
		strings.TrimSpace(operationID), operationSeq, strings.TrimSpace(factKind), attemptID)
	if len(key) > maxDedupeKeyLen {
		return "", invalid("dedupe key exceeds %d bytes", maxDedupeKeyLen)
	}
	return key, nil
}

// ValidateOperationOrder enforces per-operation succession within
// (site, tenant, operation_id): nextSeq must equal lastSeq+1 (lastSeq is 0
// when no prior fact exists). A7.2 must call this before durable write.
func ValidateOperationOrder(lastSeq, nextSeq int64) error {
	if nextSeq <= 0 {
		return invalid("operation_seq must be > 0")
	}
	if lastSeq < 0 {
		return invalid("last operation_seq is invalid")
	}
	if nextSeq != lastSeq+1 {
		return invalid("operation_seq %d is not the successor of %d", nextSeq, lastSeq)
	}
	return nil
}

// DeploymentPayloadDigest is the SHA-256 of the canonical deployment object
// used to distinguish identical replay from a conflicting payload on the same
// dedupe key. Numbers are decoded with UseNumber (same as chain.canonical) so
// int64 values above 2^53 stay distinct.
func DeploymentPayloadDigest(payload *DeploymentPayload) (string, error) {
	if payload == nil {
		return "", invalid("deployment payload is required")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// BuildDeployment validates a draft against the A7.1 contract and returns a
// Document ready to seal. It does not write to the outbox (no production
// writer switch in A7.1). A7.2 consumes this builder at acceptance time.
func BuildDeployment(draft DeploymentDraft, principal identity.Principal, received time.Time) (*Document, error) {
	draft.EventID = strings.ToLower(strings.TrimSpace(draft.EventID))
	draft.SiteID = strings.TrimSpace(draft.SiteID)
	draft.TenantID = strings.TrimSpace(draft.TenantID)
	draft.OperationID = strings.TrimSpace(draft.OperationID)
	draft.ActivationID = strings.TrimSpace(draft.ActivationID)
	draft.CorrelationID = strings.TrimSpace(draft.CorrelationID)
	draft.RegistrationID = strings.TrimSpace(draft.RegistrationID)
	draft.Action = strings.TrimSpace(draft.Action)
	draft.FactKind = strings.TrimSpace(draft.FactKind)
	draft.Stage = strings.TrimSpace(draft.Stage)
	draft.Outcome = strings.TrimSpace(draft.Outcome)
	draft.ReasonCode = strings.TrimSpace(draft.ReasonCode)
	draft.ModelName = strings.TrimSpace(draft.ModelName)
	draft.ModelVersion = strings.TrimSpace(draft.ModelVersion)
	draft.ModelKind = strings.TrimSpace(draft.ModelKind)

	if draft.SiteID == "" {
		return nil, invalid("site_id is required")
	}
	if draft.TenantID == "" {
		return nil, invalid("tenant_id is required")
	}
	if draft.LegacyImport != (draft.Legacy != nil) {
		return nil, invalid("LegacyImport and Legacy must both be set or both empty")
	}
	if draft.LegacyImport {
		// Operator must pass the same kind-specific identity checks as live
		// attribution; imported historical actors are separate (A7.4 auth later).
		if principalIsVacant(principal) {
			return nil, invalid("legacy import requires an authenticated operator")
		}
		if err := validatePrincipalIdentity(principal); err != nil {
			return nil, err
		}
	}
	if err := bindPrincipalScope(draft.TenantID, draft.SiteID, principal); err != nil {
		return nil, err
	}
	if draft.Action == "" && draft.A5Kind != "" {
		action, ok := MapA5Kind(draft.A5Kind)
		if !ok {
			return nil, invalid("unknown A5 kind")
		}
		draft.Action = action
	}
	if err := rejectClosedCodes(draft.Stage, draft.Outcome, draft.ReasonCode); err != nil {
		return nil, err
	}
	if draft.FactKind == "" {
		draft.FactKind = defaultFactKind(draft.Action, draft.Outcome)
	}
	if draft.OccurredAt.IsZero() {
		return nil, invalid("occurred_at is required")
	}
	draft.OccurredAt = draft.OccurredAt.UTC()
	if received.IsZero() {
		received = draft.OccurredAt
	}

	if err := namespaceCorrelationOperation(&draft); err != nil {
		return nil, err
	}

	runID, err := DeploymentRunID(draft.OperationID, draft.CorrelationID)
	if err != nil {
		return nil, err
	}

	attr, err := resolveAttribution(draft, principal)
	if err != nil {
		return nil, err
	}

	source := optionalArtifact(draft.Source)
	target := optionalArtifact(draft.Target)
	payload := &DeploymentPayload{
		SiteID:         draft.SiteID,
		OperationID:    draft.OperationID,
		OperationSeq:   draft.OperationSeq,
		ActivationID:   draft.ActivationID,
		ActivationSeq:  draft.ActivationSeq,
		CorrelationID:  draft.CorrelationID,
		RegistrationID: draft.RegistrationID,
		Action:         draft.Action,
		Stage:          draft.Stage,
		Outcome:        draft.Outcome,
		FactKind:       draft.FactKind,
		ReasonCode:     draft.ReasonCode,
		ModelName:      draft.ModelName,
		ModelVersion:   draft.ModelVersion,
		Generation:     draft.Generation,
		Source:         source,
		Target:         target,
		Attribution:    attr,
		Legacy:         draft.Legacy,
		CleanupWarning: draft.CleanupWarning,
	}
	if err := validateDeploymentPayload(payload); err != nil {
		return nil, err
	}
	if _, err := DeploymentDedupeKey(payload.SiteID, draft.TenantID, payload.OperationID, payload.OperationSeq, payload.FactKind); err != nil {
		return nil, err
	}

	eventTime := FormatTime(draft.OccurredAt)
	document := &Document{
		Timestamp:     eventTime,
		SchemaVersion: SchemaVersion3,
		EventID:       draft.EventID,
		EventType:     Deployment,
		RunID:         runID,
		EventTime:     eventTime,
		ReceivedTime:  FormatTime(received.UTC()),
		TenantID:      draft.TenantID,
		Producer:      ProducerAPIPacs,
		Actor:         actorFromAttribution(attr),
		Deployment:    payload,
	}
	if draft.ModelName != "" {
		document.Model = &Model{Name: draft.ModelName, Version: draft.ModelVersion, Kind: draft.ModelKind}
	}
	if draft.ReasonCode != "" {
		document.Reason = &Code{System: SystemDeploymentReason, Code: draft.ReasonCode}
	}
	if draft.Outcome != "" {
		document.Status = &Code{System: SystemDeploymentOutcome, Code: draft.Outcome}
	}
	if err := assertDeploymentNoSensitive(document); err != nil {
		return nil, err
	}
	if err := document.Validate(received); err != nil {
		return nil, err
	}
	return document, nil
}

func namespaceCorrelationOperation(draft *DeploymentDraft) error {
	switch draft.Action {
	case ActionDenied:
		return bindCorrelationOperation(draft, OperationIDPrefixDenied)
	case ActionHostObserve:
		return bindCorrelationOperation(draft, OperationIDPrefixHost)
	}
	return nil
}

// bindCorrelationOperation derives missing denied:/host: identifiers without
// overwriting a consistent pair, and rejects wrong namespaces or contradictions.
func bindCorrelationOperation(draft *DeploymentDraft, prefix string) error {
	op := draft.OperationID
	corr := draft.CorrelationID
	if op != "" && !IsCorrelationOperationID(op) {
		return nil // fact recorded against an existing real operation
	}
	if op != "" {
		if !strings.HasPrefix(op, prefix) {
			return invalid("operation_id namespace does not match action")
		}
		suffix := strings.TrimPrefix(op, prefix)
		if suffix == "" {
			return invalid("operation_id correlation suffix is required")
		}
		if corr != "" && corr != suffix {
			return invalid("correlation_id does not match namespaced operation_id")
		}
		if corr == "" {
			draft.CorrelationID = suffix
		}
	} else if corr == "" {
		if prefix == OperationIDPrefixDenied {
			return invalid("denied facts need a correlation_id before an operation exists")
		}
		return invalid("host observation needs a correlation_id")
	} else {
		draft.OperationID = prefix + corr
	}
	if draft.ActivationID != "" || draft.ActivationSeq != 0 {
		if prefix == OperationIDPrefixDenied {
			return invalid("pre-operation denial must not invent an activation")
		}
		return invalid("host observation must not invent an activation")
	}
	if draft.OperationSeq <= 0 {
		draft.OperationSeq = 1
	}
	return nil
}

func principalIsVacant(principal identity.Principal) bool {
	return strings.TrimSpace(principal.Subject) == "" &&
		strings.TrimSpace(principal.Kind) == "" &&
		strings.TrimSpace(principal.TenantID) == "" &&
		strings.TrimSpace(principal.SiteID) == "" &&
		strings.TrimSpace(principal.OnBehalfOf) == "" &&
		strings.TrimSpace(principal.ServiceID) == "" &&
		strings.TrimSpace(principal.DelegationParent) == "" &&
		strings.TrimSpace(principal.Audience) == "" &&
		strings.TrimSpace(principal.Issuer) == "" &&
		len(principal.Scopes) == 0 &&
		len(principal.RegistrationIDs) == 0 &&
		principal.ExpiresAt.IsZero() &&
		principal.IssuedAt.IsZero()
}

// validatePrincipalIdentity enforces kind-specific subject/service/delegated
// requirements. OnBehalfOf alone is never sufficient; empty and unknown kinds fail.
func validatePrincipalIdentity(principal identity.Principal) error {
	subject := strings.TrimSpace(principal.Subject)
	onBehalf := strings.TrimSpace(principal.OnBehalfOf)
	serviceID := strings.TrimSpace(principal.ServiceID)
	switch principal.Kind {
	case identity.KindUser:
		if subject == "" {
			return invalid("user principal requires a subject")
		}
	case identity.KindMachine:
		if serviceID == "" && subject == "" {
			return invalid("machine principal requires a service identity")
		}
	case identity.KindDelegated:
		if serviceID == "" {
			return invalid("delegated principal requires a service identity")
		}
		if onBehalf == "" {
			return invalid("delegated principal requires on-behalf-of")
		}
	case identity.KindSystem:
		if serviceID == "" && subject == "" {
			return invalid("system principal requires a trusted identity")
		}
	case "":
		return invalid("principal kind is required")
	default:
		return invalid("unknown principal kind")
	}
	return nil
}

func bindPrincipalScope(tenantID, siteID string, principal identity.Principal) error {
	// Only a fully vacant principal may omit tenant/site (unknown origin).
	// Any partial principal — including KindSystem without identity — must
	// match the draft tenant and site (empty values fail closed).
	if principalIsVacant(principal) {
		return nil
	}
	if strings.TrimSpace(principal.TenantID) != tenantID {
		return invalid("principal tenant does not match draft tenant")
	}
	if strings.TrimSpace(principal.SiteID) != siteID {
		return invalid("principal site does not match draft site")
	}
	return nil
}

func resolveAttribution(draft DeploymentDraft, principal identity.Principal) (DeploymentAttribution, error) {
	if draft.LegacyImport {
		return attributionFromImport(draft.TenantID, draft.ImportedAttribution)
	}
	return attributionFromPrincipal(draft.TenantID, principal, draft.ApproverSubject)
}

func attributionFromImport(tenantID string, imported ImportedAttribution) (DeploymentAttribution, error) {
	origin := strings.TrimSpace(imported.Origin)
	if origin == "" {
		origin = DeploymentOriginImported
	}
	if !deploymentOrigins[origin] {
		return DeploymentAttribution{}, invalid("imported attribution origin is not allowed")
	}
	// Imported/unverified A5 evidence is never origin_authenticated; claiming
	// "authenticated" would contradict that.
	if origin == DeploymentOriginAuthenticated {
		return DeploymentAttribution{}, invalid("imported attribution cannot claim authenticated origin")
	}
	attr := DeploymentAttribution{
		Origin:              origin,
		OriginAuthenticated: false,
	}
	pseudonymize := func(kind, value string) string {
		value = strings.TrimSpace(value)
		if value == "" {
			return ""
		}
		return logredact.Pseudonym(tenantID, kind, value)
	}
	attr.RequestingHuman = pseudonymize(logredact.KindUser, imported.RequestingHuman)
	attr.AgentID = pseudonymize(kindAgent, imported.AgentID)
	attr.EffectiveActor = pseudonymize(logredact.KindUser, imported.EffectiveActor)
	if attr.EffectiveActor == "" && imported.EffectiveActor != "" {
		attr.EffectiveActor = pseudonymize(kindAgent, imported.EffectiveActor)
	}
	attr.ApproverID = pseudonymize(logredact.KindUser, imported.ApproverID)
	attr.DelegatedHuman = pseudonymize(logredact.KindUser, imported.DelegatedHuman)
	return attr, nil
}

func defaultFactKind(action, outcome string) string {
	switch action {
	case ActionDenied:
		return FactRejected
	case ActionHostObserve:
		return FactUncertain
	case ActionCancelled:
		return FactCommitted
	default:
		if outcome == "DENIED" {
			return FactRejected
		}
		return FactCommitted
	}
}

func attributionFromPrincipal(tenantID string, principal identity.Principal, approverSubject string) (DeploymentAttribution, error) {
	tenantID = strings.TrimSpace(tenantID)
	approverSubject = strings.TrimSpace(approverSubject)
	attr := DeploymentAttribution{Origin: DeploymentOriginUnknown, OriginAuthenticated: false}

	if principalIsVacant(principal) {
		return attr, nil
	}
	if err := validatePrincipalIdentity(principal); err != nil {
		return attr, err
	}

	subject := strings.TrimSpace(principal.Subject)
	effective := strings.TrimSpace(principal.EffectiveActor())
	onBehalf := strings.TrimSpace(principal.OnBehalfOf)
	serviceID := strings.TrimSpace(principal.ServiceID)

	switch principal.Kind {
	case identity.KindUser:
		attr.RequestingHuman = logredact.Pseudonym(tenantID, logredact.KindUser, subject)
		attr.EffectiveActor = logredact.Pseudonym(tenantID, logredact.KindUser, effective)
		attr.Origin = DeploymentOriginAuthenticated
		attr.OriginAuthenticated = true
	case identity.KindMachine:
		if serviceID == "" {
			serviceID = subject
		}
		attr.AgentID = logredact.Pseudonym(tenantID, kindAgent, serviceID)
		attr.Origin = DeploymentOriginAgent
		attr.OriginAuthenticated = true
		if effective != "" && effective != subject && effective != serviceID {
			attr.EffectiveActor = logredact.Pseudonym(tenantID, logredact.KindUser, effective)
		} else {
			attr.EffectiveActor = attr.AgentID
		}
	case identity.KindDelegated:
		attr.AgentID = logredact.Pseudonym(tenantID, kindAgent, serviceID)
		attr.DelegatedHuman = logredact.Pseudonym(tenantID, logredact.KindUser, onBehalf)
		attr.RequestingHuman = attr.DelegatedHuman
		attr.EffectiveActor = attr.DelegatedHuman
		attr.Origin = DeploymentOriginAgent
		attr.OriginAuthenticated = true
	case identity.KindSystem:
		if serviceID == "" {
			serviceID = subject
		}
		attr.AgentID = logredact.Pseudonym(tenantID, kindAgent, serviceID)
		attr.EffectiveActor = attr.AgentID
		attr.Origin = DeploymentOriginAutomatic
		attr.OriginAuthenticated = true
	}

	if approverSubject != "" {
		attr.ApproverID = logredact.Pseudonym(tenantID, logredact.KindUser, approverSubject)
	}
	return attr, nil
}

func actorFromAttribution(attr DeploymentAttribution) Actor {
	switch attr.Origin {
	case DeploymentOriginAuthenticated:
		id := attr.EffectiveActor
		if id == "" {
			id = attr.RequestingHuman
		}
		if id != "" {
			return Actor{Type: Code{System: SystemActorType, Code: "user"}, ID: id}
		}
	case DeploymentOriginAgent, DeploymentOriginAutomatic, DeploymentOriginImported, DeploymentOriginExternal:
		id := attr.EffectiveActor
		if id == "" {
			id = attr.AgentID
		}
		if id == "" {
			id = attr.DelegatedHuman
		}
		if id != "" {
			return Actor{Type: Code{System: SystemActorType, Code: "system"}, ID: id}
		}
	}
	return Actor{Type: Code{System: SystemActorType, Code: "system"}}
}

func rejectClosedCodes(stage, outcome, reason string) error {
	if stage != "" && !deploymentStages[stage] {
		return invalid("deployment.stage is not an allowed code")
	}
	if outcome != "" && !deploymentOutcomes[outcome] {
		return invalid("deployment.outcome is not an allowed code")
	}
	if reason != "" && !deploymentReasonCodes[reason] {
		return invalid("deployment.reason_code is not an allowed code")
	}
	return nil
}

func optionalArtifact(a DeploymentArtifact) *DeploymentArtifact {
	a = sanitizeArtifact(a)
	if a == (DeploymentArtifact{}) {
		return nil
	}
	return &a
}

func validateDeploymentPayload(p *DeploymentPayload) error {
	if p == nil {
		return invalid("deployment payload is required")
	}
	if strings.TrimSpace(p.SiteID) == "" {
		return invalid("deployment.site_id is required")
	}
	if len(p.SiteID) > maxDeploymentSiteID {
		return invalid("deployment.site_id too long")
	}
	if strings.TrimSpace(p.OperationID) == "" {
		return invalid("deployment.operation_id is required")
	}
	if len(p.OperationID) > maxDeploymentOperation {
		return invalid("deployment.operation_id too long")
	}
	if p.OperationSeq <= 0 {
		return invalid("deployment.operation_seq must be > 0")
	}
	if !deploymentActions[p.Action] {
		return invalid("deployment.action is not an allowed code")
	}
	if !deploymentFactKinds[p.FactKind] {
		return invalid("deployment.fact_kind is not an allowed code")
	}
	if !deploymentOrigins[p.Attribution.Origin] {
		return invalid("deployment.attribution.origin is not an allowed code")
	}
	if err := rejectClosedCodes(p.Stage, p.Outcome, p.ReasonCode); err != nil {
		return err
	}
	if err := assertAttributionConsistency(p.Attribution); err != nil {
		return err
	}
	for _, field := range []struct {
		name, value string
		max         int
	}{
		{"registration_id", p.RegistrationID, maxDeploymentField},
		{"activation_id", p.ActivationID, maxDeploymentField},
		{"correlation_id", p.CorrelationID, maxDeploymentField},
		{"model_name", p.ModelName, maxDeploymentField},
		{"model_version", p.ModelVersion, maxDeploymentField},
	} {
		if field.value == "" {
			continue
		}
		if len(field.value) > field.max {
			return invalid("deployment.%s too long", field.name)
		}
	}
	if p.ActivationID != "" && p.ActivationSeq <= 0 {
		return invalid("deployment.activation_id requires activation_seq > 0")
	}
	if p.ActivationID == "" && p.ActivationSeq != 0 {
		return invalid("deployment.activation_seq requires activation_id")
	}
	if p.Source != nil {
		if err := validateArtifact("source", *p.Source); err != nil {
			return err
		}
	}
	if p.Target != nil {
		if err := validateArtifact("target", *p.Target); err != nil {
			return err
		}
	}
	for _, id := range []string{
		p.Attribution.RequestingHuman, p.Attribution.AgentID, p.Attribution.EffectiveActor,
		p.Attribution.ApproverID, p.Attribution.DelegatedHuman,
	} {
		if id != "" && !logredact.IsPseudonym(id) {
			return invalid("deployment attribution ids must be pseudonyms")
		}
	}
	if p.Legacy != nil {
		if err := validateLegacyProvenance(p.Legacy); err != nil {
			return err
		}
	}
	return nil
}

func assertAttributionConsistency(attr DeploymentAttribution) error {
	if attr.OriginAuthenticated {
		switch attr.Origin {
		case DeploymentOriginUnknown, DeploymentOriginImported, DeploymentOriginExternal:
			return invalid("deployment attribution origin_authenticated is inconsistent")
		}
	}
	if attr.Origin == DeploymentOriginAuthenticated && !attr.OriginAuthenticated {
		return invalid("deployment attribution origin_authenticated is inconsistent")
	}
	return nil
}

// assertDeploymentEnvelopeConsistency checks run_id / operation / correlation /
// activation fields agree on a sealed or built deployment document.
func assertDeploymentEnvelopeConsistency(d *Document) error {
	if d == nil || d.Deployment == nil {
		return invalid("deployment payload is required")
	}
	p := d.Deployment
	wantRun, err := DeploymentRunID(p.OperationID, p.CorrelationID)
	if err != nil {
		return invalid("deployment run_id is inconsistent with the payload")
	}
	if d.RunID != wantRun {
		return invalid("deployment run_id does not match operation correlation")
	}
	if IsCorrelationOperationID(p.OperationID) {
		if !strings.HasPrefix(d.RunID, RunIDPrefixCorrelation) {
			return invalid("correlation deployment run_id must use deploy:corr:")
		}
		if p.ActivationID != "" || p.ActivationSeq != 0 {
			return invalid("correlation deployment must not set activation")
		}
		switch {
		case strings.HasPrefix(p.OperationID, OperationIDPrefixDenied):
			corr := strings.TrimPrefix(p.OperationID, OperationIDPrefixDenied)
			if p.CorrelationID != "" && p.CorrelationID != corr {
				return invalid("deployment correlation_id does not match operation_id")
			}
		case strings.HasPrefix(p.OperationID, OperationIDPrefixHost):
			corr := strings.TrimPrefix(p.OperationID, OperationIDPrefixHost)
			if p.CorrelationID != "" && p.CorrelationID != corr {
				return invalid("deployment correlation_id does not match operation_id")
			}
		}
	} else if strings.HasPrefix(d.RunID, RunIDPrefixCorrelation) {
		return invalid("operation deployment run_id must use deploy:op:")
	}
	if (d.Reason == nil) != (p.ReasonCode == "") {
		return invalid("deployment reason envelope presence does not match payload")
	}
	if d.Reason != nil {
		if d.Reason.System != SystemDeploymentReason {
			return invalid("deployment reason system is invalid")
		}
		if d.Reason.Code != p.ReasonCode {
			return invalid("deployment reason envelope does not match payload")
		}
	}
	if (d.Status == nil) != (p.Outcome == "") {
		return invalid("deployment status envelope presence does not match payload")
	}
	if d.Status != nil {
		if d.Status.System != SystemDeploymentOutcome {
			return invalid("deployment status system is invalid")
		}
		if d.Status.Code != p.Outcome {
			return invalid("deployment status envelope does not match payload")
		}
	}
	return assertAttributionConsistency(p.Attribution)
}

func validateLegacyProvenance(legacy *LegacyProvenance) error {
	if legacy.OriginalTime != "" {
		parsed, err := time.Parse(time.RFC3339Nano, legacy.OriginalTime)
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, legacy.OriginalTime)
		}
		if err != nil {
			return invalid("legacy.original_time must be RFC 3339 UTC")
		}
		if parsed.Location() != time.UTC && parsed.Location().String() != "UTC" {
			if _, offset := parsed.Zone(); offset != 0 {
				return invalid("legacy.original_time must be UTC")
			}
		}
	}
	for _, field := range []struct{ name, value string }{
		{"original_operation", legacy.OriginalOperation},
		{"legacy_schema", legacy.LegacySchema},
	} {
		if len(field.value) > maxLegacyString {
			return invalid("legacy.%s too long", field.name)
		}
		if secretLike.MatchString(field.value) || dicomUIDLike.MatchString(field.value) {
			return invalid("legacy.%s contains a forbidden identifier", field.name)
		}
	}
	if legacy.LegacyHash != "" && !hashPattern.MatchString(legacy.LegacyHash) {
		return invalid("legacy.hash must be 64 hex chars")
	}
	if legacy.LegacyPrevHash != "" && !hashPattern.MatchString(legacy.LegacyPrevHash) {
		return invalid("legacy.prev_hash must be 64 hex chars")
	}
	if legacy.LegacyEventID != "" && !uuidPattern.MatchString(strings.ToLower(legacy.LegacyEventID)) {
		return invalid("legacy.event_id must be a UUID")
	}
	return nil
}

func validateArtifact(field string, a DeploymentArtifact) error {
	if a.ImageDigest != "" && !digestPattern.MatchString(a.ImageDigest) {
		return invalid("deployment.%s.image_digest is invalid", field)
	}
	for _, value := range []string{a.CatalogVersionID, a.ImageReference, a.LocalImageID, a.ContainerID, a.ModelVersion} {
		if len(value) > 256 {
			return invalid("deployment.%s field too long", field)
		}
		if secretLike.MatchString(value) || dicomUIDLike.MatchString(value) {
			return invalid("deployment.%s contains a forbidden identifier", field)
		}
	}
	return nil
}

func sanitizeArtifact(a DeploymentArtifact) DeploymentArtifact {
	a.CatalogVersionID = strings.TrimSpace(a.CatalogVersionID)
	a.ImageReference = strings.TrimSpace(a.ImageReference)
	a.ImageDigest = strings.ToLower(strings.TrimSpace(a.ImageDigest))
	a.LocalImageID = strings.TrimSpace(a.LocalImageID)
	a.ContainerID = strings.TrimSpace(a.ContainerID)
	a.ModelVersion = strings.TrimSpace(a.ModelVersion)
	return a
}

func assertDeploymentNoSensitive(doc *Document) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	text := string(raw)
	if secretLike.MatchString(text) {
		return invalid("deployment document contains a secret-like field")
	}
	if dicomUIDLike.MatchString(text) {
		return invalid("deployment document contains a DICOM-like identifier")
	}
	return nil
}

// CompareDeploymentPayloads reports whether two sealed deployment payloads are
// identical for dedupe replay (same digest) or a conflict.
func CompareDeploymentPayloads(a, b *DeploymentPayload) (identical bool, err error) {
	da, err := DeploymentPayloadDigest(a)
	if err != nil {
		return false, err
	}
	db, err := DeploymentPayloadDigest(b)
	if err != nil {
		return false, err
	}
	return da == db, nil
}

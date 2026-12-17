package medlog

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"api-pacs/internal/logredact"
	"api-pacs/module/access/identity"
)

// SchemaVersion3 adds the typed deployment object. Clinical writers keep
// emitting SchemaVersion (v2) until a later cutover; deployment builders emit
// SchemaVersion3. Verify and Parse accept v1, v2 and v3.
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

// Origin values mirror A5 honesty rules.
const (
	DeploymentOriginAuthenticated = "authenticated"
	DeploymentOriginAgent         = "agent"
	DeploymentOriginAutomatic     = "automatic"
	DeploymentOriginExternal      = "external"
	DeploymentOriginUnknown       = "unknown"
)

// logredact kind for machine/agent subjects.
const kindAgent = "agent"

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
		DeploymentOriginUnknown: true,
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
func DeploymentProducerTable() []DeploymentProducerStatus {
	return []DeploymentProducerStatus{
		{Action: ActionTransition, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition", Exists: true},
		{Action: ActionDenied, Producer: "api-pacs/deploymentaudit.Recorder.RecordDenied", Exists: true},
		{Action: ActionCancelled, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition (interrupted)", Exists: true},
		{Action: ActionCleanupWarning, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition (cleanup)", Exists: true},
		{Action: ActionHostObserve, Producer: "api-pacs/deploymentaudit.Recorder.RecordUnknownHostChange", Exists: true},
		{Action: ActionExecute, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition", Exists: true},
		{Action: ActionRollback, Producer: "api-pacs/deploymentaudit.Recorder.RecordTransition (rollback path)", Exists: true},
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
	Source         DeploymentArtifact    `json:"source,omitempty"`
	Target         DeploymentArtifact    `json:"target,omitempty"`
	Attribution    DeploymentAttribution `json:"attribution"`
	Legacy         *LegacyProvenance     `json:"legacy,omitempty"`
	CleanupWarning bool                  `json:"cleanup_warning,omitempty"`
}

// DeploymentDraft is the internal acceptance-time input for BuildDeployment.
// Actor fields come from Principal; request-supplied actor strings are ignored.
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
	Generation     int64
	OccurredAt     time.Time
	Source         DeploymentArtifact
	Target         DeploymentArtifact
	Legacy         *LegacyProvenance
	CleanupWarning bool
	// ApproverSubject is a verified approver identity from an authenticated
	// approval path. Empty means no approver; never invent one.
	ApproverSubject string
}

// IsClinicalEventType reports whether eventType counts toward clinical usage.
func IsClinicalEventType(eventType string) bool {
	return eventType != Deployment
}

// ClinicalEventTypes are the MedLog types included in clinical usage totals.
func ClinicalEventTypes() []string {
	return []string{InferenceStart, InternalArtifact, HumanOutput, UserFeedback, Outcome, Annotation}
}

// DeploymentRunID returns the bounded run_id representation for a draft.
// Operation-scoped facts use deploy:op:<operation_id>; pre-operation denials
// and host observations without an operation use deploy:corr:<correlation_id>.
func DeploymentRunID(operationID, correlationID string) (string, error) {
	operationID = strings.TrimSpace(operationID)
	correlationID = strings.TrimSpace(correlationID)
	switch {
	case operationID != "" && !strings.HasPrefix(operationID, "denied:") && !strings.HasPrefix(operationID, "host:"):
		if len(operationID) > 100 {
			return "", invalid("operation_id too long")
		}
		return RunIDPrefixOperation + operationID, nil
	case correlationID != "":
		if len(correlationID) > 100 {
			return "", invalid("correlation_id too long")
		}
		return RunIDPrefixCorrelation + correlationID, nil
	case strings.HasPrefix(operationID, "denied:") || strings.HasPrefix(operationID, "host:"):
		// A5 synthetic ids become correlation ids, not fabricated activations.
		id := operationID
		if len(id) > 100 {
			return "", invalid("operation_id too long")
		}
		return RunIDPrefixCorrelation + id, nil
	default:
		return "", invalid("deployment needs operation_id or correlation_id")
	}
}

// DeploymentDedupeKey is the durable uniqueness key for one logical fact.
func DeploymentDedupeKey(siteID, tenantID, operationID string, operationSeq int64, factKind string) string {
	return fmt.Sprintf("deploy:%s:%s:%s:%d:%s",
		strings.TrimSpace(siteID), strings.TrimSpace(tenantID),
		strings.TrimSpace(operationID), operationSeq, strings.TrimSpace(factKind))
}

// DeploymentPayloadDigest is the SHA-256 of the canonical deployment object
// used to distinguish identical replay from a conflicting payload on the same
// dedupe key.
func DeploymentPayloadDigest(payload *DeploymentPayload) (string, error) {
	if payload == nil {
		return "", invalid("deployment payload is required")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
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
	if err := rejectOverlongDeploymentCodes(draft.Stage, draft.Outcome, draft.ReasonCode); err != nil {
		return nil, err
	}
	draft.Stage = sanitizeDeploymentCode(draft.Stage)
	draft.Outcome = sanitizeDeploymentCode(draft.Outcome)
	draft.ReasonCode = sanitizeDeploymentReason(draft.ReasonCode)
	draft.ModelName = strings.TrimSpace(draft.ModelName)
	draft.ModelVersion = strings.TrimSpace(draft.ModelVersion)

	if draft.SiteID == "" {
		draft.SiteID = strings.TrimSpace(os.Getenv("PACS_SITE_ID"))
	}
	if draft.SiteID == "" {
		draft.SiteID = DeploymentOriginUnknown
	}
	if draft.Action == "" && draft.A5Kind != "" {
		action, ok := MapA5Kind(draft.A5Kind)
		if !ok {
			return nil, invalid("unknown A5 kind %q", draft.A5Kind)
		}
		draft.Action = action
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

	// Pre-operation denials: require correlation, forbid fabricated activation.
	if draft.Action == ActionDenied && draft.OperationID == "" {
		if draft.CorrelationID == "" {
			return nil, invalid("denied facts need a correlation_id before an operation exists")
		}
		if draft.ActivationID != "" || draft.ActivationSeq != 0 {
			return nil, invalid("pre-operation denial must not invent an activation")
		}
		draft.OperationID = draft.CorrelationID
		draft.OperationSeq = 1
	}
	if (draft.Action == ActionHostObserve) && draft.OperationID == "" {
		if draft.CorrelationID == "" {
			return nil, invalid("host observation needs a correlation_id")
		}
		draft.OperationID = draft.CorrelationID
		if draft.OperationSeq <= 0 {
			draft.OperationSeq = 1
		}
	}

	runID, err := DeploymentRunID(draft.OperationID, draft.CorrelationID)
	if err != nil {
		return nil, err
	}
	// When OperationID was synthetic (denied:/host:), prefer correlation form.
	if strings.HasPrefix(draft.OperationID, "denied:") || strings.HasPrefix(draft.OperationID, "host:") {
		if draft.CorrelationID == "" {
			draft.CorrelationID = draft.OperationID
		}
		runID, err = DeploymentRunID("", draft.CorrelationID)
		if err != nil {
			return nil, err
		}
	}

	attr, err := attributionFromPrincipal(draft.TenantID, principal, draft.ApproverSubject)
	if err != nil {
		return nil, err
	}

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
		Source:         sanitizeArtifact(draft.Source),
		Target:         sanitizeArtifact(draft.Target),
		Attribution:    attr,
		Legacy:         draft.Legacy,
		CleanupWarning: draft.CleanupWarning,
	}
	if err := validateDeploymentPayload(payload); err != nil {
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
		document.Model = &Model{Name: draft.ModelName, Version: draft.ModelVersion, Kind: "vision"}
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

func defaultFactKind(action, outcome string) string {
	switch action {
	case ActionDenied:
		return FactRejected
	case ActionHostObserve:
		return FactUncertain
	case ActionCancelled:
		return FactCommitted
	default:
		if strings.EqualFold(outcome, "DENIED") {
			return FactRejected
		}
		return FactCommitted
	}
}

func attributionFromPrincipal(tenantID string, principal identity.Principal, approverSubject string) (DeploymentAttribution, error) {
	tenantID = strings.TrimSpace(tenantID)
	approverSubject = strings.TrimSpace(approverSubject)
	attr := DeploymentAttribution{Origin: DeploymentOriginUnknown}

	subject := strings.TrimSpace(principal.Subject)
	effective := strings.TrimSpace(principal.EffectiveActor())
	onBehalf := strings.TrimSpace(principal.OnBehalfOf)
	serviceID := strings.TrimSpace(principal.ServiceID)
	if serviceID == "" {
		serviceID = subject
	}

	switch principal.Kind {
	case identity.KindUser:
		if subject != "" {
			attr.RequestingHuman = logredact.Pseudonym(tenantID, logredact.KindUser, subject)
			attr.EffectiveActor = logredact.Pseudonym(tenantID, logredact.KindUser, effective)
			attr.Origin = DeploymentOriginAuthenticated
			attr.OriginAuthenticated = true
		}
	case identity.KindMachine:
		if serviceID != "" {
			attr.AgentID = logredact.Pseudonym(tenantID, kindAgent, serviceID)
			attr.Origin = DeploymentOriginAgent
			attr.OriginAuthenticated = true
		}
		if effective != "" && effective != subject {
			attr.EffectiveActor = logredact.Pseudonym(tenantID, logredact.KindUser, effective)
		} else if serviceID != "" {
			attr.EffectiveActor = attr.AgentID
		}
	case identity.KindDelegated:
		if serviceID != "" {
			attr.AgentID = logredact.Pseudonym(tenantID, kindAgent, serviceID)
		}
		if onBehalf != "" {
			attr.DelegatedHuman = logredact.Pseudonym(tenantID, logredact.KindUser, onBehalf)
			attr.EffectiveActor = attr.DelegatedHuman
		}
		attr.Origin = DeploymentOriginAgent
		attr.OriginAuthenticated = subject != "" || serviceID != ""
	case identity.KindSystem:
		attr.Origin = DeploymentOriginAutomatic
		attr.OriginAuthenticated = true
		if serviceID != "" {
			attr.AgentID = logredact.Pseudonym(tenantID, kindAgent, serviceID)
			attr.EffectiveActor = attr.AgentID
		}
	default:
		if subject == "" && serviceID == "" && onBehalf == "" {
			attr.Origin = DeploymentOriginUnknown
			attr.OriginAuthenticated = false
		} else {
			return attr, invalid("unknown principal kind %q", principal.Kind)
		}
	}

	if approverSubject != "" {
		attr.ApproverID = logredact.Pseudonym(tenantID, logredact.KindUser, approverSubject)
	}
	return attr, nil
}

func actorFromAttribution(attr DeploymentAttribution) Actor {
	switch attr.Origin {
	case DeploymentOriginAuthenticated, DeploymentOriginAgent:
		id := attr.EffectiveActor
		if id == "" {
			id = attr.RequestingHuman
		}
		if id == "" {
			id = attr.AgentID
		}
		if id != "" {
			return Actor{Type: Code{System: SystemActorType, Code: "user"}, ID: id}
		}
	}
	return Actor{Type: Code{System: SystemActorType, Code: "system"}}
}

func validateDeploymentPayload(p *DeploymentPayload) error {
	if p == nil {
		return invalid("deployment payload is required")
	}
	if strings.TrimSpace(p.SiteID) == "" {
		return invalid("deployment.site_id is required")
	}
	if strings.TrimSpace(p.OperationID) == "" {
		return invalid("deployment.operation_id is required")
	}
	if p.OperationSeq <= 0 {
		return invalid("deployment.operation_seq must be > 0")
	}
	if !deploymentActions[p.Action] {
		return invalid("deployment.action %q", p.Action)
	}
	if !deploymentFactKinds[p.FactKind] {
		return invalid("deployment.fact_kind %q", p.FactKind)
	}
	if !deploymentOrigins[p.Attribution.Origin] {
		return invalid("deployment.attribution.origin %q", p.Attribution.Origin)
	}
	for _, field := range []struct {
		name, value string
	}{
		{"stage", p.Stage}, {"outcome", p.Outcome}, {"reason_code", p.ReasonCode},
		{"registration_id", p.RegistrationID}, {"activation_id", p.ActivationID},
		{"correlation_id", p.CorrelationID}, {"model_name", p.ModelName},
		{"model_version", p.ModelVersion},
	} {
		if field.value == "" {
			continue
		}
		if len(field.value) > 128 {
			return invalid("deployment.%s too long", field.name)
		}
		if field.name == "reason_code" || field.name == "stage" || field.name == "outcome" {
			if !codePattern.MatchString(field.value) {
				return invalid("deployment.%s %q", field.name, field.value)
			}
		}
	}
	if err := validateArtifact("source", p.Source); err != nil {
		return err
	}
	if err := validateArtifact("target", p.Target); err != nil {
		return err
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
		if p.Legacy.LegacyHash != "" && !hashPattern.MatchString(p.Legacy.LegacyHash) {
			return invalid("legacy.hash must be 64 hex chars")
		}
		if p.Legacy.LegacyPrevHash != "" && !hashPattern.MatchString(p.Legacy.LegacyPrevHash) {
			return invalid("legacy.prev_hash must be 64 hex chars")
		}
		if p.Legacy.LegacyEventID != "" && !uuidPattern.MatchString(strings.ToLower(p.Legacy.LegacyEventID)) {
			return invalid("legacy.event_id must be a UUID")
		}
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

func rejectOverlongDeploymentCodes(stage, outcome, reason string) error {
	for _, field := range []struct{ name, value string }{
		{"stage", stage}, {"outcome", outcome}, {"reason_code", reason},
	} {
		if len(strings.TrimSpace(field.value)) > 64 {
			return invalid("deployment.%s too long", field.name)
		}
	}
	return nil
}

func sanitizeDeploymentCode(value string) string {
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
	if !codePattern.MatchString(value) {
		sum := sha256.Sum256([]byte(value))
		return "h-" + hex.EncodeToString(sum[:8])
	}
	return value
}

func sanitizeDeploymentReason(value string) string {
	value = strings.TrimSpace(value)
	switch value {
	case "", "DENIED":
		if value == "DENIED" {
			return "DENIED"
		}
		return ""
	case "FORBIDDEN_ACCESS", "UNAUTHORIZED_ACCESS", "INVALID_PAYLOAD", "MISSING_RECORD",
		"INFERENCE_UPGRADE_CONFLICT", "INFERENCE_UPGRADE_UNAVAILABLE",
		"INFERENCE_DEPLOYMENT_INTERRUPTED", "INFERENCE_DEPLOYMENT_FAILED",
		"INFERENCE_DEPLOYMENT_AUDIT_UNAVAILABLE":
		return value
	default:
		return sanitizeDeploymentCode(value)
	}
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

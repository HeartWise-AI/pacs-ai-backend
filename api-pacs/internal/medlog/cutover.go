package medlog

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"api-pacs/internal/deploymentaudit"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
)

// Cutover states for the A7.4 site gate. Default is inactive (A5 writer).
const (
	CutoverInactive       = "inactive"
	CutoverQuiescing      = "quiescing"
	CutoverActive         = "active"
	CutoverRollbackReview = "rollback_review"
)

// Cutover / readiness reason codes (allowlisted; never raw input).
const (
	ReasonCutoverReady              = "READY"
	ReasonCutoverSchemaMissing      = "CUTOVER_SCHEMA_MISSING"
	ReasonCutoverSchemaInconsistent = "CUTOVER_SCHEMA_INCONSISTENT"
	ReasonMedLogSchemaMissing       = "MEDLOG_SCHEMA_MISSING"
	ReasonAdmissionUncertain        = "CUTOVER_ADMISSION_UNCERTAIN"
	ReasonMedLogNotDurable          = "MEDLOG_LOCAL_DURABILITY"
	ReasonMedLogUnresolvedIntent    = "MEDLOG_UNRESOLVED_INTENTS"
	ReasonMedLogChainInvalid        = "MEDLOG_CHAIN_INVALID"
	ReasonMedLogV3ReaderFailed      = "MEDLOG_V3_READER_FAILED"
	ReasonA5NotReady                = "A5_NOT_READY"
	ReasonQuiesceRequired           = "QUIESCE_REQUIRED"
	ReasonQuiesceConflict           = "QUIESCE_CONFLICT"
	ReasonQuiesceExpired            = "QUIESCE_EXPIRED"
	ReasonActivationBlocked         = "ACTIVATION_BLOCKED"
	ReasonWriterMisconfigured       = "WRITER_MISCONFIGURED"
	ReasonWriterFenced              = "WRITER_FENCED"
	ReasonHistorySplit              = "HISTORY_SPLIT"
	ReasonRollbackReview            = "ROLLBACK_REVIEW_REQUIRED"
	ReasonAlreadyActive             = "CUTOVER_ALREADY_ACTIVE"
	ReasonNotActive                 = "CUTOVER_NOT_ACTIVE"
	ReasonAbortUnsafe               = "ABORT_UNSAFE"
	ReasonStoreInaccessible         = "STORE_INACCESSIBLE"
	ReasonSiteRequired              = "SITE_REQUIRED"
	ReasonCheckFailed               = "CHECK_FAILED"
	ReasonUnresolvedIntegrity       = "MEDLOG_UNRESOLVED_INTEGRITY"
	ReasonFenceTriggersMissing      = "CUTOVER_FENCE_TRIGGERS_MISSING"
	ReasonSiteCutoverConflict       = "SITE_CUTOVER_CONFLICT"
	ReasonAdmissionInFlight         = "CUTOVER_ADMISSION_IN_FLIGHT"
	ReasonAdmissionExpired          = "CUTOVER_ADMISSION_EXPIRED"
)

// AdmissionLeaseTTL bounds an in-flight OperationManager.Start from Admit
// through Confirm (pre-create). Only outcome=admitted rows TTL-expire.
// firestore_uncertain rows never expire freely — they block cutover until
// reconciled or operator-resolved.
const AdmissionLeaseTTL = 2 * time.Minute

// AdmissionFirestoreSafetyMargin is subtracted from the confirmed lease expiry
// when capping CreateInferenceModelDeploymentOperation so a slow Firestore
// call cannot outlive the admission window.
const AdmissionFirestoreSafetyMargin = 2 * time.Second

// Admission outcome values (deployment_audit_admission.outcome).
const (
	AdmissionOutcomeAdmitted             = "admitted"
	AdmissionOutcomeFirestoreUncertain   = "firestore_uncertain"
	AdmissionOutcomeAbandoned            = "abandoned"
	AdmissionOutcomeDefinitivelyRejected = "definitively_rejected"
	AdmissionOutcomeCommittedAudited     = "committed_audited"
	AdmissionOutcomeOperatorResolved     = "operator_resolved"
)

// CutoverSchemaInspection distinguishes legacy-absent, complete, and partial
// cutover schema. Partial/inaccessible must fail closed for mutations.
type CutoverSchemaInspection struct {
	CutoverPresent   bool
	AdmissionPresent bool
}

// Ready is true when both cutover tables exist.
func (i CutoverSchemaInspection) Ready() bool {
	return i.CutoverPresent && i.AdmissionPresent
}

// LegacyAbsent is true when neither cutover table exists (pre-000030).
func (i CutoverSchemaInspection) LegacyAbsent() bool {
	return !i.CutoverPresent && !i.AdmissionPresent
}

// Partial is true when exactly one of the cutover tables exists.
func (i CutoverSchemaInspection) Partial() bool {
	return i.CutoverPresent != i.AdmissionPresent
}

// AdmissionRecord is a durable Start admission row.
type AdmissionRecord struct {
	AdmissionID string     `db:"admission_id"`
	OperationID string     `db:"operation_id"`
	WriterMode  string     `db:"writer_mode"`
	Outcome     string     `db:"outcome"`
	AdmittedAt  time.Time  `db:"admitted_at"`
	ExpiresAt   time.Time  `db:"expires_at"`
	CompletedAt *time.Time `db:"completed_at"`
	// RecoveryReady is evaluated by the store when listing uncertain starts.
	// Lease expiry transfers ownership but never releases the cutover fence.
	RecoveryReady bool `db:"recovery_ready"`
}

// CutoverGate is the durable site cutover record.
type CutoverGate struct {
	SiteID           string
	Generation       int64
	State            string
	QuiesceToken     string
	QuiesceExpiresAt *time.Time
	ActivatedAt      *time.Time
	LastReasonCode   string
	UpdatedAt        time.Time
}

// MutationsBlocked reports whether deployment mutations must be refused.
func (g CutoverGate) MutationsBlocked() bool {
	switch g.State {
	case CutoverQuiescing, CutoverActive, CutoverRollbackReview:
		return true
	default:
		return false
	}
}

// A5AppendBlocked is true when stale A5 writers must not append.
func (g CutoverGate) A5AppendBlocked() bool {
	return g.MutationsBlocked()
}

// MedLogWritesAllowed is true only after an explicit successful activation.
func (g CutoverGate) MedLogWritesAllowed() bool {
	return g.State == CutoverActive
}

// CutoverStore persists the site cutover gate and readiness queries.
type CutoverStore interface {
	Healthy(ctx context.Context) error
	// InspectCutoverSchema reports which cutover tables exist. DB errors fail closed.
	InspectCutoverSchema(ctx context.Context) (CutoverSchemaInspection, error)
	// SchemaReady is true only when both cutover tables exist. Legacy absent
	// returns (false, nil). Partial/inaccessible returns an error (fail closed).
	SchemaReady(ctx context.Context) (bool, error)
	MedLogSchemaReady(ctx context.Context) (bool, error)
	GetGate(ctx context.Context, siteID string) (CutoverGate, error)
	// PeekGate is strictly read-only: no UPDATE, including no quiesce expiry write.
	PeekGate(ctx context.Context, siteID string, now time.Time) (CutoverGate, error)
	BeginQuiesce(ctx context.Context, siteID, token string, now time.Time, ttl time.Duration) (CutoverGate, error)
	Activate(ctx context.Context, siteID, token string, now time.Time) (CutoverGate, error)
	AbortQuiesce(ctx context.Context, siteID, token string, now time.Time) (CutoverGate, error)
	EnterRollbackReview(ctx context.Context, siteID, reasonCode string, now time.Time) (CutoverGate, error)
	ClearActiveWhenEmpty(ctx context.Context, siteID string, now time.Time) (CutoverGate, error)
	CountDeploymentOutbox(ctx context.Context, siteID string) (int64, error)
	CountActionableIntents(ctx context.Context, siteID string, now time.Time) (int64, error)
	// CountIntegrityConflictIntents counts quarantined and RETRIES_EXHAUSTED
	// intents that are not automatically recoverable and must block cutover/rollback.
	CountIntegrityConflictIntents(ctx context.Context, siteID string) (int64, error)
	ListTenantIDsForLocalVerify(ctx context.Context, limit int) ([]string, error)
	VerifyLocalTenantChain(ctx context.Context, tenantID string) error
	// VerifyAllLocalChains discovers tenants from chain heads ∪ sealed outbox
	// inside one REPEATABLE READ read-only snapshot and verifies both directions.
	VerifyAllLocalChains(ctx context.Context) (tenantsVerified int, err error)
	FenceTriggersReady(ctx context.Context) (bool, error)
	AnyNonInactiveGate(ctx context.Context) (bool, error)
	AnyDurableCutoverGate(ctx context.Context) (bool, error)
	AdmitDeploymentStart(ctx context.Context, operationID, writerMode string, now time.Time, ttl time.Duration) error
	// ConfirmDeploymentStart renews an open unexpired admitted lease, marks
	// outcome=firestore_uncertain under __sites__, and returns the absolute
	// lease expiry for Firestore deadline capping.
	ConfirmDeploymentStart(ctx context.Context, operationID, writerMode string, now time.Time, ttl time.Duration) (expiresAt time.Time, err error)
	CompleteDeploymentStart(ctx context.Context, operationID string, now time.Time) error
	YieldDeploymentStart(ctx context.Context, operationID string, now time.Time) error
	CompleteRecoveredDeploymentStart(ctx context.Context, operationID string, now time.Time) error
	// AbortDeploymentStart abandons only pre-create admitted rows. Uncertain
	// outcomes are left open (no-op) so cutover cannot proceed unsafely.
	AbortDeploymentStart(ctx context.Context, operationID string, now time.Time) error
	// RejectDeploymentStart closes an uncertain admission after a definitive
	// Firestore rejection proving no operation was committed.
	RejectDeploymentStart(ctx context.Context, operationID string, now time.Time) error
	// ResolveAdmission closes an uncertain admission after explicit operator review.
	ResolveAdmission(ctx context.Context, operationID string, now time.Time) error
	HasOpenAdmission(ctx context.Context, now time.Time) (bool, error)
	ListUncertainAdmissions(ctx context.Context, now time.Time) ([]AdmissionRecord, error)
	GetAdmission(ctx context.Context, operationID string) (AdmissionRecord, error)
}

// DeploymentStartAdmission covers permission-validated Start through durable
// initial audit (or safe abort). Optional on OperationManager; production wires
// CutoverService so BeginQuiesce/Activate cannot race an unaudited Firestore create.
type DeploymentStartAdmission interface {
	AdmitDeploymentStart(ctx context.Context, operationID, writerMode string) error
	ConfirmDeploymentStart(ctx context.Context, operationID, writerMode string) (expiresAt time.Time, err error)
	CompleteDeploymentStart(ctx context.Context, operationID string) error
	YieldDeploymentStart(ctx context.Context, operationID string) error
	CompleteRecoveredDeploymentStart(ctx context.Context, operationID string) error
	AbortDeploymentStart(ctx context.Context, operationID string) error
	RejectDeploymentStart(ctx context.Context, operationID string) error
	ListUncertainAdmissions(ctx context.Context) ([]AdmissionRecord, error)
	ResolveAdmission(ctx context.Context, operationID string) error
}

// A5Preflight is the read-only A5 inspector used by cutover.
type A5Preflight interface {
	InspectSite(ctx context.Context, siteID string) (deploymentaudit.PreflightReport, error)
}

// CutoverService runs preflight, quiesce, activate, abort and rollback checks.
type CutoverService struct {
	Store      CutoverStore
	A5         A5Preflight
	SiteID     string
	Now        func() time.Time
	QuiesceTTL time.Duration

	mu sync.Mutex
}

func (s *CutoverService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *CutoverService) ttl() time.Duration {
	if s.QuiesceTTL > 0 {
		return s.QuiesceTTL
	}
	return 5 * time.Minute
}

func (s *CutoverService) siteID() (string, error) {
	return NormalizeCutoverSiteID(s.SiteID)
}

func errReason(code string) error {
	return errors.New(code)
}

// PreflightReport aggregates A5 emptiness and MedLog readiness (read-only).
// Sanitized for operators: no site/tenant identifiers, payloads, or secrets.
type CutoverPreflightReport struct {
	Ready       bool                            `json:"ready"`
	ReasonCodes []string                        `json:"reasonCodes"`
	A5          deploymentaudit.PreflightReport `json:"a5"`
	MedLog      MedLogReadinessReport           `json:"medlog"`
	GateState   string                          `json:"gateState"`
	Generation  int64                           `json:"generation"`
	WriterMode  string                          `json:"writerMode"`
}

// MedLogReadinessReport is a sanitized MedLog cutover readiness view.
type MedLogReadinessReport struct {
	SchemaPresent      bool  `json:"schemaPresent"`
	LocalDurable       bool  `json:"localDurable"`
	V3ReaderOK         bool  `json:"v3ReaderOk"`
	UnresolvedIntents  int64 `json:"unresolvedIntents"`
	IntegrityConflicts int64 `json:"integrityConflicts"`
	TenantsVerified    int   `json:"tenantsVerified"`
	ChainOK            bool  `json:"chainOk"`
}

// Preflight is read-only: A5 emptiness + MedLog readiness + gate inspection.
func (s *CutoverService) Preflight(ctx context.Context, writerEnv string) (CutoverPreflightReport, error) {
	selection, selErr := ParseDeploymentWriterSelection(writerEnv)
	report := CutoverPreflightReport{WriterMode: selection}
	if selErr != nil {
		report.WriterMode = ""
		report.ReasonCodes = []string{ReasonWriterMisconfigured}
		return report, nil
	}
	siteID, err := s.siteID()
	if err != nil {
		report.ReasonCodes = []string{ReasonSiteRequired}
		return report, nil
	}
	if s.Store == nil || s.A5 == nil {
		report.ReasonCodes = []string{ReasonStoreInaccessible}
		return report, nil
	}

	schemaOK, err := s.Store.SchemaReady(ctx)
	if err != nil {
		if err.Error() == ReasonCutoverSchemaInconsistent {
			report.ReasonCodes = []string{ReasonCutoverSchemaInconsistent}
			return report, nil
		}
		report.ReasonCodes = []string{ReasonStoreInaccessible}
		return report, nil
	}
	if !schemaOK {
		report.ReasonCodes = []string{ReasonCutoverSchemaMissing}
		return report, nil
	}

	gate, err := s.Store.PeekGate(ctx, siteID, s.now())
	if err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	report.GateState = gate.State
	report.Generation = gate.Generation

	anyNonInactive, err := s.Store.AnyNonInactiveGate(ctx)
	if err != nil {
		report.ReasonCodes = []string{ReasonStoreInaccessible}
		return report, nil
	}
	if anyNonInactive && gate.State == CutoverInactive {
		report.ReasonCodes = append(report.ReasonCodes, ReasonSiteCutoverConflict)
	}

	a5, err := s.A5.InspectSite(ctx, siteID)
	if err != nil {
		report.ReasonCodes = []string{ReasonCheckFailed}
		return report, nil
	}
	report.A5 = a5
	if !a5.Ready {
		report.ReasonCodes = append(report.ReasonCodes, ReasonA5NotReady)
		report.ReasonCodes = append(report.ReasonCodes, a5.ReasonCodes...)
	}

	med, medCodes := s.medLogReadiness(ctx, siteID)
	report.MedLog = med
	report.ReasonCodes = append(report.ReasonCodes, medCodes...)

	if selection == WriterMedLog && gate.State != CutoverActive {
		report.ReasonCodes = append(report.ReasonCodes, ReasonNotActive)
	} else if selection == WriterA5 && gate.State == CutoverActive {
		report.ReasonCodes = append(report.ReasonCodes, ReasonWriterFenced)
	} else if gate.State == CutoverRollbackReview {
		report.ReasonCodes = append(report.ReasonCodes, ReasonRollbackReview)
	}

	report.ReasonCodes = uniqueReasons(report.ReasonCodes)
	if len(report.ReasonCodes) == 0 {
		report.Ready = true
		report.ReasonCodes = []string{ReasonCutoverReady}
	}
	return report, nil
}

func (s *CutoverService) medLogReadiness(ctx context.Context, siteID string) (MedLogReadinessReport, []string) {
	out := MedLogReadinessReport{}
	var codes []string
	schemaOK, err := s.Store.MedLogSchemaReady(ctx)
	if err != nil {
		return out, []string{ReasonStoreInaccessible}
	}
	if !schemaOK {
		return out, []string{ReasonMedLogSchemaMissing}
	}
	out.SchemaPresent = true

	fenceOK, err := s.Store.FenceTriggersReady(ctx)
	if err != nil {
		return out, []string{ReasonStoreInaccessible}
	}
	if !fenceOK {
		return out, []string{ReasonFenceTriggersMissing}
	}

	if err := s.Store.Healthy(ctx); err != nil {
		codes = append(codes, ReasonMedLogNotDurable)
	} else {
		out.LocalDurable = true
	}

	if err := verifyV3Reader(); err != nil {
		codes = append(codes, ReasonMedLogV3ReaderFailed)
	} else {
		out.V3ReaderOK = true
	}

	unresolved, err := s.Store.CountActionableIntents(ctx, siteID, s.now())
	if err != nil {
		codes = append(codes, ReasonCheckFailed)
	} else {
		out.UnresolvedIntents = unresolved
		if unresolved > 0 {
			codes = append(codes, ReasonMedLogUnresolvedIntent)
		}
	}
	integrity, err := s.Store.CountIntegrityConflictIntents(ctx, siteID)
	if err != nil {
		codes = append(codes, ReasonCheckFailed)
	} else {
		out.IntegrityConflicts = integrity
		if integrity > 0 {
			codes = append(codes, ReasonUnresolvedIntegrity)
		}
	}

	verified, err := s.Store.VerifyAllLocalChains(ctx)
	if err != nil {
		out.ChainOK = false
		codes = append(codes, ReasonMedLogChainInvalid)
		return out, codes
	}
	out.ChainOK = true
	out.TenantsVerified = verified
	return out, codes
}

func verifyV3Reader() error {
	if !acceptedSchemaVersion(SchemaVersion3) {
		return errors.New(ReasonMedLogV3ReaderFailed)
	}
	if _, ok := MapA5Kind(A5KindTransition); !ok {
		return errors.New(ReasonMedLogV3ReaderFailed)
	}
	occurred := time.Date(2026, 12, 17, 20, 0, 0, 0, time.UTC)
	draft := DeploymentDraft{
		EventID:        "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		SiteID:         "site-a",
		TenantID:       "tenant-a",
		OperationID:    "operation-1",
		OperationSeq:   1,
		RegistrationID: "registration-1",
		A5Kind:         A5KindTransition,
		Stage:          "resolve_active",
		Outcome:        "PENDING",
		OccurredAt:     occurred,
		ModelName:      "DeepCORO-SCAD",
		ModelVersion:   "1.2.0",
		ModelKind:      "vision",
	}
	doc, err := BuildDeployment(draft, identity.Principal{}, occurred)
	if err != nil {
		return errors.New(ReasonMedLogV3ReaderFailed)
	}
	doc.Chain = Chain{Seq: 1, PrevHash: GenesisHash, Hash: strings.Repeat("a", 64)}
	raw, err := json.Marshal(doc)
	if err != nil {
		return errors.New(ReasonMedLogV3ReaderFailed)
	}
	if _, err := Parse(raw, farFuture); err != nil {
		return errors.New(ReasonMedLogV3ReaderFailed)
	}
	return nil
}

// BeginQuiesce stops deployment mutations so activation can recheck safely.
func (s *CutoverService) BeginQuiesce(ctx context.Context, token string) (CutoverGate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	siteID, err := s.siteID()
	if err != nil {
		return CutoverGate{}, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
	if s.Store == nil || s.A5 == nil {
		return CutoverGate{}, errReason(ReasonStoreInaccessible)
	}
	schemaOK, err := s.Store.SchemaReady(ctx)
	if err != nil {
		if err.Error() == ReasonCutoverSchemaInconsistent {
			return CutoverGate{}, errReason(ReasonCutoverSchemaInconsistent)
		}
		return CutoverGate{}, errReason(ReasonCutoverSchemaMissing)
	}
	if !schemaOK {
		return CutoverGate{}, errReason(ReasonCutoverSchemaMissing)
	}
	a5, err := s.A5.InspectSite(ctx, siteID)
	if err != nil || !a5.Ready {
		return CutoverGate{}, errReason(ReasonA5NotReady)
	}
	if _, medCodes := s.medLogReadiness(ctx, siteID); len(medCodes) > 0 {
		return CutoverGate{}, errReason(medCodes[0])
	}
	if open, err := s.Store.HasOpenAdmission(ctx, s.now()); err != nil {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	} else if open {
		return CutoverGate{}, errReason(ReasonAdmissionInFlight)
	}
	gate, err := s.Store.BeginQuiesce(ctx, siteID, token, s.now(), s.ttl())
	if err != nil {
		return CutoverGate{}, mapCutoverErr(err)
	}
	return gate, nil
}

// Activate rechecks under quiesce and flips the gate to active.
func (s *CutoverService) Activate(ctx context.Context, token string) (CutoverGate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	siteID, err := s.siteID()
	if err != nil {
		return CutoverGate{}, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
	gate, err := s.Store.GetGate(ctx, siteID)
	if err != nil {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
	if gate.State != CutoverQuiescing {
		return CutoverGate{}, errReason(ReasonQuiesceRequired)
	}
	if gate.QuiesceToken != token {
		return CutoverGate{}, errReason(ReasonQuiesceConflict)
	}
	if gate.QuiesceExpiresAt != nil && !gate.QuiesceExpiresAt.After(s.now()) {
		return CutoverGate{}, errReason(ReasonQuiesceExpired)
	}

	a5, err := s.A5.InspectSite(ctx, siteID)
	if err != nil || !a5.Ready {
		return CutoverGate{}, errReason(ReasonA5NotReady)
	}
	if _, medCodes := s.medLogReadiness(ctx, siteID); len(medCodes) > 0 {
		return CutoverGate{}, errReason(medCodes[0])
	}
	if open, err := s.Store.HasOpenAdmission(ctx, s.now()); err != nil {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	} else if open {
		return CutoverGate{}, errReason(ReasonAdmissionInFlight)
	}

	activated, err := s.Store.Activate(ctx, siteID, token, s.now())
	if err != nil {
		return CutoverGate{}, mapCutoverErr(err)
	}
	return activated, nil
}

// AbortQuiesce cancels activation before MedLog accepts events.
// Expired quiesce may be aborted without the original token (never auto-activates).
func (s *CutoverService) AbortQuiesce(ctx context.Context, token string) (CutoverGate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	siteID, err := s.siteID()
	if err != nil {
		return CutoverGate{}, err
	}
	gate, err := s.Store.GetGate(ctx, siteID)
	if err != nil {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
	switch gate.State {
	case CutoverQuiescing:
		aborted, abortErr := s.Store.AbortQuiesce(ctx, siteID, strings.TrimSpace(token), s.now())
		if abortErr != nil {
			return CutoverGate{}, mapCutoverErr(abortErr)
		}
		return aborted, nil
	case CutoverInactive:
		return gate, nil
	case CutoverActive, CutoverRollbackReview:
		return CutoverGate{}, errReason(ReasonAbortUnsafe)
	default:
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
}

// Rollback evaluates whether returning to A5 is safe.
// Before any MedLog deployment event: clear active gate back to inactive.
// After MedLog events: enter rollback_review and keep mutations blocked.
func (s *CutoverService) Rollback(ctx context.Context) (CutoverGate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	siteID, err := s.siteID()
	if err != nil {
		return CutoverGate{}, err
	}
	gate, err := s.Store.GetGate(ctx, siteID)
	if err != nil {
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
	switch gate.State {
	case CutoverInactive:
		return gate, nil
	case CutoverQuiescing:
		if gate.QuiesceToken == "" {
			return CutoverGate{}, errReason(ReasonQuiesceRequired)
		}
		return s.Store.AbortQuiesce(ctx, siteID, gate.QuiesceToken, s.now())
	case CutoverActive, CutoverRollbackReview:
		cleared, clearErr := s.Store.ClearActiveWhenEmpty(ctx, siteID, s.now())
		if clearErr == nil {
			return cleared, nil
		}
		if clearErr.Error() == ReasonHistorySplit {
			return s.Store.EnterRollbackReview(ctx, siteID, ReasonHistorySplit, s.now())
		}
		return CutoverGate{}, mapCutoverErr(clearErr)
	default:
		return CutoverGate{}, errReason(ReasonCheckFailed)
	}
}

// AssertWriterAllowed enforces single-writer fencing for the configured mode.
// A5 writers are refused whenever ANY gate is non-inactive (including a
// different explicit PACS_SITE_ID). Only a confirmed legacy-absent schema
// (neither cutover table, nil error) is treated as pre-000030; partial,
// inaccessible, or inconsistent schema fail closed. MedLog always requires a
// concrete non-unknown site ID.
func (s *CutoverService) AssertWriterAllowed(ctx context.Context, selection string) error {
	if s == nil || s.Store == nil {
		if selection == WriterA5 {
			return nil
		}
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	siteID := strings.ToLower(strings.TrimSpace(s.SiteID))
	schemaOK, err := s.Store.SchemaReady(ctx)
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !schemaOK {
		if selection == WriterA5 {
			return nil
		}
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	switch selection {
	case WriterA5:
		any, err := s.Store.AnyNonInactiveGate(ctx)
		if err != nil || any {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return nil
	case WriterMedLog:
		if siteID == "" || siteID == "unknown" {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		gate, err := s.Store.GetGate(ctx, siteID)
		if err != nil {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		if !gate.MedLogWritesAllowed() {
			return errors.New(apiError.InferenceDeploymentAuditUnavailable)
		}
		return nil
	default:
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
}

// GateSnapshot returns the current gate without writing (including no expiry UPDATE).
func (s *CutoverService) GateSnapshot(ctx context.Context) (CutoverGate, error) {
	siteID, err := s.siteID()
	if err != nil {
		return CutoverGate{}, err
	}
	if s.Store == nil {
		return CutoverGate{}, errReason(ReasonStoreInaccessible)
	}
	return s.Store.PeekGate(ctx, siteID, s.now())
}

// AuthoritativeMedLogHistory reports whether history must be served from MedLog.
// Any durable cutover (active/rollback_review) in the DB makes MedLog
// authoritative — including when this replica's PACS_SITE_ID conflicts — so
// stale A5 history is never served after another site cut over. Quiescing
// alone keeps A5 history; unset site with any non-inactive gate fails closed
// away from A5 via AnyNonInactiveGate.
//
// When deployment_audit_cutover exists with a durable gate but
// deployment_audit_admission is missing (partial schema), MedLog history is
// still authoritative while mutations fail closed via SchemaReady.
func (s *CutoverService) AuthoritativeMedLogHistory(ctx context.Context) (bool, error) {
	if s == nil || s.Store == nil {
		return false, errReason(ReasonStoreInaccessible)
	}
	insp, err := s.Store.InspectCutoverSchema(ctx)
	if err != nil {
		return false, errReason(ReasonStoreInaccessible)
	}
	if insp.LegacyAbsent() {
		return false, nil
	}
	if insp.CutoverPresent {
		durable, durableErr := s.Store.AnyDurableCutoverGate(ctx)
		if durableErr != nil {
			return false, durableErr
		}
		if durable {
			return true, nil
		}
	}
	if insp.Partial() {
		return false, errReason(ReasonCutoverSchemaInconsistent)
	}
	site := strings.ToLower(strings.TrimSpace(s.SiteID))
	if site == "" || site == "unknown" {
		return s.Store.AnyNonInactiveGate(ctx)
	}
	return false, nil
}

// A5ForwarderRetired is true when ANY durable cutover (active/rollback_review)
// exists in the DB, even if this replica's explicit PACS_SITE_ID conflicts.
// Env DEPLOYMENT_AUDIT_WRITER=medlog alone never retires the forwarder.
// Durable gates remain authoritative under partial schema (cutover present).
func (s *CutoverService) A5ForwarderRetired(ctx context.Context) (bool, error) {
	if s == nil || s.Store == nil {
		return false, nil
	}
	insp, err := s.Store.InspectCutoverSchema(ctx)
	if err != nil {
		return false, err
	}
	if insp.LegacyAbsent() {
		return false, nil
	}
	if !insp.CutoverPresent {
		if insp.Partial() {
			return false, errReason(ReasonCutoverSchemaInconsistent)
		}
		return false, nil
	}
	return s.Store.AnyDurableCutoverGate(ctx)
}

// AdmitDeploymentStart records an in-flight Start so BeginQuiesce/Activate
// cannot activate while an admitted A5/MedLog operation remains unresolved.
func (s *CutoverService) AdmitDeploymentStart(ctx context.Context, operationID, writerMode string) error {
	if s == nil || s.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	selection, err := ParseDeploymentWriterSelection(writerMode)
	if err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := s.AssertWriterAllowed(ctx, selection); err != nil {
		return err
	}
	if err := s.Store.AdmitDeploymentStart(ctx, operationID, selection, s.now(), AdmissionLeaseTTL); err != nil {
		return mapCutoverErr(err)
	}
	return nil
}

func (s *CutoverService) ConfirmDeploymentStart(ctx context.Context, operationID, writerMode string) (time.Time, error) {
	if s == nil || s.Store == nil {
		return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	selection, err := ParseDeploymentWriterSelection(writerMode)
	if err != nil {
		return time.Time{}, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	expiresAt, err := s.Store.ConfirmDeploymentStart(ctx, operationID, selection, s.now(), AdmissionLeaseTTL)
	if err != nil {
		return time.Time{}, mapCutoverErr(err)
	}
	return expiresAt, nil
}

func (s *CutoverService) CompleteDeploymentStart(ctx context.Context, operationID string) error {
	if s == nil || s.Store == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	if err := s.Store.CompleteDeploymentStart(ctx, operationID, s.now()); err != nil {
		return mapCutoverErr(err)
	}
	return nil
}

// YieldDeploymentStart relinquishes a failed Start's lease without clearing
// the uncertain admission. A late Firestore commit still needs reconciliation.
func (s *CutoverService) YieldDeploymentStart(ctx context.Context, operationID string) error {
	if s == nil || s.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return s.Store.YieldDeploymentStart(ctx, operationID, s.now())
}

// CompleteRecoveredDeploymentStart closes an audited orphan only after the
// original owner has yielded or expired and can no longer launch the executor.
func (s *CutoverService) CompleteRecoveredDeploymentStart(ctx context.Context, operationID string) error {
	if s == nil || s.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := s.Store.CompleteRecoveredDeploymentStart(ctx, operationID, s.now()); err != nil {
		return mapCutoverErr(err)
	}
	return nil
}

func (s *CutoverService) AbortDeploymentStart(ctx context.Context, operationID string) error {
	if s == nil || s.Store == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	return s.Store.AbortDeploymentStart(ctx, operationID, s.now())
}

func (s *CutoverService) RejectDeploymentStart(ctx context.Context, operationID string) error {
	if s == nil || s.Store == nil {
		return nil
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return nil
	}
	if err := s.Store.RejectDeploymentStart(ctx, operationID, s.now()); err != nil {
		return mapCutoverErr(err)
	}
	return nil
}

func (s *CutoverService) ResolveAdmission(ctx context.Context, operationID string) error {
	if s == nil || s.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	operationID = strings.TrimSpace(operationID)
	if operationID == "" {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if err := s.Store.ResolveAdmission(ctx, operationID, s.now()); err != nil {
		return mapCutoverErr(err)
	}
	return nil
}

func (s *CutoverService) ListUncertainAdmissions(ctx context.Context) ([]AdmissionRecord, error) {
	if s == nil || s.Store == nil {
		return nil, errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return s.Store.ListUncertainAdmissions(ctx, s.now())
}

var _ DeploymentStartAdmission = (*CutoverService)(nil)

func mapCutoverErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, ReasonAdmissionInFlight):
		return errReason(ReasonAdmissionInFlight)
	case strings.Contains(msg, ReasonAdmissionUncertain):
		return errReason(ReasonAdmissionUncertain)
	case strings.Contains(msg, ReasonAdmissionExpired):
		return errReason(ReasonAdmissionExpired)
	case strings.Contains(msg, ReasonCutoverSchemaInconsistent):
		return errReason(ReasonCutoverSchemaInconsistent)
	case strings.Contains(msg, ReasonQuiesceConflict), strings.Contains(msg, "quiesce conflict"):
		return errReason(ReasonQuiesceConflict)
	case strings.Contains(msg, ReasonAlreadyActive):
		return errReason(ReasonAlreadyActive)
	case strings.Contains(msg, ReasonQuiesceRequired):
		return errReason(ReasonQuiesceRequired)
	case strings.Contains(msg, ReasonQuiesceExpired):
		return errReason(ReasonQuiesceExpired)
	case strings.Contains(msg, ReasonA5NotReady):
		return errReason(ReasonA5NotReady)
	case strings.Contains(msg, ReasonHistorySplit):
		return errReason(ReasonHistorySplit)
	case strings.Contains(msg, ReasonNotActive):
		return errReason(ReasonNotActive)
	case strings.Contains(msg, apiError.InferenceDeploymentAuditUnavailable):
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	default:
		return errReason(ReasonCheckFailed)
	}
}

func uniqueReasons(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, code := range in {
		code = strings.TrimSpace(code)
		if code == "" || code == ReasonCutoverReady || seen[code] {
			continue
		}
		seen[code] = true
		out = append(out, code)
	}
	return out
}

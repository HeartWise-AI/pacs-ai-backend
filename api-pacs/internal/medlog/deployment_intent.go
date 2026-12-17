package medlog

import (
	"errors"
	"time"
)

// Intent states for A7.2 recovery. See docs/deployment-audit.md.
const (
	IntentPersisted          = "intent_persisted"
	IntentFirestoreCommitted = "firestore_committed"
	IntentFirestoreAborted   = "firestore_aborted"
	IntentFirestoreUncertain = "firestore_uncertain"
	IntentMedLogAppended     = "medlog_appended"
	IntentAcknowledged       = "acknowledged"
	IntentQuarantined        = "quarantined"
)

// Allowlisted recovery error codes (never free-text upstream errors).
const (
	ErrCodeLocalUnavailable    = "LOCAL_DURABILITY_UNAVAILABLE"
	ErrCodeValidationRejected  = "VALIDATION_REJECTED"
	ErrCodeConflictingReplay   = "CONFLICTING_REPLAY"
	ErrCodeFirestoreUncertain  = "FIRESTORE_UNCERTAIN"
	ErrCodeSuccessionRejected  = "SUCCESSION_REJECTED"
	ErrCodeQuarantined         = "QUARANTINED"
	ErrCodeSiteRequired        = "SITE_ID_REQUIRED"
	ErrCodeWriterMisconfigured = "WRITER_MISCONFIGURED"
	ErrCodeIntentMissing       = "INTENT_MISSING"
	ErrCodeUnsafeContinuation  = "UNSAFE_CONTINUATION"
)

// Sentinel errors for deployment writer recovery. Callers map them to API codes
// without interpolating rejected raw input.
var (
	ErrDuplicateDeploymentFact = errors.New("medlog: deployment fact already recorded")
	ErrConflictingReplay       = errors.New("medlog: conflicting deployment replay")
	ErrDeploymentQuarantined   = errors.New("medlog: deployment fact quarantined")
	ErrLocalDurability         = errors.New("medlog: local deployment durability unavailable")
	ErrUnsafeContinuation      = errors.New("medlog: uncertain deployment fact blocks continuation")
	ErrWriterMisconfigured     = errors.New("medlog: deployment writer misconfigured")
	ErrIntentStateConflict     = errors.New("medlog: deployment intent state conflict")
	ErrSystemicRecovery        = errors.New("medlog: systemic deployment recovery failure")
)

// DeploymentIntent is one durable recovery ledger row (not a second hash chain).
type DeploymentIntent struct {
	IntentID      string     `db:"intent_id"`
	EventID       string     `db:"event_id"`
	SiteID        string     `db:"site_id"`
	TenantID      string     `db:"tenant_id"`
	OperationID   string     `db:"operation_id"`
	OperationSeq  int64      `db:"operation_seq"`
	FactKind      string     `db:"fact_kind"`
	PayloadDigest string     `db:"payload_digest"`
	State         string     `db:"state"`
	Document      []byte     `db:"document"`
	DedupeKey     string     `db:"dedupe_key"`
	LastErrorCode string     `db:"last_error_code"`
	Attempts      int        `db:"attempts"`
	QuarantinedAt *time.Time `db:"quarantined_at"`
	CreatedAt     time.Time  `db:"created_at"`
	UpdatedAt     time.Time  `db:"updated_at"`
}

func intentIsOpen(state string) bool {
	return state != IntentAcknowledged
}

func intentBlocksContinuation(state string) bool {
	return state == IntentFirestoreUncertain || state == IntentQuarantined
}

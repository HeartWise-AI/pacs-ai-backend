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
	ErrCodeRetriesExhausted    = "RETRIES_EXHAUSTED"
	ErrCodeLeaseHeld           = "WRITER_LEASE_HELD"
	ErrCodeOutboxEvidence      = "OUTBOX_EVIDENCE_MISSING"
)

const (
	DefaultMaxRecoveryRetries = 8
	DefaultWriterLease        = 2 * time.Minute
	DefaultRecoveryInterval   = 15 * time.Second
	RecoveryBackoffBase       = 30 * time.Second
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
	ErrOutboxEvidenceMissing   = errors.New("medlog: outbox evidence missing after duplicate key")
	ErrWriterLeaseHeld         = errors.New("medlog: active writer lease held")
	ErrRetriesExhausted        = errors.New("medlog: deployment recovery retries exhausted")
	ErrStaleFencingToken       = errors.New("medlog: stale deployment fencing token")
)

// DeploymentIntent is one durable recovery ledger row (not a second hash chain).
type DeploymentIntent struct {
	IntentID         string     `db:"intent_id"`
	EventID          string     `db:"event_id"`
	SiteID           string     `db:"site_id"`
	TenantID         string     `db:"tenant_id"`
	OperationID      string     `db:"operation_id"`
	OperationSeq     int64      `db:"operation_seq"`
	FactKind         string     `db:"fact_kind"`
	AttemptID        string     `db:"attempt_id"`
	PayloadDigest    string     `db:"payload_digest"`
	TransitionDigest string     `db:"transition_digest"`
	State            string     `db:"state"`
	Document         []byte     `db:"document"`
	DedupeKey        string     `db:"dedupe_key"`
	LastErrorCode    string     `db:"last_error_code"`
	Attempts         int        `db:"attempts"`
	OwnerID          string     `db:"owner_id"`
	LeaseExpiresAt   *time.Time `db:"lease_expires_at"`
	FencingToken     int64      `db:"fencing_token"`
	RetryCount       int        `db:"retry_count"`
	NextRetryAt      *time.Time `db:"next_retry_at"`
	MaxRetries       int        `db:"max_retries"`
	QuarantinedAt    *time.Time `db:"quarantined_at"`
	CreatedAt        time.Time  `db:"created_at"`
	UpdatedAt        time.Time  `db:"updated_at"`
}

func intentIsOpen(state string) bool {
	return state != IntentAcknowledged
}

func intentBlocksContinuation(state string) bool {
	return state == IntentFirestoreUncertain || state == IntentQuarantined
}

func intentLeaseHeld(intent DeploymentIntent, now time.Time) bool {
	if intent.LeaseExpiresAt == nil {
		return false
	}
	return intent.LeaseExpiresAt.After(now)
}

func recoveryBackoff(retryCount int) time.Duration {
	if retryCount < 1 {
		retryCount = 1
	}
	shift := retryCount - 1
	if shift > 6 {
		shift = 6
	}
	return RecoveryBackoffBase << shift
}

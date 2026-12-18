package medlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
)

// DeploymentStore persists intents and MedLog outbox rows for deployment facts.
type DeploymentStore interface {
	Healthy(ctx context.Context) error
	LastOperationSeq(ctx context.Context, siteID, tenantID, operationID string) (int64, error)
	InsertIntent(ctx context.Context, intent DeploymentIntent) error
	GetIntentByFact(ctx context.Context, siteID, tenantID, operationID string, operationSeq int64, factKind string) (DeploymentIntent, error)
	GetIntentByEventID(ctx context.Context, eventID string) (DeploymentIntent, error)
	UpdateIntentState(ctx context.Context, eventID, state, errorCode string) error
	UpdateIntentStateCAS(ctx context.Context, eventID, fromState, toState, errorCode, ownerID string, fencingToken int64) (bool, error)
	RetireAbortedIntent(ctx context.Context, eventID, rejectedDigest string, rejectedDocument []byte, rejectedDedupeKey, ownerID string, fencingToken int64) error
	ListActionableIntents(ctx context.Context, siteID string, limit int, afterUpdatedAt time.Time, afterIntentID string, now time.Time) ([]DeploymentIntent, error)
	ScheduleRetry(ctx context.Context, eventID string, now time.Time, errorCode, ownerID string, fencingToken int64) error
	MarkRetriesExhausted(ctx context.Context, eventID string, errorCode, ownerID string, fencingToken int64) error
	ReleaseLease(ctx context.Context, eventID, ownerID string, fencingToken int64) error
	ClaimRecoveryOwnership(ctx context.Context, eventID, ownerID string, now time.Time, lease time.Duration) (DeploymentIntent, bool, error)
	RenewWriterLease(ctx context.Context, eventID, ownerID string, fencingToken int64, now time.Time, lease time.Duration) (bool, error)
	HasBlockingIntent(ctx context.Context, siteID, tenantID, operationID string) (bool, error)
	HasOpenIntent(ctx context.Context, siteID, tenantID, operationID string) (bool, error)
	AppendOutbox(ctx context.Context, doc *Document, digest, dedupeKey string) error
	OutboxExists(ctx context.Context, eventID string) (bool, error)
	GetOutboxDigest(ctx context.Context, eventID string) (string, bool, error)
	IncrementQuarantine(ctx context.Context, siteID, reasonCode string) error
	QuarantineTotal(ctx context.Context, siteID, reasonCode string) (int64, error)
}

const (
	sqlDeploymentLastOperationSeq = `
		SELECT COALESCE(MAX(operation_seq), 0)
		  FROM medlog_outbox
		 WHERE site_id = :site_id
		   AND tenant_id = :tenant_id
		   AND operation_id = :operation_id
		   AND event_type = 'deployment'`

	sqlDeploymentInsertIntent = `
		INSERT INTO medlog_deployment_intents (
			intent_id, event_id, site_id, tenant_id, operation_id, operation_seq,
			fact_kind, attempt_id, payload_digest, transition_digest, state, document, dedupe_key,
			last_error_code, owner_id, lease_expires_at, fencing_token, max_retries
		) VALUES (
			CAST(:intent_id AS uuid), CAST(:event_id AS uuid), :site_id, :tenant_id, :operation_id, :operation_seq,
			:fact_kind, CAST(:attempt_id AS uuid), :payload_digest, :transition_digest, :state, CAST(:document AS jsonb), :dedupe_key,
			:last_error_code, :owner_id, :lease_expires_at, :fencing_token, :max_retries
		)`

	sqlDeploymentGetIntentByFact = `
		SELECT CAST(intent_id AS text) AS intent_id, CAST(event_id AS text) AS event_id, site_id, tenant_id,
		       operation_id, operation_seq, fact_kind,
		       CAST(attempt_id AS text) AS attempt_id, payload_digest,
		       COALESCE(transition_digest, '') AS transition_digest, state, document,
		       dedupe_key, COALESCE(last_error_code, '') AS last_error_code, attempts,
		       COALESCE(owner_id, '') AS owner_id, lease_expires_at, fencing_token,
		       retry_count, next_retry_at, max_retries,
		       quarantined_at, created_at, updated_at
		  FROM medlog_deployment_intents
		 WHERE site_id = :site_id AND tenant_id = :tenant_id
		   AND operation_id = :operation_id AND operation_seq = :operation_seq
		   AND fact_kind = :fact_kind
		 ORDER BY updated_at DESC, intent_id DESC
		 LIMIT 1`

	sqlDeploymentGetIntentByEventID = `
		SELECT CAST(intent_id AS text) AS intent_id, CAST(event_id AS text) AS event_id, site_id, tenant_id,
		       operation_id, operation_seq, fact_kind,
		       CAST(attempt_id AS text) AS attempt_id, payload_digest,
		       COALESCE(transition_digest, '') AS transition_digest, state, document,
		       dedupe_key, COALESCE(last_error_code, '') AS last_error_code, attempts,
		       COALESCE(owner_id, '') AS owner_id, lease_expires_at, fencing_token,
		       retry_count, next_retry_at, max_retries,
		       quarantined_at, created_at, updated_at
		  FROM medlog_deployment_intents
		 WHERE event_id = CAST(:event_id AS uuid)`

	sqlDeploymentUpdateIntentState = `
		UPDATE medlog_deployment_intents
		   SET state = :state,
		       last_error_code = :last_error_code,
		       attempts = attempts + 1,
		       quarantined_at = CASE WHEN :state = 'quarantined' THEN now() ELSE quarantined_at END,
		       owner_id = CASE WHEN :state = 'acknowledged' THEN NULL ELSE owner_id END,
		       lease_expires_at = CASE WHEN :state = 'acknowledged' THEN NULL ELSE lease_expires_at END,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)`

	sqlDeploymentUpdateIntentStateCAS = `
		UPDATE medlog_deployment_intents
		   SET state = :to_state,
		       last_error_code = :last_error_code,
		       attempts = attempts + 1,
		       quarantined_at = CASE WHEN :to_state = 'quarantined' THEN now() ELSE quarantined_at END,
		       owner_id = CASE WHEN :to_state = 'acknowledged' THEN NULL ELSE owner_id END,
		       lease_expires_at = CASE WHEN :to_state = 'acknowledged' THEN NULL ELSE lease_expires_at END,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND state = :from_state
		   AND COALESCE(owner_id, '') = :owner_id
		   AND fencing_token = :fencing_token`

	sqlDeploymentRetireAbortedIntent = `
		UPDATE medlog_deployment_intents
		   SET fact_kind = 'rejected',
		       payload_digest = :payload_digest,
		       document = CAST(:document AS jsonb),
		       dedupe_key = :dedupe_key,
		       state = 'acknowledged',
		       last_error_code = NULL,
		       attempts = attempts + 1,
		       owner_id = NULL,
		       lease_expires_at = NULL,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND state = 'firestore_aborted'
		   AND fact_kind = 'committed'
		   AND COALESCE(owner_id, '') = :owner_id
		   AND fencing_token = :fencing_token`

	sqlDeploymentListActionableIntents = `
		SELECT CAST(intent_id AS text) AS intent_id, CAST(event_id AS text) AS event_id, site_id, tenant_id,
		       operation_id, operation_seq, fact_kind,
		       CAST(attempt_id AS text) AS attempt_id, payload_digest,
		       COALESCE(transition_digest, '') AS transition_digest, state, document,
		       dedupe_key, COALESCE(last_error_code, '') AS last_error_code, attempts,
		       COALESCE(owner_id, '') AS owner_id, lease_expires_at, fencing_token,
		       retry_count, next_retry_at, max_retries,
		       quarantined_at, created_at, updated_at
		  FROM medlog_deployment_intents
		 WHERE site_id = :site_id
		   AND state NOT IN ('acknowledged', 'quarantined')
		   AND COALESCE(last_error_code, '') <> 'RETRIES_EXHAUSTED'
		   AND (lease_expires_at IS NULL OR lease_expires_at <= :now)
		   AND (next_retry_at IS NULL OR next_retry_at <= :now)
		   AND (
		         updated_at > :after_updated_at
		      OR (updated_at = :after_updated_at AND CAST(intent_id AS text) > :after_intent_id)
		       )
		 ORDER BY updated_at, intent_id
		 LIMIT :limit`

	sqlDeploymentScheduleRetry = `
		UPDATE medlog_deployment_intents
		   SET retry_count = retry_count + 1,
		       next_retry_at = :next_retry_at,
		       last_error_code = :last_error_code,
		       attempts = attempts + 1,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND state NOT IN ('acknowledged', 'quarantined')
		   AND COALESCE(owner_id, '') = :owner_id
		   AND fencing_token = :fencing_token`

	sqlDeploymentMarkRetriesExhausted = `
		UPDATE medlog_deployment_intents
		   SET state = 'quarantined',
		       last_error_code = :last_error_code,
		       attempts = attempts + 1,
		       quarantined_at = now(),
		       owner_id = NULL,
		       lease_expires_at = NULL,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND state NOT IN ('acknowledged', 'quarantined')
		   AND COALESCE(owner_id, '') = :owner_id
		   AND fencing_token = :fencing_token`

	sqlDeploymentReleaseLease = `
		UPDATE medlog_deployment_intents
		   SET owner_id = NULL,
		       lease_expires_at = NULL,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND COALESCE(owner_id, '') = :owner_id
		   AND fencing_token = :fencing_token`

	sqlDeploymentClaimRecoveryOwnership = `
		UPDATE medlog_deployment_intents
		   SET owner_id = :owner_id,
		       lease_expires_at = :lease_expires_at,
		       fencing_token = fencing_token + 1,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND state NOT IN ('acknowledged', 'quarantined')
		   AND (lease_expires_at IS NULL OR lease_expires_at <= :now)
		RETURNING CAST(intent_id AS text) AS intent_id, CAST(event_id AS text) AS event_id, site_id, tenant_id,
		          operation_id, operation_seq, fact_kind,
		          CAST(attempt_id AS text) AS attempt_id, payload_digest,
		          COALESCE(transition_digest, '') AS transition_digest, state, document,
		          dedupe_key, COALESCE(last_error_code, '') AS last_error_code, attempts,
		          COALESCE(owner_id, '') AS owner_id, lease_expires_at, fencing_token,
		          retry_count, next_retry_at, max_retries,
		          quarantined_at, created_at, updated_at`

	sqlDeploymentRenewWriterLease = `
		UPDATE medlog_deployment_intents
		   SET lease_expires_at = :lease_expires_at,
		       updated_at = now()
		 WHERE event_id = CAST(:event_id AS uuid)
		   AND state NOT IN ('acknowledged', 'quarantined')
		   AND COALESCE(owner_id, '') = :owner_id
		   AND fencing_token = :fencing_token`

	sqlDeploymentGetOutboxDigest = `
		SELECT deployment_payload_digest
		  FROM medlog_outbox
		 WHERE event_id = CAST(:event_id AS uuid)`

	sqlDeploymentHasBlockingIntent = `
		SELECT EXISTS (
			SELECT 1 FROM medlog_deployment_intents
			 WHERE site_id = :site_id AND tenant_id = :tenant_id AND operation_id = :operation_id
			   AND state IN ('firestore_uncertain', 'quarantined')
		)`

	sqlDeploymentHasOpenIntent = `
		SELECT EXISTS (
			SELECT 1 FROM medlog_deployment_intents
			 WHERE site_id = :site_id AND tenant_id = :tenant_id AND operation_id = :operation_id
			   AND state <> 'acknowledged'
		)`

	sqlDeploymentAppendOutbox = `
		INSERT INTO medlog_outbox (
			event_id, tenant_id, event_type, run_id, event_time, producer,
			site_id, operation_id, operation_seq, fact_kind, deployment_payload_digest,
			source, dedupe_key, request_digest
		) VALUES (
			CAST(:event_id AS uuid), :tenant_id, :event_type, :run_id, :event_time, :producer,
			:site_id, :operation_id, :operation_seq, :fact_kind, :deployment_payload_digest,
			CAST(:source AS jsonb), :dedupe_key, :request_digest
		)`

	sqlDeploymentOutboxExists = `
		SELECT EXISTS (SELECT 1 FROM medlog_outbox WHERE event_id = CAST(:event_id AS uuid))`

	sqlDeploymentIncrementQuarantine = `
		INSERT INTO medlog_deployment_quarantine_metrics (site_id, reason_code, total, updated_at)
		VALUES (:site_id, :reason_code, 1, now())
		ON CONFLICT (site_id, reason_code) DO UPDATE
		  SET total = medlog_deployment_quarantine_metrics.total + 1,
		      updated_at = now()`

	sqlDeploymentQuarantineTotal = `
		SELECT COALESCE(total, 0) FROM medlog_deployment_quarantine_metrics
		 WHERE site_id = :site_id AND reason_code = :reason_code`

	sqlDeploymentSelectOutboxDigestByEvent = `
		SELECT deployment_payload_digest
		  FROM medlog_outbox
		 WHERE event_id = CAST(:event_id AS uuid)`

	// Committed uniqueness is one row per (site, tenant, operation, sequence).
	sqlDeploymentSelectOutboxDigestCommitted = `
		SELECT deployment_payload_digest
		  FROM medlog_outbox
		 WHERE site_id = :site_id
		   AND tenant_id = :tenant_id
		   AND operation_id = :operation_id
		   AND operation_seq = :operation_seq
		   AND fact_kind = 'committed'
		   AND event_type = 'deployment'`

	// Rejected/uncertain attempts are identified by attempt-scoped dedupe_key.
	sqlDeploymentSelectOutboxDigestByDedupe = `
		SELECT deployment_payload_digest
		  FROM medlog_outbox
		 WHERE dedupe_key = :dedupe_key
		   AND event_type = 'deployment'`
)

// MemoryDeploymentStore is an in-process store for unit tests and fault injection.
type MemoryDeploymentStore struct {
	mu          sync.Mutex
	healthy     bool
	intents     []DeploymentIntent
	byFact      map[string]int
	byEvent     map[string]int
	outbox      map[string]outboxMemRow
	outboxOrder []string
	quarantine  map[string]int64
	lastSeq     map[string]int64

	// Fault injection hooks (test only).
	FailHealthy      bool
	FailInsertIntent bool
	FailAppendOutbox bool
	FailAfterAppend  bool // append succeeds in memory but returns error (simulates crash before ack)
}

type outboxMemRow struct {
	EventID      string
	TenantID     string
	SiteID       string
	OperationID  string
	OperationSeq int64
	FactKind     string
	Digest       string
	DedupeKey    string
	Document     []byte
	RejectedAt   *time.Time
	LastError    string
}

// NewMemoryDeploymentStore returns an empty healthy memory store.
func NewMemoryDeploymentStore() *MemoryDeploymentStore {
	return &MemoryDeploymentStore{
		healthy:    true,
		byFact:     make(map[string]int),
		byEvent:    make(map[string]int),
		outbox:     make(map[string]outboxMemRow),
		quarantine: make(map[string]int64),
		lastSeq:    make(map[string]int64),
	}
}

func committedFactKey(siteID, tenantID, operationID string, operationSeq int64) string {
	return strings.Join([]string{
		strings.TrimSpace(siteID),
		strings.TrimSpace(tenantID),
		strings.TrimSpace(operationID),
		strconv.FormatInt(operationSeq, 10),
		FactCommitted,
	}, "\x00")
}

func attemptFactKey(siteID, tenantID, operationID string, operationSeq int64, factKind, attemptID string) string {
	return strings.Join([]string{
		strings.TrimSpace(siteID),
		strings.TrimSpace(tenantID),
		strings.TrimSpace(operationID),
		strconv.FormatInt(operationSeq, 10),
		strings.TrimSpace(factKind),
		strings.TrimSpace(attemptID),
	}, "\x00")
}

func memoryFactKey(intent DeploymentIntent) string {
	if intent.FactKind == FactCommitted {
		return committedFactKey(intent.SiteID, intent.TenantID, intent.OperationID, intent.OperationSeq)
	}
	return attemptFactKey(intent.SiteID, intent.TenantID, intent.OperationID, intent.OperationSeq, intent.FactKind, intent.AttemptID)
}

func (store *MemoryDeploymentStore) Healthy(context.Context) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.FailHealthy || !store.healthy {
		return ErrLocalDurability
	}
	return nil
}

func (store *MemoryDeploymentStore) SetHealthy(ok bool) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.healthy = ok
}

func (store *MemoryDeploymentStore) LastOperationSeq(_ context.Context, siteID, tenantID, operationID string) (int64, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	key := strings.Join([]string{siteID, tenantID, operationID}, "\x00")
	return store.lastSeq[key], nil
}

func (store *MemoryDeploymentStore) InsertIntent(_ context.Context, intent DeploymentIntent) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.FailInsertIntent || !store.healthy {
		return ErrLocalDurability
	}
	if intent.IntentID == "" {
		intent.IntentID = uuid.NewString()
	}
	if intent.EventID == "" {
		intent.EventID = uuid.NewString()
	}
	if intent.AttemptID == "" {
		intent.AttemptID = uuid.NewString()
	}
	if intent.MaxRetries <= 0 {
		intent.MaxRetries = DefaultMaxRecoveryRetries
	}
	fk := memoryFactKey(intent)
	if idx, ok := store.byFact[fk]; ok {
		existing := store.intents[idx]
		// Committed uniqueness is per sequence; attempt_id must not turn an
		// identical replay into a conflict (idempotent prepare after ack).
		if existing.PayloadDigest == intent.PayloadDigest {
			return ErrDuplicateDeploymentFact
		}
		return ErrConflictingReplay
	}
	if _, ok := store.byEvent[intent.EventID]; ok {
		return ErrDuplicateDeploymentFact
	}
	now := time.Now().UTC()
	intent.CreatedAt = now
	intent.UpdatedAt = now
	store.intents = append(store.intents, intent)
	idx := len(store.intents) - 1
	store.byFact[fk] = idx
	store.byEvent[intent.EventID] = idx
	return nil
}

func (store *MemoryDeploymentStore) GetIntentByFact(_ context.Context, siteID, tenantID, operationID string, operationSeq int64, factKind string) (DeploymentIntent, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if factKind == FactCommitted {
		idx, ok := store.byFact[committedFactKey(siteID, tenantID, operationID, operationSeq)]
		if !ok {
			return DeploymentIntent{}, sql.ErrNoRows
		}
		return store.intents[idx], nil
	}
	// Non-committed facts may have multiple attempts; return the newest match.
	var found *DeploymentIntent
	for i := range store.intents {
		intent := store.intents[i]
		if intent.SiteID == siteID && intent.TenantID == tenantID &&
			intent.OperationID == operationID && intent.OperationSeq == operationSeq &&
			intent.FactKind == factKind {
			cp := intent
			found = &cp
		}
	}
	if found == nil {
		return DeploymentIntent{}, sql.ErrNoRows
	}
	return *found, nil
}

func (store *MemoryDeploymentStore) GetIntentByEventID(_ context.Context, eventID string) (DeploymentIntent, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return DeploymentIntent{}, sql.ErrNoRows
	}
	return store.intents[idx], nil
}

func (store *MemoryDeploymentStore) UpdateIntentState(_ context.Context, eventID, state, errorCode string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return sql.ErrNoRows
	}
	store.intents[idx].State = state
	store.intents[idx].LastErrorCode = errorCode
	store.intents[idx].Attempts++
	store.intents[idx].UpdatedAt = time.Now().UTC()
	if state == IntentQuarantined {
		now := time.Now().UTC()
		store.intents[idx].QuarantinedAt = &now
	}
	if state == IntentAcknowledged {
		store.intents[idx].OwnerID = ""
		store.intents[idx].LeaseExpiresAt = nil
	}
	return nil
}

func (store *MemoryDeploymentStore) UpdateIntentStateCAS(_ context.Context, eventID, fromState, toState, errorCode, ownerID string, fencingToken int64) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return false, sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.State != fromState || intent.OwnerID != strings.TrimSpace(ownerID) || intent.FencingToken != fencingToken {
		return false, nil
	}
	store.intents[idx].State = toState
	store.intents[idx].LastErrorCode = errorCode
	store.intents[idx].Attempts++
	store.intents[idx].UpdatedAt = time.Now().UTC()
	if toState == IntentQuarantined {
		now := time.Now().UTC()
		store.intents[idx].QuarantinedAt = &now
	}
	if toState == IntentAcknowledged {
		store.intents[idx].OwnerID = ""
		store.intents[idx].LeaseExpiresAt = nil
	}
	return true, nil
}

func (store *MemoryDeploymentStore) RetireAbortedIntent(_ context.Context, eventID, rejectedDigest string, rejectedDocument []byte, rejectedDedupeKey, ownerID string, fencingToken int64) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.State != IntentFirestoreAborted || intent.FactKind != FactCommitted {
		return ErrIntentStateConflict
	}
	if intent.OwnerID != strings.TrimSpace(ownerID) || intent.FencingToken != fencingToken {
		return ErrStaleFencingToken
	}
	oldKey := committedFactKey(intent.SiteID, intent.TenantID, intent.OperationID, intent.OperationSeq)
	if intent.AttemptID == "" {
		intent.AttemptID = uuid.NewString()
	}
	newKey := attemptFactKey(intent.SiteID, intent.TenantID, intent.OperationID, intent.OperationSeq, FactRejected, intent.AttemptID)
	if other, exists := store.byFact[newKey]; exists && other != idx {
		return ErrConflictingReplay
	}
	delete(store.byFact, oldKey)
	intent.FactKind = FactRejected
	intent.PayloadDigest = rejectedDigest
	intent.Document = append([]byte(nil), rejectedDocument...)
	intent.DedupeKey = rejectedDedupeKey
	intent.State = IntentAcknowledged
	intent.LastErrorCode = ""
	intent.Attempts++
	intent.OwnerID = ""
	intent.LeaseExpiresAt = nil
	intent.UpdatedAt = time.Now().UTC()
	store.intents[idx] = intent
	store.byFact[newKey] = idx
	return nil
}

func (store *MemoryDeploymentStore) ListActionableIntents(_ context.Context, siteID string, limit int, afterUpdatedAt time.Time, afterIntentID string, now time.Time) ([]DeploymentIntent, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	siteID = strings.TrimSpace(siteID)
	afterIntentID = strings.TrimSpace(afterIntentID)
	out := make([]DeploymentIntent, 0, limit)
	for _, intent := range store.intents {
		if siteID != "" && intent.SiteID != siteID {
			continue
		}
		if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
			continue
		}
		if intent.LastErrorCode == ErrCodeRetriesExhausted {
			continue
		}
		if intentLeaseHeld(intent, now) {
			continue
		}
		if intent.NextRetryAt != nil && !now.IsZero() && intent.NextRetryAt.After(now) {
			continue
		}
		if !afterUpdatedAt.IsZero() {
			if intent.UpdatedAt.Before(afterUpdatedAt) {
				continue
			}
			if intent.UpdatedAt.Equal(afterUpdatedAt) && intent.IntentID <= afterIntentID {
				continue
			}
		}
		out = append(out, intent)
	}
	// Stable order by updated_at, intent_id.
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].UpdatedAt.Before(out[i].UpdatedAt) ||
				(out[j].UpdatedAt.Equal(out[i].UpdatedAt) && out[j].IntentID < out[i].IntentID) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (store *MemoryDeploymentStore) ScheduleRetry(_ context.Context, eventID string, now time.Time, errorCode, ownerID string, fencingToken int64) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		return nil
	}
	if intent.OwnerID != strings.TrimSpace(ownerID) || intent.FencingToken != fencingToken {
		return ErrStaleFencingToken
	}
	intent.RetryCount++
	next := now.Add(recoveryBackoff(intent.RetryCount))
	intent.NextRetryAt = &next
	intent.LastErrorCode = errorCode
	intent.Attempts++
	intent.UpdatedAt = now.UTC()
	store.intents[idx] = intent
	return nil
}

func (store *MemoryDeploymentStore) MarkRetriesExhausted(_ context.Context, eventID string, errorCode, ownerID string, fencingToken int64) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		return nil
	}
	if intent.OwnerID != strings.TrimSpace(ownerID) || intent.FencingToken != fencingToken {
		return ErrStaleFencingToken
	}
	now := time.Now().UTC()
	intent.State = IntentQuarantined
	intent.LastErrorCode = errorCode
	intent.Attempts++
	intent.QuarantinedAt = &now
	intent.OwnerID = ""
	intent.LeaseExpiresAt = nil
	intent.UpdatedAt = now
	store.intents[idx] = intent
	return nil
}

func (store *MemoryDeploymentStore) ReleaseLease(_ context.Context, eventID, ownerID string, fencingToken int64) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.OwnerID != strings.TrimSpace(ownerID) || intent.FencingToken != fencingToken {
		return ErrStaleFencingToken
	}
	store.intents[idx].OwnerID = ""
	store.intents[idx].LeaseExpiresAt = nil
	store.intents[idx].UpdatedAt = time.Now().UTC()
	return nil
}

func (store *MemoryDeploymentStore) ClaimRecoveryOwnership(_ context.Context, eventID, ownerID string, now time.Time, lease time.Duration) (DeploymentIntent, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return DeploymentIntent{}, false, sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		return intent, false, nil
	}
	if intentLeaseHeld(intent, now) {
		return intent, false, nil
	}
	if lease <= 0 {
		lease = DefaultWriterLease
	}
	expires := now.UTC().Add(lease)
	intent.OwnerID = strings.TrimSpace(ownerID)
	intent.LeaseExpiresAt = &expires
	intent.FencingToken++
	intent.UpdatedAt = now.UTC()
	store.intents[idx] = intent
	return intent, true, nil
}

func (store *MemoryDeploymentStore) RenewWriterLease(_ context.Context, eventID, ownerID string, fencingToken int64, now time.Time, lease time.Duration) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byEvent[strings.TrimSpace(eventID)]
	if !ok {
		return false, sql.ErrNoRows
	}
	intent := store.intents[idx]
	if intent.State == IntentAcknowledged || intent.State == IntentQuarantined {
		return false, nil
	}
	if intent.OwnerID != strings.TrimSpace(ownerID) || intent.FencingToken != fencingToken {
		return false, nil
	}
	if lease <= 0 {
		lease = DefaultWriterLease
	}
	expires := now.UTC().Add(lease)
	intent.LeaseExpiresAt = &expires
	intent.UpdatedAt = now.UTC()
	store.intents[idx] = intent
	return true, nil
}

func (store *MemoryDeploymentStore) HasBlockingIntent(_ context.Context, siteID, tenantID, operationID string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, intent := range store.intents {
		if intent.SiteID != siteID || intent.TenantID != tenantID || intent.OperationID != operationID {
			continue
		}
		if intentBlocksContinuation(intent.State) {
			return true, nil
		}
	}
	return false, nil
}

func (store *MemoryDeploymentStore) HasOpenIntent(_ context.Context, siteID, tenantID, operationID string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, intent := range store.intents {
		if intent.SiteID != siteID || intent.TenantID != tenantID || intent.OperationID != operationID {
			continue
		}
		if intentIsOpen(intent.State) {
			return true, nil
		}
	}
	return false, nil
}

func (store *MemoryDeploymentStore) AppendOutbox(_ context.Context, doc *Document, digest, dedupeKey string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.FailAppendOutbox || !store.healthy {
		return ErrLocalDurability
	}
	if doc == nil || doc.Deployment == nil {
		return ErrInvalid
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	if existing, ok := store.outbox[doc.EventID]; ok {
		if existing.Digest == digest {
			if store.FailAfterAppend {
				return ErrLocalDurability
			}
			return ErrDuplicateDeploymentFact
		}
		return ErrConflictingReplay
	}
	for _, row := range store.outbox {
		if row.DedupeKey == dedupeKey {
			if row.Digest == digest {
				if store.FailAfterAppend {
					return ErrLocalDurability
				}
				return ErrDuplicateDeploymentFact
			}
			return ErrConflictingReplay
		}
	}
	store.outbox[doc.EventID] = outboxMemRow{
		EventID:      doc.EventID,
		TenantID:     doc.TenantID,
		SiteID:       doc.Deployment.SiteID,
		OperationID:  doc.Deployment.OperationID,
		OperationSeq: doc.Deployment.OperationSeq,
		FactKind:     doc.Deployment.FactKind,
		Digest:       digest,
		DedupeKey:    dedupeKey,
		Document:     raw,
	}
	store.outboxOrder = append(store.outboxOrder, doc.EventID)
	opKey := strings.Join([]string{doc.Deployment.SiteID, doc.TenantID, doc.Deployment.OperationID}, "\x00")
	if doc.Deployment.OperationSeq > store.lastSeq[opKey] {
		store.lastSeq[opKey] = doc.Deployment.OperationSeq
	}
	if store.FailAfterAppend {
		return ErrLocalDurability
	}
	return nil
}

func (store *MemoryDeploymentStore) OutboxExists(_ context.Context, eventID string) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	_, ok := store.outbox[strings.TrimSpace(eventID)]
	return ok, nil
}

func (store *MemoryDeploymentStore) GetOutboxDigest(_ context.Context, eventID string) (string, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	row, ok := store.outbox[strings.TrimSpace(eventID)]
	if !ok {
		return "", false, nil
	}
	return row.Digest, true, nil
}

func (store *MemoryDeploymentStore) IncrementQuarantine(_ context.Context, siteID, reasonCode string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	key := siteID + "\x00" + reasonCode
	store.quarantine[key]++
	return nil
}

func (store *MemoryDeploymentStore) QuarantineTotal(_ context.Context, siteID, reasonCode string) (int64, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.quarantine[siteID+"\x00"+reasonCode], nil
}

// OutboxDocuments returns sealed-ready documents in append order (tests).
func (store *MemoryDeploymentStore) OutboxDocuments() []Document {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]Document, 0, len(store.outboxOrder))
	for _, id := range store.outboxOrder {
		row := store.outbox[id]
		var doc Document
		_ = json.Unmarshal(row.Document, &doc)
		out = append(out, doc)
	}
	return out
}

// IntentCount returns how many intents are retained (tests).
func (store *MemoryDeploymentStore) IntentCount() int {
	store.mu.Lock()
	defer store.mu.Unlock()
	return len(store.intents)
}

// ClearWriterLeases expires leases without clearing owner_id (tests simulate
// writer death after the lease duration). Ownership takeover still requires
// ClaimRecoveryOwnership to bump fencing_token.
func (store *MemoryDeploymentStore) ClearWriterLeases() {
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := range store.intents {
		store.intents[i].LeaseExpiresAt = nil
	}
}

// PostgresDeploymentStore persists intents and deployment outbox rows.
type PostgresDeploymentStore struct {
	DB *sqlx.DB
}

func (store *PostgresDeploymentStore) Healthy(ctx context.Context) error {
	if store == nil || store.DB == nil {
		return ErrLocalDurability
	}
	var one int
	if err := store.DB.QueryRowxContext(ctx, `SELECT 1`).Scan(&one); err != nil {
		return ErrLocalDurability
	}
	return nil
}

func (store *PostgresDeploymentStore) LastOperationSeq(ctx context.Context, siteID, tenantID, operationID string) (int64, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentLastOperationSeq, map[string]interface{}{
		"site_id": siteID, "tenant_id": tenantID, "operation_id": operationID,
	})
	if err != nil {
		return 0, err
	}
	compiled = store.DB.Rebind(compiled)
	var seq int64
	if err := store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&seq); err != nil {
		return 0, err
	}
	return seq, nil
}

func (store *PostgresDeploymentStore) InsertIntent(ctx context.Context, intent DeploymentIntent) error {
	if intent.IntentID == "" {
		intent.IntentID = uuid.NewString()
	}
	if intent.AttemptID == "" {
		intent.AttemptID = uuid.NewString()
	}
	if intent.MaxRetries <= 0 {
		intent.MaxRetries = DefaultMaxRecoveryRetries
	}
	_, err := store.DB.NamedExecContext(ctx, sqlDeploymentInsertIntent, map[string]interface{}{
		"intent_id":         intent.IntentID,
		"event_id":          intent.EventID,
		"site_id":           intent.SiteID,
		"tenant_id":         intent.TenantID,
		"operation_id":      intent.OperationID,
		"operation_seq":     intent.OperationSeq,
		"fact_kind":         intent.FactKind,
		"attempt_id":        intent.AttemptID,
		"payload_digest":    intent.PayloadDigest,
		"transition_digest": intent.TransitionDigest,
		"state":             intent.State,
		"document":          string(intent.Document),
		"dedupe_key":        intent.DedupeKey,
		"last_error_code":   nullString(intent.LastErrorCode),
		"owner_id":          nullString(intent.OwnerID),
		"lease_expires_at":  intent.LeaseExpiresAt,
		"fencing_token":     intent.FencingToken,
		"max_retries":       intent.MaxRetries,
	})
	return classifyDeploymentUnique(err)
}

func (store *PostgresDeploymentStore) GetIntentByFact(ctx context.Context, siteID, tenantID, operationID string, operationSeq int64, factKind string) (DeploymentIntent, error) {
	var intent DeploymentIntent
	compiled, args, err := sqlx.Named(sqlDeploymentGetIntentByFact, map[string]interface{}{
		"site_id": siteID, "tenant_id": tenantID, "operation_id": operationID,
		"operation_seq": operationSeq, "fact_kind": factKind,
	})
	if err != nil {
		return DeploymentIntent{}, err
	}
	compiled = store.DB.Rebind(compiled)
	err = store.DB.GetContext(ctx, &intent, compiled, args...)
	return intent, err
}

func (store *PostgresDeploymentStore) GetIntentByEventID(ctx context.Context, eventID string) (DeploymentIntent, error) {
	var intent DeploymentIntent
	compiled, args, err := sqlx.Named(sqlDeploymentGetIntentByEventID, map[string]interface{}{"event_id": eventID})
	if err != nil {
		return DeploymentIntent{}, err
	}
	compiled = store.DB.Rebind(compiled)
	err = store.DB.GetContext(ctx, &intent, compiled, args...)
	return intent, err
}

func (store *PostgresDeploymentStore) UpdateIntentState(ctx context.Context, eventID, state, errorCode string) error {
	_, err := store.DB.NamedExecContext(ctx, sqlDeploymentUpdateIntentState, map[string]interface{}{
		"event_id":        eventID,
		"state":           state,
		"last_error_code": nullString(errorCode),
	})
	return err
}

func (store *PostgresDeploymentStore) UpdateIntentStateCAS(ctx context.Context, eventID, fromState, toState, errorCode, ownerID string, fencingToken int64) (bool, error) {
	result, err := store.DB.NamedExecContext(ctx, sqlDeploymentUpdateIntentStateCAS, map[string]interface{}{
		"event_id":        eventID,
		"from_state":      fromState,
		"to_state":        toState,
		"last_error_code": nullString(errorCode),
		"owner_id":        strings.TrimSpace(ownerID),
		"fencing_token":   fencingToken,
	})
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (store *PostgresDeploymentStore) RetireAbortedIntent(ctx context.Context, eventID, rejectedDigest string, rejectedDocument []byte, rejectedDedupeKey, ownerID string, fencingToken int64) error {
	result, err := store.DB.NamedExecContext(ctx, sqlDeploymentRetireAbortedIntent, map[string]interface{}{
		"event_id":       eventID,
		"payload_digest": rejectedDigest,
		"document":       string(rejectedDocument),
		"dedupe_key":     rejectedDedupeKey,
		"owner_id":       strings.TrimSpace(ownerID),
		"fencing_token":  fencingToken,
	})
	if err != nil {
		return classifyDeploymentUnique(err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrIntentStateConflict
	}
	return nil
}

func (store *PostgresDeploymentStore) ListActionableIntents(ctx context.Context, siteID string, limit int, afterUpdatedAt time.Time, afterIntentID string, now time.Time) ([]DeploymentIntent, error) {
	if limit <= 0 {
		limit = 100
	}
	compiled, args, err := sqlx.Named(sqlDeploymentListActionableIntents, map[string]interface{}{
		"site_id":          siteID,
		"limit":            limit,
		"after_updated_at": afterUpdatedAt.UTC(),
		"after_intent_id":  strings.TrimSpace(afterIntentID),
		"now":              now.UTC(),
	})
	if err != nil {
		return nil, err
	}
	compiled = store.DB.Rebind(compiled)
	var rows []DeploymentIntent
	err = store.DB.SelectContext(ctx, &rows, compiled, args...)
	return rows, err
}

func (store *PostgresDeploymentStore) ScheduleRetry(ctx context.Context, eventID string, now time.Time, errorCode, ownerID string, fencingToken int64) error {
	intent, err := store.GetIntentByEventID(ctx, eventID)
	if err != nil {
		return err
	}
	nextRetry := now.Add(recoveryBackoff(intent.RetryCount + 1))
	result, err := store.DB.NamedExecContext(ctx, sqlDeploymentScheduleRetry, map[string]interface{}{
		"event_id":        eventID,
		"next_retry_at":   nextRetry.UTC(),
		"last_error_code": nullString(errorCode),
		"owner_id":        strings.TrimSpace(ownerID),
		"fencing_token":   fencingToken,
	})
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrStaleFencingToken
	}
	return nil
}

func (store *PostgresDeploymentStore) MarkRetriesExhausted(ctx context.Context, eventID string, errorCode, ownerID string, fencingToken int64) error {
	result, err := store.DB.NamedExecContext(ctx, sqlDeploymentMarkRetriesExhausted, map[string]interface{}{
		"event_id":        eventID,
		"last_error_code": nullString(errorCode),
		"owner_id":        strings.TrimSpace(ownerID),
		"fencing_token":   fencingToken,
	})
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrStaleFencingToken
	}
	return nil
}

func (store *PostgresDeploymentStore) ReleaseLease(ctx context.Context, eventID, ownerID string, fencingToken int64) error {
	result, err := store.DB.NamedExecContext(ctx, sqlDeploymentReleaseLease, map[string]interface{}{
		"event_id":      eventID,
		"owner_id":      strings.TrimSpace(ownerID),
		"fencing_token": fencingToken,
	})
	if err != nil {
		return err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrStaleFencingToken
	}
	return nil
}

func (store *PostgresDeploymentStore) ClaimRecoveryOwnership(ctx context.Context, eventID, ownerID string, now time.Time, lease time.Duration) (DeploymentIntent, bool, error) {
	if lease <= 0 {
		lease = DefaultWriterLease
	}
	expires := now.UTC().Add(lease)
	rows, err := store.DB.NamedQueryContext(ctx, sqlDeploymentClaimRecoveryOwnership, map[string]interface{}{
		"event_id":         eventID,
		"owner_id":         strings.TrimSpace(ownerID),
		"lease_expires_at": expires,
		"now":              now.UTC(),
	})
	if err != nil {
		return DeploymentIntent{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		intent, getErr := store.GetIntentByEventID(ctx, eventID)
		return intent, false, getErr
	}
	var intent DeploymentIntent
	if err := rows.StructScan(&intent); err != nil {
		return DeploymentIntent{}, false, err
	}
	return intent, true, nil
}

func (store *PostgresDeploymentStore) RenewWriterLease(ctx context.Context, eventID, ownerID string, fencingToken int64, now time.Time, lease time.Duration) (bool, error) {
	if lease <= 0 {
		lease = DefaultWriterLease
	}
	expires := now.UTC().Add(lease)
	result, err := store.DB.NamedExecContext(ctx, sqlDeploymentRenewWriterLease, map[string]interface{}{
		"event_id":         eventID,
		"owner_id":         strings.TrimSpace(ownerID),
		"fencing_token":    fencingToken,
		"lease_expires_at": expires,
	})
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (store *PostgresDeploymentStore) HasBlockingIntent(ctx context.Context, siteID, tenantID, operationID string) (bool, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentHasBlockingIntent, map[string]interface{}{
		"site_id": siteID, "tenant_id": tenantID, "operation_id": operationID,
	})
	if err != nil {
		return false, err
	}
	compiled = store.DB.Rebind(compiled)
	var exists bool
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&exists)
	return exists, err
}

func (store *PostgresDeploymentStore) HasOpenIntent(ctx context.Context, siteID, tenantID, operationID string) (bool, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentHasOpenIntent, map[string]interface{}{
		"site_id": siteID, "tenant_id": tenantID, "operation_id": operationID,
	})
	if err != nil {
		return false, err
	}
	compiled = store.DB.Rebind(compiled)
	var exists bool
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&exists)
	return exists, err
}

func (store *PostgresDeploymentStore) AppendOutbox(ctx context.Context, doc *Document, digest, dedupeKey string) error {
	if doc == nil || doc.Deployment == nil {
		return ErrInvalid
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	siteID := strings.TrimSpace(doc.Deployment.SiteID)
	tx, err := store.DB.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Lock order matches cutover mutations / triggers: advisory then row FOR SHARE.
	if _, err := tx.ExecContext(ctx, sqlCutoverAdvisoryLock, cutoverSitesLockKey); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, sqlCutoverAdvisoryLock, cutoverSiteLockKey(siteID)); err != nil {
		return err
	}
	lockCompiled, lockArgs, err := sqlx.Named(sqlCutoverLockGateForShare, map[string]interface{}{
		"site_id": siteID,
	})
	if err != nil {
		return err
	}
	lockCompiled = store.DB.Rebind(lockCompiled)
	var gateState string
	err = tx.QueryRowxContext(ctx, lockCompiled, lockArgs...).Scan(&gateState)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && gateState != CutoverActive) {
		return errors.New(ReasonWriterFenced)
	}
	if err != nil {
		return err
	}

	_, err = tx.NamedExecContext(ctx, sqlDeploymentAppendOutbox, map[string]interface{}{
		"event_id":                  doc.EventID,
		"tenant_id":                 doc.TenantID,
		"event_type":                Deployment,
		"run_id":                    doc.RunID,
		"event_time":                doc.EventTime,
		"producer":                  ProducerAPIPacs,
		"site_id":                   siteID,
		"operation_id":              doc.Deployment.OperationID,
		"operation_seq":             doc.Deployment.OperationSeq,
		"fact_kind":                 doc.Deployment.FactKind,
		"deployment_payload_digest": digest,
		"source":                    string(raw),
		"dedupe_key":                dedupeKey,
		"request_digest":            digest,
	})
	classified := classifyDeploymentUnique(err)
	if errors.Is(classified, ErrDuplicateDeploymentFact) {
		_ = tx.Rollback()
		return store.resolveOutboxDuplicate(ctx, doc, digest, dedupeKey)
	}
	if classified != nil {
		return classified
	}
	return tx.Commit()
}

func (store *PostgresDeploymentStore) resolveOutboxDuplicate(ctx context.Context, doc *Document, digest, dedupeKey string) error {
	if doc == nil || doc.Deployment == nil {
		return ErrInvalid
	}
	stored, err := store.lookupOutboxDigestByEvent(ctx, doc.EventID)
	if err == nil {
		if stored == digest {
			return ErrDuplicateDeploymentFact
		}
		return ErrConflictingReplay
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	factKind := strings.TrimSpace(doc.Deployment.FactKind)
	switch factKind {
	case FactCommitted:
		stored, err = store.lookupOutboxDigestCommitted(ctx, doc)
	case FactRejected, FactUncertain:
		stored, err = store.lookupOutboxDigestByDedupe(ctx, dedupeKey)
	default:
		return ErrOutboxEvidenceMissing
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOutboxEvidenceMissing
	}
	if err != nil {
		return err
	}
	if stored == digest {
		return ErrDuplicateDeploymentFact
	}
	return ErrConflictingReplay
}

func (store *PostgresDeploymentStore) lookupOutboxDigestByEvent(ctx context.Context, eventID string) (string, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentSelectOutboxDigestByEvent, map[string]interface{}{
		"event_id": eventID,
	})
	if err != nil {
		return "", err
	}
	compiled = store.DB.Rebind(compiled)
	var stored string
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&stored)
	return stored, err
}

func (store *PostgresDeploymentStore) lookupOutboxDigestCommitted(ctx context.Context, doc *Document) (string, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentSelectOutboxDigestCommitted, map[string]interface{}{
		"site_id":       doc.Deployment.SiteID,
		"tenant_id":     doc.TenantID,
		"operation_id":  doc.Deployment.OperationID,
		"operation_seq": doc.Deployment.OperationSeq,
	})
	if err != nil {
		return "", err
	}
	compiled = store.DB.Rebind(compiled)
	var stored string
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&stored)
	return stored, err
}

func (store *PostgresDeploymentStore) lookupOutboxDigestByDedupe(ctx context.Context, dedupeKey string) (string, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentSelectOutboxDigestByDedupe, map[string]interface{}{
		"dedupe_key": strings.TrimSpace(dedupeKey),
	})
	if err != nil {
		return "", err
	}
	compiled = store.DB.Rebind(compiled)
	var stored string
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&stored)
	return stored, err
}

func (store *PostgresDeploymentStore) OutboxExists(ctx context.Context, eventID string) (bool, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentOutboxExists, map[string]interface{}{"event_id": eventID})
	if err != nil {
		return false, err
	}
	compiled = store.DB.Rebind(compiled)
	var exists bool
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&exists)
	return exists, err
}

func (store *PostgresDeploymentStore) GetOutboxDigest(ctx context.Context, eventID string) (string, bool, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentGetOutboxDigest, map[string]interface{}{"event_id": eventID})
	if err != nil {
		return "", false, err
	}
	compiled = store.DB.Rebind(compiled)
	var digest string
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&digest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return digest, true, nil
}

func (store *PostgresDeploymentStore) IncrementQuarantine(ctx context.Context, siteID, reasonCode string) error {
	_, err := store.DB.NamedExecContext(ctx, sqlDeploymentIncrementQuarantine, map[string]interface{}{
		"site_id": siteID, "reason_code": reasonCode,
	})
	return err
}

func (store *PostgresDeploymentStore) QuarantineTotal(ctx context.Context, siteID, reasonCode string) (int64, error) {
	compiled, args, err := sqlx.Named(sqlDeploymentQuarantineTotal, map[string]interface{}{
		"site_id": siteID, "reason_code": reasonCode,
	})
	if err != nil {
		return 0, err
	}
	compiled = store.DB.Rebind(compiled)
	var total int64
	err = store.DB.QueryRowxContext(ctx, compiled, args...).Scan(&total)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return total, err
}

func classifyDeploymentUnique(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "MEDLOG_WRITER_FENCED") || strings.Contains(msg, "A5_WRITER_FENCED") {
		return errors.New(ReasonWriterFenced)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "23505" {
			return ErrDuplicateDeploymentFact
		}
		if pgErr.Code == "23514" && (strings.Contains(pgErr.Message, "MEDLOG_WRITER_FENCED") ||
			strings.Contains(pgErr.Message, "A5_WRITER_FENCED")) {
			return errors.New(ReasonWriterFenced)
		}
	}
	if strings.Contains(msg, "duplicate key") || strings.Contains(msg, "23505") {
		return ErrDuplicateDeploymentFact
	}
	return err
}

func nullString(value string) interface{} {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return value
}

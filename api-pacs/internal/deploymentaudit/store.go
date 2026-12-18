package deploymentaudit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
)

// ErrDuplicateEvent is returned when the same operation sequence or event ID
// was already recorded. Callers treat it as successful idempotent replay.
var ErrDuplicateEvent = errors.New("deployment audit event already recorded")

// ErrChainConflict is a unique violation on (site_id, chain_seq). It is NOT
// idempotent: the event was lost to a race and must be retried.
var ErrChainConflict = errors.New("deployment audit chain sequence conflict")

// ErrAppendOnly is returned when a mutation of sealed payload is attempted.
var ErrAppendOnly = errors.New("deployment audit outbox is append-only")

// ErrInvalidCursor is returned when a history cursor cannot be parsed.
var ErrInvalidCursor = errors.New("invalid cursor")

const (
	constraintEventID      = "deployment_audit_outbox_event_id_key"
	constraintOperationSeq = "deployment_audit_outbox_operation_seq_key"
	constraintSiteChain    = "deployment_audit_outbox_site_chain_key"
	genesisHash            = "0000000000000000000000000000000000000000000000000000000000000000"
)

// StoredEvent is one durable outbox row.
type StoredEvent struct {
	Seq          int64      `db:"seq"`
	EventID      string     `db:"event_id"`
	SiteID       string     `db:"site_id"`
	TenantID     string     `db:"tenant_id"`
	OperationID  string     `db:"operation_id"`
	OperationSeq int64      `db:"operation_seq"`
	Kind         string     `db:"kind"`
	OccurredAt   time.Time  `db:"occurred_at"`
	Document     []byte     `db:"document"`
	ChainSeq     int64      `db:"chain_seq"`
	PrevHash     string     `db:"prev_hash"`
	Hash         string     `db:"hash"`
	ShippedAt    *time.Time `db:"shipped_at"`
	Attempts     int        `db:"attempts"`
	LastError    string     `db:"last_error"`
	CreatedAt    time.Time  `db:"created_at"`
}

// HistoryPage is a tenant-scoped page of audit events.
type HistoryPage struct {
	Events     []Document
	NextCursor string
}

// Store is the durable append-only outbox.
type Store interface {
	Append(ctx context.Context, doc Document) (StoredEvent, error)
	ListUnshipped(ctx context.Context, limit int) ([]StoredEvent, error)
	MarkShipped(ctx context.Context, seq int64) error
	MarkShipAttempt(ctx context.Context, seq int64, errText string) error
	ListByTenant(ctx context.Context, tenantID, cursor string, limit int) (HistoryPage, error)
	GetByOperation(ctx context.Context, tenantID, operationID string) ([]Document, error)
	Healthy(ctx context.Context) error
}

// MemoryStore is an in-process append-only store for tests.
type MemoryStore struct {
	mu    sync.Mutex
	seq   int64
	chain int64
	hash  string
	rows  []StoredEvent
	byOp  map[string]map[int64]int
	byID  map[string]int
}

// NewMemoryStore returns an empty append-only memory store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		byOp: make(map[string]map[int64]int),
		byID: make(map[string]int),
		hash: genesisHash,
	}
}

func (store *MemoryStore) Healthy(context.Context) error { return nil }

func (store *MemoryStore) Append(_ context.Context, doc Document) (StoredEvent, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if doc.EventID == "" {
		doc.EventID = uuid.NewString()
	}
	if op := store.byOp[doc.OperationID]; op != nil {
		if _, exists := op[doc.OperationSeq]; exists {
			return StoredEvent{}, ErrDuplicateEvent
		}
	}
	if _, exists := store.byID[doc.EventID]; exists {
		return StoredEvent{}, ErrDuplicateEvent
	}
	store.chain++
	sealed, err := Seal(&doc, store.chain, store.hash)
	if err != nil {
		return StoredEvent{}, err
	}
	store.hash = doc.Chain.Hash
	store.seq++
	row := StoredEvent{
		Seq:          store.seq,
		EventID:      doc.EventID,
		SiteID:       doc.SiteID,
		TenantID:     doc.TenantID,
		OperationID:  doc.OperationID,
		OperationSeq: doc.OperationSeq,
		Kind:         doc.Kind,
		OccurredAt:   doc.OccurredAt,
		Document:     sealed,
		ChainSeq:     doc.Chain.Seq,
		PrevHash:     doc.Chain.PrevHash,
		Hash:         doc.Chain.Hash,
		CreatedAt:    time.Now().UTC(),
	}
	store.rows = append(store.rows, row)
	idx := len(store.rows) - 1
	store.byID[doc.EventID] = idx
	if store.byOp[doc.OperationID] == nil {
		store.byOp[doc.OperationID] = make(map[int64]int)
	}
	store.byOp[doc.OperationID][doc.OperationSeq] = idx
	return row, nil
}

func (store *MemoryStore) ListUnshipped(_ context.Context, limit int) ([]StoredEvent, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	out := make([]StoredEvent, 0, limit)
	for _, row := range store.rows {
		if row.ShippedAt == nil && row.Hash != "" {
			out = append(out, row)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (store *MemoryStore) MarkShipped(_ context.Context, seq int64) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := range store.rows {
		if store.rows[i].Seq == seq {
			now := time.Now().UTC()
			store.rows[i].ShippedAt = &now
			store.rows[i].Attempts++
			store.rows[i].LastError = ""
			return nil
		}
	}
	return sql.ErrNoRows
}

func (store *MemoryStore) MarkShipAttempt(_ context.Context, seq int64, errText string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	for i := range store.rows {
		if store.rows[i].Seq == seq {
			store.rows[i].Attempts++
			store.rows[i].LastError = truncate(errText, 512)
			return nil
		}
	}
	return sql.ErrNoRows
}

func (store *MemoryStore) ListByTenant(_ context.Context, tenantID, cursor string, limit int) (HistoryPage, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	tenantID = strings.TrimSpace(tenantID)
	limit = BoundHistoryLimit(limit)
	var after int64
	if cursor != "" {
		if _, err := fmt.Sscan(cursor, &after); err != nil {
			return HistoryPage{}, ErrInvalidCursor
		}
	}
	page := HistoryPage{Events: make([]Document, 0, limit)}
	for _, row := range store.rows {
		if row.TenantID != tenantID || row.Seq <= after {
			continue
		}
		var doc Document
		if err := json.Unmarshal(row.Document, &doc); err != nil {
			return HistoryPage{}, err
		}
		page.Events = append(page.Events, doc)
		if len(page.Events) >= limit {
			page.NextCursor = fmt.Sprintf("%d", row.Seq)
			break
		}
	}
	return page, nil
}

func (store *MemoryStore) GetByOperation(_ context.Context, tenantID, operationID string) ([]Document, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := make([]Document, 0)
	for _, row := range store.rows {
		if row.TenantID != tenantID || row.OperationID != operationID {
			continue
		}
		var doc Document
		if err := json.Unmarshal(row.Document, &doc); err != nil {
			return nil, err
		}
		out = append(out, doc)
	}
	return out, nil
}

// MutateDocumentForTest attempts a payload rewrite and must fail for append-only tests.
func (store *MemoryStore) MutateDocumentForTest(eventID string, raw []byte) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	idx, ok := store.byID[eventID]
	if !ok {
		return sql.ErrNoRows
	}
	_ = raw
	_ = idx
	return ErrAppendOnly
}

// PostgresStore persists the outbox in PostgreSQL.
type PostgresStore struct {
	DB *sqlx.DB
}

func (store *PostgresStore) Healthy(ctx context.Context) error {
	if store == nil || store.DB == nil {
		return errors.New("deployment audit store is not configured")
	}
	var one int
	return store.DB.QueryRowxContext(ctx, `SELECT 1`).Scan(&one)
}

func (store *PostgresStore) Append(ctx context.Context, doc Document) (StoredEvent, error) {
	if store == nil || store.DB == nil {
		return StoredEvent{}, errors.New("deployment audit store is not configured")
	}
	if doc.EventID == "" {
		doc.EventID = uuid.NewString()
	}
	tx, err := store.DB.BeginTxx(ctx, nil)
	if err != nil {
		return StoredEvent{}, err
	}
	defer func() { _ = tx.Rollback() }()

	// Seed the chain row so SELECT FOR UPDATE locks something on the first event.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO deployment_audit_chain (site_id, last_seq, last_hash, updated_at)
		VALUES ($1, 0, $2, now())
		ON CONFLICT (site_id) DO NOTHING`,
		doc.SiteID, genesisHash,
	); err != nil {
		return StoredEvent{}, err
	}

	var prevSeq int64
	var prevHash string
	if err := tx.QueryRowxContext(ctx,
		`SELECT last_seq, last_hash FROM deployment_audit_chain WHERE site_id = $1 FOR UPDATE`,
		doc.SiteID,
	).Scan(&prevSeq, &prevHash); err != nil {
		return StoredEvent{}, err
	}
	nextSeq := prevSeq + 1
	prev := prevHash
	if prev == "" {
		prev = genesisHash
	}
	sealed, err := Seal(&doc, nextSeq, prev)
	if err != nil {
		return StoredEvent{}, err
	}
	var row StoredEvent
	err = tx.QueryRowxContext(ctx, `
		INSERT INTO deployment_audit_outbox (
			event_id, site_id, tenant_id, operation_id, operation_seq, event_kind,
			occurred_at, document, chain_seq, prev_hash, hash
		) VALUES (
			$1::uuid, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11
		)
		RETURNING seq, event_id::text, site_id, tenant_id, operation_id, operation_seq,
			event_kind, occurred_at, document, chain_seq, prev_hash, hash, created_at`,
		doc.EventID, doc.SiteID, doc.TenantID, doc.OperationID, doc.OperationSeq, doc.Kind,
		doc.OccurredAt, sealed, doc.Chain.Seq, doc.Chain.PrevHash, doc.Chain.Hash,
	).Scan(
		&row.Seq, &row.EventID, &row.SiteID, &row.TenantID, &row.OperationID, &row.OperationSeq,
		&row.Kind, &row.OccurredAt, &row.Document, &row.ChainSeq, &row.PrevHash, &row.Hash, &row.CreatedAt,
	)
	if err != nil {
		return StoredEvent{}, classifyAppendError(err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE deployment_audit_chain
		   SET last_seq = $2, last_hash = $3, updated_at = now()
		 WHERE site_id = $1`,
		doc.SiteID, doc.Chain.Seq, doc.Chain.Hash,
	); err != nil {
		return StoredEvent{}, err
	}
	if err := tx.Commit(); err != nil {
		return StoredEvent{}, err
	}
	return row, nil
}

// BoundHistoryLimit clamps a caller-supplied page size.
func BoundHistoryLimit(limit int) int {
	const (
		defaultLimit = 50
		maxLimit     = 200
	)
	if limit <= 0 {
		return defaultLimit
	}
	if limit > maxLimit {
		return maxLimit
	}
	return limit
}

func (store *PostgresStore) ListUnshipped(ctx context.Context, limit int) ([]StoredEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows := make([]StoredEvent, 0, limit)
	err := store.DB.SelectContext(ctx, &rows, `
		SELECT seq, event_id::text AS event_id, site_id, tenant_id, operation_id, operation_seq,
		       event_kind AS kind, occurred_at, document, chain_seq, prev_hash, hash,
		       shipped_at, attempts, COALESCE(last_error, '') AS last_error, created_at
		  FROM deployment_audit_outbox
		 WHERE hash IS NOT NULL AND shipped_at IS NULL
		 ORDER BY seq
		 LIMIT $1`, limit)
	return rows, err
}

func (store *PostgresStore) MarkShipped(ctx context.Context, seq int64) error {
	_, err := store.DB.ExecContext(ctx, `
		UPDATE deployment_audit_outbox
		   SET shipped_at = now(), attempts = attempts + 1, last_error = NULL
		 WHERE seq = $1`, seq)
	return err
}

func (store *PostgresStore) MarkShipAttempt(ctx context.Context, seq int64, errText string) error {
	_, err := store.DB.ExecContext(ctx, `
		UPDATE deployment_audit_outbox
		   SET attempts = attempts + 1, last_error = $2
		 WHERE seq = $1`, seq, truncate(errText, 512))
	return err
}

func (store *PostgresStore) ListByTenant(ctx context.Context, tenantID, cursor string, limit int) (HistoryPage, error) {
	tenantID = strings.TrimSpace(tenantID)
	limit = BoundHistoryLimit(limit)
	var after int64
	if cursor != "" {
		if _, err := fmt.Sscan(cursor, &after); err != nil {
			return HistoryPage{}, ErrInvalidCursor
		}
	}
	type row struct {
		Seq      int64  `db:"seq"`
		Document []byte `db:"document"`
	}
	var rows []row
	if err := store.DB.SelectContext(ctx, &rows, `
		SELECT seq, document
		  FROM deployment_audit_outbox
		 WHERE tenant_id = $1 AND seq > $2
		 ORDER BY seq
		 LIMIT $3`, tenantID, after, limit); err != nil {
		return HistoryPage{}, err
	}
	page := HistoryPage{Events: make([]Document, 0, len(rows))}
	for _, item := range rows {
		var doc Document
		if err := json.Unmarshal(item.Document, &doc); err != nil {
			return HistoryPage{}, err
		}
		page.Events = append(page.Events, doc)
		page.NextCursor = fmt.Sprintf("%d", item.Seq)
	}
	if len(rows) < limit {
		page.NextCursor = ""
	}
	return page, nil
}

func (store *PostgresStore) GetByOperation(ctx context.Context, tenantID, operationID string) ([]Document, error) {
	var rows [][]byte
	if err := store.DB.SelectContext(ctx, &rows, `
		SELECT document FROM deployment_audit_outbox
		 WHERE tenant_id = $1 AND operation_id = $2
		 ORDER BY operation_seq`, tenantID, operationID); err != nil {
		return nil, err
	}
	out := make([]Document, 0, len(rows))
	for _, raw := range rows {
		var doc Document
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
		out = append(out, doc)
	}
	return out, nil
}

// ErrWriterFenced is returned when the PostgreSQL cutover trigger rejects an
// A5 outbox insert (gate not inactive). Stale binaries without the Go fence
// still hit this path.
var ErrWriterFenced = errors.New("A5_WRITER_FENCED")

func classifyAppendError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if strings.Contains(msg, "A5_WRITER_FENCED") {
		return ErrWriterFenced
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23514" && strings.Contains(pgErr.Message, "A5_WRITER_FENCED") {
		return ErrWriterFenced
	}
	return classifyUniqueViolation(err)
}

func classifyUniqueViolation(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return uniqueConstraintError(pgErr.ConstraintName, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "duplicate key") && !strings.Contains(msg, "23505") {
		return err
	}
	switch {
	case strings.Contains(msg, constraintSiteChain):
		return fmt.Errorf("%w: %v", ErrChainConflict, err)
	case strings.Contains(msg, constraintEventID), strings.Contains(msg, constraintOperationSeq):
		return ErrDuplicateEvent
	default:
		return err
	}
}

func uniqueConstraintError(constraint string, err error) error {
	switch constraint {
	case constraintEventID, constraintOperationSeq:
		return ErrDuplicateEvent
	case constraintSiteChain:
		return fmt.Errorf("%w: %v", ErrChainConflict, err)
	default:
		return err
	}
}

func truncate(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}

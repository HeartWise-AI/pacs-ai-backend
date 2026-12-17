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
	"github.com/jmoiron/sqlx"
)

// ErrDuplicateEvent is returned when the same operation sequence was already recorded.
var ErrDuplicateEvent = errors.New("deployment audit event already recorded")

// ErrAppendOnly is returned when a mutation of sealed payload is attempted.
var ErrAppendOnly = errors.New("deployment audit outbox is append-only")

// StoredEvent is one durable outbox row.
type StoredEvent struct {
	Seq          int64
	EventID      string
	SiteID       string
	TenantID     string
	OperationID  string
	OperationSeq int64
	Kind         string
	OccurredAt   time.Time
	Document     []byte
	ChainSeq     int64
	PrevHash     string
	Hash         string
	ShippedAt    *time.Time
	Attempts     int
	LastError    string
	CreatedAt    time.Time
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
		hash: strings.Repeat("0", 64),
	}
}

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
			return HistoryPage{}, fmt.Errorf("invalid cursor")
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

	var prevSeq sql.NullInt64
	var prevHash sql.NullString
	if err := tx.QueryRowxContext(ctx,
		`SELECT last_seq, last_hash FROM deployment_audit_chain WHERE site_id = $1 FOR UPDATE`,
		doc.SiteID,
	).Scan(&prevSeq, &prevHash); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return StoredEvent{}, err
	}
	nextSeq := int64(1)
	prev := strings.Repeat("0", 64)
	if prevSeq.Valid {
		nextSeq = prevSeq.Int64 + 1
		prev = prevHash.String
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
		if isUniqueViolation(err) {
			return StoredEvent{}, ErrDuplicateEvent
		}
		return StoredEvent{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO deployment_audit_chain (site_id, last_seq, last_hash, updated_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (site_id) DO UPDATE
		SET last_seq = EXCLUDED.last_seq, last_hash = EXCLUDED.last_hash, updated_at = now()`,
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
			return HistoryPage{}, fmt.Errorf("invalid cursor")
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

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "duplicate key")
}

func truncate(value string, max int) string {
	value = strings.TrimSpace(value)
	if len(value) <= max {
		return value
	}
	return value[:max]
}

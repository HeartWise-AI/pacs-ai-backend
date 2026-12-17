package deploymentaudit

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
)

func newPostgresStoreMock(t *testing.T) (*PostgresStore, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &PostgresStore{DB: sqlx.NewDb(db, "sqlmock")}, mock
}

func expectAppendSeedAndLock(mock sqlmock.Sqlmock, siteID string, prevSeq int64, prevHash string) {
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO deployment_audit_chain (site_id, last_seq, last_hash, updated_at) VALUES ($1, 0, $2, now()) ON CONFLICT (site_id) DO NOTHING`)).
		WithArgs(siteID, genesisHash).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT last_seq, last_hash FROM deployment_audit_chain WHERE site_id = $1 FOR UPDATE`)).
		WithArgs(siteID).
		WillReturnRows(sqlmock.NewRows([]string{"last_seq", "last_hash"}).AddRow(prevSeq, prevHash))
}

func TestPostgresStoreAppendChainsWithForUpdate(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	expectAppendSeedAndLock(mock, "site-a", 0, genesisHash)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO deployment_audit_outbox`)).
		WithArgs(
			doc.EventID, "site-a", "tenant-a", "operation-1", int64(1), KindTransition,
			sqlmock.AnyArg(), sqlmock.AnyArg(), int64(1), genesisHash, sqlmock.AnyArg(),
		).
		WillReturnRows(sqlmock.NewRows([]string{
			"seq", "event_id", "site_id", "tenant_id", "operation_id", "operation_seq",
			"event_kind", "occurred_at", "document", "chain_seq", "prev_hash", "hash", "created_at",
		}).AddRow(
			1, doc.EventID, "site-a", "tenant-a", "operation-1", 1,
			KindTransition, time.Unix(1700000000, 0).UTC(), []byte(`{"schemaVersion":"pacs-ai-deployment-audit/1"}`),
			1, genesisHash, strings.Repeat("c", 64), time.Unix(1700000000, 0).UTC(),
		))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE deployment_audit_chain SET last_seq = $2, last_hash = $3, updated_at = now() WHERE site_id = $1`)).
		WithArgs("site-a", int64(1), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	row, err := store.Append(context.Background(), doc)
	if err != nil {
		t.Fatal(err)
	}
	if row.Seq != 1 || row.ChainSeq != 1 || row.PrevHash != genesisHash {
		t.Fatalf("row=%+v", row)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreAppendExtendsExistingChain(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	prevHash := strings.Repeat("a", 64)
	expectAppendSeedAndLock(mock, "site-a", 4, prevHash)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO deployment_audit_outbox`)).
		WithArgs(
			doc.EventID, "site-a", "tenant-a", "operation-1", int64(1), KindTransition,
			sqlmock.AnyArg(), sqlmock.AnyArg(), int64(5), prevHash, sqlmock.AnyArg(),
		).
		WillReturnRows(sqlmock.NewRows([]string{
			"seq", "event_id", "site_id", "tenant_id", "operation_id", "operation_seq",
			"event_kind", "occurred_at", "document", "chain_seq", "prev_hash", "hash", "created_at",
		}).AddRow(
			10, doc.EventID, "site-a", "tenant-a", "operation-1", 1,
			KindTransition, time.Unix(1700000000, 0).UTC(), []byte(`{}`),
			5, prevHash, strings.Repeat("b", 64), time.Unix(1700000000, 0).UTC(),
		))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE deployment_audit_chain SET last_seq = $2, last_hash = $3, updated_at = now() WHERE site_id = $1`)).
		WithArgs("site-a", int64(5), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	row, err := store.Append(context.Background(), doc)
	if err != nil {
		t.Fatal(err)
	}
	if row.ChainSeq != 5 || row.PrevHash != prevHash {
		t.Fatalf("row=%+v", row)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreAppendMapsUniqueViolationToDuplicate(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	expectAppendSeedAndLock(mock, "site-a", 0, genesisHash)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO deployment_audit_outbox`)).
		WillReturnError(&pgconn.PgError{Code: "23505", ConstraintName: constraintOperationSeq})
	mock.ExpectRollback()

	if _, err := store.Append(context.Background(), doc); !errors.Is(err, ErrDuplicateEvent) {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreAppendSiteChainCollisionIsNotDuplicate(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	expectAppendSeedAndLock(mock, "site-a", 0, genesisHash)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO deployment_audit_outbox`)).
		WillReturnError(&pgconn.PgError{Code: "23505", ConstraintName: constraintSiteChain})
	mock.ExpectRollback()

	_, err = store.Append(context.Background(), doc)
	if err == nil || !errors.Is(err, ErrChainConflict) {
		t.Fatalf("err=%v", err)
	}
	if errors.Is(err, ErrDuplicateEvent) {
		t.Fatal("site_chain_key must not be treated as idempotent duplicate")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreListUnshippedScansRealColumnNames(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	occurred := time.Unix(1700000000, 0).UTC()
	created := time.Unix(1700000001, 0).UTC()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT seq, event_id::text AS event_id, site_id, tenant_id, operation_id, operation_seq, event_kind AS kind, occurred_at, document, chain_seq, prev_hash, hash, shipped_at, attempts, COALESCE(last_error, '') AS last_error, created_at FROM deployment_audit_outbox WHERE hash IS NOT NULL AND shipped_at IS NULL ORDER BY seq LIMIT $1`)).
		WithArgs(100).
		WillReturnRows(sqlmock.NewRows([]string{
			"seq", "event_id", "site_id", "tenant_id", "operation_id", "operation_seq",
			"kind", "occurred_at", "document", "chain_seq", "prev_hash", "hash",
			"shipped_at", "attempts", "last_error", "created_at",
		}).AddRow(
			3, "11111111-1111-4111-8111-111111111111", "site-a", "tenant-a", "operation-1", int64(1),
			KindTransition, occurred, []byte(`{"eventId":"11111111-1111-4111-8111-111111111111"}`),
			int64(1), genesisHash, strings.Repeat("d", 64),
			nil, 0, "", created,
		))

	rows, err := store.ListUnshipped(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows=%d", len(rows))
	}
	row := rows[0]
	if row.Seq != 3 || row.EventID == "" || row.Kind != KindTransition || row.Hash == "" || row.Attempts != 0 {
		t.Fatalf("row=%+v", row)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerStepShipsViaPostgresListUnshipped(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	occurred := time.Unix(1700000000, 0).UTC()
	body := []byte(`{"eventId":"11111111-1111-4111-8111-111111111111"}`)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT seq, event_id::text AS event_id, site_id, tenant_id, operation_id, operation_seq, event_kind AS kind, occurred_at, document, chain_seq, prev_hash, hash, shipped_at, attempts, COALESCE(last_error, '') AS last_error, created_at FROM deployment_audit_outbox WHERE hash IS NOT NULL AND shipped_at IS NULL ORDER BY seq LIMIT $1`)).
		WithArgs(100).
		WillReturnRows(sqlmock.NewRows([]string{
			"seq", "event_id", "site_id", "tenant_id", "operation_id", "operation_seq",
			"kind", "occurred_at", "document", "chain_seq", "prev_hash", "hash",
			"shipped_at", "attempts", "last_error", "created_at",
		}).AddRow(
			9, "11111111-1111-4111-8111-111111111111", "site-a", "tenant-a", "operation-1", int64(1),
			KindTransition, occurred, body, int64(1), genesisHash, strings.Repeat("e", 64),
			nil, 0, "", occurred,
		))
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE deployment_audit_outbox SET shipped_at = now(), attempts = attempts + 1, last_error = NULL WHERE seq = $1`)).
		WithArgs(int64(9)).
		WillReturnResult(sqlmock.NewResult(0, 1))

	sink := &sinkIndexer{}
	worker := &Worker{Store: store, Indexer: sink}
	shipped, err := worker.Step(context.Background())
	if err != nil || shipped != 1 {
		t.Fatalf("shipped=%d err=%v", shipped, err)
	}
	if len(sink.created) != 1 {
		t.Fatalf("created=%d", len(sink.created))
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreListByTenantUsesCursorAndBound(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(&doc, 1, genesisHash)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT seq, document FROM deployment_audit_outbox WHERE tenant_id = $1 AND seq > $2 ORDER BY seq LIMIT $3`)).
		WithArgs("tenant-a", int64(7), 200).
		WillReturnRows(sqlmock.NewRows([]string{"seq", "document"}).AddRow(8, sealed))

	page, err := store.ListByTenant(context.Background(), "tenant-a", "7", 9999)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 1 || page.NextCursor != "" {
		t.Fatalf("page=%+v", page)
	}
	if page.Events[0].EventID != doc.EventID {
		t.Fatalf("event=%+v", page.Events[0])
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreListByTenantRejectsBadCursor(t *testing.T) {
	store, _ := newPostgresStoreMock(t)
	if _, err := store.ListByTenant(context.Background(), "tenant-a", "not-a-number", 10); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("err=%v", err)
	}
}

func TestPostgresStoreMarkShippedOnlyUpdatesShippingMetadata(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	mock.ExpectExec(regexp.QuoteMeta(`UPDATE deployment_audit_outbox SET shipped_at = now(), attempts = attempts + 1, last_error = NULL WHERE seq = $1`)).
		WithArgs(int64(3)).
		WillReturnResult(sqlmock.NewResult(0, 1))
	if err := store.MarkShipped(context.Background(), 3); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresStoreHealthySelectsOne(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT 1`)).
		WillReturnRows(sqlmock.NewRows([]string{"?column?"}).AddRow(1))
	if err := store.Healthy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestMigrationDefinesAppendOnlyTriggers(t *testing.T) {
	const path = "../../infrastructures/database/postgresql/migrations/000024_deployment_audit_outbox.up.sql"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, needle := range []string{
		"deployment_audit_outbox_append_only",
		"deployment_audit_outbox_no_delete",
		"deployment_audit_outbox is append-only",
		"NEW.document IS DISTINCT FROM OLD.document",
		"FOR EACH ROW",
		constraintSiteChain,
		constraintEventID,
		constraintOperationSeq,
	} {
		if !strings.Contains(text, needle) {
			t.Fatalf("migration missing %q", needle)
		}
	}
}

func TestBoundHistoryLimit(t *testing.T) {
	if BoundHistoryLimit(0) != 50 || BoundHistoryLimit(-1) != 50 {
		t.Fatal("default")
	}
	if BoundHistoryLimit(10) != 10 {
		t.Fatal("passthrough")
	}
	if BoundHistoryLimit(1000) != 200 {
		t.Fatal("max")
	}
}

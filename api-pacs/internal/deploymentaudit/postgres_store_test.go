package deploymentaudit

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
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

func TestPostgresStoreAppendChainsWithForUpdate(t *testing.T) {
	store, mock := newPostgresStoreMock(t)
	doc, err := BuildDocument(testDraft())
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT last_seq, last_hash FROM deployment_audit_chain WHERE site_id = $1 FOR UPDATE`)).
		WithArgs("site-a").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO deployment_audit_outbox`)).
		WithArgs(
			doc.EventID, "site-a", "tenant-a", "operation-1", int64(1), KindTransition,
			sqlmock.AnyArg(), sqlmock.AnyArg(), int64(1), strings.Repeat("0", 64), sqlmock.AnyArg(),
		).
		WillReturnRows(sqlmock.NewRows([]string{
			"seq", "event_id", "site_id", "tenant_id", "operation_id", "operation_seq",
			"event_kind", "occurred_at", "document", "chain_seq", "prev_hash", "hash", "created_at",
		}).AddRow(
			1, doc.EventID, "site-a", "tenant-a", "operation-1", 1,
			KindTransition, time.Unix(1700000000, 0).UTC(), []byte(`{"schemaVersion":"pacs-ai-deployment-audit/1"}`),
			1, strings.Repeat("0", 64), strings.Repeat("c", 64), time.Unix(1700000000, 0).UTC(),
		))
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO deployment_audit_chain`)).
		WithArgs("site-a", int64(1), sqlmock.AnyArg()).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	row, err := store.Append(context.Background(), doc)
	if err != nil {
		t.Fatal(err)
	}
	if row.Seq != 1 || row.ChainSeq != 1 || row.PrevHash != strings.Repeat("0", 64) {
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
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT last_seq, last_hash FROM deployment_audit_chain WHERE site_id = $1 FOR UPDATE`)).
		WithArgs("site-a").
		WillReturnRows(sqlmock.NewRows([]string{"last_seq", "last_hash"}).AddRow(int64(4), prevHash))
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
	mock.ExpectExec(regexp.QuoteMeta(`INSERT INTO deployment_audit_chain`)).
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
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT last_seq, last_hash FROM deployment_audit_chain WHERE site_id = $1 FOR UPDATE`)).
		WithArgs("site-a").
		WillReturnError(sql.ErrNoRows)
	mock.ExpectQuery(regexp.QuoteMeta(`INSERT INTO deployment_audit_outbox`)).
		WillReturnError(errors.New(`ERROR: duplicate key value violates unique constraint "deployment_audit_outbox_operation_seq_key" (SQLSTATE 23505)`))
	mock.ExpectRollback()

	if _, err := store.Append(context.Background(), doc); !errors.Is(err, ErrDuplicateEvent) {
		t.Fatalf("err=%v", err)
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
	sealed, err := Seal(&doc, 1, strings.Repeat("0", 64))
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

package medlog

import (
	"context"
	"database/sql/driver"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
)

func toDriverArgs(args []interface{}) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, arg := range args {
		out[i] = arg
	}
	return out
}

func newDeploymentStoreMock(t *testing.T) (*PostgresDeploymentStore, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &PostgresDeploymentStore{DB: sqlx.NewDb(db, "sqlmock")}, mock
}

func sampleDeploymentDoc() *Document {
	return &Document{
		SchemaVersion: SchemaVersion3,
		EventID:       "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		EventType:     Deployment,
		TenantID:      "tenant-a",
		RunID:         "run-1",
		EventTime:     time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		Deployment: &DeploymentPayload{
			SiteID:       "site-a",
			OperationID:  "operation-1",
			OperationSeq: 1,
			FactKind:     FactCommitted,
			Action:       ActionTransition,
		},
	}
}

func TestAppendOutboxLocksGateForShareAndInserts(t *testing.T) {
	store, mock := newDeploymentStoreMock(t)
	doc := sampleDeploymentDoc()

	mock.ExpectBegin()
	lockCompiled, named, err := sqlx.Named(sqlCutoverLockGateForShare, map[string]interface{}{
		"site_id": "site-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	lockCompiled = store.DB.Rebind(lockCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(lockCompiled)).
		WithArgs(toDriverArgs(named)...).
		WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(CutoverActive))

	mock.ExpectExec(`INSERT INTO medlog_outbox`).
		WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectCommit()

	if err := store.AppendOutbox(context.Background(), doc, "digest", "dedupe"); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAppendOutboxRefusesWhenGateNotActive(t *testing.T) {
	store, mock := newDeploymentStoreMock(t)
	doc := sampleDeploymentDoc()

	mock.ExpectBegin()
	lockCompiled, named, err := sqlx.Named(sqlCutoverLockGateForShare, map[string]interface{}{
		"site_id": "site-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	lockCompiled = store.DB.Rebind(lockCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(lockCompiled)).
		WithArgs(toDriverArgs(named)...).
		WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(CutoverQuiescing))
	mock.ExpectRollback()

	err = store.AppendOutbox(context.Background(), doc, "digest", "dedupe")
	if err == nil || err.Error() != ReasonWriterFenced {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAppendOutboxTriggerFenceClassified(t *testing.T) {
	store, mock := newDeploymentStoreMock(t)
	doc := sampleDeploymentDoc()

	mock.ExpectBegin()
	lockCompiled, named, err := sqlx.Named(sqlCutoverLockGateForShare, map[string]interface{}{
		"site_id": "site-a",
	})
	if err != nil {
		t.Fatal(err)
	}
	lockCompiled = store.DB.Rebind(lockCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(lockCompiled)).
		WithArgs(toDriverArgs(named)...).
		WillReturnRows(sqlmock.NewRows([]string{"state"}).AddRow(CutoverActive))
	mock.ExpectExec(`INSERT INTO medlog_outbox`).
		WillReturnError(&pgconn.PgError{Code: "23514", Message: "MEDLOG_WRITER_FENCED"})
	mock.ExpectRollback()

	err = store.AppendOutbox(context.Background(), doc, "digest", "dedupe")
	if err == nil || err.Error() != ReasonWriterFenced {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

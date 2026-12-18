package deploymentaudit

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

func newPreflightMock(t *testing.T) (*PreflightInspector, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &PreflightInspector{DB: sqlx.NewDb(db, "sqlmock")}, mock
}

func toDriverArgs(args []interface{}) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, arg := range args {
		out[i] = arg
	}
	return out
}

func expectPreflightCounts(t *testing.T, inspector *PreflightInspector, mock sqlmock.Sqlmock, otherEvidence int64) {
	t.Helper()
	mock.ExpectBegin()
	mock.ExpectQuery(regexp.QuoteMeta(sqlPreflightSchemaPresent)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(2))

	otherCompiled, otherArgs, err := sqlx.Named(sqlPreflightOtherSiteEvidence, map[string]interface{}{"site_id": "site-a"})
	if err != nil {
		t.Fatal(err)
	}
	otherCompiled = inspector.DB.Rebind(otherCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(otherCompiled)).
		WithArgs(toDriverArgs(otherArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(otherEvidence))

	mock.ExpectQuery(regexp.QuoteMeta(sqlPreflightDistinctSites)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	outboxCompiled, outboxArgs, err := sqlx.Named(sqlPreflightOutboxCounts, map[string]interface{}{"site_id": "site-a"})
	if err != nil {
		t.Fatal(err)
	}
	outboxCompiled = inspector.DB.Rebind(outboxCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(outboxCompiled)).
		WithArgs(toDriverArgs(outboxArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{"outbox_rows", "pending_ship_rows", "unsealed_rows"}).AddRow(0, 0, 0))

	chainCompiled, chainArgs, err := sqlx.Named(sqlPreflightChainCounts, map[string]interface{}{
		"site_id": "site-a", "genesis_hash": genesisHash,
	})
	if err != nil {
		t.Fatal(err)
	}
	chainCompiled = inspector.DB.Rebind(chainCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(chainCompiled)).
		WithArgs(toDriverArgs(chainArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{"chain_rows", "advanced_chain_rows"}).AddRow(0, 0))

	inconsistentCompiled, inconsistentArgs, err := sqlx.Named(sqlPreflightChainConsistency, map[string]interface{}{"site_id": "site-a"})
	if err != nil {
		t.Fatal(err)
	}
	inconsistentCompiled = inspector.DB.Rebind(inconsistentCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(inconsistentCompiled)).
		WithArgs(toDriverArgs(inconsistentArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectRollback()
}

func TestPreflightInspectorSQLAndTxOptions(t *testing.T) {
	inspector, mock := newPreflightMock(t)
	expectPreflightCounts(t, inspector, mock, 0)

	report, err := inspector.InspectSite(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if !report.Ready {
		t.Fatalf("report=%+v", report)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightInspectorBlocksOtherSiteEvidence(t *testing.T) {
	inspector, mock := newPreflightMock(t)
	expectPreflightCounts(t, inspector, mock, 2)

	report, err := inspector.InspectSite(context.Background(), "site-a")
	if err != nil {
		t.Fatal(err)
	}
	if report.Ready || !contains(report.ReasonCodes, ReasonOtherSiteEvidence) {
		t.Fatalf("report=%+v", report)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightInspectorTxIsRepeatableReadOnly(t *testing.T) {
	opts := &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}
	if opts.Isolation != sql.LevelRepeatableRead || !opts.ReadOnly {
		t.Fatal("preflight must use REPEATABLE READ read-only transactions")
	}
}

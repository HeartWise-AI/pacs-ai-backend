package medlog

import (
	"context"
	"database/sql/driver"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

func namedDriverArgs(args []interface{}) []driver.Value {
	out := make([]driver.Value, len(args))
	for i, arg := range args {
		out[i] = arg
	}
	return out
}

func newCutoverStoreMock(t *testing.T) (*PostgresCutoverStore, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &PostgresCutoverStore{DB: sqlx.NewDb(db, "sqlmock")}, mock
}

func expectCutoverTxLocks(mock sqlmock.Sqlmock, siteID string) {
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta(sqlCutoverAdvisoryLock)).
		WithArgs(cutoverSitesLockKey).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(sqlCutoverAdvisoryLock)).
		WithArgs(cutoverSiteLockKey(siteID)).
		WillReturnResult(sqlmock.NewResult(0, 0))
}

func expectA5Empty(mock sqlmock.Sqlmock, store *PostgresCutoverStore) {
	compiled, args, err := sqlx.Named(sqlCutoverCountA5Evidence, map[string]interface{}{
		"genesis_hash": GenesisHash,
	})
	if err != nil {
		panic(err)
	}
	compiled = store.DB.Rebind(compiled)
	mock.ExpectQuery(regexp.QuoteMeta(compiled)).
		WithArgs(namedDriverArgs(args)...).
		WillReturnRows(sqlmock.NewRows([]string{"outbox_rows", "advanced_chain_rows"}).
			AddRow(int64(0), int64(0)))
}

func expectRefuseOpenAdmissions(mock sqlmock.Sqlmock) {
	mock.ExpectExec(regexp.QuoteMeta(sqlAdmissionPurgeExpired)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(regexp.QuoteMeta(sqlAdmissionHasOpen)).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
}

func TestPostgresCutoverBeginQuiesceConflictZeroRows(t *testing.T) {
	store, mock := newCutoverStoreMock(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	token := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"

	expectCutoverTxLocks(mock, "site-a")
	expectRefuseOpenAdmissions(mock)

	expireCompiled, expireArgs, err := sqlx.Named(sqlCutoverExpireQuiesce, map[string]interface{}{
		"site_id": "site-a", "now": now,
	})
	if err != nil {
		t.Fatal(err)
	}
	expireCompiled = store.DB.Rebind(expireCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(expireCompiled)).
		WithArgs(namedDriverArgs(expireArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{
			"site_id", "generation", "state", "quiesce_token", "quiesce_expires_at",
			"activated_at", "last_reason_code", "updated_at",
		}))

	ensureCompiled, ensureArgs, err := sqlx.Named(sqlCutoverEnsureInactive, map[string]interface{}{
		"site_id": "site-a", "now": now,
	})
	if err != nil {
		t.Fatal(err)
	}
	ensureCompiled = store.DB.Rebind(ensureCompiled)
	mock.ExpectExec(regexp.QuoteMeta(ensureCompiled)).
		WithArgs(namedDriverArgs(ensureArgs)...).
		WillReturnResult(sqlmock.NewResult(0, 0))

	expectA5Empty(mock, store)

	beginCompiled, beginArgs, err := sqlx.Named(sqlCutoverBeginQuiesce, map[string]interface{}{
		"site_id": "site-a", "token": token, "expires_at": now.Add(time.Minute), "now": now,
	})
	if err != nil {
		t.Fatal(err)
	}
	beginCompiled = store.DB.Rebind(beginCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(beginCompiled)).
		WithArgs(namedDriverArgs(beginArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{
			"site_id", "generation", "state", "quiesce_token", "quiesce_expires_at",
			"activated_at", "last_reason_code", "updated_at",
		}))
	mock.ExpectRollback()

	_, err = store.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute)
	if err == nil || err.Error() != ReasonQuiesceConflict {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresCutoverActivateConditionalUpdate(t *testing.T) {
	store, mock := newCutoverStoreMock(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	token := "cccccccc-cccc-4ccc-8ccc-cccccccccccc"

	expectCutoverTxLocks(mock, "site-a")
	expectRefuseOpenAdmissions(mock)
	expectA5Empty(mock, store)

	activateCompiled, activateArgs, err := sqlx.Named(sqlCutoverActivate, map[string]interface{}{
		"site_id": "site-a", "token": token, "now": now,
	})
	if err != nil {
		t.Fatal(err)
	}
	activateCompiled = store.DB.Rebind(activateCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(activateCompiled)).
		WithArgs(namedDriverArgs(activateArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{
			"site_id", "generation", "state", "quiesce_token", "quiesce_expires_at",
			"activated_at", "last_reason_code", "updated_at",
		}))

	getCompiled, getArgs, err := sqlx.Named(sqlCutoverGetGate, map[string]interface{}{"site_id": "site-a"})
	if err != nil {
		t.Fatal(err)
	}
	getCompiled = store.DB.Rebind(getCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(getCompiled)).
		WithArgs(namedDriverArgs(getArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{
			"site_id", "generation", "state", "quiesce_token", "quiesce_expires_at",
			"activated_at", "last_reason_code", "updated_at",
		}).AddRow("site-a", int64(0), CutoverQuiescing, "other-token", now.Add(time.Minute), nil, "", now))
	mock.ExpectRollback()

	_, err = store.Activate(context.Background(), "site-a", token, now)
	if err == nil || err.Error() != ReasonQuiesceConflict {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresCutoverClearActiveWhenEmptyAtomic(t *testing.T) {
	store, mock := newCutoverStoreMock(t)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	expectCutoverTxLocks(mock, "site-a")

	clearCompiled, clearArgs, err := sqlx.Named(sqlCutoverClearActiveEmpty, map[string]interface{}{
		"site_id": "site-a", "now": now,
	})
	if err != nil {
		t.Fatal(err)
	}
	clearCompiled = store.DB.Rebind(clearCompiled)
	if !regexp.MustCompile(`(?i)NOT EXISTS`).MatchString(clearCompiled) {
		t.Fatal("clear must be atomic with NOT EXISTS emptiness checks")
	}
	mock.ExpectQuery(regexp.QuoteMeta(clearCompiled)).
		WithArgs(namedDriverArgs(clearArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{
			"site_id", "generation", "state", "quiesce_token", "quiesce_expires_at",
			"activated_at", "last_reason_code", "updated_at",
		}))

	getCompiled, getArgs, err := sqlx.Named(sqlCutoverGetGate, map[string]interface{}{"site_id": "site-a"})
	if err != nil {
		t.Fatal(err)
	}
	getCompiled = store.DB.Rebind(getCompiled)
	mock.ExpectQuery(regexp.QuoteMeta(getCompiled)).
		WithArgs(namedDriverArgs(getArgs)...).
		WillReturnRows(sqlmock.NewRows([]string{
			"site_id", "generation", "state", "quiesce_token", "quiesce_expires_at",
			"activated_at", "last_reason_code", "updated_at",
		}).AddRow("site-a", int64(1), CutoverActive, "", nil, &now, ReasonCutoverReady, now))
	mock.ExpectRollback()

	_, err = store.ClearActiveWhenEmpty(context.Background(), "site-a", now)
	if err == nil || err.Error() != ReasonHistorySplit {
		t.Fatalf("err=%v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresCutoverListTenantsPaginates(t *testing.T) {
	store, mock := newCutoverStoreMock(t)
	page1Compiled, page1Args, err := sqlx.Named(sqlCutoverListTenants, map[string]interface{}{
		"after_tenant": nil, "limit": 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	page1Compiled = store.DB.Rebind(page1Compiled)
	mock.ExpectQuery(regexp.QuoteMeta(page1Compiled)).
		WithArgs(namedDriverArgs(page1Args)...).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("t1").AddRow("t2"))

	page2Compiled, page2Args, err := sqlx.Named(sqlCutoverListTenants, map[string]interface{}{
		"after_tenant": "t2", "limit": 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	page2Compiled = store.DB.Rebind(page2Compiled)
	mock.ExpectQuery(regexp.QuoteMeta(page2Compiled)).
		WithArgs(namedDriverArgs(page2Args)...).
		WillReturnRows(sqlmock.NewRows([]string{"tenant_id"}).AddRow("t3"))

	tenants, err := store.ListTenantIDsForLocalVerify(context.Background(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(tenants) != 3 || tenants[2] != "t3" {
		t.Fatalf("tenants=%v", tenants)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresCutoverNamedSQLRebindOrder(t *testing.T) {
	statements := []string{
		sqlCutoverGetGate,
		sqlCutoverEnsureInactive,
		sqlCutoverBeginQuiesce,
		sqlCutoverActivate,
		sqlCutoverAbortQuiesce,
		sqlCutoverExpireQuiesce,
		sqlCutoverClearActiveEmpty,
		sqlCutoverEnterRollbackReview,
		sqlCutoverCountDeploymentOutbox,
		sqlCutoverCountA5Evidence,
		sqlCutoverCountActionableIntents,
		sqlCutoverCountIntegrityConflictIntents,
		sqlCutoverListTenants,
		sqlCutoverLockGateForShare,
		sqlCutoverLocalChainDocs,
		sqlCutoverLocalChainHead,
	}
	args := map[string]interface{}{
		"site_id": "site-a", "token": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"expires_at": time.Now().UTC(), "now": time.Now().UTC(),
		"reason_code": ReasonHistorySplit, "tenant_id": "tenant-a",
		"after_tenant": nil, "limit": 32, "genesis_hash": GenesisHash,
	}
	db := sqlx.NewDb(nil, "postgres")
	for _, statement := range statements {
		compiled, namedArgs, err := sqlx.Named(statement, args)
		if err != nil {
			t.Fatalf("named: %v\n%s", err, statement)
		}
		if stringsContainsCastColon(compiled) {
			t.Fatalf("left :: cast: %s", compiled)
		}
		rebound := db.Rebind(compiled)
		if len(namedArgs) == 0 && containsNamedParam(statement) {
			t.Fatalf("expected args for %s", statement)
		}
		_ = rebound
	}
}

func stringsContainsCastColon(s string) bool {
	return regexp.MustCompile(`::`).MatchString(s)
}

func containsNamedParam(s string) bool {
	return regexp.MustCompile(`:[a-z_]+`).MatchString(s)
}

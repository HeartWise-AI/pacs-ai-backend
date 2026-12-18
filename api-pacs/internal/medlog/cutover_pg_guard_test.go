package medlog

import (
	"context"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
)

func TestValidateDisposableCutoverDSNRejectsUnsafeTargets(t *testing.T) {
	t.Setenv(EnvAllowDestructiveCutoverPG, "")
	if err := ValidateDisposableCutoverDSN("postgres://postgres:it@127.0.0.1:5432/inference_db?sslmode=disable"); err == nil {
		t.Fatal("missing opt-in must fail")
	}

	t.Setenv(EnvAllowDestructiveCutoverPG, "1")
	if err := ValidateDisposableCutoverDSN("postgres://postgres:it@db.example.com:5432/inference_db?sslmode=disable"); err == nil {
		t.Fatal("external host must fail")
	}
	if err := ValidateDisposableCutoverDSN("postgres://postgres:it@10.0.0.5:5432/inference_db?sslmode=disable"); err == nil {
		t.Fatal("non-loopback IP must fail")
	}
	for _, dsn := range []string{
		"postgres://postgres:it@127.0.0.1:5432/inference_db?sslmode=disable",
		"postgres://postgres:it@localhost:5432/inference_db?sslmode=disable",
		"postgres://postgres:it@[::1]:5432/inference_db?sslmode=disable",
		"host=127.0.0.1 user=postgres dbname=inference_db",
	} {
		if err := ValidateDisposableCutoverDSN(dsn); err != nil {
			t.Fatalf("loopback dsn rejected: %v", err)
		}
	}
}

func TestRequireDisposableCutoverDBRejectsUnmarkedDatabase(t *testing.T) {
	t.Setenv(EnvAllowDestructiveCutoverPG, "1")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT marker FROM cutover_pg_disposable_marker
		 WHERE marker = $1
		 LIMIT 1`)).
		WithArgs(disposableMarkerValue).
		WillReturnRows(sqlmock.NewRows([]string{"marker"}))

	err = RequireDisposableCutoverDB(context.Background(), sqlxDB,
		"postgres://postgres:it@127.0.0.1:5432/inference_db?sslmode=disable")
	if err == nil {
		t.Fatal("unmarked database must fail before destructive SQL")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssertSafeToBootstrapCutoverPGRejectsInheritedEmptyWithoutProvisionFlag(t *testing.T) {
	t.Setenv(EnvAllowDestructiveCutoverPG, "1")
	t.Setenv(EnvProvisionDisposableMarker, "")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	dsn := "postgres://postgres:it@127.0.0.1:5432/inference_db?sslmode=disable"
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name = $1`)).
		WithArgs(disposableMarkerTable).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	if err := AssertSafeToBootstrapCutoverPG(context.Background(), sqlxDB, dsn); err == nil {
		t.Fatal("inherited empty DB without PROVISION_MARKER must refuse bootstrap")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssertSafeToBootstrapCutoverPGRejectsNonEmptyOtherSchema(t *testing.T) {
	t.Setenv(EnvAllowDestructiveCutoverPG, "1")
	t.Setenv(EnvProvisionDisposableMarker, "1")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	dsn := "postgres://postgres:it@127.0.0.1:5432/inference_db?sslmode=disable"
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name = $1`)).
		WithArgs(disposableMarkerTable).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COUNT(*) FROM pg_tables
		 WHERE schemaname NOT IN ('pg_catalog', 'information_schema')`)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))

	if err := AssertSafeToBootstrapCutoverPG(context.Background(), sqlxDB, dsn); err == nil {
		t.Fatal("non-system schema tables must refuse bootstrap")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestAssertSafeToBootstrapCutoverPGAllowsProvisionedEmpty(t *testing.T) {
	t.Setenv(EnvAllowDestructiveCutoverPG, "1")
	t.Setenv(EnvProvisionDisposableMarker, "1")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	dsn := "postgres://postgres:it@127.0.0.1:5432/inference_db?sslmode=disable"
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name = $1`)).
		WithArgs(disposableMarkerTable).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	mock.ExpectQuery(regexp.QuoteMeta(`
		SELECT COUNT(*) FROM pg_tables
		 WHERE schemaname NOT IN ('pg_catalog', 'information_schema')`)).
		WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))

	if err := AssertSafeToBootstrapCutoverPG(context.Background(), sqlxDB, dsn); err != nil {
		t.Fatalf("provisioned empty DB must allow bootstrap: %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeCutoverSiteIDRejectsBlankUnknown(t *testing.T) {
	for _, site := range []string{"", " ", "unknown", "UNKNOWN", " Unknown "} {
		if _, err := NormalizeCutoverSiteID(site); err == nil {
			t.Fatalf("expected reject for %v", site)
		}
	}
	got, err := NormalizeCutoverSiteID(" Site-A ")
	if err != nil || got != "site-a" {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

package medlog

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/jmoiron/sqlx"
)

const (
	// EnvAllowDestructiveCutoverPG must be "1" before any cutover_pg destructive work.
	EnvAllowDestructiveCutoverPG = "MEDLOG_IT_ALLOW_DESTRUCTIVE"
	// EnvCutoverPGDSN is the disposable Postgres DSN for cutover_pg tests.
	EnvCutoverPGDSN = "MEDLOG_IT_PG_DSN"
	// EnvProvisionDisposableMarker allows creating cutover_pg_disposable_marker
	// on a harness- or CI-provisioned empty database. Never implied by
	// MEDLOG_IT_ALLOW_DESTRUCTIVE alone; never set for inherited DSNs.
	EnvProvisionDisposableMarker = "MEDLOG_IT_PROVISION_MARKER"

	disposableMarkerTable = "cutover_pg_disposable_marker"
	disposableMarkerValue = "MEDLOG_CUTOVER_PG_DISPOSABLE"
)

// ErrCutoverPGNotDisposable is returned when a cutover_pg target is unsafe.
var ErrCutoverPGNotDisposable = errors.New("cutover_pg requires a disposable loopback database with MEDLOG_IT_ALLOW_DESTRUCTIVE=1 and cutover_pg_disposable_marker")

// ValidateDisposableCutoverDSN checks opt-in + loopback host without opening a DB.
func ValidateDisposableCutoverDSN(dsn string) error {
	if strings.TrimSpace(os.Getenv(EnvAllowDestructiveCutoverPG)) != "1" {
		return ErrCutoverPGNotDisposable
	}
	host, err := cutoverPGHost(dsn)
	if err != nil {
		return ErrCutoverPGNotDisposable
	}
	if !isLoopbackHost(host) {
		return ErrCutoverPGNotDisposable
	}
	return nil
}

// RequireDisposableCutoverDB validates DSN policy and the disposable marker row.
func RequireDisposableCutoverDB(ctx context.Context, db *sqlx.DB, dsn string) error {
	if err := ValidateDisposableCutoverDSN(dsn); err != nil {
		return err
	}
	if db == nil {
		return ErrCutoverPGNotDisposable
	}
	var marker string
	err := db.QueryRowxContext(ctx, `
		SELECT marker FROM cutover_pg_disposable_marker
		 WHERE marker = $1
		 LIMIT 1`, disposableMarkerValue).Scan(&marker)
	if err != nil || marker != disposableMarkerValue {
		return ErrCutoverPGNotDisposable
	}
	return nil
}

// AssertSafeToBootstrapCutoverPG allows bootstrap only when:
//   - the disposable marker sentinel already exists, OR
//   - MEDLOG_IT_PROVISION_MARKER=1 AND every non-system schema is empty.
// Inherited DSNs must already possess the marker; never auto-create it from
// MEDLOG_IT_ALLOW_DESTRUCTIVE alone. Must run BEFORE cutover_pg_bootstrap.sql.
func AssertSafeToBootstrapCutoverPG(ctx context.Context, db *sqlx.DB, dsn string) error {
	if err := ValidateDisposableCutoverDSN(dsn); err != nil {
		return err
	}
	if db == nil {
		return ErrCutoverPGNotDisposable
	}
	var markerTables int
	if err := db.QueryRowxContext(ctx, `
		SELECT COUNT(*) FROM information_schema.tables
		 WHERE table_schema = 'public'
		   AND table_name = $1`, disposableMarkerTable).Scan(&markerTables); err != nil {
		return ErrCutoverPGNotDisposable
	}
	if markerTables > 0 {
		return RequireDisposableCutoverDB(ctx, db, dsn)
	}
	if strings.TrimSpace(os.Getenv(EnvProvisionDisposableMarker)) != "1" {
		return ErrCutoverPGNotDisposable
	}
	var userTables int
	if err := db.QueryRowxContext(ctx, `
		SELECT COUNT(*) FROM pg_tables
		 WHERE schemaname NOT IN ('pg_catalog', 'information_schema')`).Scan(&userTables); err != nil {
		return ErrCutoverPGNotDisposable
	}
	if userTables != 0 {
		return ErrCutoverPGNotDisposable
	}
	return nil
}

func cutoverPGHost(dsn string) (string, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return "", errors.New("empty dsn")
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", err
		}
		host := u.Hostname()
		if host == "" {
			return "", errors.New("missing host")
		}
		return host, nil
	}
	// libpq keyword form: host=...
	for _, part := range strings.Fields(dsn) {
		if strings.HasPrefix(part, "host=") {
			return strings.TrimPrefix(part, "host="), nil
		}
	}
	return "", errors.New("missing host")
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	switch h {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NormalizeCutoverSiteID trims and lowercases a site id and rejects blank/unknown.
func NormalizeCutoverSiteID(siteID string) (string, error) {
	site := strings.ToLower(strings.TrimSpace(siteID))
	if site == "" || site == "unknown" {
		return "", errors.New(ReasonSiteRequired)
	}
	return site, nil
}

// FenceTriggerNames are the 000030 writer fence triggers that must stay enabled.
func FenceTriggerNames() []string {
	return []string{
		"trigger_deployment_audit_outbox_cutover_gate",
		"trigger_medlog_outbox_deployment_cutover_gate",
		"trigger_medlog_deployment_intents_cutover_gate",
	}
}

func formatFenceTriggerList() string {
	return strings.Join(FenceTriggerNames(), ",")
}

// DisposableMarkerSQL is exported for shell/docs parity checks in unit tests.
func DisposableMarkerSQL() string {
	return fmt.Sprintf("%s/%s", disposableMarkerTable, disposableMarkerValue)
}

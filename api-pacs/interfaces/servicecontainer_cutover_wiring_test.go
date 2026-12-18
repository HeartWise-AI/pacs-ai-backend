package interfaces

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"api-pacs/internal/deploymentaudit"
	"api-pacs/internal/medlog"
)

func TestDeploymentAuditCutoverWiringPresent(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "servicecontainer.go"))
	require.NoError(t, err)
	source := string(raw)

	for _, want := range []string{
		"NewDeploymentCutoverService",
		"NewDeploymentAuditHistoryStore",
		"deploymentCutoverService",
		"FencedDeploymentWriter",
		"FencedRecorder",
		"ModeHistoryStore",
		"DeploymentHistoryStore",
		"PostgresCutoverStore",
		"AuthoritativeMedLogHistory",
		"A5ForwarderRetired",
		"A5 forwarder retired",
	} {
		require.Contains(t, source, want, "missing wiring for %s", want)
	}

	cronRaw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "cron.go"))
	require.NoError(t, err)
	require.Contains(t, string(cronRaw), "RunDeploymentAuditWorkerHandler")
	require.Contains(t, string(cronRaw), "DEPLOYMENT_AUDIT_WORKER")

	mainRaw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "../cmd/main.go"))
	require.NoError(t, err)
	main := string(mainRaw)
	for _, want := range []string{
		"deployment-audit-preflight",
		"deployment-audit-cutover",
		"deploymentCutoverFromEnv",
	} {
		require.Contains(t, main, want)
	}

	require.False(t, strings.Contains(source, "DEPLOYMENT_AUDIT_WRITER=medlog") &&
		!strings.Contains(source, "gated cutover"),
		"medlog writer must remain gated")
}

func TestNewDeploymentCutoverServiceWiresPostgresTypes(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	sqlxDB := sqlx.NewDb(db, "sqlmock")

	svc := NewDeploymentCutoverService(sqlxDB, "Site-Mixed-01")
	require.NotNil(t, svc)
	require.Equal(t, "site-mixed-01", svc.SiteID)

	_, ok := svc.Store.(*medlog.PostgresCutoverStore)
	require.True(t, ok, "cutover store must be PostgresCutoverStore")
	_, ok = svc.A5.(*deploymentaudit.PreflightInspector)
	require.True(t, ok, "A5 preflight must be PreflightInspector")

	history := NewDeploymentAuditHistoryStore(sqlxDB, medlog.WriterA5, "Site-Mixed-01", svc)
	mode, ok := history.(*deploymentaudit.ModeHistoryStore)
	require.True(t, ok)
	_, ok = mode.A5.(*deploymentaudit.PostgresStore)
	require.True(t, ok)
	medHist, ok := mode.MedLog.(*medlog.DeploymentHistoryStore)
	require.True(t, ok)
	require.Equal(t, "site-mixed-01", medHist.SiteID)
	require.NotNil(t, mode.GateActive)
	_ = mock
}

func TestHistoryWiringUsesDurableGateNotEnvAlone(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	sqlxDB := sqlx.NewDb(db, "sqlmock")
	now := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)

	memGate := medlog.NewMemoryCutoverStore()
	svc := &medlog.CutoverService{
		Store:  memGate,
		A5:     &deploymentaudit.MemoryPreflight{SchemaPresent: true},
		SiteID: "site-a",
		Now:    func() time.Time { return now },
	}
	history := NewDeploymentAuditHistoryStore(sqlxDB, medlog.WriterMedLog, "site-a", svc)
	mode := history.(*deploymentaudit.ModeHistoryStore)

	// Env says medlog but gate inactive → history stays on A5 path via GateActive.
	active, err := mode.GateActive(context.Background())
	require.NoError(t, err)
	require.False(t, active)

	token := "11111111-1111-4111-8111-111111111111"
	_, err = memGate.BeginQuiesce(context.Background(), "site-a", token, now, time.Minute)
	require.NoError(t, err)
	_, err = memGate.Activate(context.Background(), "site-a", token, now)
	require.NoError(t, err)

	active, err = mode.GateActive(context.Background())
	require.NoError(t, err)
	require.True(t, active)

	_, err = memGate.EnterRollbackReview(context.Background(), "site-a", medlog.ReasonHistorySplit, now)
	require.NoError(t, err)
	active, err = mode.GateActive(context.Background())
	require.NoError(t, err)
	require.True(t, active, "rollback_review must keep MedLog history visible")
	_ = mock
}

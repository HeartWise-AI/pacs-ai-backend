package interfaces

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDeploymentAuditCutoverWiringPresent(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "servicecontainer.go"))
	require.NoError(t, err)
	source := string(raw)

	for _, want := range []string{
		"deploymentCutoverService",
		"FencedDeploymentWriter",
		"FencedRecorder",
		"ModeHistoryStore",
		"DeploymentHistoryStore",
		"PostgresCutoverStore",
		"CutoverActive",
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

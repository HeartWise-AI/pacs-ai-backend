package interfaces

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUpgradeCoordinatorInferenceCommandRepositoryWiresPostgres(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "servicecontainer.go"))
	require.NoError(t, err)
	source := string(raw)

	idx := strings.Index(source, "modelCommandRepository := &inferenceRepository.InferenceCommandRepository{")
	require.NotEqual(t, -1, idx, "coordinator modelCommandRepository construction missing")
	snippet := source[idx:]
	end := strings.Index(snippet, "modelVersionRepository :=")
	require.NotEqual(t, -1, end)
	snippet = snippet[:end]
	require.Contains(t, snippet, "FirebaseAdminSDK:")
	require.Contains(t, snippet, "PostgresSQLDBHandlerInterface: postgresqlDBHanddler")

	commandIdx := strings.Index(source, "func InferenceCommandServiceDI()")
	require.NotEqual(t, -1, commandIdx)
	commandSnippet := source[commandIdx:]
	require.Contains(t, commandSnippet, "PostgresSQLDBHandlerInterface: postgresqlDBHanddler")
	require.Contains(t, commandSnippet, "ActivationLineage:                       commandRepository")
}

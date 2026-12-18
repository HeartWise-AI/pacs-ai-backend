package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGPUPlacementWiresPostgresIntoInferenceCommandRepository(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(file), "main.go"))
	require.NoError(t, err)
	source := string(raw)
	require.Contains(t, source, "PostgresSQLDBHandlerInterface: postgres")
	require.Contains(t, source, "POSTGRES_DB_HOST is required for --apply")
	require.Contains(t, source, "&postgresql.PostgreSQLDBHandler{}")
	require.NotContains(t, source, "commands: &repository.InferenceCommandRepository{FirebaseAdminSDK: firebase}")
	idx := strings.Index(source, "commands: &repository.InferenceCommandRepository{")
	require.NotEqual(t, -1, idx)
	snippet := source[idx : idx+220]
	require.Contains(t, snippet, "FirebaseAdminSDK: firebase")
	require.Contains(t, snippet, "PostgresSQLDBHandlerInterface: postgres")
}

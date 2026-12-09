package interfaces

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestConfiguredProcessingRunIDRequirementIsOnUnlessExplicitlyDisabled(t *testing.T) {
	t.Setenv("INFERENCE_REQUIRE_PROCESSING_RUN_ID", "")
	require.True(t, configuredProcessingRunIDRequirement())
	t.Setenv("INFERENCE_REQUIRE_PROCESSING_RUN_ID", "invalid")
	require.True(t, configuredProcessingRunIDRequirement())
	t.Setenv("INFERENCE_REQUIRE_PROCESSING_RUN_ID", "true")
	require.True(t, configuredProcessingRunIDRequirement())
	t.Setenv("INFERENCE_REQUIRE_PROCESSING_RUN_ID", "false")
	require.False(t, configuredProcessingRunIDRequirement())
	t.Setenv("INFERENCE_REQUIRE_PROCESSING_RUN_ID", "0")
	require.False(t, configuredProcessingRunIDRequirement())
}

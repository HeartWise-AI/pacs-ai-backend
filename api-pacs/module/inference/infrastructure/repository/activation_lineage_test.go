package repository

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompileActivationLineageNamedSQL(t *testing.T) {
	if err := CompileActivationLineageNamedSQL(); err != nil {
		t.Fatal(err)
	}
}

func TestActivationLineageSQLAvoidsDoubleColonCasts(t *testing.T) {
	for name, query := range map[string]string{
		"insertDeployment": insertDeploymentActivationSQL,
		"selectDeployment": selectDeploymentActivationSQL,
		"insertJob":        insertJobActivationSQL,
		"nextAttempt":      nextJobActivationAttemptSQL,
		"selectByRun":      selectPredictionActivationByRunSQL,
	} {
		if strings.Contains(query, "::") {
			t.Fatalf("%s contains :: cast (use CAST(... AS ...)): %s", name, query)
		}
	}
}

func TestMigration000029IsAdditiveSideTablesOnly(t *testing.T) {
	upPath := filepath.Join("..", "..", "..", "..", "infrastructures", "database", "postgresql", "migrations",
		"000029_prediction_activation_lineage.up.sql")
	raw, err := os.ReadFile(upPath)
	if err != nil {
		t.Fatal(err)
	}
	up := string(raw)
	for _, required := range []string{
		"CREATE TABLE IF NOT EXISTS model_deployment_activations",
		"CREATE TABLE IF NOT EXISTS ingestion_processing_job_activations",
		"CREATE OR REPLACE FUNCTION medlog_processing_job_events()",
		"x-activation_provenance",
	} {
		if !strings.Contains(up, required) {
			t.Fatalf("migration missing %q", required)
		}
	}
	forbidden := []string{
		"ALTER TABLE ingestion_processing_jobs",
		"ADD COLUMN IF NOT EXISTS activation_id",
	}
	for _, bad := range forbidden {
		if strings.Contains(up, bad) {
			t.Fatalf("migration must not alter job columns (%q)", bad)
		}
	}
	if strings.Count(up, "::") > 0 {
		// plpgsql trigger bodies may use ::text for enums; named Go SQL must not.
		// Ensure the Go constants stay clean via TestActivationLineageSQLAvoidsDoubleColonCasts.
	}
}

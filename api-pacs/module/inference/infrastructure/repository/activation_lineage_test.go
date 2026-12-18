package repository

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

func TestCompileActivationLineageNamedSQL(t *testing.T) {
	if err := CompileActivationLineageNamedSQL(); err != nil {
		t.Fatal(err)
	}
}

func TestActivationLineageSQLAvoidsDoubleColonCasts(t *testing.T) {
	for name, query := range map[string]string{
		"insertDeployment":  insertDeploymentActivationSQL,
		"selectDeployment":  selectDeploymentActivationSQL,
		"allocateAttempt":   allocateJobActivationAttemptSQL,
		"upsertActive":      upsertActiveJobAttemptSQL,
		"clearActive":       clearActiveJobAttemptSQL,
		"selectByAttemptID": selectJobActivationByAttemptIDSQL,
		"selectActive":      selectActiveJobActivationSQL,
		"selectByRun":       selectPredictionActivationByRunSQL,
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
		"CREATE TABLE IF NOT EXISTS ingestion_processing_job_attempt_counters",
		"CREATE TABLE IF NOT EXISTS ingestion_processing_job_active_attempts",
		"CREATE OR REPLACE FUNCTION medlog_processing_job_events()",
		"x-activation_provenance",
		"a.attempt_id = NEW.id || ':' || ss_job_id",
		"attempt_id",
	} {
		if !strings.Contains(up, required) {
			t.Fatalf("migration missing %q", required)
		}
	}
	if strings.Contains(up, "ORDER BY a.attempt DESC") {
		t.Fatal("trigger must not select latest attempt by job_id alone")
	}
	if strings.Contains(up, "FROM ingestion_processing_job_active_attempts active") {
		t.Fatal("terminal binding must use exact attempt_id, not the active pointer")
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
}

func TestMigration000029DownPreservesActivationTables(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "infrastructures", "database", "postgresql", "migrations")
	downRaw, err := os.ReadFile(filepath.Join(root, "000029_prediction_activation_lineage.down.sql"))
	require.NoError(t, err)
	down := string(downRaw)
	require.Contains(t, down, "CREATE OR REPLACE FUNCTION medlog_processing_job_events()")
	require.NotContains(t, down, "DROP TABLE")
	require.NotContains(t, strings.ToLower(down), "drop table if exists model_deployment_activations")
	require.NotContains(t, strings.ToLower(down), "drop table if exists ingestion_processing_job_activations")
	require.Contains(t, down, "VALUES (NEW.tenant_id, 'human-output', NEW.id, start_id, src)")

	upRaw, err := os.ReadFile(filepath.Join(root, "000029_prediction_activation_lineage.up.sql"))
	require.NoError(t, err)
	up := string(upRaw)
	require.Contains(t, up, "CREATE TABLE IF NOT EXISTS model_deployment_activations")
	require.Contains(t, up, "CREATE TABLE IF NOT EXISTS ingestion_processing_job_activations")
	require.Contains(t, up, "CREATE OR REPLACE FUNCTION medlog_processing_job_events()")
}

func TestRecordDeploymentActivationRequiresPostgres(t *testing.T) {
	repository := &InferenceCommandRepository{}
	err := repository.RecordDeploymentActivation(entity.DeploymentActivation{
		ActivationID: "act-1", TenantID: "tenant-a", RegistrationID: "reg-1", ActivationSeq: 1,
		ActivatedAt: time.Now().Unix(),
	})
	require.ErrorIs(t, err, ErrActivationMirrorUnavailable)
}

func TestSelectPredictionActivationByRunSQLDoesNotScanOlderEvents(t *testing.T) {
	require.Contains(t, selectPredictionActivationByRunSQL, "LIMIT 1")
	require.NotContains(t, selectPredictionActivationByRunSQL, "LIMIT 20")
}

func TestStampDeploymentActivationRefreshesActivatedAt(t *testing.T) {
	old := time.Now().Add(-48 * time.Hour).Unix()
	deployment := entity.InferenceModelDeployment{
		ActivationID: "old-act", ActivationSeq: 1, DeployedAt: old,
		RestoredFromActivationID: "",
	}
	before := time.Now().Unix()
	stampDeploymentActivation(&deployment, 3, "op-restore", "old-act")
	after := time.Now().Unix()
	require.NotEqual(t, "old-act", deployment.ActivationID)
	require.Equal(t, int64(3), deployment.ActivationSeq)
	require.Equal(t, "old-act", deployment.RestoredFromActivationID)
	require.GreaterOrEqual(t, deployment.DeployedAt, before)
	require.LessOrEqual(t, deployment.DeployedAt, after)
	require.NotEqual(t, old, deployment.DeployedAt)

	record := deploymentActivationRecord("tenant-a", "reg-1", deployment)
	require.Equal(t, deployment.DeployedAt, record.ActivatedAt)
	require.Equal(t, "old-act", record.RestoredFromActivationID)
}

func TestSelectDeploymentActivationMissingWithoutFirebase(t *testing.T) {
	repository := &InferenceCommandRepository{}
	_, err := repository.SelectDeploymentActivation("tenant-a", "reg-1", "act-1")
	require.EqualError(t, err, apiError.MissingRecord)
}

func TestJobActivationAllocationIsAtomicAndIdempotent(t *testing.T) {
	require.Contains(t, allocateJobActivationAttemptSQL, "ingestion_processing_job_attempt_counters")
	require.Contains(t, allocateJobActivationAttemptSQL, "ON CONFLICT (job_id) DO UPDATE")
	require.Contains(t, clearActiveJobAttemptSQL, "DELETE FROM ingestion_processing_job_active_attempts")
	require.Contains(t, upsertActiveJobAttemptSQL, "ingestion_processing_job_active_attempts")
	require.Contains(t, upsertActiveJobAttemptSQL, "WHERE ingestion_processing_job_active_attempts.attempt <= EXCLUDED.attempt")
	require.NotContains(t, allocateJobActivationAttemptSQL, "MAX(attempt)")
}

func TestSwapContinuesAfterActivationMirrorFailure(t *testing.T) {
	raw, err := os.ReadFile("InferenceCommandRepository.go")
	require.NoError(t, err)
	source := string(raw)
	require.Contains(t, source, "cannot mirror activation")
	require.Contains(t, source, "return previous, committed, nil")
	idx := strings.Index(source, "if mirrorErr := repository.RecordDeploymentActivation")
	require.NotEqual(t, -1, idx)
	snippet := source[idx : idx+350]
	require.Contains(t, snippet, "log.Printf")
	require.NotContains(t, snippet, "return previous, entity.InferenceModelDeployment{}")
}

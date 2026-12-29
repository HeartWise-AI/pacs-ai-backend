package repository

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// TestDispatchClaimAgainstPostgreSQL checks, on a migrated database, that an
// execution is claimed by one path only whatever asks at the same moment,
// that a claim is given back, completed and taken over when it expired or
// was left by a process that stopped, and that a claimed execution of a
// flagged run keeps a viewer run of its model from starting. All identifiers
// are synthetic; the fixture rows are removed at the end.
func TestDispatchClaimAgainstPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	defer database.Close()
	ctx := context.Background()
	repository := InferenceProcessingRunRepository{PostgresSQLDBHandlerInterface: &expiryIntegrationHandler{database: database}}

	const tenant, study = "claim-tenant", "1.2.826.0.1.3680043.8.498.999900010001"
	cleanup := func() {
		for _, statement := range []string{
			`DELETE FROM ingestion_dispatch_claims WHERE tenant_id = $1`,
			`DELETE FROM ingestion_processing_jobs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_processing_runs WHERE tenant_id = $1`,
			`DELETE FROM ingestion_candidates WHERE tenant_id = $1`,
			`DELETE FROM ingestion_jobs WHERE tenant_id = $1`,
		} {
			_, _ = database.Exec(statement, tenant)
		}
	}
	cleanup()
	defer cleanup()

	now := time.Now().UTC().Truncate(time.Microsecond)
	_, err = database.Exec(`
		INSERT INTO ingestion_jobs (
			id, tenant_id, dicom_modality, container_id, model_id, model_name,
			model_version, modalities, stability_minutes, recent_window_minutes,
			missing_polls_threshold, schedule_start_timestamp,
			schedule_end_timestamp, status, created_at, updated_at
		) VALUES ('claim-job', $1, 'XA', 'container', 'model', 'ModelA', 'v1',
			ARRAY['XA'], 1, 60, 3, $2, $3, 'RUNNING', $2, $2)
	`, tenant, now, now.Add(time.Hour))
	require.NoError(t, err)
	_, err = database.Exec(`
		INSERT INTO ingestion_candidates (
			id, tenant_id, ingestion_job_id, study_instance_uid, first_seen_at, last_seen_at,
			last_changed_at, missing_polls, status, created_at, updated_at
		) VALUES ('claim-cand', $1, 'claim-job', $2, $3, $3, $3, 0, 'RETRIEVAL_QUEUED', $3, $3)
	`, tenant, study, now)
	require.NoError(t, err)
	addRun := func(id, trigger, attention string, number int) {
		_, err := database.Exec(`
			INSERT INTO ingestion_processing_runs (
				id, tenant_id, study_instance_uid, run_number, run_trigger, phase,
				attention_required, attention_reasons, version, created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, 'QUEUED', $6, $7, 1, $8, $8)
		`, id, tenant, study, number, trigger, attention != "[]", attention, now)
		require.NoError(t, err)
		_, err = database.Exec(`
			INSERT INTO ingestion_processing_jobs (
				id, processing_run_id, candidate_id, tenant_id, model_name, status, created_at, updated_at
			) VALUES ($1, $2, 'claim-cand', $3, 'ModelA', 'pending', $4, $4)
		`, id+"-exec", id, tenant, now)
		require.NoError(t, err)
	}
	// A study has one study-wide run at a time: a run ends before the next.
	endRun := func(id string) {
		_, err := database.Exec(`UPDATE ingestion_processing_jobs SET status = 'completed', study_service_job_id = 'ss-' || id WHERE processing_run_id = $1`, id)
		require.NoError(t, err)
		_, err = database.Exec(`UPDATE ingestion_processing_runs SET phase = 'TERMINAL', outcome = 'FAILED' WHERE id = $1`, id)
		require.NoError(t, err)
	}
	// The run is flagged for one of its executions: by the run's flag alone
	// its pending execution counts as never sent.
	addRun("claim-run-auto", "AUTO", `[{"code":"EXPECTED_JOB_MISSING"}]`, 1)
	claim := types.ClaimExecutionForDispatch{
		TenantID: tenant, StudyInstanceUID: study, ProcessingRunID: "claim-run-auto", CandidateID: "claim-cand", ModelName: "ModelA",
	}
	viewerMayStart := func() error {
		tx, err := database.Beginx()
		require.NoError(t, err)
		defer tx.Rollback()
		return ensureNoActiveExecutionOfPhase(ctx, tx,
			types.CreateInferenceIngestionProcessingRunPlan{Run: types.CreateInferenceIngestionProcessingRun{TenantID: tenant, StudyInstanceUID: study}},
			types.CreateInferenceIngestionProcessingExecution{ModelName: "ModelA"})
	}
	require.NoError(t, viewerMayStart(), "never sent and not claimed: a viewer run may start, as before")

	// Sixteen paths ask at the same moment: one gets the execution.
	results := make(chan error, 16)
	var askers sync.WaitGroup
	for range 16 {
		askers.Add(1)
		go func() {
			defer askers.Done()
			results <- repository.ClaimExecutionForDispatch(ctx, claim)
		}()
	}
	askers.Wait()
	close(results)
	won := 0
	for result := range results {
		if result == nil {
			won++
			continue
		}
		require.EqualError(t, result, apiError.DispatchUnderWay)
	}
	require.Equal(t, 1, won)

	// Claimed: the run's flag no longer lets a viewer run of the model start.
	require.EqualError(t, viewerMayStart(), apiError.DuplicateRecord)
	t.Run("with the gate off the rule is the one before the gate", func(t *testing.T) {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
		require.NoError(t, viewerMayStart())
	})

	// Nothing was sent: the claim is given back, and can be taken at once.
	require.NoError(t, repository.FinishExecutionDispatch(ctx, claim, false))
	require.NoError(t, viewerMayStart())
	require.NoError(t, repository.ClaimExecutionForDispatch(ctx, claim))

	// Sent: completed, and not claimed again while it is recent.
	require.NoError(t, repository.FinishExecutionDispatch(ctx, claim, true))
	require.EqualError(t, repository.ClaimExecutionForDispatch(ctx, claim), apiError.DuplicateRecord)

	// A claim nobody finished (the process stopped) expires and is taken over.
	_, err = database.Exec(`UPDATE ingestion_dispatch_claims SET claimed_at = $1, dispatched_at = NULL WHERE tenant_id = $2`,
		now.Add(-DispatchClaimLifetime-time.Minute), tenant)
	require.NoError(t, err)
	require.NoError(t, viewerMayStart(), "an expired claim holds nothing")
	require.NoError(t, repository.ClaimExecutionForDispatch(ctx, claim))
	// Claimed and not sent: said as such, not as an execution that was sent
	// (first review of the gate alone, major 2).
	require.EqualError(t, repository.ClaimExecutionForDispatch(ctx, claim), apiError.DispatchUnderWay)

	// A claim taken before the process that asks started was left by a
	// process that stopped: taken over at once, not after the lifetime. One
	// taken since is somebody's, whatever the asker says.
	_, err = database.Exec(`UPDATE ingestion_dispatch_claims SET claimed_at = $1 WHERE tenant_id = $2`, now.Add(-time.Minute), tenant)
	require.NoError(t, err)
	asker := claim
	startedBefore, startedAfter := now.Add(-2*time.Minute), now.Add(-30*time.Second)
	asker.LeftBefore = &startedBefore
	require.EqualError(t, repository.ClaimExecutionForDispatch(ctx, asker), apiError.DispatchUnderWay, "claimed after the asker started")
	asker.LeftBefore = &startedAfter
	require.NoError(t, repository.ClaimExecutionForDispatch(ctx, asker), "left by a process that stopped")
	require.EqualError(t, repository.ClaimExecutionForDispatch(ctx, asker), apiError.DispatchUnderWay, "the new claim is the asker's")
	require.NoError(t, repository.FinishExecutionDispatch(ctx, claim, false))

	// A completed claim is never taken over, however old: the execution was
	// sent, and a second sending would run the model twice.
	require.NoError(t, repository.ClaimExecutionForDispatch(ctx, claim))
	require.NoError(t, repository.FinishExecutionDispatch(ctx, claim, true))
	_, err = database.Exec(`UPDATE ingestion_dispatch_claims SET claimed_at = $1 WHERE tenant_id = $2`,
		now.Add(-DispatchClaimLifetime-time.Hour), tenant)
	require.NoError(t, err)
	require.EqualError(t, repository.ClaimExecutionForDispatch(ctx, claim), apiError.DuplicateRecord, "sent: not claimed again")
	var dispatched int
	require.NoError(t, database.Get(&dispatched, `SELECT COUNT(*) FROM ingestion_dispatch_claims WHERE tenant_id = $1 AND dispatched_at IS NOT NULL`, tenant))
	require.Equal(t, 1, dispatched, "the completed claim is as it was")

	// Claims of runs that ended long ago are removed as new ones are written.
	_, err = database.Exec(`INSERT INTO ingestion_dispatch_claims (tenant_id, study_instance_uid, processing_run_id, candidate_id, model_name, claimed_at, dispatched_at)
		VALUES ($1, $2, 'claim-run-old', 'claim-cand', 'ModelA', $3, $3)`, tenant, study, now.AddDate(0, 0, -dispatchClaimRetentionDays-1))
	require.NoError(t, err)
	endRun("claim-run-auto")
	addRun("claim-run-auto-2", "AUTO", "[]", 2)
	second := claim
	second.ProcessingRunID = "claim-run-auto-2"
	require.NoError(t, repository.ClaimExecutionForDispatch(ctx, second))
	require.NoError(t, repository.FinishExecutionDispatch(ctx, second, true))
	var old int
	require.NoError(t, database.Get(&old, `SELECT COUNT(*) FROM ingestion_dispatch_claims WHERE processing_run_id = 'claim-run-old'`))
	require.Zero(t, old)

	// While a viewer run of the model is active, nothing is claimed.
	active, err := repository.ViewerRunActiveForModel(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.False(t, active)
	endRun("claim-run-auto-2")
	addRun("claim-run-viewer", "VIEWER_REQUEST", "[]", 3)
	addRun("claim-run-auto-3", "AUTO", "[]", 4)
	active, err = repository.ViewerRunActiveForModel(ctx, tenant, study, "ModelA")
	require.NoError(t, err)
	require.True(t, active)
	third := claim
	third.ProcessingRunID = "claim-run-auto-3"
	require.EqualError(t, repository.ClaimExecutionForDispatch(ctx, third), apiError.RunAlreadyActive)
	var claims int
	require.NoError(t, database.Get(&claims, `SELECT COUNT(*) FROM ingestion_dispatch_claims WHERE processing_run_id = 'claim-run-auto-3'`))
	require.Zero(t, claims)

	// The run's attention is never touched by a claim.
	var required bool
	require.NoError(t, database.Get(&required, `SELECT attention_required FROM ingestion_processing_runs WHERE id = 'claim-run-auto'`))
	require.True(t, required)
}

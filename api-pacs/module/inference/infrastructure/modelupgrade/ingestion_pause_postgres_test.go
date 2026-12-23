package modelupgrade

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

func (database *propagationTestDatabase) Execute(statement string, model interface{}) (sql.Result, error) {
	return database.database.NamedExec(statement, model)
}

const pauseTenant = "ingestion-pause-it"

type pauseFixture struct {
	t          *testing.T
	db         *sqlx.DB
	commands   *repository.InferenceCommandRepository
	propagator *IngestionJobPropagator
}

func newPauseFixture(t *testing.T) *pauseFixture {
	t.Helper()
	url := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if url == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("pgx", url)
	require.NoError(t, err)
	handler := &propagationTestDatabase{database: db}
	propagator, err := NewIngestionJobPropagator(handler, IngestionJobPropagatorConfig{PollInterval: time.Millisecond})
	require.NoError(t, err)
	clean := func() {
		_, _ = db.Exec(`DELETE FROM ingestion_jobs WHERE tenant_id = $1`, pauseTenant)
		_, _ = db.Exec(`DELETE FROM model_deployment_ingestion_pauses WHERE operation_id LIKE 'pause-it-%'`)
	}
	clean()
	t.Cleanup(func() { clean(); _ = db.Close() })
	return &pauseFixture{t, db, &repository.InferenceCommandRepository{PostgresSQLDBHandlerInterface: handler}, propagator}
}

func (f *pauseFixture) addJob(id string, status entity.InferenceIngestionJobStatus) {
	f.t.Helper()
	_, err := f.db.Exec(`INSERT INTO ingestion_jobs (id, tenant_id, dicom_modality, container_id, model_id, model_name, model_version,
			modalities, schedule_start_timestamp, schedule_end_timestamp, status)
		VALUES ($1, $2, 'US', 'old-container', 'registration-1', 'PanEcho', '1.0.0', '{US}', now(), now() + interval '1 day', $3)`, id, pauseTenant, status)
	require.NoError(f.t, err)
}

func (f *pauseFixture) status(id string) string {
	f.t.Helper()
	var status string
	require.NoError(f.t, f.db.Get(&status, `SELECT status FROM ingestion_jobs WHERE id = $1`, id))
	return status
}

func (f *pauseFixture) pause(operation string) *IngestionJobPropagationPlan {
	f.t.Helper()
	request := propagationRequest()
	request.OperationID, request.TenantID = operation, pauseTenant
	plan, err := f.propagator.PrepareAndDrain(context.Background(), request)
	require.NoError(f.t, err)
	return plan
}

// The harm: a click on Start or Stop during the pause was accepted, and the
// deployment then failed to resume its jobs.
func TestStartOrStopDuringAPauseDoesNotBreakTheResume(t *testing.T) {
	for _, resume := range []string{"activate", "restore", "recovered activate", "recovered restore"} {
		t.Run(resume, func(t *testing.T) {
			f := newPauseFixture(t)
			f.addJob("pause-it-running", "RUNNING")
			f.addJob("pause-it-stopped", "STOPPED")
			ctx := context.Background()
			plan := f.pause("pause-it-1")
			for _, id := range []string{"pause-it-running", "pause-it-stopped"} {
				for _, status := range []entity.InferenceIngestionJobStatus{"RUNNING", "STOPPED"} {
					_ = f.commands.UpdateInferenceIngestionJobStatus(pauseTenant, id, status)
				}
				require.NotEqual(t, "RUNNING", f.status(id), "a job polls while its model is swapped")
			}
			// A poll that was in flight when the job was paused.
			require.NoError(t, f.commands.UpdateInferenceIngestionJobLastExecutedAt("pause-it-running"))

			if resume == "recovered activate" || resume == "recovered restore" {
				var err error
				plan, err = f.propagator.LoadPaused(ctx, "pause-it-1")
				require.NoError(t, err)
			}
			if resume == "activate" || resume == "recovered activate" {
				updated, err := f.propagator.Activate(ctx, plan)
				require.NoError(t, err)
				require.Equal(t, 2, updated)
			} else {
				require.NoError(t, f.propagator.Restore(ctx, plan, true))
			}
			require.Equal(t, "RUNNING", f.status("pause-it-running"))
			require.Equal(t, "STOPPED", f.status("pause-it-stopped"))
		})
	}
}

func TestPausedJobRefusesStartAndStop(t *testing.T) {
	f := newPauseFixture(t)
	f.addJob("pause-it-running", "RUNNING")
	f.pause("pause-it-1")
	for _, status := range []entity.InferenceIngestionJobStatus{"RUNNING", "STOPPED"} {
		require.EqualError(t, f.commands.UpdateInferenceIngestionJobStatus(pauseTenant, "pause-it-running", status), apiError.InferenceIngestionJobPausedForDeploy)
	}
	require.EqualError(t, f.commands.UpdateInferenceIngestionJobStatus(pauseTenant, "pause-it-running", entity.InferenceIngestionJobStatusPausedForDeploy), apiError.InvalidPayload)
	require.EqualError(t, f.commands.UpdateInferenceIngestionJobStatus(pauseTenant, "pause-it-none", "RUNNING"), apiError.MissingRecord)

	// An interrupted deployment left the pause: the next one takes it over
	// with the status from before the first.
	var seenAt time.Time
	require.NoError(t, f.db.Get(&seenAt, `SELECT updated_at FROM ingestion_jobs WHERE id = 'pause-it-running'`))
	plan := f.pause("pause-it-2")
	require.Equal(t, entity.InferenceIngestionJobStatusRunning, plan.Jobs[0].Status)
	// A release decided before that takeover loses.
	require.EqualError(t, f.commands.ReleasePausedInferenceIngestionJob(pauseTenant, "pause-it-running", "STOPPED", seenAt), apiError.InferenceIngestionJobPausedForDeploy)
	require.NoError(t, f.db.Get(&seenAt, `SELECT updated_at FROM ingestion_jobs WHERE id = 'pause-it-running'`))
	require.NoError(t, f.commands.ReleasePausedInferenceIngestionJob(pauseTenant, "pause-it-running", "STOPPED", seenAt))
	require.Equal(t, "STOPPED", f.status("pause-it-running"))
	require.NoError(t, f.commands.UpdateInferenceIngestionJobStatus(pauseTenant, "pause-it-running", "RUNNING"))
	require.Equal(t, "RUNNING", f.status("pause-it-running"))
}

// The harm: an administrator of one tenant started, stopped or released the
// jobs of another by their id.
func TestAnotherTenantCannotStartStopOrReleaseAJob(t *testing.T) {
	f := newPauseFixture(t)
	f.addJob("pause-it-running", "RUNNING")
	require.EqualError(t, f.commands.UpdateInferenceIngestionJobStatus("other-tenant", "pause-it-running", "STOPPED"), apiError.MissingRecord)
	require.Equal(t, "RUNNING", f.status("pause-it-running"))
	f.pause("pause-it-1")
	require.EqualError(t, f.commands.UpdateInferenceIngestionJobStatus("other-tenant", "pause-it-running", "STOPPED"), apiError.MissingRecord,
		"the pause of another tenant's job is not told")
	var seenAt time.Time
	require.NoError(t, f.db.Get(&seenAt, `SELECT updated_at FROM ingestion_jobs WHERE id = 'pause-it-running'`))
	require.Error(t, f.commands.ReleasePausedInferenceIngestionJob("other-tenant", "pause-it-running", "STOPPED", seenAt))
	require.Equal(t, "PAUSED_FOR_DEPLOY", f.status("pause-it-running"))
}

// The harm: update and remove took any job id, whatever its tenant.
func TestAnotherTenantCannotUpdateOrDeleteAJob(t *testing.T) {
	f := newPauseFixture(t)
	f.addJob("pause-it-running", "RUNNING")
	update := repositoryTypes.UpdateInferenceIngestionJob{ID: "pause-it-running", TenantID: "other-tenant", Modalities: []string{"CT"}, StabilityMinutes: 5}
	require.EqualError(t, f.commands.UpdateInferenceIngestionJob(update), apiError.MissingRecord)
	require.EqualError(t, f.commands.DeleteInferenceIngestionJob("other-tenant", "pause-it-running"), apiError.MissingRecord)
	modality := func() (value string) {
		require.NoError(t, f.db.Get(&value, `SELECT modalities[1] FROM ingestion_jobs WHERE id = 'pause-it-running'`))
		return value
	}
	require.Equal(t, "US", modality())
	update.TenantID = pauseTenant
	require.NoError(t, f.commands.UpdateInferenceIngestionJob(update))
	require.Equal(t, "CT", modality())
	require.NoError(t, f.commands.DeleteInferenceIngestionJob(pauseTenant, "pause-it-running"))
	require.EqualError(t, f.commands.DeleteInferenceIngestionJob(pauseTenant, "pause-it-running"), apiError.MissingRecord)
}

// The harm: a job deleted during the pause made the resume of the others fail.
func TestDeletingAPausedJobIsRefusedUntilTheResume(t *testing.T) {
	f := newPauseFixture(t)
	f.addJob("pause-it-running", "RUNNING")
	f.addJob("pause-it-stopped", "STOPPED")
	plan := f.pause("pause-it-1")
	for _, id := range []string{"pause-it-running", "pause-it-stopped"} {
		require.EqualError(t, f.commands.DeleteInferenceIngestionJob(pauseTenant, id), apiError.InferenceIngestionJobPausedForDeploy)
	}
	updated, err := f.propagator.Activate(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, 2, updated)
	require.NoError(t, f.commands.DeleteInferenceIngestionJob(pauseTenant, "pause-it-running"))
}

// A pause made before migration 000029 left the jobs STOPPED.
func TestResumeOfAPauseMadeBeforeThePausedStatus(t *testing.T) {
	f := newPauseFixture(t)
	f.addJob("pause-it-running", "RUNNING")
	f.pause("pause-it-1")
	_, err := f.db.Exec(`WITH stopped AS (UPDATE ingestion_jobs SET status = 'STOPPED', paused_from_status = NULL WHERE id = 'pause-it-running')
		UPDATE model_deployment_ingestion_pauses SET paused_at = CURRENT_TIMESTAMP WHERE operation_id = 'pause-it-1'`)
	require.NoError(t, err)
	plan, err := f.propagator.LoadPaused(context.Background(), "pause-it-1")
	require.NoError(t, err)
	require.NoError(t, f.propagator.Restore(context.Background(), plan, true))
	require.Equal(t, "RUNNING", f.status("pause-it-running"))
}

// A statement that forgets the pause is refused by the database.
func TestDatabaseRefusesToEndAPauseByStatusAlone(t *testing.T) {
	f := newPauseFixture(t)
	f.addJob("pause-it-running", "RUNNING")
	_, err := f.db.Exec(`UPDATE ingestion_jobs SET status = 'PAUSED_FOR_DEPLOY' WHERE id = 'pause-it-running'`)
	require.Error(t, err, "a pause must keep the status to restore")
	f.pause("pause-it-1")
	for _, status := range []string{"RUNNING", "STOPPED"} {
		_, err = f.db.Exec(`UPDATE ingestion_jobs SET status = $1 WHERE id = 'pause-it-running'`, status)
		require.Error(t, err)
	}
}

func TestHasRunningJobsSeesWhatTheDeploymentWouldPause(t *testing.T) {
	f := newPauseFixture(t)
	request := propagationRequest()
	request.TenantID = pauseTenant
	check := func(want bool) {
		t.Helper()
		running, err := f.propagator.HasRunningJobs(context.Background(), request)
		require.NoError(t, err)
		require.Equal(t, want, running)
	}
	check(false)
	f.addJob("pause-it-stopped", entity.InferenceIngestionJobStatusStopped)
	check(false)
	f.addJob("pause-it-running", entity.InferenceIngestionJobStatusRunning)
	check(true)
	f.pause("pause-it-op") // left paused by an interrupted deployment
	check(true)
	request.TenantID = "another-tenant"
	check(false)
}

// The harm: a deployment that ended with its running jobs still paused left
// its snapshot behind for good, and the snapshot kept the automatic cleanup
// from ever removing the old container it names.
func TestNextDeploymentDropsTheSnapshotOfAPauseNobodyEnds(t *testing.T) {
	f := newPauseFixture(t)
	ctx := context.Background()
	f.addJob("pause-it-running", "RUNNING")
	inUse := func(container string) (used bool) {
		require.NoError(t, f.db.Get(&used, predecessorInUse, container, container))
		return used
	}
	snapshots := func() (ids []string) {
		require.NoError(t, f.db.Select(&ids, `SELECT operation_id FROM model_deployment_ingestion_pauses
			WHERE operation_id LIKE 'pause-it-%' ORDER BY operation_id`))
		return ids
	}

	// The first deployment rolls back while its candidate is still computing:
	// the job stays paused and the snapshot is never consumed.
	f.pause("pause-it-1")
	// A pause of another registration of the tenant belongs to its own deployment.
	_, err := f.db.Exec(`INSERT INTO model_deployment_ingestion_pauses (operation_id, snapshot) VALUES ('pause-it-other',
		jsonb_build_object('OperationID', 'pause-it-other', 'TenantID', CAST($1 AS text), 'RegistrationID', 'registration-2', 'Jobs', jsonb_build_array()))`, pauseTenant)
	require.NoError(t, err)

	// The next deployment of the model takes the job over with the status it
	// had before the first, and drops the first one's snapshot.
	plan := f.pause("pause-it-2")
	require.Equal(t, entity.InferenceIngestionJobStatusRunning, plan.Jobs[0].Status)
	require.Equal(t, []string{"pause-it-2", "pause-it-other"}, snapshots())
	require.True(t, inUse("old-container"), "the job still points at the old container")

	updated, err := f.propagator.Activate(ctx, plan)
	require.NoError(t, err)
	require.Equal(t, 1, updated)
	require.Equal(t, "RUNNING", f.status("pause-it-running"))
	require.Equal(t, []string{"pause-it-other"}, snapshots())
	require.False(t, inUse("old-container"), "nothing refers to the old container any more")
}

// The harm: a rollback that could not resume a running job left every linked
// job paused, the stopped ones too. And the rollback of the next deployment
// started the job the first had left paused, against a container that was
// still closed or was no longer the registered one.
func TestRollbackGivesJobsBackAsTheDeploymentFoundThem(t *testing.T) {
	f := newPauseFixture(t)
	ctx := context.Background()
	f.addJob("pause-it-running", "RUNNING")
	f.addJob("pause-it-stopped", "STOPPED")
	pausedFrom := func() (from string) {
		require.NoError(t, f.db.Get(&from, `SELECT COALESCE(CAST(paused_from_status AS text), '') FROM ingestion_jobs WHERE id = 'pause-it-running'`))
		return from
	}
	records := func() (count int) {
		require.NoError(t, f.db.Get(&count, `SELECT count(*) FROM model_deployment_ingestion_pauses WHERE operation_id LIKE 'pause-it-%'`))
		return count
	}

	// The first deployment rolls back while the old container does not admit
	// requests: the stopped job is given back, the running one stays paused.
	require.NoError(t, f.propagator.Restore(ctx, f.pause("pause-it-1"), false))
	require.Equal(t, "PAUSED_FOR_DEPLOY", f.status("pause-it-running"))
	require.Equal(t, "RUNNING", pausedFrom())
	require.Equal(t, "STOPPED", f.status("pause-it-stopped"))
	require.NoError(t, f.commands.DeleteInferenceIngestionJob(pauseTenant, "pause-it-stopped"), "a stopped job is not held by the pause")
	require.Zero(t, records(), "the rollback consumed its record")

	// The next deployment takes the paused job over with the status from
	// before the first. It fails before it closes anything, and after a
	// restart: the job is given back paused.
	second := f.pause("pause-it-2")
	require.Equal(t, entity.InferenceIngestionJobStatusRunning, second.Jobs[0].Status)
	require.True(t, second.Jobs[0].Paused)
	second, err := f.propagator.LoadPaused(ctx, "pause-it-2")
	require.NoError(t, err)
	require.NoError(t, f.propagator.Restore(ctx, second, true))
	require.Equal(t, "PAUSED_FOR_DEPLOY", f.status("pause-it-running"))
	require.Equal(t, "RUNNING", pausedFrom())
	require.Zero(t, records())

	// A deployment that succeeds resumes it on the new container.
	updated, err := f.propagator.Activate(ctx, f.pause("pause-it-3"))
	require.NoError(t, err)
	require.Equal(t, 1, updated)
	require.Equal(t, "RUNNING", f.status("pause-it-running"))
	var container string
	require.NoError(t, f.db.Get(&container, `SELECT container_id FROM ingestion_jobs WHERE id = 'pause-it-running'`))
	require.Equal(t, "new-container", container)
}

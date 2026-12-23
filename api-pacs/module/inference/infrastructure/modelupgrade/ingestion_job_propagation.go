package modelupgrade

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"

	postgresTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

type IngestionJobPropagationRequest struct {
	OperationID    string
	RequireRefresh bool
	TenantID       string
	RegistrationID string
	Previous       *entity.InferenceModelDeployment
	Target         entity.InferenceModelDeployment
}

type ingestionJobPropagationSnapshot struct {
	UpdatedAt    time.Time                          `db:"updated_at" json:"-"`
	ID           string                             `db:"id"`
	TenantID     string                             `db:"tenant_id"`
	ContainerID  string                             `db:"container_id"`
	ModelID      string                             `db:"model_id"`
	ModelVersion string                             `db:"model_version"`
	Status       entity.InferenceIngestionJobStatus `db:"status"`
	// Paused: an earlier deployment had left the job paused when this one
	// took it over. Status is then the status from before that pause.
	Paused bool `db:"paused"`
}

type IngestionJobPropagationPlan struct {
	OperationID    string
	RequireRefresh bool
	PausedAt       time.Time `json:"-"`
	TenantID       string
	RegistrationID string
	Target         entity.InferenceModelDeployment
	Jobs           []ingestionJobPropagationSnapshot
}

type IngestionJobPropagatorConfig struct {
	PollInterval time.Duration
}

type IngestionJobPropagator struct {
	database     postgresTypes.PostgresSQLDBHandlerInterface
	pollInterval time.Duration
}

const activateIngestionJobs = `UPDATE ingestion_jobs AS job
		SET container_id = :container_id,
			model_id = :registration_id,
			model_version = :model_version,
			status = CASE WHEN job.id = ANY(:running_ids)
				THEN CAST(:running_status AS inference_ingestion_job_status)
				ELSE CAST(:stopped_status AS inference_ingestion_job_status) END,
			paused_from_status = NULL,
			updated_at = CURRENT_TIMESTAMP
		WHERE job.tenant_id = :tenant_id
			AND job.id = ANY(:job_ids)
			AND job.status <> :running_status
			AND NOT EXISTS (
				SELECT 1 FROM ingestion_candidates AS candidate
				WHERE candidate.ingestion_job_id = job.id
					AND candidate.processing_status IN (:candidate_queued_status, :candidate_running_status)
			)
			AND NOT EXISTS (
				SELECT 1 FROM ingestion_processing_jobs AS processing
				JOIN ingestion_candidates AS candidate ON candidate.id = processing.candidate_id
				WHERE candidate.ingestion_job_id = job.id
					AND processing.status IN (:processing_pending_status, :processing_queued_status, :processing_running_status)
			)`

func NewIngestionJobPropagator(
	database postgresTypes.PostgresSQLDBHandlerInterface,
	config IngestionJobPropagatorConfig,
) (*IngestionJobPropagator, error) {
	if database == nil {
		return nil, errors.New("ingestion job propagation database is required")
	}
	if config.PollInterval <= 0 {
		config.PollInterval = 250 * time.Millisecond
	}
	return &IngestionJobPropagator{database: database, pollInterval: config.PollInterval}, nil
}

const linkedIngestionJobs = `tenant_id = :tenant_id
			AND (model_id = :registration_id
				OR container_id = :previous_container_id
				OR (:previous_artifact_id <> '' AND model_id = :previous_artifact_id))`

// HasRunningJobs reports whether PrepareAndDrain would pause a running job.
func (propagator *IngestionJobPropagator) HasRunningJobs(ctx context.Context, request IngestionJobPropagationRequest) (bool, error) {
	containerID, artifactID := "", ""
	if request.Previous != nil {
		containerID = strings.TrimSpace(request.Previous.ContainerID)
		artifactID = strings.TrimSpace(request.Previous.ArtifactModelID)
	}
	tx, err := propagator.database.Begin()
	if err != nil {
		return false, errors.New(apiError.DatabaseError)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := sqlx.NamedQueryContext(ctx, tx, `SELECT id FROM ingestion_jobs
		WHERE `+linkedIngestionJobs+` AND COALESCE(paused_from_status, status) = :running_status LIMIT 1`, map[string]interface{}{
		"tenant_id": strings.TrimSpace(request.TenantID), "registration_id": strings.TrimSpace(request.RegistrationID),
		"previous_container_id": containerID, "previous_artifact_id": artifactID,
		"running_status": entity.InferenceIngestionJobStatusRunning,
	})
	if err != nil {
		return false, errors.New(apiError.DatabaseError)
	}
	defer rows.Close()
	running := rows.Next()
	if rows.Err() != nil {
		return false, errors.New(apiError.DatabaseError)
	}
	return running, nil
}

func (propagator *IngestionJobPropagator) PrepareAndDrain(
	ctx context.Context,
	request IngestionJobPropagationRequest,
) (*IngestionJobPropagationPlan, error) {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.RegistrationID = strings.TrimSpace(request.RegistrationID)
	request.Target.ContainerID = strings.TrimSpace(request.Target.ContainerID)
	request.Target.ModelVersion = strings.TrimSpace(request.Target.ModelVersion)
	if request.TenantID == "" || request.RegistrationID == "" ||
		request.Target.ContainerID == "" || request.Target.ModelVersion == "" {
		return nil, errors.New(apiError.InvalidPayload)
	}

	previousContainerID, previousArtifactID := "", ""
	if request.Previous != nil {
		previousContainerID = strings.TrimSpace(request.Previous.ContainerID)
		previousArtifactID = strings.TrimSpace(request.Previous.ArtifactModelID)
	}
	tx, err := propagator.database.Begin()
	if err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	defer func() { _ = tx.Rollback() }()

	// A job still paused here was left by an earlier deployment (one
	// deployment runs per model): it keeps the status it had before that one.
	const selectLinked = `SELECT id, tenant_id, container_id, model_id, model_version,
			COALESCE(paused_from_status, status) AS status, paused_from_status IS NOT NULL AS paused
		FROM ingestion_jobs
		WHERE ` + linkedIngestionJobs + `
		ORDER BY id
		FOR UPDATE`
	rows, err := sqlx.NamedQueryContext(ctx, tx, selectLinked, map[string]interface{}{
		"tenant_id": request.TenantID, "registration_id": request.RegistrationID,
		"previous_container_id": previousContainerID, "previous_artifact_id": previousArtifactID,
	})
	if err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	var jobs []ingestionJobPropagationSnapshot
	for rows.Next() {
		var job ingestionJobPropagationSnapshot
		if err = rows.StructScan(&job); err != nil {
			_ = rows.Close()
			return nil, errors.New(apiError.DatabaseError)
		}
		jobs = append(jobs, job)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, errors.New(apiError.DatabaseError)
	}
	if err = rows.Close(); err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	plan := &IngestionJobPropagationPlan{
		OperationID: request.OperationID, RequireRefresh: request.RequireRefresh,
		TenantID: request.TenantID, RegistrationID: request.RegistrationID,
		Target: request.Target, Jobs: jobs,
	}
	if err = dropSupersededPauses(ctx, tx, plan); err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		if err = tx.Commit(); err != nil {
			return nil, errors.New(apiError.DatabaseError)
		}
		return plan, nil
	}
	if err = savePause(ctx, tx, plan); err != nil {
		return nil, err
	}
	jobIDs := propagationJobIDs(jobs)
	result, err := tx.NamedExecContext(ctx, `UPDATE ingestion_jobs
		SET status = :paused_status, paused_from_status = COALESCE(paused_from_status, status),
			updated_at = CURRENT_TIMESTAMP
		WHERE tenant_id = :tenant_id AND id = ANY(:job_ids)`, map[string]interface{}{
		"tenant_id": request.TenantID, "job_ids": pq.Array(jobIDs),
		"paused_status": entity.InferenceIngestionJobStatusPausedForDeploy,
	})
	if err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != int64(len(jobs)) {
		return nil, errors.New(apiError.InferenceIngestionJobUpgradeConflict)
	}
	if err = tx.Commit(); err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}

	if err = propagator.waitUntilDrained(ctx, jobIDs); err != nil {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		restoreErr := propagator.Restore(rollbackCtx, plan, true)
		cancel()
		return nil, errors.Join(err, restoreErr)
	}
	log.Printf(
		"[model-deployment] event=ingestion_jobs_drained tenant_id=%s model_id=%s jobs=%d",
		request.TenantID, request.RegistrationID, len(jobs),
	)
	return plan, nil
}

func (propagator *IngestionJobPropagator) Activate(
	ctx context.Context,
	plan *IngestionJobPropagationPlan,
) (int, error) {
	if plan == nil || len(plan.Jobs) == 0 {
		return 0, nil
	}
	tx, err := propagator.database.Begin()
	if err != nil {
		return 0, errors.New(apiError.DatabaseError)
	}
	defer func() { _ = tx.Rollback() }()
	if err = claimPause(ctx, tx, plan); err != nil {
		return 0, err
	}
	if err = lockAndVerifyPropagationJobs(ctx, tx, plan); err != nil {
		return 0, err
	}
	jobIDs := propagationJobIDs(plan.Jobs)
	runningIDs := propagationRunningJobIDs(plan.Jobs)
	result, err := tx.NamedExecContext(ctx, activateIngestionJobs, map[string]interface{}{
		"tenant_id": plan.TenantID, "job_ids": pq.Array(jobIDs), "running_ids": pq.Array(runningIDs),
		"container_id": plan.Target.ContainerID, "registration_id": plan.RegistrationID,
		"model_version":             plan.Target.ModelVersion,
		"running_status":            entity.InferenceIngestionJobStatusRunning,
		"stopped_status":            entity.InferenceIngestionJobStatusStopped,
		"candidate_queued_status":   entity.InferenceIngestionCandidateProcessingStatusQueued,
		"candidate_running_status":  entity.InferenceIngestionCandidateProcessingStatusRunning,
		"processing_pending_status": entity.InferenceIngestionProcessingJobStatusPending,
		"processing_queued_status":  entity.InferenceIngestionProcessingJobStatusQueued,
		"processing_running_status": entity.InferenceIngestionProcessingJobStatusRunning,
	})
	if err != nil {
		return 0, errors.New(apiError.DatabaseError)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != int64(len(plan.Jobs)) {
		return 0, errors.New(apiError.InferenceIngestionJobUpgradeConflict)
	}
	if err = tx.Commit(); err != nil {
		return 0, errors.New(apiError.DatabaseError)
	}
	log.Printf(
		"[model-deployment] event=ingestion_jobs_propagated tenant_id=%s model_id=%s version=%s jobs=%d resumed=%d",
		plan.TenantID, plan.RegistrationID, plan.Target.ModelVersion, len(plan.Jobs), len(runningIDs),
	)
	return len(plan.Jobs), nil
}

// Restore gives the jobs back the routing and status they had before the
// pause and consumes its record. A job that was RUNNING stays paused, with
// that status kept for whoever ends the pause, in two cases: resumeRunning is
// false, because the container it sends studies to does not admit requests;
// or an earlier deployment had already left it paused, and a deployment that
// fails gives a job back as it found it. Such a job is resumed by an
// administrator or by the next deployment that succeeds.
func (propagator *IngestionJobPropagator) Restore(
	ctx context.Context,
	plan *IngestionJobPropagationPlan,
	resumeRunning bool,
) error {
	if plan == nil || len(plan.Jobs) == 0 {
		return nil
	}
	tx, err := propagator.database.Begin()
	if err != nil {
		return errors.New(apiError.DatabaseError)
	}
	defer func() { _ = tx.Rollback() }()
	if err = claimPause(ctx, tx, plan); err != nil {
		return err
	}
	if err = lockAndVerifyPropagationJobs(ctx, tx, plan); err != nil {
		return err
	}
	leftPaused := 0
	for _, job := range plan.Jobs {
		status, pausedFrom := job.Status, interface{}(nil)
		if job.Status == entity.InferenceIngestionJobStatusRunning && (job.Paused || !resumeRunning) {
			status, pausedFrom = entity.InferenceIngestionJobStatusPausedForDeploy, job.Status
			leftPaused++
		}
		result, updateErr := tx.NamedExecContext(ctx, `UPDATE ingestion_jobs
			SET container_id = :container_id, model_id = :model_id, model_version = :model_version,
				status = :status, paused_from_status = :paused_from_status, updated_at = CURRENT_TIMESTAMP
			WHERE id = :id AND tenant_id = :tenant_id
				AND container_id = :container_id AND model_id = :model_id AND model_version = :model_version
				AND status <> :running_status`, map[string]interface{}{
			"id": job.ID, "tenant_id": job.TenantID, "container_id": job.ContainerID,
			"model_id": job.ModelID, "model_version": job.ModelVersion,
			"status": status, "paused_from_status": pausedFrom,
			"running_status": entity.InferenceIngestionJobStatusRunning,
		})
		if updateErr != nil {
			return errors.New(apiError.DatabaseError)
		}
		updated, rowsErr := result.RowsAffected()
		if rowsErr != nil || updated != 1 {
			return errors.New(apiError.InferenceIngestionJobUpgradeConflict)
		}
	}
	if err = tx.Commit(); err != nil {
		return errors.New(apiError.DatabaseError)
	}
	if leftPaused > 0 {
		log.Printf("[model-deployment] event=ingestion_jobs_left_paused deployment_id=%s tenant_id=%s model_id=%s jobs=%d resume_running=%t",
			plan.OperationID, plan.TenantID, plan.RegistrationID, leftPaused, resumeRunning)
	}
	return nil
}

func (propagator *IngestionJobPropagator) waitUntilDrained(ctx context.Context, jobIDs []string) error {
	ticker := time.NewTicker(propagator.pollInterval)
	defer ticker.Stop()
	for {
		active, err := propagator.hasActiveWork(jobIDs)
		if err != nil {
			return err
		}
		if !active {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("drain linked ingestion jobs: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (propagator *IngestionJobPropagator) hasActiveWork(jobIDs []string) (bool, error) {
	var result struct {
		Active bool `db:"active"`
	}
	err := propagator.database.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM ingestion_candidates AS candidate
		WHERE candidate.ingestion_job_id = ANY(:job_ids)
			AND candidate.processing_status IN (:candidate_queued_status, :candidate_running_status)
		UNION ALL
		SELECT 1 FROM ingestion_processing_jobs AS processing
		JOIN ingestion_candidates AS candidate ON candidate.id = processing.candidate_id
		WHERE candidate.ingestion_job_id = ANY(:job_ids)
			AND processing.status IN (:processing_pending_status, :processing_queued_status, :processing_running_status)
	) AS active`, map[string]interface{}{
		"job_ids":                   pq.Array(jobIDs),
		"candidate_queued_status":   entity.InferenceIngestionCandidateProcessingStatusQueued,
		"candidate_running_status":  entity.InferenceIngestionCandidateProcessingStatusRunning,
		"processing_pending_status": entity.InferenceIngestionProcessingJobStatusPending,
		"processing_queued_status":  entity.InferenceIngestionProcessingJobStatusQueued,
		"processing_running_status": entity.InferenceIngestionProcessingJobStatusRunning,
	}, &result)
	if err != nil {
		return false, errors.New(apiError.DatabaseError)
	}
	return result.Active, nil
}

func lockAndVerifyPropagationJobs(ctx context.Context, tx *sqlx.Tx, plan *IngestionJobPropagationPlan) error {
	rows, err := sqlx.NamedQueryContext(ctx, tx, `SELECT id, tenant_id, container_id, model_id, model_version, status, updated_at
		FROM ingestion_jobs WHERE tenant_id = :tenant_id AND id = ANY(:job_ids)
		ORDER BY id FOR UPDATE`, map[string]interface{}{
		"tenant_id": plan.TenantID, "job_ids": pq.Array(propagationJobIDs(plan.Jobs)),
	})
	if err != nil {
		return errors.New(apiError.DatabaseError)
	}
	defer rows.Close()
	current := make(map[string]ingestionJobPropagationSnapshot, len(plan.Jobs))
	for rows.Next() {
		var job ingestionJobPropagationSnapshot
		if err = rows.StructScan(&job); err != nil {
			return errors.New(apiError.DatabaseError)
		}
		current[job.ID] = job
	}
	if err = rows.Err(); err != nil {
		return errors.New(apiError.DatabaseError)
	}
	if len(current) != len(plan.Jobs) {
		return errors.New(apiError.InferenceIngestionJobUpgradeConflict)
	}
	for _, expected := range plan.Jobs {
		actual := current[expected.ID]
		if actual.TenantID != expected.TenantID || actual.ContainerID != expected.ContainerID ||
			actual.ModelID != expected.ModelID || actual.ModelVersion != expected.ModelVersion ||
			!stillPaused(plan, actual) {
			return errors.New(apiError.InferenceIngestionJobUpgradeConflict)
		}
	}
	return nil
}

// stillPaused reports whether a job is as this pause left it. The status says
// so by itself. A pause made before PAUSED_FOR_DEPLOY existed (migration
// 000029) left the job STOPPED: it must not have been written since.
func stillPaused(plan *IngestionJobPropagationPlan, job ingestionJobPropagationSnapshot) bool {
	if job.Status == entity.InferenceIngestionJobStatusStopped {
		return !plan.PausedAt.IsZero() && job.UpdatedAt.Equal(plan.PausedAt)
	}
	return job.Status == entity.InferenceIngestionJobStatusPausedForDeploy
}

func propagationJobIDs(jobs []ingestionJobPropagationSnapshot) []string {
	ids := make([]string, 0, len(jobs))
	for _, job := range jobs {
		ids = append(ids, job.ID)
	}
	return ids
}

func propagationRunningJobIDs(jobs []ingestionJobPropagationSnapshot) []string {
	ids := make([]string, 0, len(jobs))
	for _, job := range jobs {
		if job.Status == entity.InferenceIngestionJobStatusRunning {
			ids = append(ids, job.ID)
		}
	}
	return ids
}

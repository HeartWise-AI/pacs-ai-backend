package modelupgrade

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	docker "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// The snapshot and the job updates commit together. Only operation-managed
// upgrades pause jobs. There must be a durable owner before we stop any job.
func savePause(ctx context.Context, tx *sqlx.Tx, plan *IngestionJobPropagationPlan) error {
	if plan.OperationID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	payload, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_deployment_ingestion_pauses (operation_id, snapshot)
		VALUES ($1, $2)`, plan.OperationID, string(payload))
	if err != nil {
		return errors.New(apiError.DatabaseError)
	}
	return nil
}

// Consume the snapshot inside Activate or Restore. A conflict rolls back
// the deletion too. A repeated recovery cannot update jobs a second time.
func claimPause(ctx context.Context, tx *sqlx.Tx, plan *IngestionJobPropagationPlan) error {
	result, err := tx.ExecContext(ctx, `DELETE FROM model_deployment_ingestion_pauses WHERE operation_id = $1`, plan.OperationID)
	if err != nil {
		return errors.New(apiError.DatabaseError)
	}
	if count, err := result.RowsAffected(); err != nil || count != 1 {
		return errors.New(apiError.InferenceIngestionJobUpgradeConflict)
	}
	return nil
}

func (p *IngestionJobPropagator) LoadPaused(ctx context.Context, id string) (*IngestionJobPropagationPlan, error) {
	tx, err := p.database.Begin()
	if err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	defer tx.Rollback()
	var raw []byte
	var paused time.Time
	err = tx.QueryRowContext(ctx, `SELECT snapshot, paused_at FROM model_deployment_ingestion_pauses WHERE operation_id = $1`, id).Scan(&raw, &paused)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	var plan IngestionJobPropagationPlan
	if json.Unmarshal(raw, &plan) != nil || plan.OperationID != id || len(plan.Jobs) == 0 || paused.IsZero() {
		return nil, errors.New(apiError.InferenceIngestionJobUpgradeConflict)
	}
	// PostgreSQL CURRENT_TIMESTAMP is shared by the journal insert and
	// pause update. Reject even an edit that restored the original routing.
	plan.PausedAt = paused
	return &plan, nil
}

func (c *UpgradeCoordinator) confirmLinkedDeployment(ctx context.Context, tenantID, modelID string, d entity.InferenceModelDeployment) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := c.config.ConfirmDeployment(ctx, entity.ActiveDeployment{
		TenantID: tenantID, RegistrationID: modelID, State: "READY",
		ModelName: d.ModelName, ModelVersion: d.ModelVersion,
		CatalogVersionID: d.CatalogVersionID, ImageDigest: d.ImageDigest,
		ContainerID: d.ContainerID, LocalImageID: d.LocalImageID,
		ActivationID: d.ActivationID, ActivationSeq: d.ActivationSeq,
		OperationID: d.OperationID, Generation: d.Generation,
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

// RecoverIngestion never replays Docker stages. The operation lock is held
// until the caller records the terminal state. Only a verified source or the
// exact staged target may authorize writes to the paused set.
func (c *UpgradeCoordinator) RecoverIngestion(ctx context.Context, op entity.InferenceModelDeploymentOperation) (int, error) {
	plan, err := c.ingestionJobs.LoadPaused(ctx, op.ID)
	if err != nil || plan == nil {
		return 0, err
	}
	conflict := errors.New(apiError.InferenceIngestionJobUpgradeConflict)
	if plan.TenantID != op.TenantID || plan.RegistrationID != op.ModelID || plan.Target.ContainerID == op.Source.ContainerID ||
		(plan.RequireRefresh && c.config.ConfirmDeployment == nil) {
		return 0, conflict
	}
	for _, job := range plan.Jobs {
		if job.TenantID != op.TenantID || job.ID == "" ||
			(job.Status != entity.InferenceIngestionJobStatusRunning && job.Status != entity.InferenceIngestionJobStatusStopped) {
			return 0, conflict
		}
	}

	model, err := c.models.SelectInferenceModelByID(ctx, op.ModelID)
	if err != nil || model.TenantID != op.TenantID || model.ID != op.ModelID {
		return 0, conflict
	}
	d := op.Source
	switched := model.ContainerID == plan.Target.ContainerID
	if switched {
		if op.Stage != UpgradeStageActivate {
			return 0, conflict
		}
		d = plan.Target
	}
	if !fullDockerID.MatchString(d.ContainerID) || model.ContainerID != d.ContainerID || model.DockerImage != d.ImageReference {
		return 0, conflict
	}
	info, err := c.docker.GetContainerInfo(ctx, d.ContainerID)
	if err != nil || info.ID != d.ContainerID || info.ImageID == "" || info.Lifecycle != docker.LifecycleRunning {
		return 0, conflict
	}
	if current := model.Deployment; current != nil {
		if d.ModelVersion == "" || d.LocalImageID != info.ImageID || current.ContainerID != d.ContainerID ||
			current.ImageReference != d.ImageReference || current.LocalImageID != d.LocalImageID || current.ImageDigest != d.ImageDigest ||
			current.ModelName != d.ModelName || current.ModelVersion != d.ModelVersion || current.CatalogVersionID != d.CatalogVersionID ||
			current.ArtifactModelID != d.ArtifactModelID {
			return 0, conflict
		}
		// plan.Target / op.Source were snapshotted before the registration swap
		// minted activation identity. Confirm against the live committed fields.
		d.ActivationID = current.ActivationID
		d.ActivationSeq = current.ActivationSeq
		d.OperationID = current.OperationID
		d.Generation = current.Generation
		d.RestoredFromActivationID = current.RestoredFromActivationID
		d.DeployedAt = current.DeployedAt
	} else {
		// A legacy source has no deployment snapshot. Verify the original
		// immutable container and its runtime version before restoring jobs.
		if switched || d.LocalImageID != "" || d.ModelVersion != "" {
			return 0, conflict
		}
		meta, err := c.api.GetModelInfo(ctx, strings.TrimPrefix(info.Name, "/"))
		if err != nil || !meta.Success || meta.Data.Version == "" || meta.Data.ModelName == "" {
			return 0, conflict
		}
		d.LocalImageID, d.ModelName, d.ModelVersion = info.ImageID, meta.Data.ModelName, meta.Data.Version
	}
	if !switched {
		for _, job := range plan.Jobs {
			if job.ContainerID != d.ContainerID || job.ModelVersion != d.ModelVersion {
				return 0, conflict
			}
		}
	}
	if c.config.ConfirmDeployment != nil {
		if err := c.confirmLinkedDeployment(ctx, op.TenantID, op.ModelID, d); err != nil {
			return 0, err
		}
	}
	if switched {
		return c.ingestionJobs.Activate(ctx, plan)
	}
	if err := c.ingestionJobs.Restore(ctx, plan); err != nil {
		return 0, err
	}
	return len(plan.Jobs), nil
}

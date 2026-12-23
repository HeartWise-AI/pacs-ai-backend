package modelupgrade

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/jmoiron/sqlx"

	docker "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/module/inference/domain/entity"
)

// The retirement path deliberately has no force-remove or volume API.
type PredecessorRetention struct {
	Age    time.Duration
	DB     *sqlx.DB
	Models UpgradeModelReader
	Busy   func(context.Context) (bool, error)
	Docker interface {
		GetContainerInfo(context.Context, string) (docker.GetContainerInfoResult, error)
		RemoveStoppedPredecessor(context.Context, string, string, int64) error
	}
}

type predecessorRecord struct {
	Tenant       string    `db:"tenant_id"`
	Model        string    `db:"registration_id"`
	ID           string    `db:"container_id"`
	Image        string    `db:"image_id"`
	StoppedNS    int64     `db:"stopped_ns"`
	Successor    string    `db:"successor_id"`
	SuccessImage string    `db:"successor_image"`
	RecordedAt   time.Time `db:"recorded_at"`
}

func (r *PredecessorRetention) record(ctx context.Context, request UpgradeRequest, old docker.GetContainerInfoResult, active entity.InferenceModelDeployment) error {
	_, err := r.DB.ExecContext(ctx, `INSERT INTO model_deployment_predecessors
		(tenant_id, registration_id, container_id, image_id, stopped_ns, successor_id, successor_image)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		request.TenantID, request.ModelID, old.ID, old.ImageID, old.FinishedAt.UnixNano(), active.ContainerID, active.LocalImageID)
	return err
}

func (r *PredecessorRetention) Run(ctx context.Context) {
	if r.Age <= 0 {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		attempt, cancel := context.WithTimeout(ctx, 2*time.Minute)
		err := r.sweep(attempt, time.Now())
		cancel()
		if err != nil {
			log.Print("[model-deployment] event=predecessor_retirement_pending")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Only successful version switches create records. Never discover candidates
// by listing Docker containers or inferring ownership from names or tags.
func (r *PredecessorRetention) sweep(ctx context.Context, now time.Time) error {
	if r.Age <= 0 {
		return nil
	}
	if busy, err := r.Busy(ctx); err != nil || busy {
		return err
	}
	var records []predecessorRecord
	if err := r.DB.SelectContext(ctx, &records, `SELECT tenant_id, registration_id, container_id, image_id,
		stopped_ns, successor_id, successor_image, recorded_at FROM model_deployment_predecessors`); err != nil {
		return err
	}
	type owner struct{ tenant, model string }
	latest := make(map[owner]predecessorRecord)
	for _, row := range records {
		key := owner{row.Tenant, row.Model}
		if row.RecordedAt.After(latest[key].RecordedAt) {
			latest[key] = row
		}
	}
	var failures []error
	cutoff := now.Add(-r.Age)
	for _, row := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		keep := latest[owner{row.Tenant, row.Model}]
		if row.ID == keep.ID || row.ID == keep.Successor || !row.RecordedAt.Before(keep.RecordedAt) ||
			row.RecordedAt.IsZero() || row.RecordedAt.After(cutoff) || time.Unix(0, row.StoppedNS).After(cutoff) {
			continue
		}
		if err := r.retire(ctx, row, keep); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (row predecessorRecord) matches(info docker.GetContainerInfoResult) bool {
	return fullDockerID.MatchString(row.ID) && info.ID == row.ID && row.Image != "" && info.ImageID == row.Image &&
		info.Lifecycle == docker.LifecycleStopped && row.StoppedNS > 0 && !info.FinishedAt.IsZero() && info.FinishedAt.UnixNano() == row.StoppedNS
}

// predecessorInUse guards stopped jobs as well as running ones, including
// paused jobs awaiting operator review. The snapshot of a pause that no
// deployment will end is dropped by the next deployment of its model (see
// dropSupersededPauses), so it does not hold a container back for good.
const predecessorInUse = `SELECT EXISTS (
		SELECT 1 FROM ingestion_jobs WHERE starts_with($1, lower(trim(container_id)))
			OR lower(ltrim(container_id, '/')) = lower($2)
		UNION ALL
		SELECT 1 FROM model_deployment_ingestion_pauses p
		WHERE p.snapshot->'Target'->>'containerId' = $1 OR EXISTS (
			SELECT 1 FROM jsonb_array_elements(p.snapshot->'Jobs') AS entry WHERE entry->>'ContainerID' = $1
		)
	)`

func (r *PredecessorRetention) retire(ctx context.Context, row, keep predecessorRecord) error {
	if row.Tenant == "" || row.Model == "" || !fullDockerID.MatchString(row.ID) || !fullDockerID.MatchString(row.Successor) ||
		row.ID == row.Successor || row.SuccessImage == "" || !fullDockerID.MatchString(keep.ID) || !fullDockerID.MatchString(keep.Successor) {
		return nil
	}
	rollback, err := r.Docker.GetContainerInfo(ctx, keep.ID)
	if err != nil || !keep.matches(rollback) {
		return err
	}
	active, err := r.Docker.GetContainerInfo(ctx, keep.Successor)
	if err != nil || active.ID != keep.Successor || active.Lifecycle != docker.LifecycleRunning ||
		keep.SuccessImage == "" || active.ImageID != keep.SuccessImage {
		return err
	}
	old, err := r.Docker.GetContainerInfo(ctx, row.ID)
	if errdefs.IsNotFound(err) {
		return r.forget(ctx, row)
	}
	if err != nil || !row.matches(old) {
		return err
	}
	name := strings.TrimPrefix(old.Name, "/")
	models, err := r.Models.ListActiveModelRegistrations(ctx)
	if err != nil {
		return err
	}
	current := false
	for _, model := range models {
		ref := strings.TrimPrefix(strings.TrimSpace(model.ContainerID), "/")
		if ref == "" || strings.HasPrefix(row.ID, strings.ToLower(ref)) || strings.EqualFold(ref, name) ||
			(model.Deployment != nil && model.Deployment.ContainerID == row.ID) {
			return nil
		}
		if model.TenantID == row.Tenant && model.ID == row.Model && model.ContainerID == keep.Successor &&
			model.Deployment != nil && model.Deployment.ContainerID == keep.Successor && model.Deployment.LocalImageID == active.ImageID {
			current = true
		}
	}
	if !current {
		return nil
	}
	var used bool
	if err := r.DB.GetContext(ctx, &used, predecessorInUse, row.ID, name); err != nil || used {
		return err
	}
	// Recheck for deployments just before removal.
	if busy, err := r.Busy(ctx); err != nil || busy {
		return err
	}
	if err := r.Docker.RemoveStoppedPredecessor(ctx, row.ID, row.Image, row.StoppedNS); err != nil {
		return err
	}
	log.Printf("[model-deployment] event=predecessor_retired container=%.12s", row.ID)
	return r.forget(ctx, row)
}

func (r *PredecessorRetention) forget(ctx context.Context, row predecessorRecord) error {
	_, err := r.DB.ExecContext(ctx, `DELETE FROM model_deployment_predecessors WHERE container_id = $1 AND stopped_ns = $2`,
		row.ID, row.StoppedNS)
	return err
}

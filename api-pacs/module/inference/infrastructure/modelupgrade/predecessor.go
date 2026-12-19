package modelupgrade

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/containerd/errdefs"

	docker "api-pacs/infrastructures/providers/sdk/docker/types"
)

var fullDockerID = regexp.MustCompile("^[a-f0-9]{64}$")

// stopPredecessor runs while Upgrade still owns the registration's deployment
// lock. Return only stable warning codes to the operation, never SDK messages.
func (coordinator *UpgradeCoordinator) stopPredecessor(ctx context.Context, request UpgradeRequest, drainedID string, result UpgradeResult) (warning string) {
	defer func() {
		if recover() != nil {
			warning = "cleanup_panic"
		}
	}()
	active := result.Active
	if !fullDockerID.MatchString(drainedID) || !fullDockerID.MatchString(active.ContainerID) ||
		drainedID == active.ContainerID || drainedID != result.Previous.ContainerID {
		return "predecessor_unverified"
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	old, err := coordinator.docker.GetContainerInfo(ctx, drainedID)
	if errdefs.IsNotFound(err) {
		return ""
	}
	if err != nil || old.ID != drainedID {
		return "predecessor_unverified"
	}
	if old.Lifecycle == docker.LifecycleStopped {
		return ""
	}
	if old.Lifecycle != docker.LifecycleRunning {
		return "predecessor_unverified"
	}
	replacement, err := coordinator.docker.GetContainerInfo(ctx, active.ContainerID)
	if err != nil || replacement.ID != active.ContainerID || replacement.Lifecycle != docker.LifecycleRunning ||
		active.LocalImageID == "" || replacement.ImageID != active.LocalImageID {
		return "replacement_unverified"
	}

	// Recheck every tenant immediately before stopping. A registration may
	// have changed after the activation transaction released its locks.
	models, err := coordinator.models.ListActiveModelRegistrations(ctx)
	if err != nil {
		return "registry_unavailable"
	}
	confirmed := false
	for _, model := range models {
		if strings.TrimSpace(model.ContainerID) == drainedID {
			return "predecessor_registered"
		}
		if model.ID == request.ModelID && model.TenantID == request.TenantID && model.ContainerID == active.ContainerID {
			confirmed = true
		}
	}
	if !confirmed {
		return "registration_changed"
	}
	if err := coordinator.docker.StopContainer(ctx, drainedID); err != nil {
		if errdefs.IsNotFound(err) {
			return ""
		}
		return "stop_failed"
	}
	if retention := coordinator.config.Retention; retention != nil && retention.Age > 0 {
		stopped, err := coordinator.docker.GetContainerInfo(ctx, drainedID)
		if errdefs.IsNotFound(err) {
			return ""
		}
		if err != nil || stopped.ID != drainedID || old.ImageID == "" || stopped.ImageID != old.ImageID ||
			stopped.Lifecycle != docker.LifecycleStopped || stopped.FinishedAt.IsZero() {
			return "retention_unverified"
		}
		if err := retention.record(ctx, request, stopped, active); err != nil {
			return "retention_record_failed"
		}
	}
	return ""
}

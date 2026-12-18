package modelupgrade

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"api-pacs/internal/deploymentaudit"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
)

// fencedA5Bridge wires production FencedRecorder into OperationManager tests.
type fencedA5Bridge struct {
	fenced *deploymentaudit.FencedRecorder
	store  *deploymentaudit.MemoryStore
	writes atomic.Int64
}

func newFencedA5Bridge(t *testing.T, gate *medlog.CutoverService, siteID string) *fencedA5Bridge {
	t.Helper()
	store := deploymentaudit.NewMemoryStore()
	return &fencedA5Bridge{
		store: store,
		fenced: &deploymentaudit.FencedRecorder{
			Recorder: &deploymentaudit.Recorder{
				Store:  store,
				SiteID: siteID,
				Now:    func() time.Time { return time.UnixMilli(2000) },
			},
			Gate:      gate,
			Selection: medlog.WriterA5,
		},
	}
}

func (b *fencedA5Bridge) RequireAvailable() error {
	return b.fenced.RequireAvailable()
}

func (b *fencedA5Bridge) RecordTransition(
	ctx context.Context,
	operation entity.InferenceModelDeploymentOperation,
	attr DeploymentAuditAttribution,
) error {
	err := b.fenced.RecordTransition(ctx, operation, deploymentaudit.Attribution{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
	if err == nil {
		b.writes.Add(1)
	}
	return err
}

func (b *fencedA5Bridge) RecordDenied(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	attr DeploymentAuditAttribution,
) error {
	err := b.fenced.RecordDenied(ctx, tenantID, registrationID, reasonCode, deploymentaudit.Attribution{
		RequestingHuman: attr.RequestingHuman, AgentID: attr.AgentID,
		EffectivePrincipal: attr.EffectivePrincipal, ApproverID: attr.ApproverID,
		DelegatedHuman: attr.DelegatedHuman, Origin: attr.Origin,
	})
	if err == nil {
		b.writes.Add(1)
	}
	return err
}

func (b *fencedA5Bridge) RecordUnknownHostChange(
	ctx context.Context,
	tenantID, registrationID, reasonCode string,
	observed entity.InferenceModelDeployment,
) error {
	err := b.fenced.RecordUnknownHostChange(ctx, tenantID, registrationID, reasonCode, deploymentaudit.ArtifactIdentity{
		ContainerID: observed.ContainerID, ImageReference: observed.ImageReference,
		ImageDigest: observed.ImageDigest, CatalogVersionID: observed.CatalogVersionID,
	})
	if err == nil {
		b.writes.Add(1)
	}
	return err
}

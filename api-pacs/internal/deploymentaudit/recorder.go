package deploymentaudit

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// Recorder appends deployment audit events and tracks local outbox health.
type Recorder struct {
	Store  Store
	SiteID string
	Now    func() time.Time
	NewID  func() string

	unavailable atomic.Bool
	mu          sync.Mutex
	lastError   string
}

// Available reports whether local appends are currently succeeding.
func (recorder *Recorder) Available() bool {
	return recorder != nil && recorder.Store != nil && !recorder.unavailable.Load()
}

// LastError returns the most recent local persistence failure.
func (recorder *Recorder) LastError() string {
	if recorder == nil {
		return ""
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	return recorder.lastError
}

func (recorder *Recorder) now() time.Time {
	if recorder.Now != nil {
		return recorder.Now()
	}
	return time.Now().UTC()
}

func (recorder *Recorder) newID() string {
	if recorder.NewID != nil {
		return recorder.NewID()
	}
	return uuid.NewString()
}

func (recorder *Recorder) siteID() string {
	if recorder != nil && strings.TrimSpace(recorder.SiteID) != "" {
		return strings.TrimSpace(recorder.SiteID)
	}
	return SiteID()
}

func (recorder *Recorder) markFailure(err error) {
	if err == nil || errors.Is(err, ErrDuplicateEvent) {
		return
	}
	recorder.unavailable.Store(true)
	recorder.mu.Lock()
	recorder.lastError = err.Error()
	recorder.mu.Unlock()
}

func (recorder *Recorder) markSuccess() {
	recorder.unavailable.Store(false)
	recorder.mu.Lock()
	recorder.lastError = ""
	recorder.mu.Unlock()
}

// RequireAvailable refuses new Start mutations when the local outbox cannot be
// written. A prior failure latches unavailable until a successful probe
// (SELECT 1 / Healthy) or a later Append clears it. In-flight RecordTransition
// always attempts Append and does not consult this gate.
func (recorder *Recorder) RequireAvailable() error {
	if recorder == nil || recorder.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !recorder.unavailable.Load() {
		return nil
	}
	healthy, ok := recorder.Store.(HealthyStore)
	if !ok {
		// No probe surface: keep refusing Start until an in-flight Append clears the latch.
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := healthy.Healthy(ctx); err != nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	recorder.markSuccess()
	return nil
}

func (recorder *Recorder) requireConfigured() error {
	if recorder == nil || recorder.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

// RecordTransition appends one transition for a durable operation snapshot.
// It always attempts Append so a recovered outbox clears the unavailable latch.
func (recorder *Recorder) RecordTransition(ctx context.Context, operation entity.InferenceModelDeploymentOperation, attr Attribution) error {
	if err := recorder.requireConfigured(); err != nil {
		return err
	}
	attr = NormalizeAttribution(attr, operation.ActorUserID, operation.Automatic)
	kind := KindTransition
	cleanupWarning := strings.TrimSpace(operation.CleanupWarning) != ""
	switch {
	case operation.Status == entity.InferenceModelDeploymentOperationInterrupted:
		kind = KindCancelled
	case cleanupWarning:
		kind = KindCleanupWarning
	}
	draft := Draft{
		EventID:        recorder.newID(),
		SiteID:         recorder.siteID(),
		TenantID:       operation.TenantID,
		OperationID:    operation.ID,
		RegistrationID: operation.ModelID,
		OperationSeq:   operation.Sequence,
		Kind:           kind,
		ReasonCode:     operation.ErrorCode,
		Stage:          string(operation.Stage),
		Outcome:        string(operation.Status),
		OccurredAt:     time.UnixMilli(operation.UpdatedAt).UTC(),
		Attribution:    attr,
		Source:         identityFromDeployment(operation.Source),
		Target: ArtifactIdentity{
			CatalogVersionID: operation.CatalogVersionID,
			ImageReference:   operation.RequestedImage,
			ImageDigest:      operation.RequestedImageDigest,
			ModelVersion:     operation.RequestedVersion,
		},
		CleanupWarning: cleanupWarning,
	}
	if operation.Active != nil {
		draft.Target = identityFromDeployment(*operation.Active)
		if draft.Target.CatalogVersionID == "" {
			draft.Target.CatalogVersionID = operation.CatalogVersionID
		}
		if draft.Target.ModelVersion == "" {
			draft.Target.ModelVersion = operation.RequestedVersion
		}
	}
	if draft.OccurredAt.IsZero() {
		draft.OccurredAt = recorder.now()
	}
	return recorder.append(ctx, draft)
}

// RecordDenied records an authorization or validation denial before an operation exists.
func (recorder *Recorder) RecordDenied(ctx context.Context, tenantID, registrationID, reasonCode string, attr Attribution) error {
	if err := recorder.requireConfigured(); err != nil {
		return err
	}
	attr = NormalizeAttribution(attr, attr.EffectivePrincipal, false)
	if attr.Origin == "" {
		attr.Origin = OriginUnknown
	}
	return recorder.append(ctx, Draft{
		EventID:        recorder.newID(),
		SiteID:         recorder.siteID(),
		TenantID:       tenantID,
		OperationID:    "denied:" + recorder.newID(),
		RegistrationID: registrationID,
		OperationSeq:   1,
		Kind:           KindDenied,
		ReasonCode:     ReasonCode(reasonCode),
		Outcome:        "DENIED",
		OccurredAt:     recorder.now(),
		Attribution:    attr,
	})
}

// RecordUnknownHostChange records an observed host change without attributable actor.
func (recorder *Recorder) RecordUnknownHostChange(ctx context.Context, tenantID, registrationID, reasonCode string, observed ArtifactIdentity) error {
	if err := recorder.requireConfigured(); err != nil {
		return err
	}
	return recorder.append(ctx, Draft{
		EventID:        recorder.newID(),
		SiteID:         recorder.siteID(),
		TenantID:       tenantID,
		OperationID:    "host:" + recorder.newID(),
		RegistrationID: registrationID,
		OperationSeq:   1,
		Kind:           KindUnknownHostChange,
		ReasonCode:     ReasonCode(reasonCode),
		Outcome:        "OBSERVED",
		OccurredAt:     recorder.now(),
		Attribution:    Attribution{Origin: OriginUnknown},
		Target:         observed,
	})
}

func (recorder *Recorder) append(ctx context.Context, draft Draft) error {
	doc, err := BuildDocument(draft)
	if err != nil {
		recorder.markFailure(err)
		return err
	}
	_, err = recorder.Store.Append(ctx, doc)
	if errors.Is(err, ErrDuplicateEvent) {
		recorder.markSuccess()
		return nil
	}
	if err != nil {
		recorder.markFailure(err)
		return err
	}
	recorder.markSuccess()
	return nil
}

func identityFromDeployment(deployment entity.InferenceModelDeployment) ArtifactIdentity {
	return ArtifactIdentity{
		CatalogVersionID: deployment.CatalogVersionID,
		ImageReference:   deployment.ImageReference,
		ImageDigest:      deployment.ImageDigest,
		LocalImageID:     deployment.LocalImageID,
		ContainerID:      deployment.ContainerID,
		ModelVersion:     deployment.ModelVersion,
	}
}

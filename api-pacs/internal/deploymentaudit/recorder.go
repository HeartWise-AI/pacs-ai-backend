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

	unavailable  atomic.Bool
	emergencySeq atomic.Int64
	mu           sync.Mutex
	lastError    string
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

// RequireAvailable refuses new mutations when the local outbox cannot be written.
func (recorder *Recorder) RequireAvailable() error {
	if recorder == nil || recorder.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	if !recorder.Available() {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return nil
}

// RecordTransition appends one transition for a durable operation snapshot.
func (recorder *Recorder) RecordTransition(ctx context.Context, operation entity.InferenceModelDeploymentOperation, attr Attribution) error {
	if err := recorder.RequireAvailable(); err != nil {
		return err
	}
	attr = NormalizeAttribution(attr, operation.ActorUserID, operation.Automatic)
	draft := Draft{
		EventID:        recorder.newID(),
		SiteID:         recorder.siteID(),
		TenantID:       operation.TenantID,
		OperationID:    operation.ID,
		RegistrationID: operation.ModelID,
		OperationSeq:   operation.Sequence,
		Kind:           KindTransition,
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
		CleanupWarning: strings.TrimSpace(operation.CleanupWarning) != "",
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
	if recorder == nil || recorder.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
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
		ReasonCode:     reasonCode,
		Outcome:        "DENIED",
		OccurredAt:     recorder.now(),
		Attribution:    attr,
	})
}

// RecordUnknownHostChange records an observed host change without attributable actor.
func (recorder *Recorder) RecordUnknownHostChange(ctx context.Context, tenantID, registrationID, reasonCode string, observed ArtifactIdentity) error {
	if recorder == nil || recorder.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	return recorder.append(ctx, Draft{
		EventID:        recorder.newID(),
		SiteID:         recorder.siteID(),
		TenantID:       tenantID,
		OperationID:    "host:" + recorder.newID(),
		RegistrationID: registrationID,
		OperationSeq:   1,
		Kind:           KindUnknownHostChange,
		ReasonCode:     reasonCode,
		Outcome:        "OBSERVED",
		OccurredAt:     recorder.now(),
		Attribution:    Attribution{Origin: OriginUnknown},
		Target:         observed,
	})
}

// RecordEmergency writes an emergency-access audit event.
func (recorder *Recorder) RecordEmergency(ctx context.Context, kind, tenantID, grantID, reasonCode string, attr Attribution) error {
	if recorder == nil || recorder.Store == nil {
		return errors.New(apiError.InferenceDeploymentAuditUnavailable)
	}
	attr.Origin = OriginEmergency
	attr = NormalizeAttribution(attr, attr.EffectivePrincipal, false)
	attr.Origin = OriginEmergency
	return recorder.append(ctx, Draft{
		EventID:          recorder.newID(),
		SiteID:           recorder.siteID(),
		TenantID:         tenantID,
		OperationID:      "emergency:" + grantID,
		OperationSeq:     recorder.emergencySeq.Add(1),
		Kind:             kind,
		ReasonCode:       reasonCode,
		Outcome:          kind,
		OccurredAt:       recorder.now(),
		Attribution:      attr,
		EmergencyGrantID: grantID,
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

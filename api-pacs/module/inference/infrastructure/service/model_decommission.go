package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

const decommissionPreviewTTL = 5 * time.Minute

// ModelDecommissionPolicy fails closed until A3/A5 wire independent authorization,
// retention controls and append-only audit. Defaults keep destructive removal off.
type ModelDecommissionPolicy struct {
	RetentionResolved bool
	AllowDestructive  bool
	AuditConfigured   bool
	Now               func() time.Time
	PreviewTTL        time.Duration
}

func (service *InferenceCommandService) decommissionPolicy() ModelDecommissionPolicy {
	if service.ModelDecommissionPolicy != nil {
		policy := *service.ModelDecommissionPolicy
		if policy.Now == nil {
			policy.Now = time.Now
		}
		if policy.PreviewTTL <= 0 {
			policy.PreviewTTL = decommissionPreviewTTL
		}
		return policy
	}
	return ModelDecommissionPolicy{Now: time.Now, PreviewTTL: decommissionPreviewTTL}
}

// PreviewInferenceModelDecommission returns linked-job impact and a fingerprint
// that must still match at execute time. It never deletes records.
func (service *InferenceCommandService) PreviewInferenceModelDecommission(
	ctx context.Context,
	data types.PreviewInferenceModelDecommission,
) (types.InferenceModelDecommissionImpact, error) {
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.ModelID = strings.TrimSpace(data.ModelID)
	if data.TenantID == "" || data.ModelID == "" {
		return types.InferenceModelDecommissionImpact{}, errors.New(apiError.InvalidPayload)
	}
	model, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, data.ModelID)
	if err != nil {
		return types.InferenceModelDecommissionImpact{}, err
	}
	if model.TenantID != data.TenantID {
		return types.InferenceModelDecommissionImpact{}, errors.New(apiError.MissingRecord)
	}
	jobs, err := service.linkedIngestionJobIDs(model)
	if err != nil {
		return types.InferenceModelDecommissionImpact{}, err
	}
	policy := service.decommissionPolicy()
	expiresAt := policy.Now().Add(policy.PreviewTTL).Unix()
	impact := types.InferenceModelDecommissionImpact{
		ModelID:            model.ID,
		Name:               model.Name,
		ContainerID:        model.ContainerID,
		IngestionJobIDs:    append([]string(nil), jobs...),
		IngestionJobCount:  len(jobs),
		PreviewFingerprint: decommissionPreviewFingerprint(model, jobs, expiresAt),
		PreviewExpiresAt:   expiresAt,
		RetentionResolved:  policy.RetentionResolved,
		DestructiveAllowed: policy.AllowDestructive,
		AuditConfigured:    policy.AuditConfigured,
	}
	impact.RemovalAuthorized = policy.RetentionResolved && policy.AllowDestructive && policy.AuditConfigured
	if !impact.RemovalAuthorized {
		impact.BlockReason = "decommission denied until retention controls and audit are resolved"
	}
	return impact, nil
}

// DecommissionInferenceModel refuses destructive removal unless an independently
// authorized actor presents a fresh preview and retention policy is resolved.
func (service *InferenceCommandService) DecommissionInferenceModel(
	ctx context.Context,
	data types.DecommissionInferenceModel,
) error {
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.ActorUserID = strings.TrimSpace(data.ActorUserID)
	data.PreviewFingerprint = strings.TrimSpace(data.PreviewFingerprint)
	if data.TenantID == "" || data.ModelID == "" || data.ActorUserID == "" ||
		data.PreviewFingerprint == "" || data.PreviewExpiresAt <= 0 {
		return errors.New(apiError.InvalidPayload)
	}
	if !data.ActorCanDecommission {
		return errors.New(apiError.ForbiddenAccess)
	}

	policy := service.decommissionPolicy()
	now := policy.Now()
	if data.PreviewExpiresAt < now.Unix() {
		return errors.New(apiError.InferenceModelDecommissionConflict)
	}
	if !policy.RetentionResolved || !policy.AllowDestructive || !policy.AuditConfigured {
		return errors.New(apiError.InferenceModelDecommissionUnavailable)
	}

	model, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, data.ModelID)
	if err != nil {
		return err
	}
	if model.TenantID != data.TenantID {
		return errors.New(apiError.MissingRecord)
	}
	jobs, err := service.linkedIngestionJobIDs(model)
	if err != nil {
		return err
	}
	if decommissionPreviewFingerprint(model, jobs, data.PreviewExpiresAt) != data.PreviewFingerprint {
		return errors.New(apiError.InferenceModelDecommissionConflict)
	}

	// Production defaults never enable retention/audit. Even when tests enable the
	// policy flags, keep a final fail-closed barrier until A5 audit is wired.
	return errors.New(apiError.InferenceModelDecommissionUnavailable)
}

func (service *InferenceCommandService) linkedIngestionJobIDs(model entity.InferenceModel) ([]string, error) {
	if service.InferenceQueryRepositoryInterface == nil {
		return nil, errors.New(apiError.MissingConfiguration)
	}
	tenantID := model.TenantID
	jobs, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(&tenantID)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0)
	for _, job := range jobs {
		if job.ContainerID == model.ContainerID || job.ModelID == model.ID {
			ids = append(ids, job.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func decommissionPreviewFingerprint(model entity.InferenceModel, jobIDs []string, expiresAt int64) string {
	payload := strings.Join([]string{
		model.TenantID,
		model.ID,
		model.ContainerID,
		strings.Join(jobIDs, ","),
		time.Unix(expiresAt, 0).UTC().Format(time.RFC3339),
	}, "|")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

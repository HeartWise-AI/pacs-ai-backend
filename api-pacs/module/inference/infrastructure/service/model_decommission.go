package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

const (
	decommissionPreviewTTL            = 5 * time.Minute
	decommissionPreviewKeyEnvironment = "INFERENCE_DECOMMISSION_PREVIEW_KEY"
)

// ModelDecommissionPolicy fails closed until A3/A5 wire independent authorization,
// retention controls and append-only audit. Defaults keep destructive removal off.
type ModelDecommissionPolicy struct {
	RetentionResolved bool
	AllowDestructive  bool
	AuditConfigured   bool
	Now               func() time.Time
	PreviewTTL        time.Duration
	// PreviewHMACKey authenticates preview fingerprints. Nil uses the process key.
	PreviewHMACKey []byte
}

var ephemeralDecommissionPreviewKey = sync.OnceValue(func() []byte {
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		panic("cannot initialize decommission preview signing key: " + err.Error())
	}
	log.Printf("[security] %s is unset; decommission previews are bound to this process", decommissionPreviewKeyEnvironment)
	return key
})

func decommissionPreviewSigningKey(override []byte) []byte {
	if len(override) > 0 {
		return override
	}
	if configured := os.Getenv(decommissionPreviewKeyEnvironment); configured != "" {
		return []byte(configured)
	}
	return ephemeralDecommissionPreviewKey()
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
	if err := authorizeDecommissionPreview(ctx, data.TenantID, data.ModelID); err != nil {
		return types.InferenceModelDecommissionImpact{}, err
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
		PreviewFingerprint: decommissionPreviewFingerprint(policy.PreviewHMACKey, model, jobs, expiresAt),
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
	data.PreviewFingerprint = strings.TrimSpace(data.PreviewFingerprint)
	actor, err := rejectForgedActor(ctx, data.ActorUserID)
	if err != nil {
		return err
	}
	data.ActorUserID = actor
	if data.TenantID == "" || data.ModelID == "" || data.ActorUserID == "" ||
		data.PreviewFingerprint == "" || data.PreviewExpiresAt <= 0 {
		return errors.New(apiError.InvalidPayload)
	}
	if err := authorizeModelAction(ctx, identity.ActionDecommission, data.TenantID, data.ModelID, ""); err != nil {
		return err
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
	expected := decommissionPreviewFingerprint(policy.PreviewHMACKey, model, jobs, data.PreviewExpiresAt)
	if !hmac.Equal([]byte(data.PreviewFingerprint), []byte(expected)) {
		return errors.New(apiError.InferenceModelDecommissionConflict)
	}

	// Production defaults never enable retention/audit. Even when tests enable the
	// policy flags, keep a final fail-closed barrier until A5 audit is wired.
	return errors.New(apiError.InferenceModelDecommissionUnavailable)
}

// authorizeDecommissionPreview allows models.read or models.decommission for
// one registration so operators can inspect impact without deploy rights.
func authorizeDecommissionPreview(ctx context.Context, tenantID, registrationID string) error {
	if err := authorizeModelAction(ctx, identity.ActionRead, tenantID, registrationID, ""); err == nil {
		return nil
	} else if err.Error() != apiError.ForbiddenAccess {
		return err
	}
	return authorizeModelAction(ctx, identity.ActionDecommission, tenantID, registrationID, "")
}

func (service *InferenceCommandService) linkedIngestionJobIDs(model entity.InferenceModel) ([]string, error) {
	if service.InferenceQueryRepositoryInterface == nil {
		return nil, errors.New(apiError.MissingConfiguration)
	}
	tenantID := model.TenantID
	jobs, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(&tenantID)
	if err != nil {
		// Tenants with no ingestion jobs return MissingRecord; preview still works.
		if err.Error() != apiError.MissingRecord {
			return nil, err
		}
		jobs = nil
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

func decommissionPreviewFingerprint(key []byte, model entity.InferenceModel, jobIDs []string, expiresAt int64) string {
	mac := hmac.New(sha256.New, decommissionPreviewSigningKey(key))
	writeDecommissionMACField(mac, model.TenantID)
	writeDecommissionMACField(mac, model.ID)
	writeDecommissionMACField(mac, model.ContainerID)
	writeDecommissionMACField(mac, strings.Join(jobIDs, ","))
	var expires [8]byte
	binary.BigEndian.PutUint64(expires[:], uint64(expiresAt))
	_, _ = mac.Write(expires[:])
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func writeDecommissionMACField(mac interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = mac.Write(length[:])
	_, _ = mac.Write([]byte(value))
}

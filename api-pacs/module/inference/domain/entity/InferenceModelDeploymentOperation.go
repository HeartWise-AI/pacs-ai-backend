package entity

import (
	"fmt"
	"strings"
)

type InferenceModelDeploymentOperationStatus string
type InferenceModelDeploymentOperationStage string

const (
	InferenceModelDeploymentOperationPending     InferenceModelDeploymentOperationStatus = "PENDING"
	InferenceModelDeploymentOperationRunning     InferenceModelDeploymentOperationStatus = "RUNNING"
	InferenceModelDeploymentOperationCompleted   InferenceModelDeploymentOperationStatus = "COMPLETED"
	InferenceModelDeploymentOperationFailed      InferenceModelDeploymentOperationStatus = "FAILED"
	InferenceModelDeploymentOperationRolledBack  InferenceModelDeploymentOperationStatus = "ROLLED_BACK"
	InferenceModelDeploymentOperationInterrupted InferenceModelDeploymentOperationStatus = "INTERRUPTED"

	InferenceModelDeploymentStageResolveActive  InferenceModelDeploymentOperationStage = "resolve_active"
	InferenceModelDeploymentStageResolveVersion InferenceModelDeploymentOperationStage = "resolve_version"
	InferenceModelDeploymentStagePull           InferenceModelDeploymentOperationStage = "pull"
	InferenceModelDeploymentStageCreate         InferenceModelDeploymentOperationStage = "create_candidate"
	InferenceModelDeploymentStageValidate       InferenceModelDeploymentOperationStage = "validate_candidate"
	InferenceModelDeploymentStageDrain          InferenceModelDeploymentOperationStage = "drain_active"
	InferenceModelDeploymentStagePrepare        InferenceModelDeploymentOperationStage = "prepare_candidate"
	InferenceModelDeploymentStageActivate       InferenceModelDeploymentOperationStage = "activate_candidate"
)

// InferenceModelDeploymentOperation is the durable state of one administrator-
// initiated model deployment. It is also the source of truth for live progress.
type InferenceModelDeploymentOperation struct {
	TargetGPUUUID string `firestore:"target_gpu_uuid,omitempty" json:"targetGpuUuid,omitempty"`
	ID            string `firestore:"id,omitempty" json:"id"`
	TenantID      string `firestore:"tenant_id" json:"tenantId"`
	ModelID       string `firestore:"model_id" json:"modelId"`
	ActorUserID   string `firestore:"actor_user_id" json:"actorUserId"`
	// ActorKind and related fields persist the trusted principal snapshot so
	// queued machine/delegated deploys can re-check scopes without a user
	// assignment lookup. Empty ActorKind means a human session actor.
	ActorKind            string   `firestore:"actor_kind,omitempty" json:"actorKind,omitempty"`
	ActorSubject         string   `firestore:"actor_subject,omitempty" json:"actorSubject,omitempty"`
	ActorScopes          []string `firestore:"actor_scopes,omitempty" json:"-"`
	ActorSiteID          string   `firestore:"actor_site_id,omitempty" json:"actorSiteId,omitempty"`
	ActorServiceID       string   `firestore:"actor_service_id,omitempty" json:"actorServiceId,omitempty"`
	ActorOnBehalfOf      string   `firestore:"actor_on_behalf_of,omitempty" json:"actorOnBehalfOf,omitempty"`
	ActorRegistrationIDs []string `firestore:"actor_registration_ids,omitempty" json:"-"`
	ActorExpiresAt       int64    `firestore:"actor_expires_at,omitempty" json:"actorExpiresAt,omitempty"`
	// AuthorizedAction is the deploy/move/rollback decision checked at queue
	// time and re-checked before irreversible execution. Omitted from API JSON.
	AuthorizedAction string `firestore:"authorized_action,omitempty" json:"-"`
	// Attribution is durable A5 evidence copied at accept time from the
	// trusted principal. Empty fields mean unknown; they are never invented.
	RequestingHuman      string `firestore:"requesting_human,omitempty" json:"requestingHuman,omitempty"`
	AgentID              string `firestore:"agent_id,omitempty" json:"agentId,omitempty"`
	EffectivePrincipal   string `firestore:"effective_principal,omitempty" json:"effectivePrincipal,omitempty"`
	ApproverID           string `firestore:"approver_id,omitempty" json:"approverId,omitempty"`
	DelegatedHuman       string `firestore:"delegated_human,omitempty" json:"delegatedHuman,omitempty"`
	AttributionOrigin    string `firestore:"attribution_origin,omitempty" json:"attributionOrigin,omitempty"`
	CatalogVersionID     string `firestore:"catalog_version_id" json:"catalogVersionId"`
	RequestedVersion     string `firestore:"requested_version" json:"requestedVersion"`
	RequestedImage       string `firestore:"requested_image" json:"requestedImage"`
	RequestedImageDigest string `firestore:"requested_image_digest" json:"requestedImageDigest"`
	// KeepRunningImage marks a GPU move: the container is recreated from the
	// image it runs, and the catalog fields above only name the registered
	// version that image is compared with. Automatic marks a move started by
	// the placement loop.
	KeepRunningImage bool `firestore:"keep_running_image,omitempty" json:"keepRunningImage,omitempty"`
	Automatic        bool `firestore:"automatic,omitempty" json:"automatic,omitempty"`
	// ImageSource is set when a move completes: "running" when the running
	// image was kept, "registered" when the catalog version was deployed.
	ImageSource          string                                  `firestore:"image_source,omitempty" json:"imageSource,omitempty"`
	ImageDrift           bool                                    `firestore:"image_drift,omitempty" json:"imageDrift,omitempty"`
	Source InferenceModelDeployment  `firestore:"source" json:"source"`
	Active *InferenceModelDeployment `firestore:"active,omitempty" json:"active,omitempty"`
	// RestoredActivation records the new activation minted when a failed
	// upgrade restores an earlier image within the same operation (A7.3).
	// It is never the failed candidate target.
	RestoredActivation   *InferenceModelDeployment               `firestore:"restored_activation,omitempty" json:"restoredActivation,omitempty"`
	ContainerName        string                                  `firestore:"container_name,omitempty" json:"containerName,omitempty"`
	UpdatedIngestionJobs int                                     `firestore:"updated_ingestion_jobs,omitempty" json:"updatedIngestionJobs,omitempty"`
	CleanupWarning       string                                  `firestore:"cleanup_warning,omitempty" json:"cleanupWarning,omitempty"`
	Status               InferenceModelDeploymentOperationStatus `firestore:"status" json:"status"`
	Stage                InferenceModelDeploymentOperationStage  `firestore:"stage" json:"stage"`
	Sequence             int64                                   `firestore:"sequence" json:"sequence"`
	ErrorCode            string                                  `firestore:"error_code,omitempty" json:"errorCode,omitempty"`
	ErrorMessage         string                                  `firestore:"error_message,omitempty" json:"errorMessage,omitempty"`
	RollbackError        string                                  `firestore:"rollback_error,omitempty" json:"rollbackError,omitempty"`
	CreatedAt            int64                                   `firestore:"created_at" json:"createdAt"`
	StartedAt            int64                                   `firestore:"started_at,omitempty" json:"startedAt,omitempty"`
	UpdatedAt            int64                                   `firestore:"updated_at" json:"updatedAt"`
	FinishedAt           int64                                   `firestore:"finished_at,omitempty" json:"finishedAt,omitempty"`
}

func (*InferenceModelDeploymentOperation) GetModelName() string {
	return "inference_model_deployment_operations"
}

func (operation *InferenceModelDeploymentOperation) Normalize() {
	operation.ID = strings.TrimSpace(operation.ID)
	operation.TenantID = strings.TrimSpace(operation.TenantID)
	operation.ModelID = strings.TrimSpace(operation.ModelID)
	operation.ActorUserID = strings.TrimSpace(operation.ActorUserID)
	operation.ActorKind = strings.TrimSpace(operation.ActorKind)
	operation.ActorSubject = strings.TrimSpace(operation.ActorSubject)
	operation.ActorSiteID = strings.TrimSpace(operation.ActorSiteID)
	operation.ActorServiceID = strings.TrimSpace(operation.ActorServiceID)
	operation.ActorOnBehalfOf = strings.TrimSpace(operation.ActorOnBehalfOf)
	operation.AuthorizedAction = strings.TrimSpace(operation.AuthorizedAction)
	operation.RequestingHuman = strings.TrimSpace(operation.RequestingHuman)
	operation.AgentID = strings.TrimSpace(operation.AgentID)
	operation.EffectivePrincipal = strings.TrimSpace(operation.EffectivePrincipal)
	operation.ApproverID = strings.TrimSpace(operation.ApproverID)
	operation.DelegatedHuman = strings.TrimSpace(operation.DelegatedHuman)
	operation.AttributionOrigin = strings.TrimSpace(operation.AttributionOrigin)
	operation.TargetGPUUUID = strings.TrimSpace(operation.TargetGPUUUID)
	operation.CatalogVersionID = strings.TrimSpace(operation.CatalogVersionID)
	operation.RequestedVersion = strings.TrimSpace(operation.RequestedVersion)
	operation.RequestedImage = strings.TrimSpace(operation.RequestedImage)
	operation.RequestedImageDigest = strings.TrimSpace(operation.RequestedImageDigest)
	operation.ContainerName = strings.TrimSpace(operation.ContainerName)
	operation.Status = InferenceModelDeploymentOperationStatus(strings.ToUpper(strings.TrimSpace(string(operation.Status))))
	operation.Stage = InferenceModelDeploymentOperationStage(strings.TrimSpace(string(operation.Stage)))
	operation.ErrorCode = strings.TrimSpace(operation.ErrorCode)
	operation.ErrorMessage = strings.TrimSpace(operation.ErrorMessage)
	operation.RollbackError = strings.TrimSpace(operation.RollbackError)
}

func (operation InferenceModelDeploymentOperation) Terminal() bool {
	switch operation.Status {
	case InferenceModelDeploymentOperationCompleted,
		InferenceModelDeploymentOperationFailed,
		InferenceModelDeploymentOperationRolledBack,
		InferenceModelDeploymentOperationInterrupted:
		return true
	default:
		return false
	}
}

func (operation InferenceModelDeploymentOperation) Validate() error {
	if operation.ID == "" || len(operation.ID) > 128 || operation.TenantID == "" || operation.ModelID == "" ||
		operation.ActorUserID == "" || operation.CatalogVersionID == "" || operation.RequestedVersion == "" ||
		operation.RequestedImage == "" || operation.RequestedImageDigest == "" {
		return fmt.Errorf("deployment operation identity is incomplete")
	}
	if operation.Source.ContainerID == "" || operation.Source.ImageReference == "" {
		return fmt.Errorf("deployment operation source is incomplete")
	}
	if !validInferenceModelDeploymentStage(operation.Stage) {
		return fmt.Errorf("deployment operation stage is invalid")
	}
	if operation.Sequence <= 0 || operation.CreatedAt <= 0 || operation.UpdatedAt < operation.CreatedAt {
		return fmt.Errorf("deployment operation timing is invalid")
	}
	switch operation.Status {
	case InferenceModelDeploymentOperationPending:
		if operation.StartedAt != 0 || operation.FinishedAt != 0 {
			return fmt.Errorf("pending deployment operation cannot be started or finished")
		}
	case InferenceModelDeploymentOperationRunning:
		if operation.StartedAt < operation.CreatedAt || operation.FinishedAt != 0 {
			return fmt.Errorf("running deployment operation timing is invalid")
		}
	case InferenceModelDeploymentOperationCompleted:
		if operation.StartedAt < operation.CreatedAt || operation.FinishedAt < operation.StartedAt || operation.Active == nil {
			return fmt.Errorf("completed deployment operation is incomplete")
		}
	case InferenceModelDeploymentOperationFailed,
		InferenceModelDeploymentOperationRolledBack,
		InferenceModelDeploymentOperationInterrupted:
		if operation.FinishedAt < operation.CreatedAt ||
			(operation.StartedAt > 0 && operation.FinishedAt < operation.StartedAt) ||
			operation.ErrorCode == "" || operation.ErrorMessage == "" {
			return fmt.Errorf("terminal deployment operation failure is incomplete")
		}
	default:
		return fmt.Errorf("deployment operation status is invalid")
	}
	return nil
}

func validInferenceModelDeploymentStage(stage InferenceModelDeploymentOperationStage) bool {
	switch stage {
	case InferenceModelDeploymentStageResolveActive,
		InferenceModelDeploymentStageResolveVersion,
		InferenceModelDeploymentStagePull,
		InferenceModelDeploymentStageCreate,
		InferenceModelDeploymentStageValidate,
		InferenceModelDeploymentStageDrain,
		InferenceModelDeploymentStagePrepare,
		InferenceModelDeploymentStageActivate:
		return true
	default:
		return false
	}
}

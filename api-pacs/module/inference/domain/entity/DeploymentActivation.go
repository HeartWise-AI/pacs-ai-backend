package entity

// DeploymentActivation is the immutable record of one successful registration
// switch (A7.3). A rollback that restores an earlier digest is a new activation
// even when ImageDigest matches a prior activation.
type DeploymentActivation struct {
	ActivationID             string `json:"activationId" firestore:"activation_id"`
	ActivationSeq            int64  `json:"activationSeq" firestore:"activation_seq"`
	TenantID                 string `json:"tenantId" firestore:"tenant_id"`
	RegistrationID           string `json:"registrationId" firestore:"registration_id"`
	OperationID              string `json:"operationId,omitempty" firestore:"operation_id,omitempty"`
	Generation               int64  `json:"generation,omitempty" firestore:"generation,omitempty"`
	CatalogVersionID         string `json:"catalogVersionId,omitempty" firestore:"catalog_version_id,omitempty"`
	ImageDigest              string `json:"imageDigest,omitempty" firestore:"image_digest,omitempty"`
	ImageReference           string `json:"imageReference,omitempty" firestore:"image_reference,omitempty"`
	LocalImageID             string `json:"localImageId,omitempty" firestore:"local_image_id,omitempty"`
	ContainerID              string `json:"containerId,omitempty" firestore:"container_id,omitempty"`
	ModelName                string `json:"modelName,omitempty" firestore:"model_name,omitempty"`
	ModelVersion             string `json:"modelVersion,omitempty" firestore:"model_version,omitempty"`
	RestoredFromActivationID string `json:"restoredFromActivationId,omitempty" firestore:"restored_from_activation_id,omitempty"`
	ActivatedAt              int64  `json:"activatedAt" firestore:"activated_at"`
}

// ActivationProvenanceUnknown is the explicit marker for legacy or unmanaged
// executions with no trustworthy activation evidence.
const ActivationProvenanceUnknown = "unknown"

// ActivationProvenanceTrusted marks server-resolved activation evidence.
const ActivationProvenanceTrusted = "trusted"

// DeploymentActivationCollection is the Firestore subcollection under a
// registration that holds immutable activation history.
const DeploymentActivationCollection = "activations"

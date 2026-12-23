package entity

type OutputMode string

const (
	OutputModeJSON            OutputMode = "JSON"
	OutputModeOHIFAnnotations OutputMode = "OHIF_ANNOTATIONS"
	OutputModeHTML            OutputMode = "HTML"
	OutputModeWebApp          OutputMode = "WEB_APP"
	OutputModePDF             OutputMode = "PDF"
)

// InferenceModel holds the inference model entity fields
type InferenceModel struct {
	PreferredGPUUUID    string                    `firestore:"preferred_gpu_uuid,omitempty"`
	ID                  string                    `firestore:"id,omitempty"`
	TenantID            string                    `firestore:"tenant_id"`
	ContainerID         string                    `firestore:"container_id"`
	Name                string                    `firestore:"name"`
	DockerImage         string                    `firestore:"docker_image"`
	Deployment          *InferenceModelDeployment `firestore:"deployment,omitempty"`
	Envs                []string                  `firestore:"envs"`
	DisallowedDICOMTags []string                  `firestore:"disallowed_dicom_tags"`
	OutputMode          OutputMode                `firestore:"output_mode"`
	CreatedAt           int                       `firestore:"created_at"`
	UpdatedAt           int                       `firestore:"updated_at"`
}

// InferenceModelDeployment identifies the exact artifact backing a model
// registration. Legacy records may not have this snapshot until upgraded.
type InferenceModelDeployment struct {
	GPUUUID          string                    `firestore:"gpu_uuid,omitempty" json:"gpuUuid,omitempty"`
	ContainerID      string                    `firestore:"container_id" json:"containerId"`
	CatalogVersionID string                    `firestore:"catalog_version_id,omitempty" json:"catalogVersionId,omitempty"`
	ArtifactModelID  string                    `firestore:"artifact_model_id,omitempty" json:"artifactModelId,omitempty"`
	ImageReference   string                    `firestore:"image_reference" json:"imageReference"`
	ImageDigest      string                    `firestore:"image_digest" json:"imageDigest"`
	LocalImageID     string                    `firestore:"local_image_id" json:"localImageId"`
	ModelVersion     string                    `firestore:"model_version" json:"modelVersion"`
	ModelName        string                    `firestore:"model_name,omitempty" json:"modelName,omitempty"`
	Provenance       *InferenceModelProvenance `firestore:"provenance,omitempty" json:"provenance,omitempty"`
	DeployedAt       int64                     `firestore:"deployed_at" json:"deployedAt"`
}

// InferenceModelProvenance is the immutable weights and source identity copied
// from the validated candidate's model-info contract.
type InferenceModelProvenance struct {
	SourceRepository string  `firestore:"source_repository" json:"sourceRepository"`
	SourceRevision   *string `firestore:"source_revision" json:"sourceRevision"`
	ModelRepository  string  `firestore:"model_repository" json:"modelRepository"`
	ModelRevision    string  `firestore:"model_revision" json:"modelRevision"`
	WeightsPath      string  `firestore:"weights_path" json:"weightsPath"`
	WeightsSHA256    string  `firestore:"weights_sha256" json:"weightsSha256"`
	// SameOutputsAs is stored and served as the model declares it.
	SameOutputsAs *InferenceModelSameOutputs `firestore:"same_outputs_as,omitempty" json:"sameOutputsAs,omitempty"`
}

// InferenceModelSameOutputs names an earlier release whose JSON results this
// one repeats exactly, and the version the release check compared.
type InferenceModelSameOutputs struct {
	Version    string `firestore:"version" json:"version"`
	CheckedFor string `firestore:"checked_for" json:"checkedFor"`
}

// GetModelName returns the model name of inference entity that can be used for naming schemas
func (entity *InferenceModel) GetModelName() string {
	return "inference_models"
}

package entity

import (
	"context"
	"encoding/json"
)

type deploymentContextKey struct{}

func WithExpectedDeployment(ctx context.Context, deployment ActiveDeployment) context.Context {
	return context.WithValue(ctx, deploymentContextKey{}, deployment)
}

func ExpectedDeployment(ctx context.Context) (ActiveDeployment, bool) {
	deployment, ok := ctx.Value(deploymentContextKey{}).(ActiveDeployment)
	return deployment, ok
}

type studyServiceJobContextKey struct{}

// WithStudyServiceJob names the study-service job a gateway call serves.
func WithStudyServiceJob(ctx context.Context, jobID string) context.Context {
	return context.WithValue(ctx, studyServiceJobContextKey{}, jobID)
}

// StudyServiceJobFromContext returns the job named by WithStudyServiceJob.
func StudyServiceJobFromContext(ctx context.Context) (string, bool) {
	jobID, ok := ctx.Value(studyServiceJobContextKey{}).(string)
	return jobID, ok && jobID != ""
}

// ActiveDeployment is the internal, tenant-scoped execution contract. ContainerID
// is immutable: a queued job must never resolve a mutable Docker name again.
type ActiveDeployment struct {
	TenantID         string `json:"tenantId"`
	RegistrationID   string `json:"registrationId"`
	ModelName        string `json:"modelName"`
	ModelVersion     string `json:"modelVersion"`
	CatalogVersionID string `json:"catalogVersionId"`
	ImageDigest      string `json:"imageDigest"`
	ContainerID      string `json:"containerId"`
	LocalImageID     string `json:"localImageId"`
	State            string `json:"state"`
}

type ActiveDeploymentRegistry struct {
	SchemaVersion int                `json:"schemaVersion"`
	Revision      string             `json:"revision"`
	Models        []ActiveDeployment `json:"models"`
}

// Metadata envelopes remain unmodified, including selector fields and locales.
type DeploymentMetadata struct {
	Deployment ActiveDeployment `json:"deployment"`
	ModelInfo  json.RawMessage  `json:"modelInfo"`
	ModelFacts json.RawMessage  `json:"modelFacts"`
}

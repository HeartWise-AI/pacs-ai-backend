package rest

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"api-pacs/module/inference/domain/entity"
)

type activeDeploymentProvider interface {
	ActiveDeployments(context.Context) (entity.ActiveDeploymentRegistry, error)
}

type deploymentMetadataProvider interface {
	DeploymentMetadata(context.Context, string, entity.ActiveDeployment) (entity.DeploymentMetadata, error)
}

// GetDeploymentMetadata uses the same service authentication and immutable
// identity as prediction; callers cannot provide a URL or mutable model alias.
func (controller *InferenceCommandController) GetDeploymentMetadata(w http.ResponseWriter, r *http.Request) {
	if !authorizeStudyService(w, r) {
		return
	}
	tenant := strings.TrimSpace(r.Header.Get("X-Tenant-ID"))
	raw := r.Header.Get("X-PACS-Deployment")
	var expected entity.ActiveDeployment
	if tenant == "" || len(raw) > 8192 || json.Unmarshal([]byte(raw), &expected) != nil {
		http.Error(w, "Tenant and deployment identity are required", http.StatusBadRequest)
		return
	}
	provider, ok := controller.InferenceCommandServiceInterface.(deploymentMetadataProvider)
	if !ok {
		http.Error(w, "Deployment metadata unavailable", http.StatusServiceUnavailable)
		return
	}
	metadata, err := provider.DeploymentMetadata(r.Context(), tenant, expected)
	if err != nil {
		writeManagedPredictError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(metadata)
}

// GetActiveDeployments is private to the trusted study-service identity. The
// response contains all tenants so every worker can initialize after restart.
func (controller *InferenceCommandController) GetActiveDeployments(w http.ResponseWriter, r *http.Request) {
	if !authorizeStudyService(w, r) {
		return
	}
	provider, ok := controller.InferenceCommandServiceInterface.(activeDeploymentProvider)
	if !ok {
		http.Error(w, "Deployment registry unavailable", http.StatusServiceUnavailable)
		return
	}
	registry, err := provider.ActiveDeployments(r.Context())
	if err != nil {
		http.Error(w, "Deployment registry unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(registry)
}

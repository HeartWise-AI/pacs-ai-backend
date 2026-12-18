package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/identity"
	"api-pacs/module/inference/domain/entity"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
)

// ActivationLineageStore persists and reads prediction-to-activation lineage.
type ActivationLineageStore interface {
	BindIngestionJobActivation(binding infraRepository.JobActivationBinding) error
	SelectDeploymentActivation(tenantID, registrationID, activationID string) (entity.DeploymentActivation, error)
	SelectPredictionActivationByRun(tenantID, runID string) (infraRepository.PredictionActivationEvidence, error)
	SelectJobActivationByAttemptID(attemptID string) (infraRepository.JobActivationBinding, error)
}

// PredictionActivationView is the allowlisted API projection for a run's
// activation provenance. Secrets and raw operational payloads are excluded.
type PredictionActivationView struct {
	RunID            string                      `json:"runId"`
	EventID          string                      `json:"eventId,omitempty"`
	EventType        string                      `json:"eventType,omitempty"`
	Provenance       string                      `json:"provenance"`
	ActivationID     string                      `json:"activationId,omitempty"`
	ActivationSeq    int64                       `json:"activationSeq,omitempty"`
	RegistrationID   string                      `json:"registrationId,omitempty"`
	OperationID      string                      `json:"operationId,omitempty"`
	Generation       int64                       `json:"generation,omitempty"`
	CatalogVersionID string                      `json:"catalogVersionId,omitempty"`
	ImageDigest      string                      `json:"imageDigest,omitempty"`
	ModelName        string                      `json:"modelName,omitempty"`
	ModelVersion     string                      `json:"modelVersion,omitempty"`
	ContainerID      string                      `json:"containerId,omitempty"`
	RestoredFrom     string                      `json:"restoredFromActivationId,omitempty"`
	Activation       *entity.DeploymentActivation `json:"activation,omitempty"`
}

// IngestionAttemptID builds a deterministic attempt identity from the ingestion
// job and study-service dispatch job so duplicate dispatches are idempotent.
func IngestionAttemptID(jobID, studyServiceJobID string) string {
	jobID = strings.TrimSpace(jobID)
	studyServiceJobID = strings.TrimSpace(studyServiceJobID)
	if jobID == "" || studyServiceJobID == "" {
		return ""
	}
	return jobID + ":" + studyServiceJobID
}

func (service *InferenceCommandService) bindQueuedJobActivation(
	jobID, tenantID, studyServiceJobID string, deployment *entity.ActiveDeployment,
) error {
	if service.ActivationLineage == nil || strings.TrimSpace(jobID) == "" || strings.TrimSpace(tenantID) == "" {
		return nil
	}
	attemptID := IngestionAttemptID(jobID, studyServiceJobID)
	if attemptID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	binding := infraRepository.JobActivationBinding{
		JobID: jobID, TenantID: tenantID, AttemptID: attemptID,
		Provenance: entity.ActivationProvenanceUnknown,
	}
	if deployment != nil {
		binding.ActivationID = strings.TrimSpace(deployment.ActivationID)
		binding.ActivationSeq = deployment.ActivationSeq
		binding.RegistrationID = strings.TrimSpace(deployment.RegistrationID)
		binding.ContainerID = strings.TrimSpace(deployment.ContainerID)
		binding.ImageDigest = strings.TrimSpace(deployment.ImageDigest)
		binding.ModelVersion = strings.TrimSpace(deployment.ModelVersion)
		binding.CatalogVersionID = strings.TrimSpace(deployment.CatalogVersionID)
		binding.OperationID = strings.TrimSpace(deployment.OperationID)
		binding.Generation = deployment.Generation
		if binding.ActivationID != "" {
			binding.Provenance = entity.ActivationProvenanceTrusted
		}
	}
	if err := service.ActivationLineage.BindIngestionJobActivation(binding); err != nil {
		return fmt.Errorf("cannot bind ingestion job %s: %w", jobID, err)
	}
	return nil
}

func denyActivationLookup(err error) error {
	if err == nil {
		return nil
	}
	switch err.Error() {
	case apiError.UnauthorizedAccess, apiError.ForbiddenAccess, apiError.MissingRecord:
		return errors.New(apiError.MissingRecord)
	default:
		return err
	}
}

func unknownPredictionView(runID string) PredictionActivationView {
	return PredictionActivationView{RunID: runID, Provenance: entity.ActivationProvenanceUnknown}
}

func trustedBindingEvidence(binding infraRepository.JobActivationBinding) bool {
	return strings.TrimSpace(binding.ActivationID) != "" &&
		strings.TrimSpace(binding.RegistrationID) != "" &&
		binding.Provenance == entity.ActivationProvenanceTrusted
}

// reconcileRunActivationBinding returns the durable (jobID, studyServiceJobID)
// attempt binding for an ingestion run when MedLog evidence is unknown,
// unsealed, or rejected. It never consults the live deployment or a prior
// attempt's activation.
func (service *InferenceCommandService) reconcileRunActivationBinding(
	tenantID, runID string, evidence infraRepository.PredictionActivationEvidence,
) (infraRepository.JobActivationBinding, bool) {
	if service.ActivationLineage == nil {
		return infraRepository.JobActivationBinding{}, false
	}
	jobID := strings.TrimSpace(evidence.SourceJobID)
	if jobID == "" {
		jobID = strings.TrimSpace(runID)
	}
	studyServiceJobID := strings.TrimSpace(evidence.StudyServiceJobID)
	attemptID := IngestionAttemptID(jobID, studyServiceJobID)
	if attemptID == "" {
		return infraRepository.JobActivationBinding{}, false
	}
	binding, err := service.ActivationLineage.SelectJobActivationByAttemptID(attemptID)
	if err != nil {
		return infraRepository.JobActivationBinding{}, false
	}
	if strings.TrimSpace(binding.TenantID) != tenantID || strings.TrimSpace(binding.JobID) != jobID {
		return infraRepository.JobActivationBinding{}, false
	}
	if strings.TrimSpace(binding.AttemptID) != attemptID {
		return infraRepository.JobActivationBinding{}, false
	}
	return binding, true
}

func (service *InferenceCommandService) authorizePredictionActivationEvidence(
	ctx context.Context, tenantID string, evidence infraRepository.PredictionActivationEvidence, binding infraRepository.JobActivationBinding, hasBinding bool,
) error {
	registrationID := strings.TrimSpace(evidence.RegistrationID)
	if registrationID == "" && hasBinding {
		registrationID = strings.TrimSpace(binding.RegistrationID)
	}
	if registrationID != "" {
		return denyActivationLookup(authorizeReadRegistration(ctx, tenantID, registrationID))
	}
	principal, ok := identity.FromContext(ctx)
	if ok && len(principal.RegistrationIDs) > 0 {
		// Restricted principals must not learn event existence for unverifiable
		// or unauthorized registrations.
		return errors.New(apiError.MissingRecord)
	}
	return nil
}

func (service *InferenceCommandService) fillTrustedActivationView(
	view *PredictionActivationView, tenantID, registrationID, activationID string,
) error {
	activation, err := service.ActivationLineage.SelectDeploymentActivation(tenantID, registrationID, activationID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			view.Provenance = entity.ActivationProvenanceUnknown
			view.ActivationID = ""
			view.RegistrationID = ""
			view.ImageDigest = ""
			return nil
		}
		return err
	}
	view.ActivationID = activation.ActivationID
	view.RegistrationID = activation.RegistrationID
	view.ActivationSeq = activation.ActivationSeq
	view.OperationID = activation.OperationID
	view.Generation = activation.Generation
	view.CatalogVersionID = activation.CatalogVersionID
	view.ImageDigest = activation.ImageDigest
	view.ModelName = activation.ModelName
	view.ModelVersion = activation.ModelVersion
	view.ContainerID = activation.ContainerID
	view.RestoredFrom = activation.RestoredFromActivationID
	view.Activation = &activation
	view.Provenance = entity.ActivationProvenanceTrusted
	return nil
}

// LookupPredictionActivation returns the activation projection for a clinical
// run within the authenticated tenant. Wrong-scope requests receive MissingRecord
// without disclosing existence. Legacy runs return provenance=unknown.
func (service *InferenceCommandService) LookupPredictionActivation(
	ctx context.Context, tenantID, runID string,
) (PredictionActivationView, error) {
	tenantID, runID = strings.TrimSpace(tenantID), strings.TrimSpace(runID)
	if tenantID == "" || runID == "" {
		return PredictionActivationView{}, errors.New(apiError.InvalidPayload)
	}
	if err := denyActivationLookup(authorizeModelAction(ctx, identity.ActionRead, tenantID, "", "")); err != nil {
		return PredictionActivationView{}, err
	}
	if service.ActivationLineage == nil {
		return unknownPredictionView(runID), nil
	}
	evidence, err := service.ActivationLineage.SelectPredictionActivationByRun(tenantID, runID)
	if err != nil {
		return PredictionActivationView{}, err
	}

	needsReconcile := evidence.Unsealed || evidence.Rejected ||
		evidence.ActivationID == "" ||
		evidence.RegistrationID == "" ||
		evidence.Provenance != entity.ActivationProvenanceTrusted
	binding, hasBinding := infraRepository.JobActivationBinding{}, false
	if needsReconcile {
		binding, hasBinding = service.reconcileRunActivationBinding(tenantID, runID, evidence)
	}

	foundEvent := strings.TrimSpace(evidence.EventID) != ""
	if !foundEvent && !hasBinding {
		return PredictionActivationView{}, errors.New(apiError.MissingRecord)
	}
	if err := service.authorizePredictionActivationEvidence(ctx, tenantID, evidence, binding, hasBinding); err != nil {
		return PredictionActivationView{}, err
	}

	view := unknownPredictionView(runID)
	view.EventID = evidence.EventID
	view.EventType = evidence.EventType

	if !evidence.Unsealed && !evidence.Rejected &&
		evidence.ActivationID != "" &&
		evidence.RegistrationID != "" &&
		evidence.Provenance == entity.ActivationProvenanceTrusted {
		view.ActivationID = evidence.ActivationID
		view.RegistrationID = evidence.RegistrationID
		view.ImageDigest = evidence.ImageDigest
		if err := service.fillTrustedActivationView(&view, tenantID, view.RegistrationID, view.ActivationID); err != nil {
			return PredictionActivationView{}, err
		}
		return view, nil
	}

	if hasBinding && trustedBindingEvidence(binding) {
		view.ActivationID = binding.ActivationID
		view.RegistrationID = binding.RegistrationID
		view.ImageDigest = binding.ImageDigest
		if err := service.fillTrustedActivationView(&view, tenantID, view.RegistrationID, view.ActivationID); err != nil {
			return PredictionActivationView{}, err
		}
		return view, nil
	}

	return view, nil
}

// LookupDeploymentActivation returns one activation for a registration in the
// authenticated tenant. Wrong tenant/registration/id is MissingRecord.
func (service *InferenceCommandService) LookupDeploymentActivation(
	ctx context.Context, tenantID, registrationID, activationID string,
) (entity.DeploymentActivation, error) {
	tenantID = strings.TrimSpace(tenantID)
	registrationID = strings.TrimSpace(registrationID)
	activationID = strings.TrimSpace(activationID)
	if tenantID == "" || registrationID == "" || activationID == "" {
		return entity.DeploymentActivation{}, errors.New(apiError.InvalidPayload)
	}
	if err := denyActivationLookup(authorizeReadRegistration(ctx, tenantID, registrationID)); err != nil {
		return entity.DeploymentActivation{}, err
	}
	if service.ActivationLineage == nil {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	return service.ActivationLineage.SelectDeploymentActivation(tenantID, registrationID, activationID)
}

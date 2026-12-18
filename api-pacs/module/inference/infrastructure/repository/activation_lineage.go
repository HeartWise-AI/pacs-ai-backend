package repository

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
)

// Named SQL for A7.3 activation lineage. Never use :: casts — sqlx.Named
// turns them into :params.

const insertDeploymentActivationSQL = `
INSERT INTO model_deployment_activations (
    activation_id, tenant_id, registration_id, activation_seq, operation_id,
    generation, catalog_version_id, image_digest, image_reference, local_image_id,
    container_id, model_name, model_version, restored_from_activation_id, activated_at
) VALUES (
    :activation_id, :tenant_id, :registration_id, :activation_seq, :operation_id,
    :generation, :catalog_version_id, :image_digest, :image_reference, :local_image_id,
    :container_id, :model_name, :model_version, :restored_from_activation_id, :activated_at
)
ON CONFLICT (activation_id) DO NOTHING`

const selectDeploymentActivationSQL = `
SELECT activation_id, tenant_id, registration_id, activation_seq, operation_id,
       generation, catalog_version_id, image_digest, image_reference, local_image_id,
       container_id, model_name, model_version, restored_from_activation_id,
       CAST(EXTRACT(EPOCH FROM activated_at) AS bigint) AS activated_at_unix
  FROM model_deployment_activations
 WHERE tenant_id = :tenant_id
   AND registration_id = :registration_id
   AND activation_id = :activation_id
 LIMIT 1`

const insertJobActivationSQL = `
INSERT INTO ingestion_processing_job_activations (
    job_id, attempt, tenant_id, activation_id, activation_seq, registration_id,
    container_id, image_digest, model_version, catalog_version_id, operation_id,
    generation, provenance
) VALUES (
    :job_id, :attempt, :tenant_id, :activation_id, :activation_seq, :registration_id,
    :container_id, :image_digest, :model_version, :catalog_version_id, :operation_id,
    :generation, :provenance
)
ON CONFLICT (job_id, attempt) DO NOTHING`

const nextJobActivationAttemptSQL = `
SELECT COALESCE(MAX(attempt), 0) + 1 AS next_attempt
  FROM ingestion_processing_job_activations
 WHERE job_id = :job_id`

const selectPredictionActivationByRunSQL = `
SELECT CAST(document #>> '{x,x-activation_id}' AS text) AS activation_id,
       CAST(document #>> '{x,x-activation_provenance}' AS text) AS provenance,
       CAST(document #>> '{x,x-registration_id}' AS text) AS registration_id,
       CAST(document #>> '{x,x-image_digest}' AS text) AS image_digest,
       run_id,
       event_type,
       CAST(event_id AS text) AS event_id
  FROM medlog_outbox
 WHERE tenant_id = :tenant_id
   AND run_id = :run_id
   AND event_type IN ('inference-start', 'human-output')
   AND document IS NOT NULL
 ORDER BY seq DESC
 LIMIT 20`

type deploymentActivationRow struct {
	ActivationID             string `db:"activation_id"`
	TenantID                 string `db:"tenant_id"`
	RegistrationID           string `db:"registration_id"`
	ActivationSeq            int64  `db:"activation_seq"`
	OperationID              string `db:"operation_id"`
	Generation               int64  `db:"generation"`
	CatalogVersionID         string `db:"catalog_version_id"`
	ImageDigest              string `db:"image_digest"`
	ImageReference           string `db:"image_reference"`
	LocalImageID             string `db:"local_image_id"`
	ContainerID              string `db:"container_id"`
	ModelName                string `db:"model_name"`
	ModelVersion             string `db:"model_version"`
	RestoredFromActivationID string `db:"restored_from_activation_id"`
	ActivatedAtUnix          int64  `db:"activated_at_unix"`
}

// JobActivationBinding is one append-only ingestion attempt binding.
type JobActivationBinding struct {
	JobID            string `db:"job_id"`
	Attempt          int    `db:"attempt"`
	TenantID         string `db:"tenant_id"`
	ActivationID     string `db:"activation_id"`
	ActivationSeq    int64  `db:"activation_seq"`
	RegistrationID   string `db:"registration_id"`
	ContainerID      string `db:"container_id"`
	ImageDigest      string `db:"image_digest"`
	ModelVersion     string `db:"model_version"`
	CatalogVersionID string `db:"catalog_version_id"`
	OperationID      string `db:"operation_id"`
	Generation       int64  `db:"generation"`
	Provenance       string `db:"provenance"`
}

// RecordDeploymentActivation mirrors a Firestore activation into Postgres.
// Conflicts are ignored so retries stay idempotent.
func (repository *InferenceCommandRepository) RecordDeploymentActivation(activation entity.DeploymentActivation) error {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return nil
	}
	activation.ActivationID = strings.TrimSpace(activation.ActivationID)
	activation.TenantID = strings.TrimSpace(activation.TenantID)
	activation.RegistrationID = strings.TrimSpace(activation.RegistrationID)
	if activation.ActivationID == "" || activation.TenantID == "" || activation.RegistrationID == "" || activation.ActivationSeq <= 0 {
		return errors.New(apiError.InvalidPayload)
	}
	activatedAt := time.Unix(activation.ActivatedAt, 0).UTC()
	if activation.ActivatedAt <= 0 {
		activatedAt = time.Now().UTC()
	}
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(insertDeploymentActivationSQL, map[string]interface{}{
		"activation_id":               activation.ActivationID,
		"tenant_id":                   activation.TenantID,
		"registration_id":             activation.RegistrationID,
		"activation_seq":              activation.ActivationSeq,
		"operation_id":                activation.OperationID,
		"generation":                  activation.Generation,
		"catalog_version_id":          activation.CatalogVersionID,
		"image_digest":                activation.ImageDigest,
		"image_reference":             activation.ImageReference,
		"local_image_id":              activation.LocalImageID,
		"container_id":                activation.ContainerID,
		"model_name":                  activation.ModelName,
		"model_version":               activation.ModelVersion,
		"restored_from_activation_id": activation.RestoredFromActivationID,
		"activated_at":                activatedAt,
	})
	return err
}

// SelectDeploymentActivation returns one activation scoped to tenant and
// registration. Wrong-scope and missing rows both return MissingRecord.
func (repository *InferenceCommandRepository) SelectDeploymentActivation(
	tenantID, registrationID, activationID string,
) (entity.DeploymentActivation, error) {
	tenantID, registrationID, activationID = strings.TrimSpace(tenantID), strings.TrimSpace(registrationID), strings.TrimSpace(activationID)
	if tenantID == "" || registrationID == "" || activationID == "" {
		return entity.DeploymentActivation{}, errors.New(apiError.InvalidPayload)
	}
	if repository.PostgresSQLDBHandlerInterface == nil {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	var row deploymentActivationRow
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(selectDeploymentActivationSQL, map[string]interface{}{
		"tenant_id": tenantID, "registration_id": registrationID, "activation_id": activationID,
	}, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
		}
		return entity.DeploymentActivation{}, err
	}
	if row.TenantID != tenantID || row.RegistrationID != registrationID || row.ActivationID != activationID {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	return entity.DeploymentActivation{
		ActivationID:             row.ActivationID,
		ActivationSeq:            row.ActivationSeq,
		TenantID:                 row.TenantID,
		RegistrationID:           row.RegistrationID,
		OperationID:              row.OperationID,
		Generation:               row.Generation,
		CatalogVersionID:         row.CatalogVersionID,
		ImageDigest:              row.ImageDigest,
		ImageReference:           row.ImageReference,
		LocalImageID:             row.LocalImageID,
		ContainerID:              row.ContainerID,
		ModelName:                row.ModelName,
		ModelVersion:             row.ModelVersion,
		RestoredFromActivationID: row.RestoredFromActivationID,
		ActivatedAt:              row.ActivatedAtUnix,
	}, nil
}

// BindIngestionJobActivation appends one attempt binding for an ingestion job.
func (repository *InferenceCommandRepository) BindIngestionJobActivation(binding JobActivationBinding) error {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return nil
	}
	binding.JobID = strings.TrimSpace(binding.JobID)
	binding.TenantID = strings.TrimSpace(binding.TenantID)
	if binding.JobID == "" || binding.TenantID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if binding.Provenance == "" {
		binding.Provenance = entity.ActivationProvenanceUnknown
	}
	if binding.Attempt <= 0 {
		var next struct {
			NextAttempt int `db:"next_attempt"`
		}
		if err := repository.PostgresSQLDBHandlerInterface.QueryRow(nextJobActivationAttemptSQL, map[string]interface{}{
			"job_id": binding.JobID,
		}, &next); err != nil {
			return err
		}
		binding.Attempt = next.NextAttempt
		if binding.Attempt <= 0 {
			binding.Attempt = 1
		}
	}
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(insertJobActivationSQL, binding)
	return err
}

// PredictionActivationEvidence is the allowlisted projection of a run's
// activation attribution for authorized readers.
type PredictionActivationEvidence struct {
	RunID          string
	EventID        string
	EventType      string
	ActivationID   string
	Provenance     string
	RegistrationID string
	ImageDigest    string
}

// SelectPredictionActivationByRun reads sealed/outbox documents for a run and
// returns the newest activation attribution. Missing evidence is explicit unknown.
func (repository *InferenceCommandRepository) SelectPredictionActivationByRun(
	tenantID, runID string,
) (PredictionActivationEvidence, error) {
	tenantID, runID = strings.TrimSpace(tenantID), strings.TrimSpace(runID)
	if tenantID == "" || runID == "" {
		return PredictionActivationEvidence{}, errors.New(apiError.InvalidPayload)
	}
	evidence := PredictionActivationEvidence{
		RunID: runID, Provenance: entity.ActivationProvenanceUnknown,
	}
	if repository.PostgresSQLDBHandlerInterface == nil {
		return evidence, nil
	}
	rows := []struct {
		ActivationID   sql.NullString `db:"activation_id"`
		Provenance     sql.NullString `db:"provenance"`
		RegistrationID sql.NullString `db:"registration_id"`
		ImageDigest    sql.NullString `db:"image_digest"`
		RunID          string         `db:"run_id"`
		EventType      string         `db:"event_type"`
		EventID        string         `db:"event_id"`
	}{}
	if err := repository.PostgresSQLDBHandlerInterface.Query(selectPredictionActivationByRunSQL, map[string]interface{}{
		"tenant_id": tenantID, "run_id": runID,
	}, &rows); err != nil {
		return PredictionActivationEvidence{}, err
	}
	if len(rows) == 0 {
		return evidence, nil
	}
	for _, row := range rows {
		evidence.RunID = row.RunID
		evidence.EventID = row.EventID
		evidence.EventType = row.EventType
		if row.ActivationID.Valid && strings.TrimSpace(row.ActivationID.String) != "" {
			evidence.ActivationID = strings.TrimSpace(row.ActivationID.String)
			evidence.Provenance = entity.ActivationProvenanceTrusted
			if row.Provenance.Valid && strings.TrimSpace(row.Provenance.String) != "" {
				evidence.Provenance = strings.TrimSpace(row.Provenance.String)
			}
			if row.RegistrationID.Valid {
				evidence.RegistrationID = strings.TrimSpace(row.RegistrationID.String)
			}
			if row.ImageDigest.Valid {
				evidence.ImageDigest = strings.TrimSpace(row.ImageDigest.String)
			}
			return evidence, nil
		}
		if row.Provenance.Valid && strings.TrimSpace(row.Provenance.String) != "" {
			evidence.Provenance = strings.TrimSpace(row.Provenance.String)
		}
	}
	return evidence, nil
}

// CompileActivationLineageNamedSQL exercises sqlx.Named on every A7.3 constant.
func CompileActivationLineageNamedSQL() error {
	for _, query := range []string{
		insertDeploymentActivationSQL,
		selectDeploymentActivationSQL,
		insertJobActivationSQL,
		nextJobActivationAttemptSQL,
		selectPredictionActivationByRunSQL,
	} {
		if _, _, err := sqlx.Named(query, map[string]interface{}{
			"activation_id":               "a",
			"tenant_id":                   "t",
			"registration_id":             "r",
			"activation_seq":              int64(1),
			"operation_id":                "o",
			"generation":                  int64(1),
			"catalog_version_id":          "c",
			"image_digest":                "d",
			"image_reference":             "ref",
			"local_image_id":              "local",
			"container_id":                "cid",
			"model_name":                  "m",
			"model_version":               "v",
			"restored_from_activation_id": "",
			"activated_at":                time.Now(),
			"job_id":                      "job",
			"attempt":                     1,
			"provenance":                  "trusted",
			"run_id":                      "run",
		}); err != nil {
			return err
		}
	}
	return nil
}

package repository

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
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

const allocateJobActivationAttemptSQL = `
WITH next AS (
    INSERT INTO ingestion_processing_job_attempt_counters (job_id, last_attempt)
    VALUES (:job_id, 1)
    ON CONFLICT (job_id) DO UPDATE
        SET last_attempt = ingestion_processing_job_attempt_counters.last_attempt + 1
    RETURNING last_attempt AS attempt
)
INSERT INTO ingestion_processing_job_activations (
    job_id, attempt, attempt_id, tenant_id, activation_id, activation_seq, registration_id,
    container_id, image_digest, model_version, catalog_version_id, operation_id,
    generation, provenance
)
SELECT :job_id, next.attempt, :attempt_id, :tenant_id, :activation_id, :activation_seq, :registration_id,
       :container_id, :image_digest, :model_version, :catalog_version_id, :operation_id,
       :generation, :provenance
  FROM next
RETURNING attempt`

const upsertActiveJobAttemptSQL = `
INSERT INTO ingestion_processing_job_active_attempts (job_id, attempt, attempt_id)
VALUES (:job_id, :attempt, :attempt_id)
ON CONFLICT (job_id) DO UPDATE
    SET attempt = EXCLUDED.attempt,
        attempt_id = EXCLUDED.attempt_id,
        bound_at = now()
  WHERE ingestion_processing_job_active_attempts.attempt <= EXCLUDED.attempt`

const clearActiveJobAttemptSQL = `
DELETE FROM ingestion_processing_job_active_attempts
 WHERE job_id = :job_id`

const selectJobActivationByAttemptIDSQL = `
SELECT job_id, attempt, attempt_id, tenant_id, activation_id, activation_seq, registration_id,
       container_id, image_digest, model_version, catalog_version_id, operation_id,
       generation, provenance
  FROM ingestion_processing_job_activations
 WHERE attempt_id = :attempt_id
 LIMIT 1`

const selectActiveJobActivationSQL = `
SELECT a.job_id, a.attempt, a.attempt_id, a.tenant_id, a.activation_id, a.activation_seq, a.registration_id,
       a.container_id, a.image_digest, a.model_version, a.catalog_version_id, a.operation_id,
       a.generation, a.provenance
  FROM ingestion_processing_job_active_attempts active
  JOIN ingestion_processing_job_activations a
    ON a.job_id = active.job_id AND a.attempt = active.attempt
 WHERE active.job_id = :job_id
 LIMIT 1`

const selectPredictionActivationByRunSQL = `
SELECT CAST(o.document #>> '{x,x-activation_id}' AS text) AS activation_id,
       CAST(o.document #>> '{x,x-activation_provenance}' AS text) AS provenance,
       CAST(o.document #>> '{x,x-registration_id}' AS text) AS registration_id,
       CAST(o.document #>> '{x,x-image_digest}' AS text) AS image_digest,
       COALESCE(
           NULLIF(BTRIM(link.study_service_job_id), ''),
           CAST(o.source #>> '{study_service_job_id}' AS text)
       ) AS study_service_job_id,
       COALESCE(
           NULLIF(BTRIM(link.job_id), ''),
           CAST(o.source #>> '{job_id}' AS text)
       ) AS source_job_id,
       o.run_id,
       o.event_type,
       CAST(o.event_id AS text) AS event_id,
       CAST(CASE WHEN o.document IS NULL THEN true ELSE false END AS boolean) AS unsealed,
       CAST(CASE WHEN o.rejected_at IS NOT NULL THEN true ELSE false END AS boolean) AS rejected
  FROM medlog_outbox o
  LEFT JOIN medlog_event_attempt_links link ON link.event_id = o.event_id
 WHERE o.tenant_id = :tenant_id
   AND o.run_id = :run_id
   AND o.event_type IN ('inference-start', 'human-output')
 ORDER BY o.seq DESC
 LIMIT 1`

// Conditional dispatch persistence: never regress terminal/running status.
const markQueuedIfPendingSQL = `
UPDATE ingestion_processing_jobs
   SET status = 'queued',
       model_version = COALESCE(:model_version, model_version),
       modality = COALESCE(:modality, modality),
       study_service_job_id = COALESCE(:study_service_job_id, study_service_job_id),
       error_message = NULL
 WHERE id = :id
   AND status = 'pending'`

// markQueuedFromFailedRetrySQL is the dedicated legacy FAILED reopen helper.
// It is scoped to processing_run_id IS NULL only. Dispatch refuses ambiguous
// reopenings without independent retry authorization (binding must not mint
// its own MAX(attempt) proof), so this statement is defense-in-depth.
const markQueuedFromFailedRetrySQL = `
UPDATE ingestion_processing_jobs j
   SET status = 'queued',
       model_version = COALESCE(:model_version, j.model_version),
       modality = COALESCE(:modality, j.modality),
       study_service_job_id = :study_service_job_id,
       error_message = NULL,
       started_at = NULL,
       completed_at = NULL,
       last_event_id = NULL,
       last_event_sequence = NULL
 WHERE j.id = :id
   AND j.status = 'failed'
   AND j.processing_run_id IS NULL
   AND (
         j.study_service_job_id IS NULL
         OR BTRIM(j.study_service_job_id) = ''
         OR j.study_service_job_id IS DISTINCT FROM :study_service_job_id
       )
   AND EXISTS (
         SELECT 1
           FROM ingestion_processing_job_activations a
          WHERE a.job_id = :id
            AND a.attempt_id = :attempt_id
            AND a.attempt = (
                  SELECT MAX(m.attempt)
                    FROM ingestion_processing_job_activations m
                   WHERE m.job_id = :id
                )
       )`

const correlateStudyServiceJobSQL = `
UPDATE ingestion_processing_jobs
   SET study_service_job_id = :study_service_job_id
 WHERE id = :id
   AND (study_service_job_id IS NULL OR BTRIM(study_service_job_id) = '')`

// updateProcessingJobSQL persists callback/status updates without clobbering a
// bound study-service correlation. Stale callbacks with a mismatched job ID
// match zero rows and are rejected by the repository.
const updateProcessingJobSQL = `
UPDATE ingestion_processing_jobs
   SET status = :status,
       model_version = COALESCE(:model_version, model_version),
       modality = COALESCE(:modality, modality),
       study_service_job_id = COALESCE(:study_service_job_id, study_service_job_id),
       error_message = :error_message,
       last_event_id = COALESCE(:last_event_id, last_event_id),
       last_event_sequence = COALESCE(:last_event_sequence, last_event_sequence),
       started_at = COALESCE(:started_at, started_at),
       completed_at = COALESCE(:completed_at, completed_at)
 WHERE id = :id
   AND (
         CAST(:study_service_job_id AS text) IS NULL
         OR BTRIM(CAST(:study_service_job_id AS text)) = ''
         OR study_service_job_id IS NULL
         OR BTRIM(study_service_job_id) = ''
         OR study_service_job_id = CAST(:study_service_job_id AS text)
       )`

// markQueuedAlreadyPresentUnknownVersionSQL durably correlates a reused
// study-service job when original model_version evidence is absent: queue the
// still-pending row, bind study_service_job_id, and clear only unverified
// planned model_version. It never overwrites a bound job ID or non-pending row.
const markQueuedAlreadyPresentUnknownVersionSQL = `
UPDATE ingestion_processing_jobs
   SET status = 'queued',
       study_service_job_id = CAST(:study_service_job_id AS text),
       model_version = NULL,
       modality = COALESCE(:modality, modality),
       error_message = NULL
 WHERE id = :id
   AND status = 'pending'
   AND (study_service_job_id IS NULL OR BTRIM(study_service_job_id) = '')`

// ErrActivationMirrorUnavailable reports a missing Postgres mirror dependency.
// Callers must not roll back an already-committed Firestore activation for it.
var ErrActivationMirrorUnavailable = errors.New("activation postgres mirror unavailable")

// ErrProcessingJobUpdateRejected reports that an update matched no rows, typically
// because study_service_job_id correlation did not match the bound value.
var ErrProcessingJobUpdateRejected = errors.New("processing job update rejected")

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
	AttemptID        string `db:"attempt_id"`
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
// Conflicts are ignored so retries stay idempotent. A nil Postgres handler is
// a wiring fault and must surface — never silently succeed.
func (repository *InferenceCommandRepository) RecordDeploymentActivation(activation entity.DeploymentActivation) error {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return ErrActivationMirrorUnavailable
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
// When the Postgres mirror misses (sql.ErrNoRows / MissingRecord) OR any
// Postgres read error occurs (connection/query outage), authorized recovery
// reads the Firestore activations/{activationID} subcollection written in the
// registration swap transaction. After a verified Firestore hit, Postgres is
// repaired with a synchronous best-effort backfill (RecordDeploymentActivation
// on the shared DB handler; failures are logged and ignored so lookup still
// returns the verified Firestore activation).
func (repository *InferenceCommandRepository) SelectDeploymentActivation(
	tenantID, registrationID, activationID string,
) (entity.DeploymentActivation, error) {
	tenantID, registrationID, activationID = strings.TrimSpace(tenantID), strings.TrimSpace(registrationID), strings.TrimSpace(activationID)
	if tenantID == "" || registrationID == "" || activationID == "" {
		return entity.DeploymentActivation{}, errors.New(apiError.InvalidPayload)
	}
	if repository.PostgresSQLDBHandlerInterface != nil {
		activation, err := repository.selectDeploymentActivationFromPostgres(tenantID, registrationID, activationID)
		if err == nil {
			return activation, nil
		}
		// Fall through to Firestore for missing rows and mirror read outages.
	}
	activation, err := repository.selectDeploymentActivationFromFirestore(tenantID, registrationID, activationID)
	if err != nil {
		return entity.DeploymentActivation{}, err
	}
	repository.bestEffortBackfillDeploymentActivation(activation)
	return activation, nil
}

// bestEffortBackfillDeploymentActivation synchronously mirrors a verified
// Firestore activation into Postgres. It does not use a separate context
// timeout; callers treat mirror write failures as non-fatal.
func (repository *InferenceCommandRepository) bestEffortBackfillDeploymentActivation(activation entity.DeploymentActivation) {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return
	}
	if err := repository.RecordDeploymentActivation(activation); err != nil {
		log.Printf("[activation-lineage] cannot backfill postgres activation mirror activation_id=%s: %v",
			activation.ActivationID, err)
	}
}

func (repository *InferenceCommandRepository) selectDeploymentActivationFromPostgres(
	tenantID, registrationID, activationID string,
) (entity.DeploymentActivation, error) {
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

func (repository *InferenceCommandRepository) selectDeploymentActivationFromFirestore(
	tenantID, registrationID, activationID string,
) (entity.DeploymentActivation, error) {
	if repository.firestoreActivationLookup != nil {
		return repository.firestoreActivationLookup(tenantID, registrationID, activationID)
	}
	if repository.FirebaseAdminSDK == nil {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	ctx := context.Background()
	client, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		return entity.DeploymentActivation{}, err
	}
	model := entity.InferenceModel{}
	snapshot, err := client.Collection(model.GetModelName()).Doc(registrationID).
		Collection(entity.DeploymentActivationCollection).Doc(activationID).Get(ctx)
	if status.Code(err) == codes.NotFound {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	if err != nil {
		return entity.DeploymentActivation{}, err
	}
	var activation entity.DeploymentActivation
	if err := snapshot.DataTo(&activation); err != nil {
		return entity.DeploymentActivation{}, err
	}
	activation.ActivationID = strings.TrimSpace(activation.ActivationID)
	if activation.ActivationID == "" {
		activation.ActivationID = activationID
	}
	activation.TenantID = strings.TrimSpace(activation.TenantID)
	activation.RegistrationID = strings.TrimSpace(activation.RegistrationID)
	if activation.RegistrationID == "" {
		activation.RegistrationID = registrationID
	}
	if activation.TenantID != tenantID || activation.RegistrationID != registrationID || activation.ActivationID != activationID {
		return entity.DeploymentActivation{}, errors.New(apiError.MissingRecord)
	}
	return activation, nil
}

// BindIngestionJobActivation allocates one attempt binding and marks it active.
// Callers must supply a deterministic AttemptID. Existing AttemptIDs are
// idempotent and never bump the attempt counter. New AttemptIDs clear the prior
// active pointer in a committed step before allocating, so a failed bind cannot
// inherit a previous attempt's activation (trigger resolves unknown).
func (repository *InferenceCommandRepository) BindIngestionJobActivation(binding JobActivationBinding) error {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return ErrActivationMirrorUnavailable
	}
	binding.JobID = strings.TrimSpace(binding.JobID)
	binding.TenantID = strings.TrimSpace(binding.TenantID)
	binding.AttemptID = strings.TrimSpace(binding.AttemptID)
	if binding.JobID == "" || binding.TenantID == "" || binding.AttemptID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if binding.Provenance == "" {
		binding.Provenance = entity.ActivationProvenanceUnknown
	}

	existing, err := repository.selectJobActivationByAttemptID(binding.AttemptID)
	if err == nil {
		if existing.JobID != binding.JobID || existing.TenantID != binding.TenantID {
			return errors.New(apiError.InvalidPayload)
		}
		return repository.setActiveJobAttempt(binding.JobID, existing.Attempt, binding.AttemptID)
	}
	if err.Error() != apiError.MissingRecord {
		return err
	}

	// Commit the clear before allocation so a failed new-attempt bind leaves no
	// active pointer (unknown), never the previous attempt's activation.
	if err := repository.clearActiveJobAttempt(binding.JobID); err != nil {
		return err
	}

	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	existing, err = selectJobActivationByAttemptIDTx(tx, binding.AttemptID)
	if err == nil {
		if existing.JobID != binding.JobID || existing.TenantID != binding.TenantID {
			return errors.New(apiError.InvalidPayload)
		}
		if err := setActiveJobAttemptTx(tx, binding.JobID, existing.Attempt, binding.AttemptID); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err.Error() != apiError.MissingRecord {
		return err
	}

	params := map[string]interface{}{
		"job_id":             binding.JobID,
		"attempt_id":         binding.AttemptID,
		"tenant_id":          binding.TenantID,
		"activation_id":      binding.ActivationID,
		"activation_seq":     binding.ActivationSeq,
		"registration_id":    binding.RegistrationID,
		"container_id":       binding.ContainerID,
		"image_digest":       binding.ImageDigest,
		"model_version":      binding.ModelVersion,
		"catalog_version_id": binding.CatalogVersionID,
		"operation_id":       binding.OperationID,
		"generation":         binding.Generation,
		"provenance":         binding.Provenance,
	}
	var allocated struct {
		Attempt int `db:"attempt"`
	}
	if err := namedGetTx(tx, allocateJobActivationAttemptSQL, params, &allocated); err != nil {
		if !errors.Is(err, sql.ErrNoRows) && !isUniqueViolation(err) {
			return err
		}
		// Postgres aborts the transaction after a unique violation; recover
		// outside the failed tx by reaffirming the winning attempt row.
		_ = tx.Rollback()
		existing, lookupErr := repository.selectJobActivationByAttemptID(binding.AttemptID)
		if lookupErr != nil {
			return lookupErr
		}
		if existing.JobID != binding.JobID || existing.TenantID != binding.TenantID {
			return errors.New(apiError.InvalidPayload)
		}
		return repository.setActiveJobAttempt(binding.JobID, existing.Attempt, binding.AttemptID)
	}
	if allocated.Attempt <= 0 {
		return errors.New(apiError.DatabaseError)
	}
	if err := setActiveJobAttemptTx(tx, binding.JobID, allocated.Attempt, binding.AttemptID); err != nil {
		return err
	}
	return tx.Commit()
}

func (repository *InferenceCommandRepository) clearActiveJobAttempt(jobID string) error {
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(clearActiveJobAttemptSQL, map[string]interface{}{
		"job_id": jobID,
	})
	return err
}

func (repository *InferenceCommandRepository) setActiveJobAttempt(jobID string, attempt int, attemptID string) error {
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(upsertActiveJobAttemptSQL, map[string]interface{}{
		"job_id": jobID, "attempt": attempt, "attempt_id": attemptID,
	})
	return err
}

func setActiveJobAttemptTx(tx *sqlx.Tx, jobID string, attempt int, attemptID string) error {
	_, err := namedExecTx(tx, upsertActiveJobAttemptSQL, map[string]interface{}{
		"job_id": jobID, "attempt": attempt, "attempt_id": attemptID,
	})
	return err
}

func (repository *InferenceCommandRepository) selectJobActivationByAttemptID(attemptID string) (JobActivationBinding, error) {
	var row JobActivationBinding
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(selectJobActivationByAttemptIDSQL, map[string]interface{}{
		"attempt_id": attemptID,
	}, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobActivationBinding{}, errors.New(apiError.MissingRecord)
		}
		return JobActivationBinding{}, err
	}
	return row, nil
}

// SelectJobActivationByAttemptID returns the durable binding for one
// job_id:study_service_job_id attempt. Missing rows are MissingRecord.
func (repository *InferenceCommandRepository) SelectJobActivationByAttemptID(attemptID string) (JobActivationBinding, error) {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return JobActivationBinding{}, errors.New(apiError.InvalidPayload)
	}
	if repository.PostgresSQLDBHandlerInterface == nil {
		return JobActivationBinding{}, errors.New(apiError.MissingRecord)
	}
	return repository.selectJobActivationByAttemptID(attemptID)
}

// SelectActiveJobActivation returns the binding currently marked active for a
// job. Missing active rows are explicit unknown (no inheritance).
func (repository *InferenceCommandRepository) SelectActiveJobActivation(jobID string) (JobActivationBinding, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return JobActivationBinding{}, errors.New(apiError.InvalidPayload)
	}
	if repository.PostgresSQLDBHandlerInterface == nil {
		return JobActivationBinding{JobID: jobID, Provenance: entity.ActivationProvenanceUnknown}, nil
	}
	var row JobActivationBinding
	err := repository.PostgresSQLDBHandlerInterface.QueryRow(selectActiveJobActivationSQL, map[string]interface{}{
		"job_id": jobID,
	}, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobActivationBinding{JobID: jobID, Provenance: entity.ActivationProvenanceUnknown}, nil
		}
		return JobActivationBinding{}, err
	}
	return row, nil
}

func selectJobActivationByAttemptIDTx(tx *sqlx.Tx, attemptID string) (JobActivationBinding, error) {
	var row JobActivationBinding
	err := namedGetTx(tx, selectJobActivationByAttemptIDSQL, map[string]interface{}{
		"attempt_id": attemptID,
	}, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return JobActivationBinding{}, errors.New(apiError.MissingRecord)
		}
		return JobActivationBinding{}, err
	}
	return row, nil
}

func namedExecTx(tx *sqlx.Tx, query string, arg interface{}) (sql.Result, error) {
	return tx.NamedExec(query, arg)
}

func namedGetTx(tx *sqlx.Tx, query string, arg interface{}, dest interface{}) error {
	bound, args, err := sqlx.Named(query, arg)
	if err != nil {
		return err
	}
	return tx.Get(dest, tx.Rebind(bound), args...)
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

type predictionActivationOutboxRow struct {
	ActivationID      sql.NullString `db:"activation_id"`
	Provenance        sql.NullString `db:"provenance"`
	RegistrationID    sql.NullString `db:"registration_id"`
	ImageDigest       sql.NullString `db:"image_digest"`
	StudyServiceJobID sql.NullString `db:"study_service_job_id"`
	SourceJobID       sql.NullString `db:"source_job_id"`
	RunID             string         `db:"run_id"`
	EventType         string         `db:"event_type"`
	EventID           string         `db:"event_id"`
	Unsealed          bool           `db:"unsealed"`
	Rejected          bool           `db:"rejected"`
}

// PredictionActivationEvidence is the allowlisted projection of a run's
// activation attribution for authorized readers.
type PredictionActivationEvidence struct {
	RunID             string
	EventID           string
	EventType         string
	ActivationID      string
	Provenance        string
	RegistrationID    string
	ImageDigest       string
	StudyServiceJobID string
	SourceJobID       string
	Unsealed          bool
	Rejected          bool
}

// SelectPredictionActivationByRun reads the newest outbox event for a run
// (including unsealed or rejected rows). Materialization and trust are evaluated
// after selection — older sealed events are never scanned to inherit activation.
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
	var row predictionActivationOutboxRow
	if err := repository.PostgresSQLDBHandlerInterface.QueryRow(selectPredictionActivationByRunSQL, map[string]interface{}{
		"tenant_id": tenantID, "run_id": runID,
	}, &row); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return evidence, nil
		}
		return PredictionActivationEvidence{}, err
	}
	evidence.RunID = row.RunID
	evidence.EventID = row.EventID
	evidence.EventType = row.EventType
	evidence.Unsealed = row.Unsealed
	evidence.Rejected = row.Rejected
	if row.StudyServiceJobID.Valid {
		evidence.StudyServiceJobID = strings.TrimSpace(row.StudyServiceJobID.String)
	}
	if row.SourceJobID.Valid {
		evidence.SourceJobID = strings.TrimSpace(row.SourceJobID.String)
	}
	if evidence.Unsealed || evidence.Rejected {
		evidence.Provenance = entity.ActivationProvenanceUnknown
		return evidence, nil
	}
	if row.Provenance.Valid && strings.TrimSpace(row.Provenance.String) != "" {
		evidence.Provenance = strings.TrimSpace(row.Provenance.String)
	}
	if row.ActivationID.Valid {
		evidence.ActivationID = strings.TrimSpace(row.ActivationID.String)
	}
	if row.RegistrationID.Valid {
		evidence.RegistrationID = strings.TrimSpace(row.RegistrationID.String)
	}
	if row.ImageDigest.Valid {
		evidence.ImageDigest = strings.TrimSpace(row.ImageDigest.String)
	}
	if evidence.ActivationID == "" || evidence.Provenance != entity.ActivationProvenanceTrusted {
		evidence.Provenance = entity.ActivationProvenanceUnknown
		evidence.ActivationID = ""
	}
	return evidence, nil
}

// MarkInferenceIngestionProcessingJobQueuedIfPending atomically moves a still-
// pending execution to queued. Returns false when another writer already
// advanced the row (running/terminal) so dispatch cannot regress status.
func (repository *InferenceCommandRepository) MarkInferenceIngestionProcessingJobQueuedIfPending(
	data types.MarkQueuedProcessingDispatch,
) (bool, error) {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return false, errors.New(apiError.DatabaseError)
	}
	data.ID = strings.TrimSpace(data.ID)
	if data.ID == "" {
		return false, errors.New(apiError.InvalidPayload)
	}
	result, err := repository.PostgresSQLDBHandlerInterface.Execute(markQueuedIfPendingSQL, map[string]interface{}{
		"id":                   data.ID,
		"model_version":        nullableStringValue(data.ModelVersion),
		"modality":             nullableStringValue(data.Modality),
		"study_service_job_id": nullableStringValue(data.StudyServiceJobID),
	})
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// MarkInferenceIngestionProcessingJobQueuedFromFailedRetry atomically re-queues
// a FAILED legacy job for a genuine newer attempt. The incoming study-service
// job must already be bound as this job's newest activation attempt; stale
// historical attempt_ids and empty correlation leave FAILED untouched.
func (repository *InferenceCommandRepository) MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(
	data types.MarkQueuedProcessingDispatch,
) (bool, error) {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return false, errors.New(apiError.DatabaseError)
	}
	data.ID = strings.TrimSpace(data.ID)
	studyServiceJobID := ""
	if data.StudyServiceJobID != nil {
		studyServiceJobID = strings.TrimSpace(*data.StudyServiceJobID)
	}
	attemptID := strings.TrimSpace(data.ID) + ":" + studyServiceJobID
	if data.ID == "" || studyServiceJobID == "" {
		return false, errors.New(apiError.InvalidPayload)
	}
	result, err := repository.PostgresSQLDBHandlerInterface.Execute(markQueuedFromFailedRetrySQL, map[string]interface{}{
		"id":                   data.ID,
		"model_version":        nullableStringValue(data.ModelVersion),
		"modality":             nullableStringValue(data.Modality),
		"study_service_job_id": studyServiceJobID,
		"attempt_id":           attemptID,
	})
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// CorrelateInferenceIngestionProcessingStudyServiceJob sets study_service_job_id
// only when it is still empty. It never changes status, event markers, errors,
// or an already-bound study-service job ID.
func (repository *InferenceCommandRepository) CorrelateInferenceIngestionProcessingStudyServiceJob(
	jobID, studyServiceJobID string,
) error {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return errors.New(apiError.DatabaseError)
	}
	jobID, studyServiceJobID = strings.TrimSpace(jobID), strings.TrimSpace(studyServiceJobID)
	if jobID == "" || studyServiceJobID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	_, err := repository.PostgresSQLDBHandlerInterface.Execute(correlateStudyServiceJobSQL, map[string]interface{}{
		"id": jobID, "study_service_job_id": studyServiceJobID,
	})
	return err
}

// MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion
// correlates a reused study-service job while clearing unverified planned
// model_version. Returns false when the row is no longer a pending
// uncorrelated execution (concurrent callback/update wins).
func (repository *InferenceCommandRepository) MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(
	data types.MarkQueuedProcessingDispatch,
) (bool, error) {
	if repository.PostgresSQLDBHandlerInterface == nil {
		return false, errors.New(apiError.DatabaseError)
	}
	data.ID = strings.TrimSpace(data.ID)
	studyServiceJobID := ""
	if data.StudyServiceJobID != nil {
		studyServiceJobID = strings.TrimSpace(*data.StudyServiceJobID)
	}
	if data.ID == "" || studyServiceJobID == "" {
		return false, errors.New(apiError.InvalidPayload)
	}
	result, err := repository.PostgresSQLDBHandlerInterface.Execute(markQueuedAlreadyPresentUnknownVersionSQL, map[string]interface{}{
		"id":                   data.ID,
		"modality":             nullableStringValue(data.Modality),
		"study_service_job_id": studyServiceJobID,
	})
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// CompileActivationLineageNamedSQL exercises sqlx.Named on every A7.3 constant.
func CompileActivationLineageNamedSQL() error {
	for _, query := range []string{
		insertDeploymentActivationSQL,
		selectDeploymentActivationSQL,
		allocateJobActivationAttemptSQL,
		upsertActiveJobAttemptSQL,
		clearActiveJobAttemptSQL,
		selectJobActivationByAttemptIDSQL,
		selectActiveJobActivationSQL,
		selectPredictionActivationByRunSQL,
		markQueuedIfPendingSQL,
		markQueuedFromFailedRetrySQL,
		correlateStudyServiceJobSQL,
		updateProcessingJobSQL,
		markQueuedAlreadyPresentUnknownVersionSQL,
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
			"attempt_id":                  "attempt-1",
			"provenance":                  "trusted",
			"run_id":                      "run",
			"id":                          "job",
			"modality":                    "XA",
			"study_service_job_id":        "ss-1",
			"status":                      "queued",
			"error_message":               nil,
			"last_event_id":               nil,
			"last_event_sequence":         nil,
			"started_at":                  nil,
			"completed_at":                nil,
		}); err != nil {
			return err
		}
	}
	return nil
}

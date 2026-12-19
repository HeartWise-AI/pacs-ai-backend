package repository

import (
	"context"
	"errors"
	"strings"

	"github.com/jmoiron/sqlx"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/repository/types"
)

// ResearchCohortRepository stores research cohorts (migration 000024). Every
// statement binds its values and is scoped to the tenant. Named statements
// use CAST(... AS ...), never "::" (sqlx would read it as a parameter).
type ResearchCohortRepository struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
}

// maximumResearchCohortsListed bounds the cohort list of a tenant.
const maximumResearchCohortsListed = 500

const researchCohortColumns = `
	CAST(c.id AS text) AS id, c.tenant_id, c.name, c.description, c.kind, c.filters,
	jsonb_array_length(c.study_instance_uids) AS study_count, c.created_by, c.created_at,
	COALESCE(snap.snapshots, 0) AS snapshots, COALESCE(snap.latest_version, 0) AS latest_version,
	snap.latest_frozen_at`

const researchCohortSnapshotsJoin = `
	LEFT JOIN LATERAL (
		SELECT COUNT(*) AS snapshots, MAX(s.version) AS latest_version, MAX(s.frozen_at) AS latest_frozen_at
		FROM research_cohort_snapshots s
		WHERE s.cohort_id = c.id AND s.tenant_id = :tenant_id
	) snap ON TRUE`

const createResearchCohortSQL = `
	INSERT INTO research_cohorts (tenant_id, name, description, kind, filters, study_instance_uids, created_by, created_at)
	VALUES (:tenant_id, :name, :description, :kind, CAST(:filters AS jsonb), CAST(:study_instance_uids AS jsonb), :created_by, now())
	RETURNING CAST(id AS text) AS id, tenant_id, name, description, kind, filters, study_instance_uids,
		jsonb_array_length(study_instance_uids) AS study_count, created_by, created_at,
		0 AS snapshots, 0 AS latest_version, CAST(NULL AS timestamptz) AS latest_frozen_at`

const listResearchCohortsSQL = `
	SELECT` + researchCohortColumns + `
	FROM research_cohorts c` + researchCohortSnapshotsJoin + `
	WHERE c.tenant_id = :tenant_id
	ORDER BY c.created_at DESC, c.id DESC
	LIMIT :limit`

const getResearchCohortSQL = `
	SELECT` + researchCohortColumns + `, c.study_instance_uids
	FROM research_cohorts c` + researchCohortSnapshotsJoin + `
	WHERE c.tenant_id = :tenant_id AND c.id = CAST(:id AS uuid)`

const deleteResearchCohortSQL = `
	DELETE FROM research_cohorts WHERE tenant_id = :tenant_id AND id = CAST(:id AS uuid)`

// The next version is computed in the statement; two concurrent freezes of
// the same cohort collide on the primary key (DuplicateRecord).
const createResearchCohortSnapshotSQL = `
	INSERT INTO research_cohort_snapshots
		(cohort_id, tenant_id, version, study_instance_uids, study_count, truncated, frozen_by, frozen_at)
	SELECT c.id, c.tenant_id,
		COALESCE((SELECT MAX(s.version) FROM research_cohort_snapshots s WHERE s.cohort_id = c.id), 0) + 1,
		CAST(:study_instance_uids AS jsonb), :study_count, :truncated, :frozen_by, :frozen_at
	FROM research_cohorts c
	WHERE c.tenant_id = :tenant_id AND c.id = CAST(:cohort_id AS uuid)
	RETURNING CAST(cohort_id AS text) AS cohort_id, version, study_count, truncated, frozen_by, frozen_at`

const listResearchCohortSnapshotsSQL = `
	SELECT CAST(s.cohort_id AS text) AS cohort_id, s.version, s.study_count, s.truncated, s.frozen_by, s.frozen_at
	FROM research_cohort_snapshots s
	WHERE s.tenant_id = :tenant_id AND s.cohort_id = CAST(:cohort_id AS uuid)
	ORDER BY s.version DESC`

const getResearchCohortSnapshotSQL = `
	SELECT CAST(s.cohort_id AS text) AS cohort_id, s.version, s.study_count, s.truncated, s.frozen_by, s.frozen_at,
		s.study_instance_uids
	FROM research_cohort_snapshots s
	WHERE s.tenant_id = :tenant_id AND s.cohort_id = CAST(:cohort_id AS uuid)
	  AND (:version = 0 OR s.version = :version)
	ORDER BY s.version DESC
	LIMIT 1`

func requireCohortScope(tenantID, cohortID string) error {
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(cohortID) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	return nil
}

// inCohortTransaction runs a cohort change and its MedLog event (the outbox
// is in the same database) in one transaction: if either fails nothing is
// kept. Without audit the change is refused.
func (repository *ResearchCohortRepository) inCohortTransaction(
	ctx context.Context,
	audit types.ResearchCohortAudit,
	change func(tx *sqlx.Tx) (cohortID string, version int, err error),
) error {
	if audit == nil {
		return errors.New(apiError.CohortAuditUnavailable)
	}
	tx, err := repository.PostgresSQLDBHandlerInterface.Begin()
	if err != nil {
		return processingRunError(err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	cohortID, version, err := change(tx)
	if err != nil {
		return err
	}
	if err := audit(ctx, tx, cohortID, version); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return processingRunError(err)
	}
	committed = true
	return nil
}

// namedGet compiles a named statement exactly as the handler does and reads one row in tx.
func namedGet(ctx context.Context, tx *sqlx.Tx, statement string, args map[string]interface{}, target interface{}) error {
	query, values, err := sqlx.Named(statement, args)
	if err != nil {
		return processingRunError(err)
	}
	return processingRunError(tx.GetContext(ctx, target, tx.Rebind(query), values...))
}

// CreateResearchCohort inserts a cohort and its MedLog event, and returns it.
func (repository *ResearchCohortRepository) CreateResearchCohort(ctx context.Context, data types.CreateResearchCohort, audit types.ResearchCohortAudit) (types.ResearchCohortRow, error) {
	if strings.TrimSpace(data.TenantID) == "" || strings.TrimSpace(data.CreatedBy) == "" {
		return types.ResearchCohortRow{}, errors.New(apiError.InvalidPayload)
	}
	var row types.ResearchCohortRow
	err := repository.inCohortTransaction(ctx, audit, func(tx *sqlx.Tx) (string, int, error) {
		err := namedGet(ctx, tx, createResearchCohortSQL, map[string]interface{}{
			"tenant_id": data.TenantID, "name": data.Name, "description": data.Description, "kind": data.Kind,
			"filters": data.FiltersJSON, "study_instance_uids": data.StudiesJSON, "created_by": data.CreatedBy,
		}, &row)
		return row.ID, 0, err
	})
	if err != nil {
		return types.ResearchCohortRow{}, err
	}
	return row, nil
}

// ListResearchCohorts returns the tenant's cohorts, newest first.
func (repository *ResearchCohortRepository) ListResearchCohorts(_ context.Context, tenantID string) ([]types.ResearchCohortRow, error) {
	if strings.TrimSpace(tenantID) == "" {
		return nil, errors.New(apiError.InvalidPayload)
	}
	rows := make([]types.ResearchCohortRow, 0)
	if err := repository.PostgresSQLDBHandlerInterface.Query(listResearchCohortsSQL, map[string]interface{}{
		"tenant_id": tenantID, "limit": maximumResearchCohortsListed,
	}, &rows); err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

// GetResearchCohort returns one cohort of the tenant with its study list.
func (repository *ResearchCohortRepository) GetResearchCohort(_ context.Context, tenantID, cohortID string) (types.ResearchCohortRow, error) {
	if err := requireCohortScope(tenantID, cohortID); err != nil {
		return types.ResearchCohortRow{}, err
	}
	var row types.ResearchCohortRow
	if err := repository.PostgresSQLDBHandlerInterface.QueryRow(getResearchCohortSQL, map[string]interface{}{
		"tenant_id": tenantID, "id": cohortID,
	}, &row); err != nil {
		return types.ResearchCohortRow{}, processingRunError(err)
	}
	return row, nil
}

// DeleteResearchCohort deletes a cohort of the tenant and its snapshots, with its MedLog event.
func (repository *ResearchCohortRepository) DeleteResearchCohort(ctx context.Context, tenantID, cohortID string, audit types.ResearchCohortAudit) error {
	if err := requireCohortScope(tenantID, cohortID); err != nil {
		return err
	}
	return repository.inCohortTransaction(ctx, audit, func(tx *sqlx.Tx) (string, int, error) {
		query, values, err := sqlx.Named(deleteResearchCohortSQL, map[string]interface{}{"tenant_id": tenantID, "id": cohortID})
		if err != nil {
			return "", 0, processingRunError(err)
		}
		result, err := tx.ExecContext(ctx, tx.Rebind(query), values...)
		if err != nil {
			return "", 0, processingRunError(err)
		}
		if affected, err := result.RowsAffected(); err != nil {
			return "", 0, processingRunError(err)
		} else if affected == 0 {
			return "", 0, errors.New(apiError.MissingRecord)
		}
		return cohortID, 0, nil
	})
}

// CreateResearchCohortSnapshot stores the next frozen version of a cohort, with its MedLog event.
func (repository *ResearchCohortRepository) CreateResearchCohortSnapshot(ctx context.Context, data types.CreateResearchCohortSnapshot, audit types.ResearchCohortAudit) (types.ResearchCohortSnapshotRow, error) {
	if err := requireCohortScope(data.TenantID, data.CohortID); err != nil {
		return types.ResearchCohortSnapshotRow{}, err
	}
	var row types.ResearchCohortSnapshotRow
	err := repository.inCohortTransaction(ctx, audit, func(tx *sqlx.Tx) (string, int, error) {
		err := namedGet(ctx, tx, createResearchCohortSnapshotSQL, map[string]interface{}{
			"tenant_id": data.TenantID, "cohort_id": data.CohortID, "study_instance_uids": data.StudiesJSON,
			"study_count": data.StudyCount, "truncated": data.Truncated, "frozen_by": data.FrozenBy, "frozen_at": data.FrozenAt,
		}, &row)
		return row.CohortID, row.Version, err
	})
	if err != nil {
		return types.ResearchCohortSnapshotRow{}, err
	}
	return row, nil
}

// ListResearchCohortSnapshots returns the versions of a cohort, newest first.
func (repository *ResearchCohortRepository) ListResearchCohortSnapshots(_ context.Context, tenantID, cohortID string) ([]types.ResearchCohortSnapshotRow, error) {
	if err := requireCohortScope(tenantID, cohortID); err != nil {
		return nil, err
	}
	rows := make([]types.ResearchCohortSnapshotRow, 0)
	if err := repository.PostgresSQLDBHandlerInterface.Query(listResearchCohortSnapshotsSQL, map[string]interface{}{
		"tenant_id": tenantID, "cohort_id": cohortID,
	}, &rows); err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

// GetResearchCohortSnapshot returns one version (0: the latest) with its study list.
func (repository *ResearchCohortRepository) GetResearchCohortSnapshot(_ context.Context, tenantID, cohortID string, version int) (types.ResearchCohortSnapshotRow, error) {
	if err := requireCohortScope(tenantID, cohortID); err != nil {
		return types.ResearchCohortSnapshotRow{}, err
	}
	if version < 0 {
		return types.ResearchCohortSnapshotRow{}, errors.New(apiError.InvalidPayload)
	}
	var row types.ResearchCohortSnapshotRow
	if err := repository.PostgresSQLDBHandlerInterface.QueryRow(getResearchCohortSnapshotSQL, map[string]interface{}{
		"tenant_id": tenantID, "cohort_id": cohortID, "version": version,
	}, &row); err != nil {
		return types.ResearchCohortSnapshotRow{}, processingRunError(err)
	}
	return row, nil
}

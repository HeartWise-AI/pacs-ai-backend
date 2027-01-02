package repository

import (
	"context"
	"errors"
	"strings"

	"github.com/lib/pq"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/repository/types"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

// InferencePredictionsRepository reads the AI Predictions page: exams with
// processing runs, the latest execution of each model, and earlier executions.
// Every statement is tenant-scoped and binds every value; only fixed SQL
// fragments are chosen in Go.
type InferencePredictionsRepository struct {
	postgresqlTypes.PostgresSQLDBHandlerInterface
}

// automaticRunTriggers are the triggers shown as "Automatic": runs started by
// ingestion, and the runs imported from before processing runs existed.
const automaticRunTriggers = `('AUTO', 'LEGACY_IMPORT')`

// predictionsScopeFragment restricts the runs aliased r to the exams of a scope.
func predictionsScopeFragment(scope types.PredictionsScope) (string, error) {
	const prefix = ` AND r.study_instance_uid IN (
			SELECT scope_runs.study_instance_uid FROM ingestion_processing_runs scope_runs
			WHERE scope_runs.tenant_id = :tenant_id AND `
	// The run of another procedure phase is not a run of the exam's results:
	// it puts no exam in a launcher's scope.
	const diagnostic = ` AND NOT EXISTS (
				SELECT 1 FROM ingestion_processing_jobs phase_jobs
				WHERE phase_jobs.processing_run_id = scope_runs.id
					AND phase_jobs.tenant_id = :tenant_id
					AND phase_jobs.procedure_phase <> 'diagnostic'))`
	switch scope {
	case types.PredictionsScopeAll:
		return "", nil
	case types.PredictionsScopeRequestedBy:
		return prefix + `scope_runs.requested_by_user_id = :requested_by_user_id` + diagnostic, nil
	case types.PredictionsScopeAutomatic:
		return prefix + `scope_runs.run_trigger IN ` + automaticRunTriggers + diagnostic, nil
	case types.PredictionsScopePeople:
		return prefix + `scope_runs.requested_by_user_id IS NOT NULL` + diagnostic, nil
	default:
		return "", errors.New(apiError.InvalidPayload)
	}
}

// predictionsRunFilterFragment keeps the runs aliased r of a launcher scope (export lines).
func predictionsRunFilterFragment(scope types.PredictionsScope) (string, error) {
	switch scope {
	case "", types.PredictionsScopeAll:
		return "", nil
	case types.PredictionsScopeRequestedBy:
		return ` AND r.requested_by_user_id = :requested_by_user_id`, nil
	case types.PredictionsScopeAutomatic:
		return ` AND r.run_trigger IN ` + automaticRunTriggers, nil
	case types.PredictionsScopePeople:
		return ` AND r.requested_by_user_id IS NOT NULL`, nil
	default:
		return "", errors.New(apiError.InvalidPayload)
	}
}

func predictionsStatusFragment(status types.PredictionsExamStatus) (string, error) {
	switch status {
	case types.PredictionsExamStatusAny:
		return "", nil
	case types.PredictionsExamStatusActive:
		return ` AND exams.any_active`, nil
	case types.PredictionsExamStatusAttention:
		return ` AND exams.any_attention`, nil
	case types.PredictionsExamStatusCompleted:
		return ` AND exams.all_completed`, nil
	default:
		return "", errors.New(apiError.InvalidPayload)
	}
}

// escapeLikePattern makes user text match literally inside ILIKE ... ESCAPE '\'.
func escapeLikePattern(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

// predictionExecutionEventSQL is the last event of an execution aliased
// activity_jobs, exactly as the expression index of migration 000013 has it.
const predictionExecutionEventSQL = `COALESCE(activity_jobs.completed_at, activity_jobs.started_at)`

// predictionActivitySQL is the activity time of an execution aliased j of a
// run aliased r.
const predictionActivitySQL = `COALESCE(j.completed_at, j.started_at, r.created_at)`

// The status filter asks what the latest execution of each model means for the
// exam. The execution says which of an exam's runs still counts for that model
// (a failed model that was run again since no longer does); what it means
// comes from the stored outcome of its run, never from counting executions
// again:
//
//	SUCCESS, SUCCESS_WITH_SKIPS       completed
//	PARTIAL_SUCCESS, FAILED           needs attention, for the model that failed or was cancelled
//	NO_RESULT                         needs attention, unless the run expired
//	any, for a model that expired     neither: it never ran
//	CANCELLED                         neither: a person ended the run
//
// A skipped model therefore needs attention only when its run gave no result.
// A model that failed in a run still active needs attention at once.
const (
	predictionNeedsAttentionSQL = `(
					(latest.status = 'failed' AND latest.run_outcome IS DISTINCT FROM 'CANCELLED')
					OR (latest.status = 'cancelled' AND latest.run_outcome IN ('PARTIAL_SUCCESS', 'FAILED'))
					OR (latest.status = 'skipped' AND NOT latest.expired AND latest.run_outcome IN ('NO_RESULT', 'FAILED')))`
	predictionIsDoneSQL = `latest.status = 'completed'
					OR (latest.status = 'skipped' AND NOT latest.expired AND COALESCE(latest.run_outcome, '') IN ('SUCCESS_WITH_SKIPS', 'PARTIAL_SUCCESS'))`
)

// buildListPredictionExamsQuery returns the exam page statement and its arguments.
//
// The activity time of an execution is a real event: when it completed, else
// when it started, else when its run was created (predictionActivitySQL).
// updated_at is never used: reconciliation and restarts touch it without
// anything happening to the exam. An exam's last activity is the latest
// activity of the newest execution of each of its models; the page is ordered
// by it and the date filter applies to it.
//
// exam_keys narrows the tenant's exams by scope, and when a start date is
// given to the exams with a run created or an execution completed or started
// since then: a superset of those whose last activity is in range, which the
// indexes on runs (tenant_id, created_at) and on executions (tenant_id,
// COALESCE(completed_at, started_at)) serve; latest keeps the newest
// execution of each model of those exams and marks
// the stalled ones exactly like predictionExecutionState does; exams
// aggregates the latest states (a stalled model needs attention and is not
// active; an expired one needs neither); meta picks the stored patient ID, accession,
// modalities and study date from the candidates of those executions.
func buildListPredictionExamsQuery(data types.ListPredictionExams) (string, map[string]interface{}, error) {
	scope, err := predictionsScopeFragment(data.Scope)
	if err != nil {
		return "", nil, err
	}
	if data.RestrictToStudies {
		scope += ` AND r.study_instance_uid = ANY(:study_instance_uids)`
	}
	if data.PrivateFrom != nil {
		scope += ` AND ` + orthancRepository.ResultsVisibleSQL("r.study_instance_uid")
	}
	status, err := predictionsStatusFragment(data.Status)
	if err != nil {
		return "", nil, err
	}
	args := map[string]interface{}{
		"tenant_id":            data.TenantID,
		"requested_by_user_id": data.RequestedByUserID,
		"model_name":           data.ModelName,
		"stalled_before":       data.StalledBefore,
		"limit":                data.Limit,
		"offset":               data.Offset,
	}
	if data.PrivateFrom != nil {
		args["results_viewer"] = data.PrivateFrom.UserID
	}
	if data.RestrictToStudies {
		args["study_instance_uids"] = pq.Array(data.StudyInstanceUIDs)
	}

	examKeys := `
			SELECT DISTINCT r.study_instance_uid
			FROM ingestion_processing_runs r
			WHERE r.tenant_id = :tenant_id` + scope
	if data.From != nil {
		examKeys = `
			SELECT r.study_instance_uid
			FROM ingestion_processing_runs r
			WHERE r.tenant_id = :tenant_id AND r.created_at >= :from` + scope + `
			UNION
			SELECT r.study_instance_uid
			FROM ingestion_processing_jobs activity_jobs
			JOIN ingestion_processing_runs r
				ON r.id = activity_jobs.processing_run_id AND r.tenant_id = :tenant_id
			WHERE activity_jobs.tenant_id = :tenant_id
			  AND activity_jobs.procedure_phase = 'diagnostic'
			  AND ` + predictionExecutionEventSQL + ` >= :from` + scope
		args["from"] = *data.From
	}
	latestFilters := hiddenModelsFilter("j", args)
	if data.ModelName != "" {
		latestFilters += ` AND j.model_name = :model_name`
	}

	pageFilters := status
	if data.From != nil {
		pageFilters += ` AND exams.last_activity_at >= :from`
	}
	if data.To != nil {
		pageFilters += ` AND exams.last_activity_at < :to`
		args["to"] = *data.To
	}
	if modality := strings.ToUpper(strings.TrimSpace(data.Modality)); modality != "" {
		pageFilters += ` AND (exams.dispatched_with_modality OR meta.modalities_in_study ILIKE :modality_pattern ESCAPE '\')`
		args["modality"] = modality
		args["modality_pattern"] = "%" + escapeLikePattern(modality) + "%"
	} else {
		args["modality"] = ""
	}
	if search := strings.TrimSpace(data.Search); search != "" {
		pageFilters += ` AND (meta.patient_id ILIKE :search_pattern ESCAPE '\'
			OR meta.accession_number ILIKE :search_pattern ESCAPE '\'
			OR exams.study_instance_uid = :search)`
		args["search"] = search
		args["search_pattern"] = "%" + escapeLikePattern(search) + "%"
	}

	if data.LeaveOutProvisional {
		pageFilters += ` AND ` + hasMoreThanProvisionalSQL("exams.study_instance_uid", latestFilters)
	}

	query := `
		WITH exam_keys AS (` + examKeys + `
		),
		latest AS (
			SELECT DISTINCT ON (r.study_instance_uid, j.model_name)
				r.study_instance_uid, j.model_name, CAST(j.status AS text) AS status, j.modality, j.candidate_id,
				` + predictionActivitySQL + ` AS activity_at,
				(CAST(j.status AS text) IN ('pending', 'queued')
					AND NULLIF(BTRIM(j.study_service_job_id), '') IS NULL
					AND r.created_at < :stalled_before) AS stalled,
				(CAST(j.status AS text) = 'skipped'
					AND COALESCE(j.skip_reason_code, '') = 'EXPIRED_NEVER_RAN') AS expired,
				CAST(r.outcome AS text) AS run_outcome
			FROM exam_keys
			JOIN ingestion_processing_runs r
				ON r.tenant_id = :tenant_id AND r.study_instance_uid = exam_keys.study_instance_uid
			JOIN ingestion_processing_jobs j
				ON j.processing_run_id = r.id AND j.tenant_id = :tenant_id
				AND j.procedure_phase = 'diagnostic'
			WHERE TRUE` + latestFilters + `
			ORDER BY r.study_instance_uid, j.model_name, ` + shownExecutionOrderSQL("r", "j") + `
		),
		exams AS (
			SELECT latest.study_instance_uid,
				MAX(latest.activity_at) AS last_activity_at,
				BOOL_OR(latest.status IN ('pending', 'queued', 'running') AND NOT latest.stalled) AS any_active,
				BOOL_OR(latest.stalled OR ` + predictionNeedsAttentionSQL + `) AS any_attention,
				BOOL_AND(` + predictionIsDoneSQL + `) AS all_completed,
				BOOL_OR(UPPER(COALESCE(latest.modality, '')) = :modality) AS dispatched_with_modality
			FROM latest
			GROUP BY latest.study_instance_uid
		),
		meta AS (
			SELECT DISTINCT ON (latest.study_instance_uid)
				latest.study_instance_uid, c.patient_id, c.accession_number, c.modalities_in_study, c.study_date
			FROM latest
			JOIN ingestion_candidates c ON c.id = latest.candidate_id AND c.tenant_id = :tenant_id
			ORDER BY latest.study_instance_uid,
				(c.patient_id IS NULL AND c.accession_number IS NULL), c.updated_at DESC, c.id
		)
		SELECT exams.study_instance_uid, exams.last_activity_at,
			meta.patient_id, meta.accession_number, meta.modalities_in_study, meta.study_date,
			COUNT(*) OVER () AS total
		FROM exams
		LEFT JOIN meta ON meta.study_instance_uid = exams.study_instance_uid
		WHERE TRUE` + pageFilters + `
		ORDER BY exams.last_activity_at DESC, exams.study_instance_uid DESC
		LIMIT :limit OFFSET :offset`
	return query, args, nil
}

// ListPredictionExams returns one page of exams, most recent activity first,
// and the number of exams matching the filters.
func (repository *InferencePredictionsRepository) ListPredictionExams(_ context.Context, data types.ListPredictionExams) (types.PredictionExamPage, error) {
	if strings.TrimSpace(data.TenantID) == "" || data.Limit <= 0 || data.Offset < 0 ||
		(data.Scope == types.PredictionsScopeRequestedBy && strings.TrimSpace(data.RequestedByUserID) == "") {
		return types.PredictionExamPage{}, errors.New(apiError.InvalidPayload)
	}
	if data.RestrictToStudies && len(data.StudyInstanceUIDs) == 0 {
		return types.PredictionExamPage{Exams: []types.PredictionExamRow{}}, nil
	}
	query, args, err := buildListPredictionExamsQuery(data)
	if err != nil {
		return types.PredictionExamPage{}, err
	}
	rows := make([]types.PredictionExamRow, 0)
	if err := repository.PostgresSQLDBHandlerInterface.Query(query, args, &rows); err != nil {
		return types.PredictionExamPage{}, processingRunError(err)
	}
	page := types.PredictionExamPage{Exams: rows}
	if len(rows) > 0 {
		page.Total = rows[0].Total
	}
	return page, nil
}

const predictionExecutionColumns = `
	r.study_instance_uid, r.id AS run_id, r.run_number, r.run_trigger, r.phase AS run_phase, r.outcome AS run_outcome,
	r.attention_reasons AS run_attention_reasons, r.requested_by_user_id,
	r.created_at AS run_created_at, r.cancelled_at,
	j.id AS execution_id, j.model_name, j.model_version, j.modality, j.status,
	j.study_service_job_id, j.error_message, j.skip_reason_code, j.skip_reason_message,
	j.started_at, j.completed_at, j.created_at, j.updated_at, j.exam_coverage,
	c.status AS candidate_status`

const predictionExecutionJoins = `
	FROM ingestion_processing_runs r
	JOIN ingestion_processing_jobs j ON j.processing_run_id = r.id AND j.tenant_id = :tenant_id
		AND j.procedure_phase = 'diagnostic'
	LEFT JOIN ingestion_candidates c ON c.id = j.candidate_id AND c.tenant_id = :tenant_id`

// ListPredictionExecutions returns the executions of a bounded set of exams:
// the newest of each model (with the number of earlier ones) or all of them,
// grouped by exam, newest run first.
func (repository *InferencePredictionsRepository) ListPredictionExecutions(_ context.Context, data types.ListPredictionExecutions) ([]types.PredictionExecutionRow, error) {
	rows := make([]types.PredictionExecutionRow, 0)
	if len(data.StudyInstanceUIDs) == 0 {
		return rows, nil
	}
	if strings.TrimSpace(data.TenantID) == "" ||
		(data.LaunchedBy == types.PredictionsScopeRequestedBy && strings.TrimSpace(data.RequestedByUserID) == "") {
		return nil, errors.New(apiError.InvalidPayload)
	}
	runFilter, err := predictionsRunFilterFragment(data.LaunchedBy)
	if err != nil {
		return nil, err
	}
	filters := runFilter
	if data.ModelName != "" {
		filters += ` AND j.model_name = :model_name`
	}
	args := map[string]interface{}{
		"tenant_id":            data.TenantID,
		"study_instance_uids":  pq.Array(data.StudyInstanceUIDs),
		"model_name":           data.ModelName,
		"requested_by_user_id": data.RequestedByUserID,
	}
	filters += hiddenModelsFilter("j", args)
	if data.RunsCreatedBefore != nil {
		filters += ` AND r.created_at <= :runs_created_before`
		args["runs_created_before"] = *data.RunsCreatedBefore
	}
	where := `
	WHERE r.tenant_id = :tenant_id AND r.study_instance_uid = ANY(:study_instance_uids)` + filters

	// Each execution says what it was sent of its exam, and the newest
	// execution of a model is never one on a part of the exam when one
	// that is not exists (shownExecutionOrderSQL), whatever the switch
	// says now.
	columns := predictionExecutionColumns
	var query string
	if data.LatestOnly {
		query = `SELECT * FROM (
			SELECT DISTINCT ON (r.study_instance_uid, j.model_name)` + columns + `,
				(COUNT(*) OVER (PARTITION BY r.study_instance_uid, j.model_name) - 1) AS earlier_runs` +
			predictionExecutionJoins + where + `
			ORDER BY r.study_instance_uid, j.model_name, ` + shownExecutionOrderSQL("r", "j") + `
		) latest
		ORDER BY latest.study_instance_uid, latest.model_name`
	} else {
		query = `SELECT` + columns + `, 0 AS earlier_runs` + predictionExecutionJoins + where + `
		ORDER BY r.study_instance_uid, r.run_number DESC, j.created_at ASC, j.id ASC`
	}
	if err := repository.PostgresSQLDBHandlerInterface.Query(query, args, &rows); err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

// ListPredictionModelHistory returns the executions of one model on one exam,
// newest first, with one extra row to tell whether more exist.
func (repository *InferencePredictionsRepository) ListPredictionModelHistory(_ context.Context, data types.ListPredictionModelHistory) ([]types.PredictionExecutionRow, error) {
	if strings.TrimSpace(data.TenantID) == "" || strings.TrimSpace(data.StudyInstanceUID) == "" ||
		strings.TrimSpace(data.ModelName) == "" || data.Limit <= 0 || data.Offset < 0 {
		return nil, errors.New(apiError.InvalidPayload)
	}
	rows := make([]types.PredictionExecutionRow, 0)
	columns := predictionExecutionColumns
	args := map[string]interface{}{
		"tenant_id": data.TenantID, "study_instance_uid": data.StudyInstanceUID,
		"model_name": data.ModelName, "limit": data.Limit + 1, "offset": data.Offset,
	}
	err := repository.PostgresSQLDBHandlerInterface.Query(`SELECT`+columns+`, 0 AS earlier_runs`+predictionExecutionJoins+`
		WHERE r.tenant_id = :tenant_id AND r.study_instance_uid = :study_instance_uid AND j.model_name = :model_name`+
		hiddenModelsFilter("j", args)+`
		ORDER BY r.run_number DESC, j.created_at DESC, j.id DESC
		LIMIT :limit OFFSET :offset`, args, &rows)
	if err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

// ListPredictionLaunchers counts the runs of each exam by trigger and requester.
func (repository *InferencePredictionsRepository) ListPredictionLaunchers(_ context.Context, tenantID string, studyInstanceUIDs []string) ([]types.PredictionLauncherRow, error) {
	rows := make([]types.PredictionLauncherRow, 0)
	if len(studyInstanceUIDs) == 0 {
		return rows, nil
	}
	if strings.TrimSpace(tenantID) == "" {
		return nil, errors.New(apiError.InvalidPayload)
	}
	args := map[string]interface{}{"tenant_id": tenantID, "study_instance_uids": pq.Array(studyInstanceUIDs)}
	err := repository.PostgresSQLDBHandlerInterface.Query(`
		SELECT r.study_instance_uid, r.run_trigger, r.requested_by_user_id,
			COUNT(*) AS runs, MIN(r.created_at) AS first_at
		FROM ingestion_processing_runs r
		WHERE r.tenant_id = :tenant_id AND r.study_instance_uid = ANY(:study_instance_uids)
			AND NOT EXISTS (
				SELECT 1 FROM ingestion_processing_jobs phase_jobs
				WHERE phase_jobs.processing_run_id = r.id
					AND phase_jobs.tenant_id = :tenant_id
					AND phase_jobs.procedure_phase <> 'diagnostic')`+hiddenRunsFilter("r", args)+`
		GROUP BY r.study_instance_uid, r.run_trigger, r.requested_by_user_id
		ORDER BY r.study_instance_uid, first_at ASC`, args, &rows)
	if err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

// buildCountReturnedReportsQuery returns the report-counts statement and its
// arguments. The time expression is exactly the one of the
// idx_ingestion_processing_jobs_tenant_activity index (migration 000013) so
// the range is served by (tenant_id, COALESCE(completed_at, started_at)).
// A provisional result is not counted: the one of the whole exam is.
func buildCountReturnedReportsQuery(data types.CountReturnedReports) (string, map[string]interface{}) {
	query := `
		SELECT j.model_name,
			COALESCE(j.model_version, '') AS model_version,
			COALESCE(j.modality, '') AS modality,
			COUNT(*) AS completed_count
		FROM ingestion_processing_jobs j
		WHERE j.tenant_id = :tenant_id
		  AND CAST(j.status AS text) = 'completed'
		  AND j.procedure_phase = 'diagnostic'
		  AND (j.exam_coverage IS NULL OR j.exam_coverage->>'kind' = 'whole')
		  AND COALESCE(j.processing_run_id, '') NOT LIKE 'partial-exam-%'
		  AND COALESCE(j.completed_at, j.started_at) >= :from
		  AND COALESCE(j.completed_at, j.started_at) < :to
		GROUP BY 1, 2, 3
		ORDER BY 1, 2, 3`
	return query, map[string]interface{}{
		"tenant_id": data.TenantID,
		"from":      data.From,
		"to":        data.To,
	}
}

// CountReturnedReports counts the completed executions ("reports returned")
// of each model version and modality of a tenant in [From, To).
func (repository *InferencePredictionsRepository) CountReturnedReports(_ context.Context, data types.CountReturnedReports) ([]types.ReturnedReportCountRow, error) {
	if strings.TrimSpace(data.TenantID) == "" || data.From.IsZero() || data.To.IsZero() || !data.From.Before(data.To) {
		return nil, errors.New(apiError.InvalidPayload)
	}
	query, args := buildCountReturnedReportsQuery(data)
	rows := make([]types.ReturnedReportCountRow, 0)
	if err := repository.PostgresSQLDBHandlerInterface.Query(query, args, &rows); err != nil {
		return nil, processingRunError(err)
	}
	return rows, nil
}

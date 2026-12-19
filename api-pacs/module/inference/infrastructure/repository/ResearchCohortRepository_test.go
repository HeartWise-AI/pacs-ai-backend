package repository

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/repository/types"
)

const testCohortID = "4b2a7f0e-1c3d-4e5f-8a9b-0c1d2e3f4a5b"

// sqlmock does not parse SQL: compile every named statement the way the
// handler does (sqlx) and check that no "::" cast or unbound name survives.
func TestResearchCohortStatementsSurviveNamedQueryCompilation(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	statements := map[string]struct {
		sql  string
		args map[string]interface{}
	}{
		"create": {createResearchCohortSQL, map[string]interface{}{
			"tenant_id": "tenant-a", "name": "n", "description": "d", "kind": "studies",
			"filters": "{}", "study_instance_uids": `["1.2.3.4"]`, "created_by": "user-a",
		}},
		"list":   {listResearchCohortsSQL, map[string]interface{}{"tenant_id": "tenant-a", "limit": 500}},
		"get":    {getResearchCohortSQL, map[string]interface{}{"tenant_id": "tenant-a", "id": testCohortID}},
		"delete": {deleteResearchCohortSQL, map[string]interface{}{"tenant_id": "tenant-a", "id": testCohortID}},
		"freeze": {createResearchCohortSnapshotSQL, map[string]interface{}{
			"tenant_id": "tenant-a", "cohort_id": testCohortID, "study_instance_uids": "[]",
			"study_count": 0, "truncated": false, "frozen_by": "user-a", "frozen_at": now,
		}},
		"snapshots": {listResearchCohortSnapshotsSQL, map[string]interface{}{"tenant_id": "tenant-a", "cohort_id": testCohortID}},
		"snapshot":  {getResearchCohortSnapshotSQL, map[string]interface{}{"tenant_id": "tenant-a", "cohort_id": testCohortID, "version": 2}},
	}
	for name, statement := range statements {
		t.Run(name, func(t *testing.T) {
			require.NotContains(t, statement.sql, "::", "sqlx turns :: into :")
			compiled, args, err := sqlx.Named(statement.sql, statement.args)
			require.NoError(t, err)
			require.NotContains(t, compiled, ":", "every :name is bound")
			require.Equal(t, strings.Count(compiled, "?"), len(args))
			if name == "create" {
				require.Contains(t, statement.sql, "VALUES (:tenant_id,")
			} else {
				require.Contains(t, statement.sql, "tenant_id = :tenant_id", "tenant-scoped")
			}
		})
	}
}

func TestRestrictedPredictionExamsQueryCompilesAndBindsTheStudyList(t *testing.T) {
	query, args, err := buildListPredictionExamsQuery(types.ListPredictionExams{
		TenantID: "tenant-a", Scope: types.PredictionsScopeAll, RestrictToStudies: true,
		StudyInstanceUIDs: []string{"1.2.840.99999.1", "1.2.840.99999.2"}, Limit: 200,
	})
	require.NoError(t, err)
	require.Contains(t, query, "AND r.study_instance_uid = ANY(:study_instance_uids)")
	require.Equal(t, pq.Array([]string{"1.2.840.99999.1", "1.2.840.99999.2"}), args["study_instance_uids"])
	require.NotContains(t, query, "1.2.840.99999.1", "UIDs are bound, never inlined")
	compiled, _, err := sqlx.Named(query, args)
	require.NoError(t, err)
	require.NotContains(t, compiled, ":study_instance_uids")

	from := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	query, _, err = buildListPredictionExamsQuery(types.ListPredictionExams{
		TenantID: "tenant-a", Scope: types.PredictionsScopeAutomatic, RestrictToStudies: true,
		StudyInstanceUIDs: []string{"1.2.840.99999.1"}, From: &from, Limit: 200,
	})
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(query, "AND r.study_instance_uid = ANY(:study_instance_uids)"),
		"both pre-filter branches keep the study restriction")

	query, args, err = buildListPredictionExamsQuery(types.ListPredictionExams{TenantID: "tenant-a", Scope: types.PredictionsScopeAll, Limit: 25})
	require.NoError(t, err)
	require.NotContains(t, query, "study_instance_uids")
	require.NotContains(t, args, "study_instance_uids")
}

func TestRestrictedPredictionExamsWithAnEmptyListReadNothing(t *testing.T) {
	handler := &processingRunTestHandler{query: func(string, interface{}, interface{}) error {
		t.Fatal("an empty cohort must not query")
		return nil
	}}
	repository := InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler}
	page, err := repository.ListPredictionExams(context.Background(), types.ListPredictionExams{
		TenantID: "tenant-a", Scope: types.PredictionsScopeAll, RestrictToStudies: true, Limit: 10,
	})
	require.NoError(t, err)
	require.Empty(t, page.Exams)
	require.Zero(t, page.Total)
}

func TestPredictionExecutionsCanStopAtAFreezeTime(t *testing.T) {
	var statement string
	var bound map[string]interface{}
	handler := &processingRunTestHandler{query: func(query string, model interface{}, _ interface{}) error {
		statement, bound = query, model.(map[string]interface{})
		return nil
	}}
	repository := InferencePredictionsRepository{PostgresSQLDBHandlerInterface: handler}
	frozenAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	_, err := repository.ListPredictionExecutions(context.Background(), types.ListPredictionExecutions{
		TenantID: "tenant-a", StudyInstanceUIDs: []string{"1.2.3.4"}, RunsCreatedBefore: &frozenAt,
	})
	require.NoError(t, err)
	require.Contains(t, statement, "AND r.created_at <= :runs_created_before")
	require.Equal(t, frozenAt, bound["runs_created_before"])
	_, _, err = sqlx.Named(statement, bound)
	require.NoError(t, err)

	_, err = repository.ListPredictionExecutions(context.Background(), types.ListPredictionExecutions{
		TenantID: "tenant-a", StudyInstanceUIDs: []string{"1.2.3.4"},
	})
	require.NoError(t, err)
	require.NotContains(t, statement, "runs_created_before")
}

func TestResearchCohortRepositoryScopesEveryReadToTheTenant(t *testing.T) {
	var bound []map[string]interface{}
	handler := &processingRunTestHandler{
		queryRow: func(_ string, model interface{}, _ interface{}) error {
			bound = append(bound, model.(map[string]interface{}))
			return sql.ErrNoRows
		},
		query: func(_ string, model interface{}, _ interface{}) error {
			bound = append(bound, model.(map[string]interface{}))
			return nil
		},
	}
	repository := ResearchCohortRepository{PostgresSQLDBHandlerInterface: handler}
	ctx := context.Background()

	_, err := repository.GetResearchCohort(ctx, "tenant-b", testCohortID)
	require.EqualError(t, err, apiError.MissingRecord, "a cohort of another tenant is missing")
	_, err = repository.GetResearchCohortSnapshot(ctx, "tenant-b", testCohortID, 0)
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = repository.ListResearchCohorts(ctx, "tenant-b")
	require.NoError(t, err)
	_, err = repository.ListResearchCohortSnapshots(ctx, "tenant-b", testCohortID)
	require.NoError(t, err)
	require.Len(t, bound, 4)
	for _, args := range bound {
		require.Equal(t, "tenant-b", args["tenant_id"])
	}

	_, err = repository.GetResearchCohort(ctx, "", testCohortID)
	require.EqualError(t, err, apiError.InvalidPayload)
	_, err = repository.ListResearchCohorts(ctx, " ")
	require.EqualError(t, err, apiError.InvalidPayload)
	_, err = repository.GetResearchCohortSnapshot(ctx, "tenant-a", testCohortID, -1)
	require.EqualError(t, err, apiError.InvalidPayload)
	require.Len(t, bound, 4, "invalid requests never reach the database")
}

func cohortTxRepository(t *testing.T) (ResearchCohortRepository, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	handler := &processingRunTestHandler{db: sqlx.NewDb(db, "pgx")}
	return ResearchCohortRepository{PostgresSQLDBHandlerInterface: handler}, mock
}

var researchCohortReturnColumns = []string{
	"id", "tenant_id", "name", "description", "kind", "filters", "study_instance_uids", "study_count",
	"created_by", "created_at", "snapshots", "latest_version", "latest_frozen_at",
}

func TestResearchCohortChangesCommitWithTheirMedLogEvent(t *testing.T) {
	repository, mock := cohortTxRepository(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO research_cohorts").
		WithArgs("tenant-a", "n", "", "studies", "{}", `["1.2.3.4"]`, "user-a").
		WillReturnRows(sqlmock.NewRows(researchCohortReturnColumns).AddRow(
			testCohortID, "tenant-a", "n", "", "studies", []byte("{}"), []byte(`["1.2.3.4"]`), 1, "user-a", now, 0, 0, nil))
	mock.ExpectExec("INSERT INTO medlog_outbox").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	var audited []string
	audit := func(ctx context.Context, exec sqlx.ExecerContext, cohortID string, version int) error {
		_, isTx := exec.(*sqlx.Tx)
		require.True(t, isTx, "the event is written in the change's transaction")
		audited = append(audited, cohortID)
		_, err := exec.ExecContext(ctx, "INSERT INTO medlog_outbox (tenant_id) VALUES ($1)", "tenant-a")
		return err
	}
	row, err := repository.CreateResearchCohort(context.Background(), types.CreateResearchCohort{
		TenantID: "tenant-a", Name: "n", Kind: "studies", FiltersJSON: "{}", StudiesJSON: `["1.2.3.4"]`, CreatedBy: "user-a",
	}, audit)
	require.NoError(t, err)
	require.Equal(t, testCohortID, row.ID)
	require.Equal(t, []string{testCohortID}, audited)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResearchCohortChangesRollBackWhenTheMedLogEventFails(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	failing := func(context.Context, sqlx.ExecerContext, string, int) error {
		return errors.New(apiError.CohortAuditUnavailable)
	}
	ctx := context.Background()

	repository, mock := cohortTxRepository(t)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO research_cohorts").WillReturnRows(sqlmock.NewRows(researchCohortReturnColumns).AddRow(
		testCohortID, "tenant-a", "n", "", "studies", []byte("{}"), []byte("[]"), 0, "user-a", now, 0, 0, nil))
	mock.ExpectRollback()
	_, err := repository.CreateResearchCohort(ctx, types.CreateResearchCohort{TenantID: "tenant-a", Name: "n", Kind: "studies", FiltersJSON: "{}", StudiesJSON: "[]", CreatedBy: "user-a"}, failing)
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.NoError(t, mock.ExpectationsWereMet())

	repository, mock = cohortTxRepository(t)
	var version int
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO research_cohort_snapshots").WillReturnRows(sqlmock.NewRows(
		[]string{"cohort_id", "version", "study_count", "truncated", "frozen_by", "frozen_at"}).AddRow(testCohortID, 3, 1, false, "user-a", now))
	mock.ExpectRollback()
	_, err = repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{TenantID: "tenant-a", CohortID: testCohortID, StudiesJSON: "[]", FrozenBy: "user-a", FrozenAt: now},
		func(_ context.Context, _ sqlx.ExecerContext, _ string, v int) error {
			version = v
			return errors.New(apiError.CohortAuditUnavailable)
		})
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.Equal(t, 3, version, "the audit gets the new version")
	require.NoError(t, mock.ExpectationsWereMet())

	repository, mock = cohortTxRepository(t)
	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM research_cohorts").WithArgs("tenant-a", testCohortID).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()
	require.EqualError(t, repository.DeleteResearchCohort(ctx, "tenant-a", testCohortID, failing), apiError.CohortAuditUnavailable)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestResearchCohortChangesNeedAnAuditAndMatchTheTenant(t *testing.T) {
	ctx := context.Background()
	repository, mock := cohortTxRepository(t)
	_, err := repository.CreateResearchCohort(ctx, types.CreateResearchCohort{TenantID: "tenant-a", CreatedBy: "user-a"}, nil)
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.EqualError(t, repository.DeleteResearchCohort(ctx, "tenant-a", testCohortID, nil), apiError.CohortAuditUnavailable)
	require.NoError(t, mock.ExpectationsWereMet(), "no transaction without an audit")

	called := false
	audit := func(context.Context, sqlx.ExecerContext, string, int) error { called = true; return nil }
	mock.ExpectBegin()
	mock.ExpectExec("DELETE FROM research_cohorts").WithArgs("tenant-b", testCohortID).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectRollback()
	require.EqualError(t, repository.DeleteResearchCohort(ctx, "tenant-b", testCohortID, audit), apiError.MissingRecord)
	mock.ExpectBegin()
	mock.ExpectQuery("INSERT INTO research_cohort_snapshots").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg(), "tenant-b", testCohortID).
		WillReturnError(sql.ErrNoRows)
	mock.ExpectRollback()
	_, err = repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{TenantID: "tenant-b", CohortID: testCohortID, StudiesJSON: "[]", FrozenBy: "u"}, audit)
	require.EqualError(t, err, apiError.MissingRecord, "another tenant's cohort is missing")
	require.False(t, called, "nothing to log when nothing changed")
	require.NoError(t, mock.ExpectationsWereMet())
}

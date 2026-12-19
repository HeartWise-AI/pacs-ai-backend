package repository

import (
	"context"
	"database/sql"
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

func TestResearchCohortRepositoryScopesEveryCallToTheTenant(t *testing.T) {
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
		execute: func(_ string, model interface{}) (sql.Result, error) {
			bound = append(bound, model.(map[string]interface{}))
			return sqlmock.NewResult(0, 0), nil
		},
	}
	repository := ResearchCohortRepository{PostgresSQLDBHandlerInterface: handler}
	ctx := context.Background()

	_, err := repository.GetResearchCohort(ctx, "tenant-b", testCohortID)
	require.EqualError(t, err, apiError.MissingRecord, "a cohort of another tenant is missing")
	require.EqualError(t, repository.DeleteResearchCohort(ctx, "tenant-b", testCohortID), apiError.MissingRecord)
	_, err = repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{TenantID: "tenant-b", CohortID: testCohortID, StudiesJSON: "[]", FrozenBy: "u"})
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = repository.GetResearchCohortSnapshot(ctx, "tenant-b", testCohortID, 0)
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = repository.ListResearchCohorts(ctx, "tenant-b")
	require.NoError(t, err)
	_, err = repository.ListResearchCohortSnapshots(ctx, "tenant-b", testCohortID)
	require.NoError(t, err)
	require.Len(t, bound, 6)
	for _, args := range bound {
		require.Equal(t, "tenant-b", args["tenant_id"])
	}

	_, err = repository.GetResearchCohort(ctx, "", testCohortID)
	require.EqualError(t, err, apiError.InvalidPayload)
	_, err = repository.ListResearchCohorts(ctx, " ")
	require.EqualError(t, err, apiError.InvalidPayload)
	_, err = repository.GetResearchCohortSnapshot(ctx, "tenant-a", testCohortID, -1)
	require.EqualError(t, err, apiError.InvalidPayload)
	require.Len(t, bound, 6, "invalid requests never reach the database")
}

func TestResearchCohortDeleteReportsSuccess(t *testing.T) {
	handler := &processingRunTestHandler{execute: func(string, interface{}) (sql.Result, error) {
		return sqlmock.NewResult(0, 1), nil
	}}
	repository := ResearchCohortRepository{PostgresSQLDBHandlerInterface: handler}
	require.NoError(t, repository.DeleteResearchCohort(context.Background(), "tenant-a", testCohortID))
}

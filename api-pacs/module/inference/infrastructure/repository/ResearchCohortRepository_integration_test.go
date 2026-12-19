package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/repository/types"
)

type cohortIntegrationTxHandler struct {
	worklistIntegrationTxHandler
}

func (handler *cohortIntegrationTxHandler) Execute(statement string, model interface{}) (sql.Result, error) {
	return handler.tx.NamedExec(statement, model)
}

// Runs against a database with migration 000024 applied (synthetic data,
// rolled back): WORKLIST_INTEGRATION_DATABASE_URL=postgres://...
func TestResearchCohortRepositoryAgainstPostgreSQL(t *testing.T) {
	databaseURL := os.Getenv("WORKLIST_INTEGRATION_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("WORKLIST_INTEGRATION_DATABASE_URL is not set")
	}
	database, err := sqlx.Connect("pgx", databaseURL)
	require.NoError(t, err)
	defer database.Close()
	tx, err := database.Beginx()
	require.NoError(t, err)
	defer tx.Rollback()
	repository := ResearchCohortRepository{PostgresSQLDBHandlerInterface: &cohortIntegrationTxHandler{worklistIntegrationTxHandler{tx: tx}}}
	ctx := context.Background()

	studies := `["1.2.826.0.1.3680043.10.9999.1","1.2.826.0.1.3680043.10.9999.2"]`
	created, err := repository.CreateResearchCohort(ctx, types.CreateResearchCohort{
		TenantID: "rc-tenant-a", Name: "Synthetic list", Kind: types.ResearchCohortKindStudies,
		FiltersJSON: "{}", StudiesJSON: studies, CreatedBy: "user-a",
	})
	require.NoError(t, err)
	require.Len(t, created.ID, 36)
	require.Equal(t, 2, created.StudyCount)
	require.Zero(t, created.LatestVersion)
	filters, err := repository.CreateResearchCohort(ctx, types.CreateResearchCohort{
		TenantID: "rc-tenant-a", Name: "Synthetic filters", Kind: types.ResearchCohortKindFilters,
		FiltersJSON: `{"view":"all","model":"DeepCORO-JEPA"}`, StudiesJSON: "[]", CreatedBy: "user-a",
	})
	require.NoError(t, err)
	require.JSONEq(t, `{"view":"all","model":"DeepCORO-JEPA"}`, string(filters.FiltersJSON))

	listed, err := repository.ListResearchCohorts(ctx, "rc-tenant-a")
	require.NoError(t, err)
	require.Len(t, listed, 2)
	require.Nil(t, listed[0].StudiesJSON, "the list never reads study lists")
	other, err := repository.ListResearchCohorts(ctx, "rc-tenant-b")
	require.NoError(t, err)
	require.Empty(t, other)

	got, err := repository.GetResearchCohort(ctx, "rc-tenant-a", created.ID)
	require.NoError(t, err)
	require.JSONEq(t, studies, string(got.StudiesJSON))
	_, err = repository.GetResearchCohort(ctx, "rc-tenant-b", created.ID)
	require.EqualError(t, err, apiError.MissingRecord)

	frozenAt := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	for version := 1; version <= 2; version++ {
		snapshot, err := repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{
			TenantID: "rc-tenant-a", CohortID: created.ID, StudiesJSON: `["1.2.826.0.1.3680043.10.9999.1"]`,
			StudyCount: 1, Truncated: version == 2, FrozenBy: "user-a", FrozenAt: frozenAt.Add(time.Duration(version) * time.Hour),
		})
		require.NoError(t, err)
		require.Equal(t, version, snapshot.Version)
	}
	_, err = repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{
		TenantID: "rc-tenant-b", CohortID: created.ID, StudiesJSON: "[]", FrozenBy: "user-b", FrozenAt: frozenAt,
	})
	require.EqualError(t, err, apiError.MissingRecord, "another tenant cannot freeze it")

	got, err = repository.GetResearchCohort(ctx, "rc-tenant-a", created.ID)
	require.NoError(t, err)
	require.Equal(t, 2, got.Snapshots)
	require.Equal(t, 2, got.LatestVersion)
	require.True(t, got.LatestFrozen.Equal(frozenAt.Add(2*time.Hour)))

	versions, err := repository.ListResearchCohortSnapshots(ctx, "rc-tenant-a", created.ID)
	require.NoError(t, err)
	require.Len(t, versions, 2)
	require.Equal(t, 2, versions[0].Version)
	latest, err := repository.GetResearchCohortSnapshot(ctx, "rc-tenant-a", created.ID, 0)
	require.NoError(t, err)
	require.Equal(t, 2, latest.Version)
	require.True(t, latest.Truncated)
	first, err := repository.GetResearchCohortSnapshot(ctx, "rc-tenant-a", created.ID, 1)
	require.NoError(t, err)
	var firstStudies []string
	require.NoError(t, json.Unmarshal(first.StudiesJSON, &firstStudies))
	require.Equal(t, []string{"1.2.826.0.1.3680043.10.9999.1"}, firstStudies)
	_, err = repository.GetResearchCohortSnapshot(ctx, "rc-tenant-a", created.ID, 7)
	require.EqualError(t, err, apiError.MissingRecord)

	require.EqualError(t, repository.DeleteResearchCohort(ctx, "rc-tenant-b", created.ID), apiError.MissingRecord)
	require.NoError(t, repository.DeleteResearchCohort(ctx, "rc-tenant-a", created.ID))
	_, err = repository.GetResearchCohortSnapshot(ctx, "rc-tenant-a", created.ID, 0)
	require.EqualError(t, err, apiError.MissingRecord, "snapshots go with the cohort")

	// The cohort narrowing of the predictions queries is valid SQL.
	predictions := InferencePredictionsRepository{PostgresSQLDBHandlerInterface: &cohortIntegrationTxHandler{worklistIntegrationTxHandler{tx: tx}}}
	from := frozenAt.Add(-24 * time.Hour)
	page, err := predictions.ListPredictionExams(ctx, types.ListPredictionExams{
		TenantID: "rc-tenant-a", Scope: types.PredictionsScopeAutomatic, RestrictToStudies: true, ModelName: "DeepCORO-JEPA",
		StudyInstanceUIDs: []string{"1.2.826.0.1.3680043.10.9999.1"}, From: &from, Limit: 200,
	})
	require.NoError(t, err)
	require.Empty(t, page.Exams)
	_, err = predictions.ListPredictionExecutions(ctx, types.ListPredictionExecutions{
		TenantID: "rc-tenant-a", StudyInstanceUIDs: []string{"1.2.826.0.1.3680043.10.9999.1"}, RunsCreatedBefore: &frozenAt,
	})
	require.NoError(t, err)
}

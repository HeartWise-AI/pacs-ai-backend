package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/infrastructure/repository/types"
)

type cohortIntegrationTxHandler struct {
	worklistIntegrationTxHandler
}

// cohortIntegrationDBHandler reads through the test transaction's handler
// but begins real transactions for the cohort changes.
type cohortIntegrationDBHandler struct {
	cohortIntegrationTxHandler
	db *sqlx.DB
}

func (handler *cohortIntegrationDBHandler) Begin() (*sqlx.Tx, error) { return handler.db.Beginx() }

func (handler *cohortIntegrationDBHandler) Query(statement string, model interface{}, target interface{}) error {
	prepared, err := handler.db.PrepareNamed(statement)
	if err != nil {
		return err
	}
	defer prepared.Close()
	return prepared.Select(target, model)
}

func (handler *cohortIntegrationDBHandler) QueryRow(statement string, model interface{}, target interface{}) error {
	prepared, err := handler.db.PrepareNamed(statement)
	if err != nil {
		return err
	}
	defer prepared.Close()
	return prepared.Get(target, model)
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
	ctx := context.Background()
	// The cohort transactions are savepoint-free nested work: run them on a
	// handler whose Begin opens real transactions on the database, then
	// clean up the synthetic rows.
	repository := ResearchCohortRepository{PostgresSQLDBHandlerInterface: &cohortIntegrationDBHandler{
		cohortIntegrationTxHandler: cohortIntegrationTxHandler{worklistIntegrationTxHandler{tx: tx}}, db: database}}
	defer func() {
		_, _ = database.Exec(`DELETE FROM research_cohorts WHERE tenant_id LIKE 'rc-tenant-%'`)
		_, _ = database.Exec(`DELETE FROM medlog_outbox WHERE tenant_id LIKE 'rc-tenant-%'`)
	}()
	outboxCount := func(tenantID string) int {
		var count int
		require.NoError(t, database.Get(&count, `SELECT COUNT(*) FROM medlog_outbox WHERE tenant_id = $1`, tenantID))
		return count
	}
	audit := func(ctx context.Context, exec sqlx.ExecerContext, cohortID string, version int) error {
		return (&medlog.Recorder{}).LogCohortIn(ctx, exec, "rc-tenant-a", medlog.CohortEvent{
			UserID: "user-a", CohortID: cohortID, Kind: "studies", Action: medlog.CohortCreated, Version: version,
		}, time.Now().UTC())
	}
	failing := func(context.Context, sqlx.ExecerContext, string, int) error {
		return errors.New(apiError.CohortAuditUnavailable)
	}

	studies := `["1.2.826.0.1.3680043.10.9999.1","1.2.826.0.1.3680043.10.9999.2"]`
	_, err = repository.CreateResearchCohort(ctx, types.CreateResearchCohort{
		TenantID: "rc-tenant-a", Name: "Rolled back", Kind: types.ResearchCohortKindStudies,
		FiltersJSON: "{}", StudiesJSON: studies, CreatedBy: "user-a",
	}, failing)
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	created, err := repository.CreateResearchCohort(ctx, types.CreateResearchCohort{
		TenantID: "rc-tenant-a", Name: "Synthetic list", Kind: types.ResearchCohortKindStudies,
		FiltersJSON: "{}", StudiesJSON: studies, CreatedBy: "user-a",
	}, audit)
	require.NoError(t, err)
	require.Equal(t, 1, outboxCount("rc-tenant-a"), "the create and its event are committed together")
	require.Len(t, created.ID, 36)
	require.Equal(t, 2, created.StudyCount)
	require.Zero(t, created.LatestVersion)
	filters, err := repository.CreateResearchCohort(ctx, types.CreateResearchCohort{
		TenantID: "rc-tenant-a", Name: "Synthetic filters", Kind: types.ResearchCohortKindFilters,
		FiltersJSON: `{"view":"all","model":"DeepCORO-JEPA"}`, StudiesJSON: "[]", CreatedBy: "user-a",
	}, audit)
	require.NoError(t, err)
	require.JSONEq(t, `{"view":"all","model":"DeepCORO-JEPA"}`, string(filters.FiltersJSON))

	listed, err := repository.ListResearchCohorts(ctx, "rc-tenant-a")
	require.NoError(t, err)
	require.Len(t, listed, 2, "the rolled-back cohort is not stored")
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
		}, audit)
		require.NoError(t, err)
		require.Equal(t, version, snapshot.Version)
	}
	_, err = repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{
		TenantID: "rc-tenant-b", CohortID: created.ID, StudiesJSON: "[]", FrozenBy: "user-b", FrozenAt: frozenAt,
	}, audit)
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

	_, err = repository.CreateResearchCohortSnapshot(ctx, types.CreateResearchCohortSnapshot{
		TenantID: "rc-tenant-a", CohortID: created.ID, StudiesJSON: "[]", FrozenBy: "user-a", FrozenAt: frozenAt,
	}, failing)
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	versions, err = repository.ListResearchCohortSnapshots(ctx, "rc-tenant-a", created.ID)
	require.NoError(t, err)
	require.Len(t, versions, 2, "the failed freeze left no version")

	require.EqualError(t, repository.DeleteResearchCohort(ctx, "rc-tenant-b", created.ID, audit), apiError.MissingRecord)
	require.EqualError(t, repository.DeleteResearchCohort(ctx, "rc-tenant-a", created.ID, failing), apiError.CohortAuditUnavailable)
	_, err = repository.GetResearchCohort(ctx, "rc-tenant-a", created.ID)
	require.NoError(t, err, "the failed delete was rolled back")
	require.NoError(t, repository.DeleteResearchCohort(ctx, "rc-tenant-a", created.ID, audit))
	require.Equal(t, 5, outboxCount("rc-tenant-a"), "2 creates + 2 freezes + 1 delete")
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

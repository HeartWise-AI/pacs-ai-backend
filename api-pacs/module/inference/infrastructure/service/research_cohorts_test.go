package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

// cohortRepositoryFake keeps cohorts in memory, scoped by tenant like the
// SQL statements.
type cohortRepositoryFake struct {
	cohorts   map[string]repositoryTypes.ResearchCohortRow
	snapshots map[string][]repositoryTypes.ResearchCohortSnapshotRow
	calls     int
	next      int
}

func newCohortRepositoryFake() *cohortRepositoryFake {
	return &cohortRepositoryFake{cohorts: map[string]repositoryTypes.ResearchCohortRow{}, snapshots: map[string][]repositoryTypes.ResearchCohortSnapshotRow{}}
}

// cohortTxFake stands for the transaction the repository passes to the audit.
type cohortTxFake struct{ sqlx.ExecerContext }

func (fake *cohortRepositoryFake) CreateResearchCohort(ctx context.Context, data repositoryTypes.CreateResearchCohort, audit repositoryTypes.ResearchCohortAudit) (repositoryTypes.ResearchCohortRow, error) {
	fake.calls++
	if audit == nil {
		return repositoryTypes.ResearchCohortRow{}, errors.New(apiError.CohortAuditUnavailable)
	}
	fake.next++
	var studies []string
	_ = json.Unmarshal([]byte(data.StudiesJSON), &studies)
	row := repositoryTypes.ResearchCohortRow{
		ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", fake.next), TenantID: data.TenantID, Name: data.Name,
		Description: data.Description, Kind: data.Kind, FiltersJSON: []byte(data.FiltersJSON),
		StudiesJSON: []byte(data.StudiesJSON), StudyCount: len(studies), CreatedBy: data.CreatedBy, CreatedAt: predictionsTestNow,
	}
	if err := audit(ctx, cohortTxFake{}, row.ID, 0); err != nil {
		return repositoryTypes.ResearchCohortRow{}, err // rolled back
	}
	fake.cohorts[row.ID] = row
	return row, nil
}

func (fake *cohortRepositoryFake) ListResearchCohorts(_ context.Context, tenantID string) ([]repositoryTypes.ResearchCohortRow, error) {
	fake.calls++
	rows := []repositoryTypes.ResearchCohortRow{}
	for _, row := range fake.cohorts {
		if row.TenantID == tenantID {
			row.StudiesJSON = nil
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func (fake *cohortRepositoryFake) GetResearchCohort(_ context.Context, tenantID, cohortID string) (repositoryTypes.ResearchCohortRow, error) {
	fake.calls++
	row, ok := fake.cohorts[cohortID]
	if !ok || row.TenantID != tenantID {
		return repositoryTypes.ResearchCohortRow{}, errors.New(apiError.MissingRecord)
	}
	if versions := fake.snapshots[cohortID]; len(versions) > 0 {
		row.Snapshots, row.LatestVersion = len(versions), versions[len(versions)-1].Version
	}
	return row, nil
}

func (fake *cohortRepositoryFake) DeleteResearchCohort(ctx context.Context, tenantID, cohortID string, audit repositoryTypes.ResearchCohortAudit) error {
	fake.calls++
	if row, ok := fake.cohorts[cohortID]; !ok || row.TenantID != tenantID {
		return errors.New(apiError.MissingRecord)
	}
	if audit == nil {
		return errors.New(apiError.CohortAuditUnavailable)
	}
	if err := audit(ctx, cohortTxFake{}, cohortID, 0); err != nil {
		return err
	}
	delete(fake.cohorts, cohortID)
	delete(fake.snapshots, cohortID)
	return nil
}

func (fake *cohortRepositoryFake) CreateResearchCohortSnapshot(ctx context.Context, data repositoryTypes.CreateResearchCohortSnapshot, audit repositoryTypes.ResearchCohortAudit) (repositoryTypes.ResearchCohortSnapshotRow, error) {
	fake.calls++
	if row, ok := fake.cohorts[data.CohortID]; !ok || row.TenantID != data.TenantID {
		return repositoryTypes.ResearchCohortSnapshotRow{}, errors.New(apiError.MissingRecord)
	}
	snapshot := repositoryTypes.ResearchCohortSnapshotRow{
		CohortID: data.CohortID, Version: len(fake.snapshots[data.CohortID]) + 1, StudyCount: data.StudyCount,
		Truncated: data.Truncated, FrozenBy: data.FrozenBy, FrozenAt: data.FrozenAt, StudiesJSON: []byte(data.StudiesJSON),
	}
	if audit == nil {
		return repositoryTypes.ResearchCohortSnapshotRow{}, errors.New(apiError.CohortAuditUnavailable)
	}
	if err := audit(ctx, cohortTxFake{}, data.CohortID, snapshot.Version); err != nil {
		return repositoryTypes.ResearchCohortSnapshotRow{}, err
	}
	fake.snapshots[data.CohortID] = append(fake.snapshots[data.CohortID], snapshot)
	return snapshot, nil
}

func (fake *cohortRepositoryFake) ListResearchCohortSnapshots(_ context.Context, tenantID, cohortID string) ([]repositoryTypes.ResearchCohortSnapshotRow, error) {
	fake.calls++
	if row, ok := fake.cohorts[cohortID]; !ok || row.TenantID != tenantID {
		return nil, errors.New(apiError.MissingRecord)
	}
	return fake.snapshots[cohortID], nil
}

func (fake *cohortRepositoryFake) GetResearchCohortSnapshot(_ context.Context, tenantID, cohortID string, version int) (repositoryTypes.ResearchCohortSnapshotRow, error) {
	fake.calls++
	if row, ok := fake.cohorts[cohortID]; !ok || row.TenantID != tenantID {
		return repositoryTypes.ResearchCohortSnapshotRow{}, errors.New(apiError.MissingRecord)
	}
	versions := fake.snapshots[cohortID]
	for index := len(versions) - 1; index >= 0; index-- {
		if version == 0 || versions[index].Version == version {
			return versions[index], nil
		}
	}
	return repositoryTypes.ResearchCohortSnapshotRow{}, errors.New(apiError.MissingRecord)
}

type cohortLogFake struct {
	tenants []string
	events  []medlog.CohortEvent
	execs   []sqlx.ExecerContext
	err     error
}

func (fake *cohortLogFake) LogCohortIn(_ context.Context, exec sqlx.ExecerContext, tenantID string, event medlog.CohortEvent, _ time.Time) error {
	fake.execs = append(fake.execs, exec)
	fake.tenants = append(fake.tenants, tenantID)
	fake.events = append(fake.events, event)
	return fake.err
}

type cohortFixture struct {
	service     *ResearchCohortService
	cohorts     *cohortRepositoryFake
	predictions *predictionsRepositoryFake
	exportLog   *exportLogFake
	cohortLog   *cohortLogFake
}

func newCohortFixture() cohortFixture {
	predictions, studyService := jsonlFixture()
	predictions.pages = nil
	exportLog := &exportLogFake{}
	cohorts := newCohortRepositoryFake()
	cohortLog := &cohortLogFake{}
	return cohortFixture{
		service: &ResearchCohortService{
			Repository: cohorts, Predictions: jsonlService(predictions, studyService, exportLog), Log: cohortLog, Now: pinnedNow,
		},
		cohorts: cohorts, predictions: predictions, exportLog: exportLog, cohortLog: cohortLog,
	}
}

// examPage is a page of the synthetic exam of jsonlFixture, or of other UIDs.
func examPage(uids ...string) repositoryTypes.PredictionExamPage {
	page := repositoryTypes.PredictionExamPage{Total: len(uids)}
	for _, uid := range uids {
		page.Exams = append(page.Exams, repositoryTypes.PredictionExamRow{
			StudyInstanceUID: uid, PatientID: strPointer(syntheticMRN), AccessionNumber: strPointer(syntheticAccession),
			ModalitiesInStudy: strPointer("XA"), StudyDate: strPointer("20261201"), LastActivityAt: predictionsTestNow,
		})
	}
	return page
}

func cohortActor(tenant, user, role string) types.ResearchCohortActor {
	return types.ResearchCohortActor{TenantID: tenant, UserID: user, Role: role, CanUseCohorts: true}
}

func exportCohort(t *testing.T, fixture cohortFixture, actor types.ResearchCohortActor, cohortID, version string) ([]map[string]any, string) {
	t.Helper()
	var body bytes.Buffer
	_, err := fixture.service.ExportResearchCohortJSONL(context.Background(), types.ExportResearchCohort{
		Actor: actor, CohortID: cohortID, Version: version, Options: types.PredictionsJSONLOptions{IncludeResults: true},
	}, func(bool) io.Writer { return &body })
	require.NoError(t, err)
	return readJSONLLines(t, body.Bytes()), body.String()
}

const otherSyntheticUID = "1.2.826.0.1.3680043.10.9999.7"

func TestResearchCohortsNeedThePermissionAndASession(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	denied := cohortActor("tenant-a", "user-a", "USER")
	denied.CanUseCohorts = false
	request := types.ResearchCohortRequest{Actor: denied, CohortID: "00000000-0000-4000-8000-000000000001"}

	_, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: denied, Name: "x", StudyInstanceUIDs: []string{syntheticUID}})
	require.EqualError(t, err, apiError.ForbiddenAccess)
	_, err = fixture.service.ListResearchCohorts(ctx, denied)
	require.EqualError(t, err, apiError.ForbiddenAccess)
	_, err = fixture.service.GetResearchCohort(ctx, request)
	require.EqualError(t, err, apiError.ForbiddenAccess)
	_, err = fixture.service.FreezeResearchCohort(ctx, request)
	require.EqualError(t, err, apiError.ForbiddenAccess)
	require.EqualError(t, fixture.service.DeleteResearchCohort(ctx, request), apiError.ForbiddenAccess)
	started := false
	_, err = fixture.service.ExportResearchCohortJSONL(ctx, types.ExportResearchCohort{Actor: denied, CohortID: request.CohortID},
		func(bool) io.Writer { started = true; return io.Discard })
	require.EqualError(t, err, apiError.ForbiddenAccess)
	require.False(t, started)

	_, err = fixture.service.ListResearchCohorts(ctx, types.ResearchCohortActor{CanUseCohorts: true, UserID: "user-a"})
	require.EqualError(t, err, apiError.UnauthorizedAccess)
	require.Zero(t, fixture.cohorts.calls, "refused before any database call")
	require.Empty(t, fixture.predictions.examQueries)
	require.Empty(t, fixture.exportLog.starts)
	require.Empty(t, fixture.cohortLog.events)
}

func TestCreateResearchCohortValidatesTheDefinition(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	actor := cohortActor("tenant-a", "user-a", "USER")
	for name, data := range map[string]types.CreateResearchCohort{
		"no name":              {Name: " ", StudyInstanceUIDs: []string{syntheticUID}},
		"control characters":   {Name: "a\x00b", StudyInstanceUIDs: []string{syntheticUID}},
		"neither":              {Name: "x"},
		"both":                 {Name: "x", StudyInstanceUIDs: []string{syntheticUID}, Filters: &types.ResearchCohortFilters{}},
		"not a UID":            {Name: "x", StudyInstanceUIDs: []string{syntheticMRN}},
		"mine view is private": {Name: "x", Filters: &types.ResearchCohortFilters{View: "mine"}},
		"bad status":           {Name: "x", Filters: &types.ResearchCohortFilters{Status: "done"}},
		"bad modality":         {Name: "x", Filters: &types.ResearchCohortFilters{Modality: "X A"}},
		"empty range": {Name: "x", Filters: &types.ResearchCohortFilters{
			From: &predictionsTestNow, To: &predictionsTestNow}},
	} {
		data.Actor = actor
		_, err := fixture.service.CreateResearchCohort(ctx, data)
		require.EqualError(t, err, apiError.InvalidPayload, name)
	}
	tooMany := make([]string, MaximumResearchCohortStudies+1)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("1.2.826.0.1.3680043.10.9999.%d", index+1)
	}
	_, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: actor, Name: "x", StudyInstanceUIDs: tooMany})
	require.EqualError(t, err, apiError.InvalidPayload)
	require.Zero(t, fixture.cohorts.calls)

	cohort, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{
		Actor: actor, Name: "  McGill pilot ", Description: "synthetic",
		StudyInstanceUIDs: []string{syntheticUID, " " + syntheticUID + " ", otherSyntheticUID},
	})
	require.NoError(t, err)
	require.Equal(t, "McGill pilot", cohort.Name)
	require.Equal(t, repositoryTypes.ResearchCohortKindStudies, cohort.Kind)
	require.Equal(t, 2, cohort.StudyCount, "duplicates are dropped")
	require.Nil(t, cohort.Filters)
	encoded, _ := json.Marshal(cohort)
	require.NotContains(t, string(encoded), syntheticUID, "the API never returns the listed UIDs")
	require.JSONEq(t, `["`+syntheticUID+`","`+otherSyntheticUID+`"]`, string(fixture.cohorts.cohorts[cohort.ID].StudiesJSON))

	require.Len(t, fixture.cohortLog.events, 1)
	event := fixture.cohortLog.events[0]
	require.Equal(t, medlog.CohortEvent{UserID: "user-a", CohortID: cohort.ID, Kind: "studies", Action: medlog.CohortCreated, StudyCount: 2}, event)
	require.Equal(t, []string{"tenant-a"}, fixture.cohortLog.tenants)
}

func TestFilterCohortExportsItsLiveSelectionWithoutRawIdentifiers(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	actor := cohortActor("tenant-a", "user-a", "USER")
	cohort, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{
		Actor: actor, Name: "JEPA XA", Filters: &types.ResearchCohortFilters{View: "automatic", Model: "DeepCORO-JEPA", Modality: "xa", Status: "any"},
	})
	require.NoError(t, err)
	require.Equal(t, &types.ResearchCohortFilters{View: "automatic", Model: "DeepCORO-JEPA", Modality: "XA"}, cohort.Filters)
	require.Equal(t, map[string]string{"view": "automatic", "model": "DeepCORO-JEPA", "status": "", "modality": "XA"}, fixture.cohortLog.events[0].Filters)

	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	lines, output := exportCohort(t, fixture, actor, cohort.ID, "")
	query := fixture.predictions.examQueries[0]
	require.Equal(t, "tenant-a", query.TenantID)
	require.Equal(t, repositoryTypes.PredictionsScopeAutomatic, query.Scope)
	require.Equal(t, "DeepCORO-JEPA", query.ModelName)
	require.Equal(t, "XA", query.Modality)
	require.False(t, query.RestrictToStudies, "a live filters cohort is not a list")
	require.True(t, query.LeaveOutProvisional, "an exam with only a provisional result is not in a cohort")
	require.Nil(t, fixture.predictions.executionQueries[0].RunsCreatedBefore)

	for _, raw := range []string{syntheticMRN, syntheticAccession, syntheticUID, "user-a", "html_report"} {
		require.NotContains(t, output, raw, "no raw identifier in a cohort export")
	}
	require.Equal(t, ExportPseudonym(testExportKey, "tenant-a", exportKindStudy, syntheticUID), lines[0]["study_pseudonym"],
		"same pseudonyms as the predictions export")
	summary := lines[len(lines)-1]
	require.Equal(t, "summary", summary["record"])
	require.Equal(t, cohort.ID, summary["cohort_id"])
	require.Equal(t, float64(0), summary["cohort_version"], "version 0 is the live definition")
	require.NotContains(t, summary, "cohort_frozen_at")
	require.Equal(t, cohort.ID, fixture.exportLog.starts[0].CohortID)
	require.Equal(t, "filters", fixture.exportLog.starts[0].CohortKind)
	require.Equal(t, cohort.ID, fixture.exportLog.finishes[0].CohortID)
	require.Equal(t, "automatic", fixture.exportLog.starts[0].Filters["view"])
}

func TestStudiesCohortExportsOnlyItsListedStudies(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	actor := cohortActor("tenant-a", "user-a", "USER")
	cohort, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{
		Actor: actor, Name: "list", StudyInstanceUIDs: []string{syntheticUID, otherSyntheticUID},
	})
	require.NoError(t, err)
	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	lines, output := exportCohort(t, fixture, actor, cohort.ID, "")
	query := fixture.predictions.examQueries[0]
	require.True(t, query.RestrictToStudies)
	require.Equal(t, []string{syntheticUID, otherSyntheticUID}, query.StudyInstanceUIDs)
	require.Equal(t, repositoryTypes.PredictionsScopeAll, query.Scope)
	require.NotContains(t, output, syntheticUID)
	require.NotContains(t, output, otherSyntheticUID)
	require.Equal(t, cohort.ID, lines[len(lines)-1]["cohort_id"])
	require.Equal(t, "studies", fixture.exportLog.starts[0].CohortKind)
}

func TestFrozenVersionsMakeCohortExportsReproducible(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	actor := cohortActor("tenant-a", "user-a", "USER")
	cohort, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{
		Actor: actor, Name: "frozen", Filters: &types.ResearchCohortFilters{Model: "DeepCORO-JEPA", Status: "completed"},
	})
	require.NoError(t, err)
	request := types.ResearchCohortRequest{Actor: actor, CohortID: cohort.ID}

	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	first, err := fixture.service.FreezeResearchCohort(ctx, request)
	require.NoError(t, err)
	require.Equal(t, types.ResearchCohortSnapshot{Version: 1, StudyCount: 1, FrozenBy: "user-a", FrozenAt: predictionsTestNow}, first)
	require.Equal(t, repositoryTypes.PredictionsExamStatusCompleted, fixture.predictions.examQueries[0].Status, "freeze resolves the filters")
	require.True(t, fixture.predictions.examQueries[0].LeaveOutProvisional, "an exam with only a provisional result is not frozen")
	frozenEvent := fixture.cohortLog.events[1]
	require.Equal(t, medlog.CohortFrozen, frozenEvent.Action)
	require.Equal(t, 1, frozenEvent.Version)
	require.Equal(t, 1, frozenEvent.StudyCount)

	// The selection changes; a second freeze is version 2.
	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(otherSyntheticUID, syntheticUID)}
	second, err := fixture.service.FreezeResearchCohort(ctx, request)
	require.NoError(t, err)
	require.Equal(t, 2, second.Version)
	require.Equal(t, 2, second.StudyCount)

	// Version 1 still exports exactly its exams and the runs made before it was frozen.
	fixture.predictions.examQueries, fixture.predictions.executionQueries = nil, nil
	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	lines, _ := exportCohort(t, fixture, actor, cohort.ID, "1")
	query := fixture.predictions.examQueries[0]
	require.True(t, query.RestrictToStudies)
	require.Equal(t, []string{syntheticUID}, query.StudyInstanceUIDs)
	require.Equal(t, repositoryTypes.PredictionsExamStatusAny, query.Status, "membership is fixed: no status or date filter")
	require.Nil(t, query.From)
	require.Equal(t, "DeepCORO-JEPA", query.ModelName, "the model filter still selects the lines")
	require.Equal(t, predictionsTestNow, *fixture.predictions.executionQueries[0].RunsCreatedBefore)
	summary := lines[len(lines)-1]
	require.Equal(t, float64(1), summary["cohort_version"])
	require.Equal(t, predictionsTestNow.Format(time.RFC3339), summary["cohort_frozen_at"])
	require.Equal(t, 1, fixture.exportLog.starts[len(fixture.exportLog.starts)-1].CohortVersion)

	// No version: the latest frozen one.
	fixture.predictions.examQueries = nil
	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	lines, _ = exportCohort(t, fixture, actor, cohort.ID, "")
	require.Equal(t, []string{otherSyntheticUID, syntheticUID}, fixture.predictions.examQueries[0].StudyInstanceUIDs)
	require.Equal(t, float64(2), lines[len(lines)-1]["cohort_version"])

	// live: the filters as they select today.
	fixture.predictions.examQueries = nil
	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	lines, _ = exportCohort(t, fixture, actor, cohort.ID, "live")
	require.False(t, fixture.predictions.examQueries[0].RestrictToStudies)
	require.Equal(t, repositoryTypes.PredictionsExamStatusCompleted, fixture.predictions.examQueries[0].Status)
	require.Equal(t, float64(0), lines[len(lines)-1]["cohort_version"])

	for version, code := range map[string]string{"9": apiError.MissingRecord, "abc": apiError.InvalidPayload, "0": apiError.InvalidPayload, "-1": apiError.InvalidPayload} {
		started := false
		_, err := fixture.service.ExportResearchCohortJSONL(ctx, types.ExportResearchCohort{Actor: actor, CohortID: cohort.ID, Version: version},
			func(bool) io.Writer { started = true; return io.Discard })
		require.EqualError(t, err, code, version)
		require.False(t, started, version)
	}

	detail, err := fixture.service.GetResearchCohort(ctx, request)
	require.NoError(t, err)
	require.Len(t, detail.Snapshots, 2)
	encoded, _ := json.Marshal(detail)
	require.NotContains(t, string(encoded), syntheticUID, "snapshots are counted, never listed")
}

func TestFreezeCapsTheMembershipAtTheExportBound(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	actor := cohortActor("tenant-a", "user-a", "ADMIN")
	cohort, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: actor, Name: "all", Filters: &types.ResearchCohortFilters{}})
	require.NoError(t, err)
	total := MaximumPredictionsJSONLExams + 1
	for offset := 0; offset < total; offset += predictionsExportBatch {
		uids := []string{}
		for index := offset; index < offset+predictionsExportBatch && index < total; index++ {
			uids = append(uids, fmt.Sprintf("1.2.826.0.1.3680043.10.8888.%d", index+1))
		}
		page := examPage(uids...)
		page.Total = total
		fixture.predictions.pages = append(fixture.predictions.pages, page)
	}
	snapshot, err := fixture.service.FreezeResearchCohort(ctx, types.ResearchCohortRequest{Actor: actor, CohortID: cohort.ID})
	require.NoError(t, err)
	require.Equal(t, MaximumPredictionsJSONLExams, snapshot.StudyCount)
	require.True(t, snapshot.Truncated)
	require.True(t, fixture.cohortLog.events[1].Truncated)
}

func TestResearchCohortsAreTenantIsolated(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	owner := cohortActor("tenant-a", "user-a", "OWNER")
	cohort, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: owner, Name: "a", StudyInstanceUIDs: []string{syntheticUID}})
	require.NoError(t, err)

	other := cohortActor("tenant-b", "user-a", "OWNER")
	request := types.ResearchCohortRequest{Actor: other, CohortID: cohort.ID}
	listed, err := fixture.service.ListResearchCohorts(ctx, other)
	require.NoError(t, err)
	require.Empty(t, listed)
	_, err = fixture.service.GetResearchCohort(ctx, request)
	require.EqualError(t, err, apiError.MissingRecord)
	_, err = fixture.service.FreezeResearchCohort(ctx, request)
	require.EqualError(t, err, apiError.MissingRecord)
	require.EqualError(t, fixture.service.DeleteResearchCohort(ctx, request), apiError.MissingRecord)
	started := false
	_, err = fixture.service.ExportResearchCohortJSONL(ctx, types.ExportResearchCohort{Actor: other, CohortID: cohort.ID},
		func(bool) io.Writer { started = true; return io.Discard })
	require.EqualError(t, err, apiError.MissingRecord)
	require.False(t, started)
	require.Empty(t, fixture.predictions.examQueries)
	require.Empty(t, fixture.exportLog.starts)

	_, err = fixture.service.GetResearchCohort(ctx, types.ResearchCohortRequest{Actor: owner, CohortID: "../../etc"})
	require.EqualError(t, err, apiError.MissingRecord, "a malformed ID is never queried")

	listed, err = fixture.service.ListResearchCohorts(ctx, owner)
	require.NoError(t, err)
	require.Len(t, listed, 1)
}

func TestDeleteResearchCohortIsForItsCreatorOrAnAdministrator(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	creator := cohortActor("tenant-a", "user-a", "USER")
	first, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: creator, Name: "a", StudyInstanceUIDs: []string{syntheticUID}})
	require.NoError(t, err)
	second, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: creator, Name: "b", StudyInstanceUIDs: []string{syntheticUID}})
	require.NoError(t, err)

	colleague := cohortActor("tenant-a", "user-b", "USER")
	require.EqualError(t, fixture.service.DeleteResearchCohort(ctx, types.ResearchCohortRequest{Actor: colleague, CohortID: first.ID}), apiError.ForbiddenAccess)
	require.NoError(t, fixture.service.DeleteResearchCohort(ctx, types.ResearchCohortRequest{Actor: creator, CohortID: first.ID}))
	require.NoError(t, fixture.service.DeleteResearchCohort(ctx, types.ResearchCohortRequest{Actor: cohortActor("tenant-a", "admin-1", "ADMIN"), CohortID: second.ID}))
	require.Empty(t, fixture.cohorts.cohorts)

	deleted := fixture.cohortLog.events[len(fixture.cohortLog.events)-1]
	require.Equal(t, medlog.CohortEvent{UserID: "admin-1", CohortID: second.ID, Kind: "studies", Action: medlog.CohortDeleted, StudyCount: 1}, deleted)
}

func TestCohortChangesFailClosedWhenMedLogCannotLogThem(t *testing.T) {
	fixture := newCohortFixture()
	ctx := context.Background()
	actor := cohortActor("tenant-a", "user-a", "OWNER")
	kept, err := fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: actor, Name: "kept", StudyInstanceUIDs: []string{syntheticUID}})
	require.NoError(t, err)
	require.Equal(t, cohortTxFake{}, fixture.cohortLog.execs[0], "the event is written in the change's transaction")

	fixture.cohortLog.err = errors.New("outbox down")
	_, err = fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: actor, Name: "lost", StudyInstanceUIDs: []string{syntheticUID}})
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.Len(t, fixture.cohorts.cohorts, 1, "the create is rolled back")

	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	_, err = fixture.service.FreezeResearchCohort(ctx, types.ResearchCohortRequest{Actor: actor, CohortID: kept.ID})
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.Empty(t, fixture.cohorts.snapshots[kept.ID], "the freeze is rolled back")

	require.EqualError(t, fixture.service.DeleteResearchCohort(ctx, types.ResearchCohortRequest{Actor: actor, CohortID: kept.ID}), apiError.CohortAuditUnavailable)
	require.Contains(t, fixture.cohorts.cohorts, kept.ID, "the delete is rolled back")

	// Without MedLog configured, nothing is changed at all.
	fixture.service.Log = nil
	fixture.cohortLog.err = nil
	calls := fixture.cohorts.calls
	_, err = fixture.service.CreateResearchCohort(ctx, types.CreateResearchCohort{Actor: actor, Name: "x", StudyInstanceUIDs: []string{syntheticUID}})
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.Equal(t, calls, fixture.cohorts.calls, "refused before the database")
	_, err = fixture.service.FreezeResearchCohort(ctx, types.ResearchCohortRequest{Actor: actor, CohortID: kept.ID})
	require.EqualError(t, err, apiError.CohortAuditUnavailable)
	require.EqualError(t, fixture.service.DeleteResearchCohort(ctx, types.ResearchCohortRequest{Actor: actor, CohortID: kept.ID}), apiError.CohortAuditUnavailable)
	require.Contains(t, fixture.cohorts.cohorts, kept.ID)
	require.Empty(t, fixture.cohorts.snapshots[kept.ID])
}

func TestCohortExportIsRefusedWhenItCannotBeLogged(t *testing.T) {
	fixture := newCohortFixture()
	actor := cohortActor("tenant-a", "user-a", "USER")
	cohort, err := fixture.service.CreateResearchCohort(context.Background(), types.CreateResearchCohort{Actor: actor, Name: "a", StudyInstanceUIDs: []string{syntheticUID}})
	require.NoError(t, err)
	fixture.exportLog.startErr = errors.New("outbox down")
	fixture.predictions.pages = []repositoryTypes.PredictionExamPage{examPage(syntheticUID)}
	started := false
	_, err = fixture.service.ExportResearchCohortJSONL(context.Background(), types.ExportResearchCohort{Actor: actor, CohortID: cohort.ID},
		func(bool) io.Writer { started = true; return io.Discard })
	require.EqualError(t, err, apiError.ExportAuditUnavailable)
	require.False(t, started)
}

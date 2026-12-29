package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// The one rule of which completed result of a model stands as its result
// (review B3: the best-run rule put a result made on a part of the exam
// before the one made on the whole of it).
func TestTheResultToShow(t *testing.T) {
	for name, tc := range map[string]struct {
		results []shownResult
		shown   int
	}{
		"none":                          {nil, -1},
		"the one study-service reports": {[]shownResult{{Best: true, CompletedAt: "2026-01-01T10:00:00Z"}, {CompletedAt: "2026-01-01T11:00:00Z"}}, 0},
		"whole beats a partial that is reported as the best": {[]shownResult{
			{Provisional: true, Best: true, CompletedAt: "2026-01-01T12:00:00Z"}, {CompletedAt: "2026-01-01T10:00:00Z"},
		}, 1},
		"whole beats a newer partial": {[]shownResult{
			{CompletedAt: "2026-01-01T10:00:00Z", Best: true}, {Provisional: true, CompletedAt: "2026-01-01T12:00:00Z"},
		}, 0},
		"among wholes none reported: the first listed": {[]shownResult{
			{Provisional: true, Best: true}, {CompletedAt: "2026-01-01T12:00:00Z"}, {CompletedAt: "2026-01-01T10:00:00Z"},
		}, 1},
		"among partials the newest, whatever is reported": {[]shownResult{
			{Provisional: true, Best: true, CompletedAt: "2026-01-01T10:00:00Z"}, {Provisional: true, CompletedAt: "2026-01-01T12:00:00Z"},
			{Provisional: true, CompletedAt: "2026-01-01T11:00:00Z"},
		}, 1},
		"one partial": {[]shownResult{{Provisional: true, Best: true}}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.shown, resultToShow(tc.results))
		})
	}
}

// coverageResults is a model with two completed runs on an exam: an early
// one on four of six series (run-early) and the one on the complete exam
// (run-1). bestIsPartial: study-service reports the early one as the
// model's result.
func coverageResults(t *testing.T, bestIsPartial bool) (*InferenceQueryService, *viewerStudyResultsProvider, *viewerResultsRunRepository) {
	t.Helper()
	service, provider, runs := viewerResultsService()
	earlyRun, earlyJob, wholeRun, wholeJob := "partial-exam-0001", "job-early", "run-1", "job-1"
	runs.runs[earlyRun] = entity.InferenceIngestionProcessingRun{
		ID: earlyRun, TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
	}
	runs.executions[earlyRun] = []entity.InferenceIngestionProcessingJob{{
		ID: "execution-early", ProcessingRunID: &earlyRun, ModelName: "DeepCORO-JEPA",
		Status: entity.InferenceIngestionProcessingJobStatusCompleted, StudyServiceJobID: &earlyJob,
		ExamCoverage: partialCoverage(4, 6, "early"),
	}}
	whole := wholeCovered
	runs.executions[wholeRun][0].ExamCoverage = &whole
	earlyAt, wholeAt := "2026-11-26T08:41:20-05:00", "2026-11-26T09:16:15-05:00"
	early := serviceTypes.StudyServiceLatestResult{JobID: earlyJob, CompletedAt: &earlyAt, ProcessingRunID: &earlyRun}
	final := serviceTypes.StudyServiceLatestResult{JobID: wholeJob, CompletedAt: &wholeAt, ProcessingRunID: &wholeRun}
	best, other := final, early
	if bestIsPartial {
		best, other = early, final
	}
	listedBest := best
	listedBest.Best = true
	best.ModelName, best.Modality, best.Status = "DeepCORO-JEPA", "angiogram", "completed"
	best.Runs = []serviceTypes.StudyServiceLatestResult{other, listedBest}
	provider.results = serviceTypes.StudyServiceLatestResults{StudyInstanceUID: "1.2.3", Results: []serviceTypes.StudyServiceLatestResult{best}}
	return service, provider, runs
}

// The latest results of an exam: every result and every listed run says
// what it was made on, from its execution, and the result that is shown is
// never one made on a part of the exam when one made on the whole exam is
// there, whatever study-service reports as the best.
func TestLatestResultsSayWhatEachResultWasMadeOnAndShowTheWholeExamFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		bestIsPartial bool
		label, phases string
	}{
		"study-service reports the whole exam":  {false, "", ""},
		"study-service reports the partial run": {true, "", ""},
		// Review B4: the mark was lost on the results asked by label and
		// on those of every phase.
		"asked by label":       {true, "DIAGNOSTIC", ""},
		"asked for all phases": {true, "", serviceTypes.AllRunPhases},
	} {
		t.Run(name, func(t *testing.T) {
			service, _, _ := coverageResults(t, tc.bestIsPartial)

			response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
				TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Label: tc.label, Phases: tc.phases,
			})

			require.NoError(t, err)
			require.Len(t, response.Results, 1)
			shown := response.Results[0]
			require.Equal(t, "job-1", shown.StudyServiceJobID, "the result on the whole exam is the one shown")
			require.Equal(t, "execution-1", *shown.ExecutionID)
			require.False(t, shown.ExamCoverage.IsProvisional())
			require.Len(t, shown.Runs, 2)
			byJob := map[string]serviceTypes.StudyLatestModelResult{}
			for _, run := range shown.Runs {
				byJob[run.StudyServiceJobID] = run
			}
			require.Equal(t, partialCoverage(4, 6, "early"), byJob["job-early"].ExamCoverage)
			require.Equal(t, &wholeCovered, byJob["job-1"].ExamCoverage)
			payload, err := json.Marshal(byJob["job-early"])
			require.NoError(t, err)
			require.Contains(t, string(payload), `"examCoverage":{"kind":"partial","seriesRead":4,"seriesAnnounced":6,"reason":"early"}`)
		})
	}
	t.Run("only runs on a part of the exam: the newest, marked", func(t *testing.T) {
		service, provider, runs := coverageResults(t, true)
		runs.executions["run-1"][0].ExamCoverage = partialCoverage(5, 6, "timeout")

		response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})

		require.NoError(t, err)
		require.Equal(t, "job-1", response.Results[0].StudyServiceJobID, "the newest: %v", provider.results.Results[0].JobID)
		require.Equal(t, partialCoverage(5, 6, "timeout"), response.Results[0].ExamCoverage)
	})
	t.Run("an execution that never took its coverage is provisional", func(t *testing.T) {
		service, _, runs := coverageResults(t, false)
		runs.executions["run-1"][0].ExamCoverage = entity.UnknownExamCoverage()
		runs.executions["partial-exam-0001"][0].ExamCoverage = entity.UnknownExamCoverage()

		response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})

		require.NoError(t, err)
		require.True(t, response.Results[0].ExamCoverage.IsProvisional())
	})
	t.Run("study-service says a job ran on a part of the exam, the execution says nothing", func(t *testing.T) {
		service, provider, runs := coverageResults(t, false)
		runs.executions["run-1"][0].ExamCoverage = nil
		runs.executions["partial-exam-0001"][0].ExamCoverage = nil
		require.NoError(t, json.Unmarshal([]byte(`{"kind":"partial","seriesRead":4,"seriesAnnounced":6,"reason":"early","schema":"pacs-ai-exam-coverage-v1"}`),
			&provider.results.Results[0].Runs[0].ExamCoverage))
		// Either spelling of the key is read.
		var decoded serviceTypes.StudyServiceLatestResult
		require.NoError(t, json.Unmarshal([]byte(`{"jobId":"j","exam_coverage":{"kind":"partial","series_read":4,"series_announced":6,"reason":"early"}}`), &decoded))
		require.Equal(t, partialCoverage(4, 6, "early").Wire(), *decoded.SaidExamCoverage())

		response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})

		require.NoError(t, err)
		shown := response.Results[0]
		require.Equal(t, "job-1", shown.StudyServiceJobID)
		require.Nil(t, shown.ExamCoverage, "made with the rule off: final as it always was")
		payload, err := json.Marshal(shown.Runs[1])
		require.NoError(t, err)
		require.NotContains(t, string(payload), "examCoverage")
		require.Equal(t, partialCoverage(4, 6, "early"), shown.Runs[0].ExamCoverage)
	})
}

// The result of one execution, the result of one job, the run history and
// the run detail carry the coverage; a provisional result is never written
// to the study, never the input of another model, and never exported as
// the model's reading.
func TestAProvisionalResultIsMarkedWhereverItIsReadAndNeverUsedAsFinal(t *testing.T) {
	ctx := context.Background()
	service, repository, dispatcher, renderer, input := renamedResultService("CardioSyntax", "CardioSyntax")
	renderer.response.Data.HTMLBase64 = base64.StdEncoding.EncodeToString([]byte("%PDF-1.7 synthetic"))
	reports := &StoreBackReports{Results: service, Studies: storeBackStudiesFake{}}
	storeBack := func() error {
		_, _, _, _, _, _, _, err := reports.RegisteredStoreBackReport(ctx, input.TenantID, input.RunID+":"+input.ExecutionID)
		return err
	}
	require.NoError(t, storeBack())

	repository.execution.ExamCoverage = partialCoverage(4, 6, "early")
	result, err := service.GetProcessingRunExecutionResult(ctx, input)
	require.NoError(t, err)
	require.Equal(t, partialCoverage(4, 6, "early"), result.ExamCoverage)
	payload, err := json.Marshal(result)
	require.NoError(t, err)
	require.Contains(t, string(payload), `"examCoverage":{"kind":"partial"`)
	require.EqualError(t, storeBack(), apiError.ReportNotAvailable, "a provisional report is not written to the study")

	// The execution says nothing (or is missing), the job does.
	repository.execution.ExamCoverage = nil
	dispatcher.job.ExamCoverage = &entity.ExamCoverageWire{Kind: "partial", Reason: "viewer"}
	require.EqualError(t, storeBack(), apiError.ReportNotAvailable)
	whole := wholeCovered
	repository.execution.ExamCoverage, dispatcher.job.ExamCoverage = &whole, &entity.ExamCoverageWire{Kind: "whole"}
	require.NoError(t, storeBack())

	// A job read by its id, and as the input of another model.
	upstream, _, _ := viewerResultsService()
	info := renderingModelInfo(true)
	info.UpstreamInputs = upstreamInputsFixture()
	upstream.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	job := jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
	upstream.ProcessingResultProviderInterface = job
	accepted := upstream.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", upstreamInputsFixture(), map[string]string{"jepa": "job-1"}, nil)
	require.Empty(t, accepted["jepa"].Error)
	job.job.ExamCoverage = &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(4), SeriesAnnounced: seriesCount(6), Reason: "early"}
	refused := upstream.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", upstreamInputsFixture(), map[string]string{"jepa": "job-1"}, nil)
	requireRefused(t, refused, "jepa", "wrong_phase")
	_, phaseRefused := UpstreamPhaseRefused(refused)
	require.True(t, phaseRefused, "the request is refused, not answered without the input")
	stored, err := upstream.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"})
	require.NoError(t, err)
	require.Equal(t, partialCoverage(4, 6, "early"), stored.ExamCoverage)

	// The run history and the run detail.
	runID := "partial-exam-0001"
	now := time.Now().UTC()
	history := &worklistHistoryRunRepository{
		historyPage: repositoryTypes.InferenceIngestionProcessingRunHistoryPage{Runs: []entity.InferenceIngestionProcessingRun{{
			ID: runID, TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 1, RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
			Phase: entity.InferenceIngestionProcessingRunPhaseTerminal, Version: 2, CreatedAt: now, UpdatedAt: now,
		}}},
		run: entity.InferenceIngestionProcessingRun{ID: runID, TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 1, Version: 2},
		executions: []entity.InferenceIngestionProcessingJob{{
			ID: "execution-early", ProcessingRunID: &runID, ModelName: "DeepCORO-JEPA", Status: entity.InferenceIngestionProcessingJobStatusCompleted,
			ExamCoverage: partialCoverage(4, 6, "early"), UpdatedAt: now,
		}},
	}
	query := InferenceQueryService{InferenceProcessingRunRepositoryInterface: history}
	page, err := query.GetStudyProcessingRunHistory(ctx, serviceTypes.GetStudyProcessingRunHistory{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Limit: 10})
	require.NoError(t, err)
	require.Equal(t, partialCoverage(4, 6, "early"), page.Runs[0].Executions[0].ExamCoverage)
	detail, err := query.GetProcessingRunDetail(ctx, serviceTypes.GetProcessingRunDetail{TenantID: "tenant-a", RunID: runID})
	require.NoError(t, err)
	require.Equal(t, partialCoverage(4, 6, "early"), detail.Executions[0].ExamCoverage)

	// The AI Predictions page and its exports.
	row := stalledPredictionRow(entity.InferenceIngestionProcessingJobStatusCompleted, strPointer("job-early"), time.Hour)
	row.ExamCoverage = partialCoverage(4, 6, "early")
	execution := buildPredictionExecution(&row, "user-a", nil, predictionsTestNow.Add(-24*time.Hour))
	require.Equal(t, partialCoverage(4, 6, "early"), execution.ExamCoverage)
	require.Equal(t, string(execution.State)+" (provisional: partial exam)", predictionExportStatus(execution))
	require.Contains(t, predictionExportLine(repositoryTypes.PredictionExamRow{}, execution), string(execution.State)+" (provisional: partial exam)")
	final := execution
	final.ExamCoverage = &whole
	require.Equal(t, string(final.State), predictionExportStatus(final))
	tenant := "tenant-a"
	exported := serviceTypes.StudyServiceJob{JobID: "job-1", TenantID: &tenant, StudyInstanceUID: "2.1", ModelName: "DeepCORO-JEPA", Status: "completed"}
	finalRow := row
	finalRow.ExamCoverage = nil
	require.True(t, exportJobMatches(exported, tenant, "job-1", &finalRow))
	require.False(t, exportJobMatches(exported, tenant, "job-1", &row), "a provisional reading is not exported as the model's")
	exported.ExamCoverage = &entity.ExamCoverageWire{Kind: "partial", Reason: "early"}
	require.False(t, exportJobMatches(exported, tenant, "job-1", &finalRow))
}

// The work list reads the coverage of the result its row shows, and its
// rule of which run the row shows, only while runs on a partial exam are
// enabled: the query is the one of before otherwise.
func TestTheWorkListSaysWhetherTheResultItShowsIsProvisional(t *testing.T) {
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	t.Setenv("PARTIAL_EXAM_ENABLED", "true")
	repository := &worklistStatusQueryRepository{page: repositoryTypes.WorklistStudyStatusPage{Studies: []repositoryTypes.WorklistStudyStatus{
		{StudyInstanceUID: "1.2.3", ExamCoverage: partialCoverage(4, 6, "early")}, {StudyInstanceUID: "1.2.4"},
	}}}
	service := InferenceQueryService{InferenceQueryRepositoryInterface: repository}

	page, err := service.GetWorklistStudyStatuses(context.Background(), serviceTypes.GetWorklistStudyStatuses{TenantID: "tenant-a", Limit: 10})

	require.NoError(t, err)
	require.True(t, repository.input.WithExamCoverage)
	payload, err := json.Marshal(page.Studies)
	require.NoError(t, err)
	require.Contains(t, string(payload), `"examCoverage":{"kind":"partial","seriesRead":4,"seriesAnnounced":6,"reason":"early"}`)
	require.Equal(t, 1, countOf(string(payload), "examCoverage"), "a row whose result is final says nothing")

	t.Setenv("PARTIAL_EXAM_ENABLED", "false")
	_, err = service.GetWorklistStudyStatuses(context.Background(), serviceTypes.GetWorklistStudyStatuses{TenantID: "tenant-a", Limit: 10})
	require.NoError(t, err)
	require.False(t, repository.input.WithExamCoverage)
}

func countOf(text, part string) int {
	count := 0
	for index := 0; index+len(part) <= len(text); index++ {
		if text[index:index+len(part)] == part {
			count++
		}
	}
	return count
}

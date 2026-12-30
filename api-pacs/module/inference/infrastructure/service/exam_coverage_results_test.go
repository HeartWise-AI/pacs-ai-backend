package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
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
		// Review B2 minor: the times are compared as times, not as text.
		"among partials the newest across time zone offsets": {[]shownResult{
			{Provisional: true, Best: true, CompletedAt: "2026-01-01T12:30:00+02:00"}, {Provisional: true, CompletedAt: "2026-01-01T11:00:00Z"},
		}, 1},
		"among partials the newest with fractions of a second": {[]shownResult{
			{Provisional: true, CompletedAt: "2026-01-01T11:00:00Z"}, {Provisional: true, CompletedAt: "2026-01-01T11:00:00.500Z"},
		}, 1},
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

// The work list says what the result its row shows was made on, whatever
// the switch says now (review B2 blocker 1): a provisional result that is
// stored stays one after the switch is turned off.
func TestTheWorkListSaysWhetherTheResultItShowsIsProvisional(t *testing.T) {
	for _, enabled := range []string{"true", "false"} {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
		t.Setenv("PARTIAL_EXAM_ENABLED", enabled)
		repository := &worklistStatusQueryRepository{page: repositoryTypes.WorklistStudyStatusPage{Studies: []repositoryTypes.WorklistStudyStatus{
			{StudyInstanceUID: "1.2.3", ExamCoverage: partialCoverage(4, 6, "early")}, {StudyInstanceUID: "1.2.4"},
		}}}
		service := InferenceQueryService{InferenceQueryRepositoryInterface: repository}

		page, err := service.GetWorklistStudyStatuses(context.Background(), serviceTypes.GetWorklistStudyStatuses{TenantID: "tenant-a", Limit: 10})

		require.NoError(t, err)
		payload, err := json.Marshal(page.Studies)
		require.NoError(t, err)
		require.Contains(t, string(payload), `"examCoverage":{"kind":"partial","seriesRead":4,"seriesAnnounced":6,"reason":"early"}`, "switch "+enabled)
		require.Equal(t, 1, countOf(string(payload), "examCoverage"), "a row whose result is final says nothing")
	}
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

// coverageRecords is api-pacs's record of what the executions of an exam
// were sent of it.
type coverageRecords struct {
	rows []repositoryTypes.ExecutionExamCoverage
	err  error
}

func (records *coverageRecords) ListStudyExamCoverage(context.Context, string, string) ([]repositoryTypes.ExecutionExamCoverage, error) {
	return records.rows, records.err
}

// Review B2 blocker 3: a result read by its study-service job, and the
// input of another model, are final or provisional by api-pacs's own
// record of the execution, whatever study-service says, or does not say,
// of the job (an execution created while the switch was on and sent after
// it was turned off; a study-service that lost the field).
func TestAJobResultIsFinalOrProvisionalByTheRecordOfApiPacs(t *testing.T) {
	ctx := context.Background()
	read := func(t *testing.T, records *coverageRecords, change func(*serviceTypes.StudyServiceJobResult)) (serviceTypes.StudyJobResult, error, map[string]dockerInferenceTypes.UpstreamResult) {
		service, _, _ := viewerResultsService()
		info := renderingModelInfo(true)
		info.UpstreamInputs = upstreamInputsFixture()
		service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
		job := jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
		if change != nil {
			change(&job.job)
		}
		service.ProcessingResultProviderInterface = job
		if records != nil {
			service.ExamCoverageRecords = records
		}
		result, err := service.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"})
		resolved := service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", upstreamInputsFixture(), map[string]string{"jepa": "job-1"}, nil)
		return result, err, resolved
	}
	record := func(executionID, runID, jobID string, coverage *entity.ExamCoverage) *coverageRecords {
		return &coverageRecords{rows: []repositoryTypes.ExecutionExamCoverage{{
			ExecutionID: executionID, ProcessingRunID: runID, StudyServiceJobID: jobID, ExamCoverage: coverage,
		}}}
	}
	whole := wholeCovered

	t.Run("nothing recorded, nothing said: final, as before", func(t *testing.T) {
		result, err, resolved := read(t, &coverageRecords{}, nil)
		require.NoError(t, err)
		require.Nil(t, result.ExamCoverage)
		require.Empty(t, resolved["jepa"].Error)
	})
	for name, tc := range map[string]struct {
		records *coverageRecords
		change  func(*serviceTypes.StudyServiceJobResult)
		shown   *entity.ExamCoverage
	}{
		"the record of the job is the one an execution is born with, study-service says nothing": {
			record("execution-1", "run-1", "job-1", entity.UnknownExamCoverage()), nil, entity.UnknownExamCoverage()},
		"the record of the job says a part of the exam": {
			record("execution-1", "run-1", "job-1", partialCoverage(4, 6, "viewer")), nil, partialCoverage(4, 6, "viewer")},
		"the record is found by the execution the job names": {
			record("execution-9", "run-1", "another-job", partialCoverage(4, 6, "early")),
			func(job *serviceTypes.StudyServiceJobResult) { job.ProcessingExecutionID = strPointer(" execution-9 ") }, partialCoverage(4, 6, "early")},
		"the job names a run on a part of the exam, nothing is recorded": {
			&coverageRecords{}, func(job *serviceTypes.StudyServiceJobResult) { job.ProcessingRunID = strPointer("partial-exam-0001") }, entity.UnknownExamCoverage()},
		"the record is of a run on a part of the exam and lost its coverage": {
			record("execution-1", "partial-exam-0001", "job-1", nil), nil, entity.UnknownExamCoverage()},
		"the record says whole, study-service says a part": {
			record("execution-1", "run-1", "job-1", &whole),
			func(job *serviceTypes.StudyServiceJobResult) {
				job.ExamCoverage = &entity.ExamCoverageWire{Kind: "partial", SeriesRead: seriesCount(4), SeriesAnnounced: seriesCount(6), Reason: "early"}
			}, partialCoverage(4, 6, "early")},
		"the record says a part, study-service says whole": {
			record("execution-1", "run-1", "job-1", partialCoverage(4, 6, "early")),
			func(job *serviceTypes.StudyServiceJobResult) {
				job.ExamCoverage = &entity.ExamCoverageWire{Kind: "whole", Reason: "complete_exam"}
			},
			partialCoverage(4, 6, "early")},
	} {
		t.Run(name, func(t *testing.T) {
			result, err, resolved := read(t, tc.records, tc.change)
			require.NoError(t, err)
			require.Equal(t, tc.shown, result.ExamCoverage)
			require.True(t, result.ExamCoverage.IsProvisional())
			requireRefused(t, resolved, "jepa", "wrong_phase")
		})
	}
	t.Run("the record says whole: final", func(t *testing.T) {
		result, err, resolved := read(t, record("execution-1", "run-1", "job-1", &whole), nil)
		require.NoError(t, err)
		require.Equal(t, &whole, result.ExamCoverage)
		require.Empty(t, resolved["jepa"].Error)
	})
	t.Run("the record cannot be read: nothing is answered", func(t *testing.T) {
		result, err, resolved := read(t, &coverageRecords{err: errors.New(apiError.DatabaseError)}, nil)
		require.EqualError(t, err, apiError.InferenceResultServiceUnavailable)
		require.Empty(t, result.Result)
		require.NotEmpty(t, resolved["jepa"].Error, "not passed on as an input")
	})

	// The latest results of an exam, by the same record: a run whose
	// execution is not matched here, and of which study-service says
	// nothing, is still the one api-pacs recorded.
	t.Run("latest results", func(t *testing.T) {
		service, _, runs := coverageResults(t, true)
		for runID := range runs.executions {
			runs.executions[runID][0].ExamCoverage = nil
		}
		delete(runs.runs, "partial-exam-0001") // the run cannot be loaded
		service.ExamCoverageRecords = &coverageRecords{rows: []repositoryTypes.ExecutionExamCoverage{
			{ExecutionID: "execution-early", ProcessingRunID: "partial-exam-0001", StudyServiceJobID: "job-early", ExamCoverage: partialCoverage(4, 6, "early")},
			{ExecutionID: "execution-1", ProcessingRunID: "run-1", StudyServiceJobID: "job-1", ExamCoverage: &whole},
		}}
		response, err := service.GetStudyLatestModelResults(ctx, serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})
		require.NoError(t, err)
		require.Equal(t, "job-1", response.Results[0].StudyServiceJobID, "the result on the whole exam is the one shown")
		byJob := map[string]*entity.ExamCoverage{}
		for _, run := range response.Results[0].Runs {
			byJob[run.StudyServiceJobID] = run.ExamCoverage
		}
		require.Equal(t, partialCoverage(4, 6, "early"), byJob["job-early"])
		require.False(t, byJob["job-1"].IsProvisional())

		service.ExamCoverageRecords = &coverageRecords{err: errors.New(apiError.DatabaseError)}
		_, err = service.GetStudyLatestModelResults(ctx, serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3"})
		require.EqualError(t, err, apiError.InferenceResultServiceUnavailable)
	})
}

// Review B2 blocker 1 and majors 2 and 4, on the AI Predictions page and
// its exports: a stored provisional execution is marked, and left out of
// the research file, whatever the switch says now; the exam list and the
// executions are read with no form that depends on it.
func TestStoredProvisionalExecutionsStayProvisionalOnThePredictionsPageWhateverTheSwitch(t *testing.T) {
	for _, enabled := range []string{"true", "false"} {
		t.Run("PARTIAL_EXAM_ENABLED="+enabled, func(t *testing.T) {
			t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
			t.Setenv("PARTIAL_EXAM_ENABLED", enabled)
			// The first execution was made on a part of the exam; the
			// third is of a run on a part of the exam that lost its coverage.
			fresh := func() (*InferencePredictionsService, *exportStudyServiceFake) {
				repository, studyService := jsonlFixture()
				repository.executions[0].ExamCoverage = partialCoverage(4, 6, "early")
				repository.executions[2].RunID = "partial-exam-0002"
				return jsonlService(repository, studyService, &exportLogFake{}), studyService
			}

			service, _ := fresh()
			page, err := service.ListPredictions(context.Background(), basePredictionsRequest(serviceTypes.PredictionsViewAll, "OWNER"))
			require.NoError(t, err)
			marked := map[string]bool{}
			for _, model := range page.Exams[0].Models {
				marked[model.ModelName] = model.ExamCoverage.IsProvisional()
			}
			require.Equal(t, map[string]bool{"DeepCORO-JEPA": true, "CathEF-CLIP": false, "DeepRV-CLIP": true}, marked)

			var csvBody bytes.Buffer
			service, _ = fresh()
			_, err = service.ExportPredictions(context.Background(), basePredictionsRequest(serviceTypes.PredictionsViewAll, "OWNER"), func(bool) io.Writer { return &csvBody })
			require.NoError(t, err)
			require.Equal(t, 2, countOf(csvBody.String(), "(provisional: partial exam)"), csvBody.String())

			for _, withResults := range []bool{true, false} {
				var body bytes.Buffer
				service, studyService := fresh()
				summary, err := service.ExportPredictionsJSONL(context.Background(), basePredictionsRequest(serviceTypes.PredictionsViewAll, "OWNER"),
					serviceTypes.PredictionsJSONLOptions{IncludeResults: withResults}, func(bool) io.Writer { return &body })
				require.NoError(t, err)
				require.Equal(t, 1, summary.Rows, "only the execution that is not provisional is a line")
				lines := readJSONLLines(t, body.Bytes())
				require.Equal(t, "prediction", lines[0]["record"])
				require.NotContains(t, body.String(), "lad_stenosis", "no provisional reading in a research file")
				require.Empty(t, studyService.resultCalls, "nothing is asked of study-service for a provisional execution")
			}
		})
	}
}

// The AI field of a report says that a result is provisional: by the record of the
// execution or by what study-service says of the job, and never by silence of a reader.
func TestTheProvisionalResultsAmongTheRunsOfAReport(t *testing.T) {
	ctx, jobs := context.Background(), []string{"job-1", " job-early ", "job-unknown", ""}
	service, provider, _ := coverageResults(t, false)
	records := &coverageRecordsFake{rows: []repositoryTypes.ExecutionExamCoverage{
		{StudyServiceJobID: "job-early", ExecutionID: "execution-early", ExamCoverage: partialCoverage(4, 6, "early")},
		{StudyServiceJobID: "job-1", ExecutionID: "execution-1", ExamCoverage: &wholeCovered},
	}}
	service.ExamCoverageRecords = records
	provisional, _, err := service.ProvisionalResults(ctx, "tenant-a", "1.2.3", jobs)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"job-early": true}, provisional)
	require.Equal(t, "tenant-a 1.2.3", records.asked)

	// study-service says it of a job whose record says nothing.
	records.rows = nil
	provider.results.Results[0].ExamCoverage = &entity.ExamCoverageWire{Kind: "partial", Reason: "viewer"}
	provider.results.Results[0].ProcessingRunID = nil
	for index := range provider.results.Results[0].Runs {
		provider.results.Results[0].Runs[index].ProcessingRunID = nil
	}
	provisional, _, err = service.ProvisionalResults(ctx, "tenant-a", "1.2.3", jobs)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"job-1": true}, provisional)

	records.err = errors.New("no database")
	_, _, err = service.ProvisionalResults(ctx, "tenant-a", "1.2.3", jobs)
	require.EqualError(t, err, apiError.InferenceResultServiceUnavailable)
	_, _, err = service.ProvisionalResults(ctx, " ", "1.2.3", jobs)
	require.EqualError(t, err, apiError.InvalidPayload)
}

type coverageRecordsFake struct {
	rows  []repositoryTypes.ExecutionExamCoverage
	err   error
	asked string
}

func (fake *coverageRecordsFake) ListStudyExamCoverage(_ context.Context, tenantID, studyInstanceUID string) ([]repositoryTypes.ExecutionExamCoverage, error) {
	fake.asked = tenantID + " " + studyInstanceUID
	return fake.rows, fake.err
}

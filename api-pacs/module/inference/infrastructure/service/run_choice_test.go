package service

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

func TestReplacingALabelAndChoosingARunKeepTheChecksOfALabel(t *testing.T) {
	service, provider := runLabelService()
	service.MedLogRuns = &fakeJobExecutions{executions: map[string]string{"tenant-a/job-1": "exec-1"}}
	ctx := accessctx.WithAccess(context.Background(), accessEntity.Access{Role: "USER", AllModels: true})
	target := types.GetRunLabels{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"}

	refused := map[string]types.GetRunLabels{}
	other, foreign, denied := target, target, target
	other.StudyInstanceUID = "9.9.9"
	foreign.TenantID = "tenant-b"
	denied.AllowModel = func(string) bool { return false }
	refused[apiError.MissingRecord], refused[apiError.ForbiddenAccess] = other, denied
	refused[apiError.InvalidPayload] = types.GetRunLabels{}
	check := func(target types.GetRunLabels, want string) {
		_, err := service.ChooseStudyBestRun(ctx, types.ChooseBestRun{GetRunLabels: target, UserID: "user-a"})
		require.EqualError(t, err, want)
		_, err = service.UndoStudyBestRun(ctx, types.ChooseBestRun{GetRunLabels: target, UserID: "user-a"})
		require.EqualError(t, err, want)
		_, err = service.ReplaceStudyRunLabel(ctx, types.ChangeRunLabel{GetRunLabels: target, UserID: "user-a", Label: "DIAGNOSTIC", ReplaceWith: "POST-PCI"})
		require.EqualError(t, err, want)
	}
	for want, target := range refused {
		check(target, want)
	}
	check(foreign, apiError.MissingRecord)
	require.Empty(t, provider.best)
	require.Empty(t, provider.added)

	run, err := service.ChooseStudyBestRun(ctx, types.ChooseBestRun{GetRunLabels: target, UserID: "user-a"})
	require.NoError(t, err)
	require.Equal(t, "user-a", *run.ChosenBy)
	require.Equal(t, "job-1", run.StudyServiceJobID)
	_, err = service.UndoStudyBestRun(ctx, types.ChooseBestRun{GetRunLabels: target, UserID: "user-b"})
	require.EqualError(t, err, apiError.MissingRecord, "not the chosen run")
	require.Equal(t, []string{"choose tenant-a/job-1 user-a", "undo tenant-a/job-1 user-b"}, provider.best)

	labels, err := service.ReplaceStudyRunLabel(ctx, types.ChangeRunLabel{GetRunLabels: target, UserID: "user-a", Label: "diagnostic", ReplaceWith: " POST-PCI "})
	require.NoError(t, err)
	require.Equal(t, "POST-PCI", labels.Labels[0].Label)
	_, err = service.ReplaceStudyRunLabel(ctx, types.ChangeRunLabel{GetRunLabels: target, UserID: "user-a", Label: "absent", ReplaceWith: "x"})
	require.EqualError(t, err, apiError.MissingRecord)
	for _, bad := range [][2]string{{"", "x"}, {"x", " "}, {"x", strings.Repeat("y", 41)}} {
		_, err = service.ReplaceStudyRunLabel(ctx, types.ChangeRunLabel{GetRunLabels: target, UserID: "user-a", Label: bad[0], ReplaceWith: bad[1]})
		require.EqualError(t, err, apiError.InvalidPayload)
	}
	for _, audit := range provider.audits {
		require.Equal(t, types.RunLabelAudit{ExecutionID: "exec-1", RaterRole: "USER"}, audit)
	}
	require.Len(t, provider.audits, 4)
}

func TestStudyServiceDispatcherBestRunRoutes(t *testing.T) {
	var calls []string
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, strings.Join([]string{r.Method, r.URL.RequestURI(), r.Header.Get("X-Tenant-ID"), r.Header.Get("X-PACS-Execution-Id"), string(body)}, " "))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"jobId":"job-1","studyInstanceUID":"1.2.3","runPhase":"diagnostic","chosenBy":"user-a","chosenAt":"2026-01-01T00:00:00Z"}`))
	}))
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceOperatorToken: "operator", StudyServiceClient: server.Client()}
	ctx, audit := context.Background(), types.RunLabelAudit{ExecutionID: "exec-1"}

	run, err := dispatcher.ChooseBestRun(ctx, "tenant-a", "job-1", "user-a", audit)
	require.NoError(t, err)
	require.Equal(t, "user-a", *run.ChosenBy)
	_, err = dispatcher.UndoBestRun(ctx, "tenant-a", "job-1", "user-a", audit)
	require.NoError(t, err)
	_, err = dispatcher.ReplaceJobLabel(ctx, "tenant-a", "job-1", "LEFT", "RIGHT", "user-a", audit)
	require.NoError(t, err)
	status = http.StatusConflict
	_, err = dispatcher.ChooseBestRun(ctx, "tenant-a", "job-1", "user-a", audit)
	require.EqualError(t, runLabelError("tenant-a", "job-1", err), apiError.RunCannotBeChosen)
	require.Equal(t, []string{
		`PUT /jobs/job-1/best-run tenant-a exec-1 {"chosenBy":"user-a"}`,
		`DELETE /jobs/job-1/best-run?removedBy=user-a tenant-a exec-1 `,
		`PUT /jobs/job-1/labels tenant-a exec-1 {"changedBy":"user-a","label":"LEFT","replaceWith":"RIGHT"}`,
	}, calls[:3])
}

// chosenPayload: job-old was chosen by a person before job-new, which has more videos.
const chosenPayload = `{"studyInstanceUID":"1.2.3","results":[{"jobId":"job-old","modelName":"DeepCORO-JEPA","modality":"angiogram",
	"status":"completed","runPhase":"diagnostic","storedRunPhase":"diagnostic","phaseSource":"run","labelConflict":false,%COVERAGE%
	"selectedBy":"person","choice":{"chosenBy":"user-a","chosenAt":"2026-01-02T00:00:00Z","newerRun":{"jobId":"job-new","completedAt":"2026-01-03T00:00:00Z"}},
	"runs":[
	{"jobId":"job-new","best":false,"runPhase":"diagnostic","storedRunPhase":"diagnostic","phaseSource":"run","labelConflict":true,"selectedBy":null,"choice":null,"completedAt":"2026-01-03T00:00:00Z"},
	{"jobId":"job-old","best":true,"runPhase":"diagnostic","storedRunPhase":"diagnostic","phaseSource":"run","labelConflict":false,%COVERAGE%"selectedBy":"person",
	 "choice":{"chosenBy":"user-a","chosenAt":"2026-01-02T00:00:00Z","newerRun":{"jobId":"job-new","completedAt":"2026-01-03T00:00:00Z"}},"completedAt":"2026-01-01T00:00:00Z"}]}]}`

func TestAPersonsChoiceIsPassedWithOrWithoutPhases(t *testing.T) {
	for _, phases := range []string{"", types.AllRunPhases} {
		answer, _ := latestResults(t, strings.ReplaceAll(chosenPayload, "%COVERAGE%", ""), phases)
		require.Len(t, answer.Results, 1)
		result := answer.Results[0]
		require.Equal(t, "job-old", result.StudyServiceJobID)
		require.Equal(t, types.SelectedByPerson, *result.SelectedBy)
		require.Equal(t, "user-a", *result.Choice.ChosenBy)
		require.Equal(t, "job-new", result.Choice.NewerRun.JobID)
		require.False(t, *result.LabelConflict)
		require.Len(t, result.Runs, 2)
		require.Nil(t, result.Runs[0].SelectedBy)
		require.Nil(t, result.Runs[0].Choice)
		require.True(t, *result.Runs[0].LabelConflict)
		require.True(t, *result.Runs[1].BestRun)
		require.Equal(t, types.SelectedByPerson, *result.Runs[1].SelectedBy)
		require.Equal(t, phases == "", result.PhaseSource == "", "the phase is said with ?phases=all")
	}
}

func TestAChosenProvisionalRunStandsAndStaysProvisional(t *testing.T) {
	answer, _ := latestResults(t, strings.ReplaceAll(chosenPayload, "%COVERAGE%", `"examCoverage":{"kind":"partial"},`), "")
	require.Equal(t, "job-old", answer.Results[0].StudyServiceJobID)
	require.True(t, answer.Results[0].ExamCoverage.IsProvisional())

	// The rule alone never lets it stand before a run on the whole exam.
	byRule := strings.ReplaceAll(strings.ReplaceAll(chosenPayload, `"selectedBy":"person"`, `"selectedBy":"rule"`), "%COVERAGE%", `"examCoverage":{"kind":"partial"},`)
	answer, _ = latestResults(t, byRule, "")
	require.Equal(t, "job-new", answer.Results[0].StudyServiceJobID)
	require.Equal(t, types.SelectedByRule, *answer.Results[0].SelectedBy)
	require.Nil(t, answer.Results[0].Choice)
	require.Equal(t, types.SelectedByRule, *answer.Results[0].Runs[0].SelectedBy)
	require.Nil(t, answer.Results[0].Runs[1].SelectedBy)
}

func TestAPersonsLabelDecidesThePhaseShown(t *testing.T) {
	result := func(job, phase, stored string) string {
		return `{"jobId":"` + job + `","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","processingRunId":"run-1","runPhase":"` + phase +
			`","storedRunPhase":"` + stored + `","phaseSource":"label","phasePlan":{"phase":"` + stored + `"},"runs":[]}`
	}
	for name, tc := range map[string]struct {
		phase, stored string
		withoutPhases int
	}{
		"diagnostic run labelled POST-PCI": {"post_pci", "diagnostic", 0},
		"post-PCI run labelled DIAGNOSTIC": {"diagnostic", "post_pci", 1},
	} {
		t.Run(name, func(t *testing.T) {
			payload := `{"studyInstanceUID":"1.2.3","results":[` + result("job-1", tc.phase, tc.stored) + `]}`
			read := func(phases string) []types.StudyLatestModelResult {
				service, provider, runs := viewerResultsService()
				require.NoError(t, json.Unmarshal([]byte(payload), &provider.results))
				runs.executions["run-1"][0].ProcedurePhase = tc.stored
				answer, err := service.GetStudyLatestModelResults(context.Background(), types.GetStudyLatestModelResults{
					TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Phases: phases,
				})
				require.NoError(t, err)
				return answer.Results
			}
			require.Len(t, read(""), tc.withoutPhases, "only what counts as diagnostic is shown without phases")
			shown := read(types.AllRunPhases)
			require.Len(t, shown, 1)
			require.Equal(t, tc.phase, shown[0].RunPhase)
			require.Equal(t, tc.stored, shown[0].StoredRunPhase)
			require.Equal(t, types.PhaseSourceLabel, shown[0].PhaseSource)
			require.Nil(t, shown[0].PhasePlan, "the plan is of the phase the run left")
			require.Equal(t, tc.phase == types.DefaultRunPhase, shown[0].ExecutionID != nil, "the report and the vote of an execution are for what counts as diagnostic")
		})
	}
}

func TestAJobIsRecordedWithItsStoredPhaseAndJudgedWithTheLabelledOne(t *testing.T) {
	var job types.StudyServiceJob
	require.NoError(t, json.Unmarshal([]byte(`{"job_id":"job-1","run_phase":"diagnostic","effective_run_phase":"post_pci","phase_source":"label","phase_plan":{"phase":"diagnostic"}}`), &job))
	require.False(t, job.Diagnostic())
	require.Equal(t, "diagnostic", reconciledStudyServiceCallback("candidate-1", job).RunPhase)
	require.Equal(t, "post_pci", resultRunPhase(entity.InferenceIngestionProcessingJob{}, job))

	job.PhaseSource, job.EffectiveRunPhase = "run", "diagnostic"
	require.True(t, job.Diagnostic())
}

func TestTheExportCarriesBothPhasesAndLeavesOutARelabelledReading(t *testing.T) {
	for name, tc := range map[string]struct {
		effective, status string
		wantEffective     any
	}{
		"diagnostic":          {"diagnostic", types.PredictionResultIncluded, "diagnostic"},
		"labelled POST-PCI":   {"post_pci", types.PredictionResultOtherPhase, "post_pci"},
		"older study-service": {"", types.PredictionResultIncluded, nil},
	} {
		t.Run(name, func(t *testing.T) {
			repository, studyService := jsonlFixture()
			labels := studyService.labels["ss-1"]
			labels.RunPhase = tc.effective
			studyService.labels["ss-1"] = labels
			var body bytes.Buffer
			_, err := jsonlService(repository, studyService, &exportLogFake{}).ExportPredictionsJSONL(context.Background(),
				basePredictionsRequest(types.PredictionsViewAutomatic, "USER"), types.PredictionsJSONLOptions{IncludeResults: true},
				func(bool) io.Writer { return &body })
			require.NoError(t, err)
			line := readJSONLLines(t, body.Bytes())[0]
			require.Equal(t, "diagnostic", line["run_phase"])
			require.Equal(t, tc.wantEffective, line["effective_run_phase"])
			require.Equal(t, tc.status, line["result_status"])
			require.Equal(t, tc.status != types.PredictionResultIncluded, line["result"] == nil)
		})
	}
}

func TestTheRunsOfAPhaseLabelAreAnsweredWhenAskedByThatLabel(t *testing.T) {
	service, provider, _ := viewerResultsService()
	require.NoError(t, json.Unmarshal([]byte(`{"studyInstanceUID":"1.2.3","results":[{"jobId":"job-9","modelName":"DeepCORO-JEPA","modality":"angiogram",
		"status":"completed","runPhase":"post_pci","storedRunPhase":"diagnostic","phaseSource":"label","labels":["POST-PCI"]}]}`), &provider.results))
	for label, want := range map[string]int{"POST-PCI": 1, "": 0} {
		answer, err := service.GetStudyLatestModelResults(context.Background(), types.GetStudyLatestModelResults{
			TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Label: label,
		})
		require.NoError(t, err)
		require.Len(t, answer.Results, want)
		if want == 1 {
			require.Equal(t, "post_pci", answer.Results[0].RunPhase, "never without its phase")
		}
	}
}

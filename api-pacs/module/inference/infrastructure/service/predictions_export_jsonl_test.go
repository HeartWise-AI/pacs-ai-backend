package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

// Synthetic test key and identifiers only.
var testExportKey = []byte("test-export-pseudonym-key-0123456789abcdef")

type exportLogFake struct {
	startErr  error
	starts    []medlog.ExportEvent
	tenants   []string
	finishes  []medlog.ExportEvent
	statuses  []string
	execution medlog.Execution
}

func (fake *exportLogFake) StartExport(_ context.Context, tenantID string, event medlog.ExportEvent, _ time.Time) (medlog.Execution, error) {
	fake.tenants = append(fake.tenants, tenantID)
	fake.starts = append(fake.starts, event)
	if fake.startErr != nil {
		return medlog.Execution{}, fake.startErr
	}
	fake.execution = medlog.Execution{TenantID: tenantID, RunID: "export-1", StartEventID: "start-1"}
	return fake.execution, nil
}

func (fake *exportLogFake) FinishExport(_ context.Context, execution medlog.Execution, event medlog.ExportEvent, status string, _ time.Time) error {
	fake.finishes = append(fake.finishes, event)
	fake.statuses = append(fake.statuses, status)
	return nil
}

type exportStudyServiceFake struct {
	mutex        sync.Mutex
	results      map[string]types.StudyServiceJobResult
	labels       map[string]types.StudyServiceJobLabels
	resultCalls  []string
	labelCalls   []string
	callTenants  map[string]bool
	resultErrors map[string]error
}

func (fake *exportStudyServiceFake) GetJobResultByID(_ context.Context, tenantID, jobID string) (types.StudyServiceJobResult, bool, error) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.resultCalls = append(fake.resultCalls, jobID)
	fake.callTenants[tenantID] = true
	if err := fake.resultErrors[jobID]; err != nil {
		return types.StudyServiceJobResult{}, false, err
	}
	result, ok := fake.results[jobID]
	return result, ok, nil
}

func (fake *exportStudyServiceFake) GetJobLabels(_ context.Context, tenantID, jobID string) (types.StudyServiceJobLabels, bool, error) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	fake.labelCalls = append(fake.labelCalls, jobID)
	fake.callTenants[tenantID] = true
	labels, ok := fake.labels[jobID]
	return labels, ok, nil
}

const (
	syntheticMRN       = "SYNTH-MRN-0001"
	syntheticAccession = "SYNTH-ACC-0001"
	syntheticUID       = "1.2.826.0.1.3680043.10.9999.1"
)

func completedJob(jobID, model string, result string) types.StudyServiceJobResult {
	tenant := "tenant-a"
	return types.StudyServiceJobResult{
		StudyServiceJob: types.StudyServiceJob{
			JobID: jobID, StudyInstanceUID: syntheticUID, PatientID: syntheticMRN, TenantID: &tenant,
			ModelName: model, Status: "completed",
		},
		ResultJSON: json.RawMessage(result),
	}
}

func jsonlFixture() (*predictionsRepositoryFake, *exportStudyServiceFake) {
	now := predictionsTestNow
	started, completed := now.Add(-2*time.Minute), now.Add(-time.Minute)
	skip := entity.InferenceIngestionProcessingJobSkipReasonRequiredSeriesMissing
	repository := &predictionsRepositoryFake{
		pages: []repositoryTypes.PredictionExamPage{{Total: 1, Exams: []repositoryTypes.PredictionExamRow{{
			StudyInstanceUID: syntheticUID, PatientID: strPointer(syntheticMRN), AccessionNumber: strPointer(syntheticAccession),
			ModalitiesInStudy: strPointer("XA"), StudyDate: strPointer("20261201"), LastActivityAt: now, Total: 1,
		}}}},
		executions: []repositoryTypes.PredictionExecutionRow{
			{StudyInstanceUID: syntheticUID, RunID: "run-1", ExecutionID: "ex-1", RunNumber: 2,
				RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto, RunPhase: entity.InferenceIngestionProcessingRunPhaseTerminal,
				ModelName: "DeepCORO-JEPA", ModelVersion: strPointer("2.2.6"), Modality: strPointer("XA"),
				Status: entity.InferenceIngestionProcessingJobStatusCompleted, StudyServiceJobID: strPointer("ss-1"),
				StartedAt: &started, CompletedAt: &completed, CreatedAt: now.Add(-3 * time.Minute)},
			{StudyInstanceUID: syntheticUID, RunID: "run-2", ExecutionID: "ex-2", RunNumber: 1,
				RunTrigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest, RunPhase: entity.InferenceIngestionProcessingRunPhaseTerminal,
				RequestedByUserID: strPointer("user-a"), ModelName: "CathEF-CLIP",
				Status: entity.InferenceIngestionProcessingJobStatusSkipped, SkipReasonCode: &skip,
				SkipReasonMessage: strPointer("no video for " + syntheticMRN)},
			{StudyInstanceUID: syntheticUID, RunID: "run-2", ExecutionID: "ex-3",
				RunTrigger: entity.InferenceIngestionProcessingRunTriggerViewerRequest, RunPhase: entity.InferenceIngestionProcessingRunPhaseTerminal,
				RequestedByUserID: strPointer("user-a"), ModelName: "DeepRV-CLIP",
				Status: entity.InferenceIngestionProcessingJobStatusCompleted, StudyServiceJobID: strPointer("ss-3"),
				CompletedAt: &completed},
		},
	}
	for index := range repository.executions {
		repository.executions[index].RunCreatedAt = now.Add(-30 * time.Minute)
	}
	outcome := entity.InferenceIngestionProcessingRunOutcomeSuccessWithSkips
	repository.executions[1].RunOutcome = &outcome
	studyService := &exportStudyServiceFake{
		callTenants: map[string]bool{},
		results: map[string]types.StudyServiceJobResult{
			"ss-1": completedJob("ss-1", "DeepCORO-JEPA", `{"diagnosis":"severe LAD lesion","predictions":{"lad_stenosis":0.81},`+
				`"patient_id":"`+syntheticMRN+`","study_instance_uid":"`+syntheticUID+`","html_report":"<p>`+syntheticMRN+`</p>"}`),
			// A job of another study must not be exported for this execution.
			"ss-3": func() types.StudyServiceJobResult {
				job := completedJob("ss-3", "DeepRV-CLIP", `{"predictions":{"rvef":40}}`)
				job.StudyInstanceUID = "1.2.826.0.1.3680043.10.9999.2"
				return job
			}(),
		},
		labels: map[string]types.StudyServiceJobLabels{
			"ss-1": {JobID: "ss-1", StudyInstanceUID: syntheticUID, ModelName: "DeepCORO-JEPA",
				Labels: []types.RunLabel{
					{Label: "DIAGNOSTIC", Key: "diagnostic", Source: "automatic"},
					{Label: "Patient " + syntheticMRN, Key: "patient", Source: "user"},
					{Label: "research", Key: "research", Source: "user"},
				}},
		},
	}
	return repository, studyService
}

type exportModelIDsFake struct{ tenants []string }

func (fake *exportModelIDsFake) ModelIDResolver(_ context.Context, tenantID string) func(string, string) string {
	fake.tenants = append(fake.tenants, tenantID)
	return func(name, version string) string {
		if name == "DeepCORO-JEPA" && version == "2.2.6" {
			return "deepcoro-jepa"
		}
		return ""
	}
}

func jsonlService(repository *predictionsRepositoryFake, studyService *exportStudyServiceFake, exportLog *exportLogFake) *InferencePredictionsService {
	return &InferencePredictionsService{
		Now: pinnedNow, Repository: repository, ExportPseudonymKey: testExportKey,
		ExportResults: studyService, ExportLabels: studyService, ExportLog: exportLog,
		ExportModelIDs: &exportModelIDsFake{},
	}
}

func readJSONLLines(t *testing.T, body []byte) []map[string]any {
	t.Helper()
	var lines []map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		var line map[string]any
		require.NoError(t, json.Unmarshal(scanner.Bytes(), &line), scanner.Text())
		lines = append(lines, line)
	}
	return lines
}

func TestExportPseudonymIsStableTenantAndKindDependent(t *testing.T) {
	first := ExportPseudonym(testExportKey, "tenant-a", exportKindPatient, syntheticMRN)
	require.Regexp(t, regexp.MustCompile(`^p_[0-9a-f]{32}$`), first)
	require.Equal(t, first, ExportPseudonym(testExportKey, " tenant-a ", exportKindPatient, " "+syntheticMRN+" "), "stable across exports")
	require.NotEqual(t, first, ExportPseudonym(testExportKey, "tenant-b", exportKindPatient, syntheticMRN), "keyed per tenant")
	require.NotEqual(t, first[2:], ExportPseudonym(testExportKey, "tenant-a", exportKindStudy, syntheticMRN)[2:], "kind is hashed")
	require.NotEqual(t, first, ExportPseudonym([]byte("another-synthetic-key-0123456789abcdef"), "tenant-a", exportKindPatient, syntheticMRN))
	require.Regexp(t, regexp.MustCompile(`^s_[0-9a-f]{32}$`), ExportPseudonym(testExportKey, "tenant-a", exportKindStudy, syntheticUID))
	require.Equal(t, "", ExportPseudonym(testExportKey, "tenant-a", exportKindPatient, "  "))
}

func TestConfiguredExportPseudonymKeyFailsClosed(t *testing.T) {
	t.Setenv(PredictionsExportPseudonymKeyEnv, "")
	require.Nil(t, ConfiguredExportPseudonymKey())
	t.Setenv(PredictionsExportPseudonymKeyEnv, "too-short")
	require.Nil(t, ConfiguredExportPseudonymKey())
	t.Setenv(PredictionsExportPseudonymKeyEnv, " "+string(testExportKey)+" ")
	require.Equal(t, testExportKey, ConfiguredExportPseudonymKey())
}

func TestExportPredictionsJSONLRefusesWithoutAKey(t *testing.T) {
	repository, studyService := jsonlFixture()
	exportLog := &exportLogFake{}
	for _, key := range [][]byte{nil, []byte("short")} {
		service := jsonlService(repository, studyService, exportLog)
		service.ExportPseudonymKey = key
		started := false
		_, err := service.ExportPredictionsJSONL(context.Background(), basePredictionsRequest(types.PredictionsViewMine, "USER"),
			types.PredictionsJSONLOptions{IncludeResults: true}, func(bool) io.Writer { started = true; return io.Discard })
		require.EqualError(t, err, apiError.ExportPseudonymKeyMissing)
		require.False(t, started, "nothing is written without a key")
	}
	require.Empty(t, repository.examQueries)
	require.Empty(t, exportLog.starts)
	require.Empty(t, studyService.resultCalls)
}

func TestExportPredictionsJSONLWritesPseudonymisedLinesAndASummary(t *testing.T) {
	repository, studyService := jsonlFixture()
	exportLog := &exportLogFake{}
	service := jsonlService(repository, studyService, exportLog)
	var body bytes.Buffer
	request := basePredictionsRequest(types.PredictionsViewAll, "OWNER")
	request.Search = syntheticMRN
	request.LaunchedBy = "user:user-b"
	summary, err := service.ExportPredictionsJSONL(context.Background(), request,
		types.PredictionsJSONLOptions{IncludeResults: true}, func(bool) io.Writer { return &body })
	require.NoError(t, err)
	require.Equal(t, 3, summary.Rows)
	require.Equal(t, 1, summary.Exams)

	output := body.String()
	for _, raw := range []string{syntheticMRN, syntheticAccession, syntheticUID, "user-a", "run-1", "ex-1", "html_report", "20261201"} {
		require.NotContains(t, output, raw, "no raw identifier in the export")
	}
	lines := readJSONLLines(t, body.Bytes())
	require.Len(t, lines, 4)

	first := lines[0]
	require.Equal(t, "prediction", first["record"])
	require.Equal(t, ExportPseudonym(testExportKey, "tenant-a", exportKindPatient, syntheticMRN), first["patient_pseudonym"])
	require.Equal(t, ExportPseudonym(testExportKey, "tenant-a", exportKindStudy, syntheticUID), first["study_pseudonym"])
	require.Equal(t, ExportPseudonym(testExportKey, "tenant-a", exportKindAccession, syntheticAccession), first["accession_pseudonym"])
	require.Regexp(t, `^r_[0-9a-f]{32}$`, first["run_pseudonym"])
	require.Regexp(t, `^e_[0-9a-f]{32}$`, first["execution_pseudonym"])
	require.Equal(t, "XA", first["modality"])
	require.Equal(t, "2026-12-01", first["exam_date"])
	require.Equal(t, "DeepCORO-JEPA", first["model_name"])
	require.Equal(t, "2.2.6", first["model_version"])
	require.Equal(t, []any{"DIAGNOSTIC"}, first["run_labels"], "only canonical automatic labels; free-text labels are dropped")
	require.NotContains(t, output, "research")
	require.Equal(t, "deepcoro-jepa", first["model_id"])
	require.Equal(t, "completed", first["status"])
	require.Equal(t, "auto", first["trigger"])
	require.Equal(t, "AUTO", first["trigger_detail"])
	require.Equal(t, float64(2), first["run_number"])
	require.Equal(t, float64(60), first["duration_seconds"])
	require.Equal(t, "included", first["result_status"])
	require.Equal(t, map[string]any{"diagnosis": "severe LAD lesion", "predictions": map[string]any{"lad_stenosis": 0.81}}, first["result"])
	for _, field := range []string{"created_at", "started_at", "completed_at", "skip_reason_code", "accession_pseudonym"} {
		require.Contains(t, first, field)
	}

	skipped := lines[1]
	require.Equal(t, "manual", skipped["trigger"])
	require.Equal(t, "skipped", skipped["status"])
	require.Equal(t, "REQUIRED_SERIES_MISSING", skipped["skip_reason_code"])
	require.Equal(t, "not_completed", skipped["result_status"])
	require.Equal(t, "SUCCESS_WITH_SKIPS", skipped["run_outcome"])
	require.Contains(t, first, "run_outcome")
	require.Nil(t, first["run_outcome"], "null when the run has none")
	require.Nil(t, skipped["model_id"], "an unresolved model has a null model_id")
	require.Contains(t, skipped, "model_id")
	require.Nil(t, skipped["result"])
	require.Nil(t, skipped["run_labels"], "no study-service job, no labels")

	mismatched := lines[2]
	require.Equal(t, "unavailable", mismatched["result_status"], "a job of another study is not exported")
	require.Nil(t, mismatched["result"])

	last := lines[3]
	require.Equal(t, "summary", last["record"])
	require.Equal(t, types.PredictionsJSONLFormat, last["format"])
	require.Equal(t, float64(3), last["rows"])
	require.Equal(t, false, last["truncated"])

	// Tenant scope: the session's tenant reaches the database and study-service.
	require.Equal(t, "tenant-a", repository.examQueries[0].TenantID)
	require.True(t, repository.examQueries[0].LeaveOutProvisional, "an exam with only a provisional result is not counted")
	require.Equal(t, "tenant-a", repository.executionQueries[0].TenantID)
	require.Equal(t, map[string]bool{"tenant-a": true}, studyService.callTenants)
	require.ElementsMatch(t, []string{"ss-1", "ss-3"}, studyService.resultCalls)

	// MedLog: one start and one completed end, without identifiers.
	require.Equal(t, []string{"tenant-a"}, exportLog.tenants)
	require.Equal(t, []string{medlog.ExportCompleted}, exportLog.statuses)
	end := exportLog.finishes[0]
	require.Equal(t, 3, end.Rows)
	require.Equal(t, 1, end.Exams)
	require.False(t, end.Truncated)
	require.Equal(t, "jsonl", end.Format)
	require.True(t, end.SearchUsed)
	require.Equal(t, "user", end.Filters["launched_by"], "a launcher user ID is reduced to its kind")
	require.Equal(t, "all", end.Filters["view"])
	encoded, _ := json.Marshal(end)
	require.NotContains(t, string(encoded), syntheticMRN)
	require.NotContains(t, string(encoded), "user-b")
}

func TestExportPredictionsJSONLWithoutResultsCallsNoResultLookup(t *testing.T) {
	repository, studyService := jsonlFixture()
	exportLog := &exportLogFake{}
	var body bytes.Buffer
	_, err := jsonlService(repository, studyService, exportLog).ExportPredictionsJSONL(context.Background(),
		basePredictionsRequest(types.PredictionsViewAutomatic, "USER"), types.PredictionsJSONLOptions{},
		func(bool) io.Writer { return &body })
	require.NoError(t, err)
	require.Empty(t, studyService.resultCalls)
	lines := readJSONLLines(t, body.Bytes())
	require.Equal(t, "not_requested", lines[0]["result_status"])
	require.False(t, exportLog.starts[0].IncludeResults)
}

func TestExportPredictionsJSONLKeepsTheCSVScopeAndRefusesBeforeWriting(t *testing.T) {
	repository, studyService := jsonlFixture()
	exportLog := &exportLogFake{}
	started := false
	_, err := jsonlService(repository, studyService, exportLog).ExportPredictionsJSONL(context.Background(),
		basePredictionsRequest(types.PredictionsViewAll, "USER"), types.PredictionsJSONLOptions{IncludeResults: true},
		func(bool) io.Writer { started = true; return io.Discard })
	require.EqualError(t, err, apiError.ForbiddenAccess, "view=all stays administrators only")
	require.False(t, started)
	require.Empty(t, exportLog.starts, "a refused export is not logged as started")

	_, err = jsonlService(repository, studyService, exportLog).ExportPredictionsJSONL(context.Background(),
		basePredictionsRequest(types.PredictionsViewMine, "USER"), types.PredictionsJSONLOptions{},
		func(bool) io.Writer { return io.Discard })
	require.NoError(t, err)
	require.Equal(t, repositoryTypes.PredictionsScopeRequestedBy, repository.examQueries[0].Scope, "mine keeps the user's runs")
	require.Equal(t, "user-a", repository.examQueries[0].RequestedByUserID)
}

func TestExportPredictionsJSONLRefusesWhenMedLogIsUnavailable(t *testing.T) {
	for name, exportLog := range map[string]*exportLogFake{"start fails": {startErr: errors.New("db down")}, "no log": nil} {
		repository, studyService := jsonlFixture()
		service := jsonlService(repository, studyService, exportLog)
		if exportLog == nil {
			service.ExportLog = nil
		}
		started := false
		_, err := service.ExportPredictionsJSONL(context.Background(), basePredictionsRequest(types.PredictionsViewMine, "USER"),
			types.PredictionsJSONLOptions{IncludeResults: true}, func(bool) io.Writer { started = true; return io.Discard })
		require.EqualError(t, err, apiError.ExportAuditUnavailable, name)
		require.False(t, started, name)
	}
}

func TestExportPredictionsJSONLHonoursModelAccessAndTruncation(t *testing.T) {
	repository, studyService := jsonlFixture()
	repository.pages[0].Total = MaximumPredictionsJSONLExams + 1
	exportLog := &exportLogFake{}
	request := basePredictionsRequest(types.PredictionsViewAutomatic, "USER")
	request.AllowModelName = func(name string) bool { return name != "DeepRV-CLIP" }
	var body bytes.Buffer
	truncated := false
	summary, err := jsonlService(repository, studyService, exportLog).ExportPredictionsJSONL(context.Background(), request,
		types.PredictionsJSONLOptions{IncludeResults: true}, func(value bool) io.Writer { truncated = value; return &body })
	require.NoError(t, err)
	require.True(t, truncated)
	require.True(t, summary.Truncated)
	require.Equal(t, 2, summary.Rows)
	require.NotContains(t, body.String(), "DeepRV-CLIP", "a model withheld from the session is not exported")
	require.NotContains(t, studyService.resultCalls, "ss-3")
	require.True(t, exportLog.finishes[0].Truncated)
	lines := readJSONLLines(t, body.Bytes())
	require.Equal(t, true, lines[len(lines)-1]["truncated"])
}

func TestExportResultFieldsKeepsOnlyPredictionsAndDiagnosis(t *testing.T) {
	kept, ok := exportResultFields(json.RawMessage(`{"result":{"predictions":{"a":1},"patient_name":"X"},"patient_id":"Y"}`))
	require.True(t, ok, "a wrapped result is found one level down")
	require.JSONEq(t, `{"predictions":{"a":1}}`, string(kept))
	_, ok = exportResultFields(json.RawMessage(`{"report":"<html></html>"}`))
	require.False(t, ok)
	_, ok = exportResultFields(json.RawMessage(`[1,2]`))
	require.False(t, ok)
	require.Nil(t, exportExamDate(strPointer("not a date")))
	require.Equal(t, "2026-12-01", *exportExamDate(strPointer("2026-12-01")))
	require.True(t, strings.HasPrefix(ExportPseudonym(testExportKey, "t", exportKindExecution, "x"), "e_"))
}

func TestExportLabelCodesKeepOnlyAutomaticCodes(t *testing.T) {
	require.Equal(t, []string{"DIAGNOSTIC", "SCREENING"}, exportLabelCodes([]types.RunLabel{
		{Label: "diagnostic", Source: "automatic"},
		{Label: "DIAGNOSTIC", Source: "Automatic"},
		{Label: "SCREENING", Source: "automatic"},
		{Label: "Mr Synthetic Name", Source: "automatic"},
		{Label: "CONTROL", Source: "user"},
		{Label: "CONTROL"},
	}))
	require.Equal(t, []string{}, exportLabelCodes(nil))
}

func TestModelIDResolverWithoutRegistrationsResolvesNothing(t *testing.T) {
	resolve := (&InferenceQueryService{}).ModelIDResolver(context.Background(), "tenant-a")
	require.Equal(t, "", resolve("DeepCORO-JEPA", "2.2.6"))
}

func TestPseudonymiseResultUIDsReplacesDICOMUIDs(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	raw := json.RawMessage(`{"predictions":{"model_version":"2.2.6","explainability":[{"series_instance_uid":"1.2.840.113619.2.55.3.1","sop_instance_uid":"2.25.123456789","frame":3}],"by_series":{"1.2.840.10008.5.1.4":{"p":0.4}},"study_uid":"x-1","lvef":54.2,"ip":"10.0.0.1"},"diagnosis":"ok"}`)
	out, ok := pseudonymiseResultUIDs(raw, key, "tenant-a")
	if !ok {
		t.Fatal("not encoded")
	}
	text := string(out)
	for _, raw := range []string{"1.2.840.113619.2.55.3.1", "2.25.123456789", "1.2.840.10008.5.1.4", "x-1"} {
		if strings.Contains(text, raw) {
			t.Fatalf("raw UID %s left in %s", raw, text)
		}
	}
	for _, kept := range []string{`"model_version":"2.2.6"`, `"lvef":54.2`, `"frame":3`, `"ip":"10.0.0.1"`, `"diagnosis":"ok"`} {
		if !strings.Contains(text, kept) {
			t.Fatalf("%s missing from %s", kept, text)
		}
	}
	want := ExportPseudonym(key, "tenant-a", exportKindDICOMUID, "2.25.123456789")
	if !strings.HasPrefix(want, "u_") || !strings.Contains(text, want) {
		t.Fatalf("pseudonym %s not in %s", want, text)
	}
	again, _ := pseudonymiseResultUIDs(raw, key, "tenant-a")
	if string(again) != text {
		t.Fatal("pseudonyms not stable")
	}
}

func TestExportPseudonymisesResultUIDsWithTheServiceKey(t *testing.T) {
	// Another key in the environment must not be used: the service's
	// configured key (the same value in production) is.
	t.Setenv(PredictionsExportPseudonymKeyEnv, "another-synthetic-key-0123456789abcdef")
	repository, studyService := jsonlFixture()
	seriesUID := "1.2.826.0.1.3680043.10.9999.1.5"
	studyService.results["ss-1"] = completedJob("ss-1", "DeepCORO-JEPA", `{"predictions":{"series_uid":"`+seriesUID+`","lad":0.8}}`)
	service := jsonlService(repository, studyService, &exportLogFake{})
	var body bytes.Buffer
	_, err := service.ExportPredictionsJSONL(context.Background(), basePredictionsRequest(types.PredictionsViewAll, "OWNER"),
		types.PredictionsJSONLOptions{IncludeResults: true}, func(bool) io.Writer { return &body })
	require.NoError(t, err)
	require.NotContains(t, body.String(), seriesUID)
	require.Contains(t, body.String(), ExportPseudonym(testExportKey, "tenant-a", exportKindDICOMUID, seriesUID))
	require.NotContains(t, body.String(), ExportPseudonym([]byte("another-synthetic-key-0123456789abcdef"), "tenant-a", exportKindDICOMUID, seriesUID))
}

// The export of a renamed model's old results used to say "unavailable".
func TestExportPredictionsJSONLIncludesTheResultOfARenamedModel(t *testing.T) {
	repository, studyService := jsonlFixture()
	repository.executions = repository.executions[:1]
	repository.executions[0].ModelName = "EchoAlign (research use only)"
	job := completedJob("ss-1", "EchoAlign", `{"predictions":{"lvef":55}}`)
	export := func() string {
		studyService.results["ss-1"] = job
		var body bytes.Buffer
		_, err := jsonlService(repository, studyService, &exportLogFake{}).ExportPredictionsJSONL(context.Background(),
			basePredictionsRequest(types.PredictionsViewAll, "OWNER"),
			types.PredictionsJSONLOptions{IncludeResults: true}, func(bool) io.Writer { return &body })
		require.NoError(t, err)
		return body.String()
	}

	job.ModelVersion = strPointer("2.2.6")
	require.Contains(t, export(), `"lvef":55`)
	job.ModelVersion = strPointer("9.9.9")
	require.NotContains(t, export(), `"lvef":55`, "a renamed model must still be the same version")
}

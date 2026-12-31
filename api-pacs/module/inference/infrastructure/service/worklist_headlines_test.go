package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
	orthancEntity "api-pacs/module/orthanc/domain/entity"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

const headlineRoot = "1.2.826.0.1.3680043.8.498."

func headlineStudy(number int) string { return fmt.Sprintf("%s%d", headlineRoot, number) }

// headlineBackend stands for study-service: per study, the case of headlines.json that
// its models answered (reporttemplate/domain/entity/testdata).
type headlineBackend struct {
	mu         sync.Mutex
	answers    map[string]json.RawMessage
	cases      map[string]map[string]string
	sideChecks map[string]json.RawMessage

	tenant  string
	studies map[string]string // study -> case
	// change edits what is answered for a study.
	latest    func(study string, results []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult
	resolved  func(study, answer string) string
	wait      time.Duration
	err       map[string]error
	asked     []string // latest results
	elements  []string // report elements
	jobs      []string // stored results
	models    []any
	now, most int
}

func newHeadlineService(t *testing.T, studies map[string]string) (*InferenceQueryService, *headlineBackend) {
	t.Helper()
	raw, err := os.ReadFile("../../../reporttemplate/domain/entity/testdata/headlines.json")
	require.NoError(t, err)
	var file struct {
		Answers    map[string]json.RawMessage   `json:"answers"`
		Cases      map[string]map[string]string `json:"cases"`
		SideChecks map[string]json.RawMessage   `json:"sideChecks"`
	}
	require.NoError(t, json.Unmarshal(raw, &file))
	backend := &headlineBackend{answers: file.Answers, cases: file.Cases, sideChecks: file.SideChecks, tenant: "tenant-a", studies: studies}
	for _, name := range studies {
		require.Contains(t, file.Cases, name)
	}
	service, _, _ := viewerResultsService()
	service.StudyResultsProvider = backend
	service.ReportElements = backend
	service.ProcessingResultProviderInterface = backend
	return service, backend
}

func (backend *headlineBackend) GetLatestStudyResults(ctx context.Context, tenantID, study, _, _, _ string) (serviceTypes.StudyServiceLatestResults, bool, error) {
	backend.mu.Lock()
	backend.asked = append(backend.asked, study)
	backend.now++
	backend.most = max(backend.most, backend.now)
	backend.mu.Unlock()
	defer func() { backend.mu.Lock(); backend.now--; backend.mu.Unlock() }()
	if backend.wait > 0 {
		select {
		case <-time.After(backend.wait):
		case <-ctx.Done():
			return serviceTypes.StudyServiceLatestResults{}, false, ctx.Err()
		}
	}
	if err := backend.err[study]; err != nil {
		return serviceTypes.StudyServiceLatestResults{}, false, err
	}
	name, found := backend.studies[study]
	if !found || tenantID != backend.tenant {
		return serviceTypes.StudyServiceLatestResults{}, false, nil
	}
	results := []serviceTypes.StudyServiceLatestResult{}
	version := "9.9.9"
	for model := range backend.cases[name] {
		results = append(results, serviceTypes.StudyServiceLatestResult{JobID: "job-" + model, ModelName: model, ModelVersion: &version, Modality: "angiogram", Status: "completed"})
	}
	if backend.latest != nil {
		results = backend.latest(study, results)
	}
	return serviceTypes.StudyServiceLatestResults{StudyInstanceUID: study, Results: results}, true, nil
}

func (backend *headlineBackend) Resolve(_ context.Context, tenantID, study string, _ []string, models any) (json.RawMessage, error) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.elements = append(backend.elements, study)
	backend.models = append(backend.models, models)
	if tenantID != backend.tenant {
		return nil, errors.New("another tenant")
	}
	elements := []string{}
	for model, answer := range backend.cases[backend.studies[study]] {
		if slices.Contains(models.([]string), model) {
			elements = append(elements, strings.Trim(string(backend.answers[answer]), "[]\n"))
		}
	}
	answer := `{"studyInstanceUID":"` + study + `","elements":[` + strings.Join(elements, ",") + `]}`
	if backend.resolved != nil {
		answer = backend.resolved(study, answer)
	}
	return json.RawMessage(answer), nil
}

func (backend *headlineBackend) GetJobResultByID(_ context.Context, tenantID, jobID string) (serviceTypes.StudyServiceJobResult, bool, error) {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.jobs = append(backend.jobs, jobID)
	job := serviceTypes.StudyServiceJobResult{}
	// The tests that read a stored result ask for one angiogram.
	for study, name := range backend.studies {
		if side, found := backend.sideChecks[name]; found {
			job.JobID, job.StudyInstanceUID, job.TenantID, job.ResultJSON = jobID, study, &tenantID, side
		}
	}
	return job, job.JobID != "", nil
}

func headlinesOf(t *testing.T, service *InferenceQueryService, ctx context.Context, tenant string, studies ...string) map[string]serviceTypes.WorklistHeadline {
	t.Helper()
	answer, err := service.GetWorklistHeadlines(ctx, serviceTypes.GetWorklistHeadlines{TenantID: tenant, StudyInstanceUIDs: studies})
	require.NoError(t, err)
	require.NotNil(t, answer.Studies)
	return answer.Studies
}

func headlineFR(headline serviceTypes.WorklistHeadline) string {
	if headline.Headline == nil {
		return ""
	}
	return headline.Headline.FR
}

func TestWorklistHeadlinesAnswerTheContract(t *testing.T) {
	study := headlineStudy(1)
	service, backend := newHeadlineService(t, map[string]string{study: "none_reduced_lvef"})
	answer, err := service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: []string{study, headlineStudy(2)}})
	require.NoError(t, err)
	body, err := json.Marshal(answer)
	require.NoError(t, err)
	line := func(topicFR, topicEN, textFR, textEN, level, model string) string {
		return `{"topic":{"fr":"` + topicFR + `","en":"` + topicEN + `"},"text":{"fr":"` + textFR + `","en":"` + textEN + `"},"level":"` + level +
			`","modelName":"` + model + `","modelVersion":"9.9.9","runId":"","executionId":""}`
	}
	// The second study has no result: absent.
	require.JSONEq(t, `{"studies":{"`+study+`":{"headline":{"fr":"FEVG ~30 %, réduite","en":"LVEF ~30%, reduced"},"level":"abnormal","provisional":false,"modelName":"CathEF-CLIP","lines":[`+
		line("Coronaires", "Coronary arteries", "Pas de sténose significative", "No significant stenosis", "normal", "DeepCORO-JEPA")+`,`+
		line("Occlusion chronique", "Chronic occlusion", "Non détectée", "Not detected", "none", "DeepCORO-JEPA")+`,`+
		line("Ventricule gauche", "Left ventricle", "FEVG ~30 %, réduite", "LVEF ~30%, reduced", "abnormal", "CathEF-CLIP")+`]}},"notRead":[]}`, string(body))
	require.Equal(t, []string{study}, backend.elements)
}

func TestWorklistHeadlineSaysWhichSideWasRead(t *testing.T) {
	for name, expected := range map[string]struct {
		fr, level string
		jobs      int
	}{
		"none":                         {"Pas de sténose significative", "normal", 1},
		"right_not_imaged":             {"Coronaire droite non évaluée, pas de sténose significative à gauche", "none", 1},
		"sides_not_checked":            {"", "none", 1},
		"sides_not_checked_lesion":     {"Sténose sévère de l'IVA proximale (~80 %)", "abnormal", 0},
		"right_not_imaged_lesion_left": {"Sténose sévère de l'IVA proximale (~80 %)", "abnormal", 0},
		"panecho_quiet":                {"FEVG ~58 %", "none", 0},
	} {
		service, backend := newHeadlineService(t, map[string]string{headlineStudy(1): name})
		headline := headlinesOf(t, service, context.Background(), "tenant-a", headlineStudy(1))[headlineStudy(1)]
		require.Equal(t, expected.fr, headlineFR(headline), name)
		require.Equal(t, expected.level, headline.Level, name)
		require.Len(t, backend.jobs, expected.jobs, name) // the stored result is read only when it decides
	}
	// Without the stored result, nothing says which side was read.
	service, _ := newHeadlineService(t, map[string]string{headlineStudy(1): "none"})
	service.ProcessingResultProviderInterface = nil
	headline := headlinesOf(t, service, context.Background(), "tenant-a", headlineStudy(1))[headlineStudy(1)]
	require.Nil(t, headline.Headline)
	require.Equal(t, "none", headline.Level)
}

func TestWorklistHeadlinesOfAPrivateUploadAndOfAnotherTenant(t *testing.T) {
	upload, open := headlineStudy(1), headlineStudy(2)
	service, backend := newHeadlineService(t, map[string]string{upload: "severe", open: "severe"})
	service.ResultVisibility = &orthancRepository.UploadResultVisibility{Uploads: headlineUploads{{TenantID: "tenant-a", StudyInstanceUID: upload, UploadedByUserID: "user-a"}}}
	as := func(user, role string) context.Context {
		ctx := context.WithValue(context.Background(), iamTypes.UserIDCtx, user)
		return accessctx.WithAccess(ctx, accessEntity.ForRole(role, nil))
	}

	require.Len(t, headlinesOf(t, service, as("user-a", iamEntity.UserRole), "tenant-a", upload, open), 2)
	backend.asked, backend.elements = nil, nil
	seen := headlinesOf(t, service, as("user-b", iamEntity.UserRole), "tenant-a", upload, open)
	require.Len(t, seen, 1)
	require.Contains(t, seen, open)
	require.ElementsMatch(t, []string{upload, open}, backend.asked) // asked as any study, and its answer is dropped
	require.Equal(t, []string{open}, backend.elements)

	require.Empty(t, headlinesOf(t, service, as("user-c", iamEntity.UserRole), "tenant-b", upload, open))
}

type headlineUploads []orthancEntity.StudyUpload

func (uploads headlineUploads) SelectTenantUploadsAnyState(_ context.Context, tenantID string, studies []string) ([]orthancEntity.StudyUpload, error) {
	found := []orthancEntity.StudyUpload{}
	for _, upload := range uploads {
		if upload.TenantID == tenantID && slices.Contains(studies, upload.StudyInstanceUID) {
			found = append(found, upload)
		}
	}
	return found, nil
}

func TestWorklistHeadlinesKeepOnlyTheRunsShown(t *testing.T) {
	study := headlineStudy(1)
	read := func(name string, change func(*headlineBackend)) (serviceTypes.WorklistHeadline, bool, *headlineBackend) {
		service, backend := newHeadlineService(t, map[string]string{study: name})
		change(backend)
		headline, found := headlinesOf(t, service, context.Background(), "tenant-a", study)[study]
		return headline, found, backend
	}
	eachResult := func(change func(*serviceTypes.StudyServiceLatestResult)) func(*headlineBackend) {
		return func(backend *headlineBackend) {
			backend.latest = func(_ string, results []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
				for index := range results {
					change(&results[index])
				}
				return results
			}
		}
	}

	// A run on a part of the exam: marked, without a sentence, and never normal.
	partial := &entity.ExamCoverageWire{}
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"partial"}`), partial))
	for _, name := range []string{"severe", "none"} {
		headline, found, _ := read(name, eachResult(func(result *serviceTypes.StudyServiceLatestResult) { result.ExamCoverage = partial }))
		require.True(t, found)
		require.True(t, headline.Provisional)
		require.Nil(t, headline.Headline)
		require.Equal(t, "none", headline.Level)
		require.Empty(t, headline.Lines)
	}
	headline, _, _ := read("provisional", func(*headlineBackend) {})
	require.True(t, headline.Provisional)                                 // study-service says it
	headline, _, _ = read("provisional", func(backend *headlineBackend) { // and names the run
		backend.resolved = func(_, answer string) string {
			return strings.ReplaceAll(answer, `"source": null`, `"source": {"modelName":"DeepCORO-JEPA","jobId":"job-DeepCORO-JEPA"}`)
		}
	})
	require.True(t, headline.Provisional)
	require.Nil(t, headline.Headline)
	// One of two results is provisional: the other one's finding stands.
	headline, _, _ = read("none_reduced_lvef", eachResult(func(result *serviceTypes.StudyServiceLatestResult) {
		if result.ModelName == "DeepCORO-JEPA" {
			result.ExamCoverage = partial
		}
	}))
	require.True(t, headline.Provisional)
	require.Equal(t, "FEVG ~30 %, réduite", headlineFR(headline))
	require.Len(t, headline.Lines, 1)

	// Only a post-PCI result, a failed model alone, or no result: the study is absent.
	_, found, backend := read("severe", eachResult(func(result *serviceTypes.StudyServiceLatestResult) { result.RunPhase = "post_pci" }))
	require.False(t, found)
	require.Empty(t, backend.elements)
	_, found, _ = read("severe", func(backend *headlineBackend) {
		backend.latest = func(string, []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
			return nil
		}
	})
	require.False(t, found)
	// One failed model (no result) beside one that found nothing decisive.
	headline, _, _ = read("none_reduced_lvef", func(backend *headlineBackend) {
		backend.latest = func(_ string, results []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
			return slices.DeleteFunc(results, func(result serviceTypes.StudyServiceLatestResult) bool { return result.ModelName == "CathEF-CLIP" })
		}
	})
	require.Equal(t, "Pas de sténose significative", headlineFR(headline))

	// study-service read another run than the one shown: its values are not used.
	headline, _, _ = read("severe", eachResult(func(result *serviceTypes.StudyServiceLatestResult) { result.JobID = "job-newer" }))
	require.Nil(t, headline.Headline)
	require.Empty(t, headline.Lines)
	headline, _, _ = read("none_all_quiet", eachResult(func(result *serviceTypes.StudyServiceLatestResult) {
		if result.ModelName == "CathEF-CLIP" {
			result.JobID = "job-newer"
		}
	}))
	require.Nil(t, headline.Headline)

	// The answer of another study is refused, whatever it says.
	_, found, _ = read("severe", func(backend *headlineBackend) {
		backend.resolved = func(study, answer string) string { return strings.Replace(answer, study, headlineStudy(77), 1) }
	})
	require.False(t, found)
}

func TestWorklistHeadlinesLeaveOutRetiredAndHiddenModels(t *testing.T) {
	study := headlineStudy(1)
	service, backend := newHeadlineService(t, map[string]string{study: "none_reduced_lvef"})
	backend.latest = func(_ string, results []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
		for _, name := range []string{"CardioSyntax", "DeepCoro_CLIP_generic", "MedGemma"} {
			results = append(results, serviceTypes.StudyServiceLatestResult{JobID: "job-" + name, ModelName: name, Status: "completed"})
		}
		return results
	}
	headlinesOf(t, service, context.Background(), "tenant-a", study)
	require.ElementsMatch(t, []string{"DeepCORO-JEPA", "CathEF-CLIP", "MedGemma"}, backend.models[0])

	// The models the user may not see are not read.
	answer, err := service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: []string{study},
		Allowed: func(results serviceTypes.StudyLatestModelResults) serviceTypes.StudyLatestModelResults {
			results.Results = slices.DeleteFunc(results.Results, func(result serviceTypes.StudyLatestModelResult) bool { return result.ModelName != "CathEF-CLIP" })
			return results
		}})
	require.NoError(t, err)
	require.Equal(t, []string{"CathEF-CLIP"}, backend.models[1])
	require.Len(t, answer.Studies[study].Lines, 1)

	// Only retired models: absent, and nothing asked.
	backend.latest = func(string, []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
		return []serviceTypes.StudyServiceLatestResult{{JobID: "job-1", ModelName: "CardioSyntax", Status: "completed"}}
	}
	backend.elements = nil
	require.Empty(t, headlinesOf(t, service, context.Background(), "tenant-a", study))
	require.Empty(t, backend.elements)
}

// The LVEF of a model that the user may not see, that the site hides or whose
// result is provisional does not show through the main line.
func TestWorklistHeadlineOfTwoLVEFsNamesOnlyWhatTheUserSees(t *testing.T) {
	study := headlineStudy(1)
	const both = "FEVG ~20 % ou ~34 % selon le modèle, réduite"
	partial := &entity.ExamCoverageWire{}
	require.NoError(t, json.Unmarshal([]byte(`{"kind":"partial"}`), partial))
	for name, expected := range map[string]struct {
		fr      string
		allowed func(serviceTypes.StudyLatestModelResults) serviceTypes.StudyLatestModelResults
		retired string
		latest  func(string, []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult
	}{
		"both": {fr: both},
		"restricted": {fr: "FEVG ~34 %, réduite", allowed: func(results serviceTypes.StudyLatestModelResults) serviceTypes.StudyLatestModelResults {
			results.Results = slices.DeleteFunc(results.Results, func(result serviceTypes.StudyLatestModelResult) bool { return result.ModelName == "EchoAlign" })
			return results
		}},
		"retired and hidden":   {fr: "FEVG ~34 %, réduite", retired: "EchoAlign=PanEcho:hidden"},
		"retired, still shown": {fr: both, retired: "EchoAlign=PanEcho"},
		"provisional": {fr: "FEVG ~34 %, réduite", latest: func(_ string, results []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
			for index := range results {
				if results[index].ModelName == "EchoAlign" {
					results[index].ExamCoverage = partial
				}
			}
			return results
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(retiredModelsVariable, expected.retired)
			service, backend := newHeadlineService(t, map[string]string{study: "echo_both_quiet"})
			backend.latest = expected.latest
			backend.resolved = func(_, answer string) string { // PanEcho 57.8, EchoAlign 58.4
				var resolved map[string]any
				require.NoError(t, json.Unmarshal([]byte(answer), &resolved))
				for _, element := range resolved["elements"].([]any) {
					element := element.(map[string]any)
					for id, number := range map[string]string{"panecho.lvef": "34", "echoalign.lvef": "20"} {
						if element["id"] == id {
							element["value"], element["sentence"] = json.Number(number), map[string]string{"fr": "FEVG : ~" + number + " %.", "en": "LVEF: ~" + number + "%."}
						}
					}
				}
				changed, err := json.Marshal(resolved)
				require.NoError(t, err)
				return string(changed)
			}
			answer, err := service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: []string{study}, Allowed: expected.allowed})
			require.NoError(t, err)
			require.Equal(t, expected.fr, headlineFR(answer.Studies[study]))
			body, err := json.Marshal(answer)
			require.NoError(t, err)
			require.Equal(t, expected.fr == both, strings.Contains(string(body), "20 %"))
			require.Equal(t, expected.fr == both, strings.Contains(string(body), "EchoAlign"))
		})
	}
}

func TestWorklistHeadlinesRefuseABadRequest(t *testing.T) {
	service, backend := newHeadlineService(t, nil)
	many := []string{}
	for number := range serviceTypes.MaximumWorklistHeadlineStudies + 1 {
		many = append(many, headlineStudy(number+1))
	}
	for _, studies := range [][]string{nil, {}, {""}, {"1.2/../3"}, {"9990001 " + "x"}, {strings.Repeat("1", 65)}, many} {
		_, err := service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: studies})
		require.EqualError(t, err, apiError.InvalidPayload)
	}
	_, err := service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{StudyInstanceUIDs: many[:1]})
	require.EqualError(t, err, apiError.InvalidPayload)
	require.Empty(t, backend.asked)
	require.Empty(t, headlinesOf(t, service, context.Background(), "tenant-a", many[:50]...))
	require.Len(t, backend.asked, 50)
	service.ReportElements = nil
	_, err = service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: many[:1]})
	require.EqualError(t, err, apiError.InferenceResultServiceUnavailable)
}

func TestWorklistHeadlinesAreBoundedAndLogNoIdentifier(t *testing.T) {
	studies, names := []string{}, map[string]string{}
	for number := range 25 {
		studies = append(studies, headlineStudy(number+1))
		names[headlineStudy(number+1)] = "severe"
	}
	service, backend := newHeadlineService(t, names)
	backend.err = map[string]error{studies[3]: errors.New("connection refused")}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	// notRead names what the answer leaves out, in the order asked.
	ask := func(t *testing.T) (map[string]serviceTypes.WorklistHeadline, []string) {
		answer, err := service.GetWorklistHeadlines(context.Background(), serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: studies})
		require.NoError(t, err)
		require.Equal(t, slices.DeleteFunc(slices.Clone(studies), func(study string) bool { _, read := answer.Studies[study]; return read }), answer.NotRead)
		return answer.Studies, answer.NotRead
	}
	synctest.Test(t, func(t *testing.T) {
		backend.wait = time.Second
		start := time.Now()
		seen, notRead := ask(t)
		require.Len(t, seen, 24)
		require.Equal(t, []string{studies[3]}, notRead) // one failure leaves out one study
		require.Equal(t, 7*time.Second, time.Since(start))
		require.Equal(t, worklistHeadlineConcurrency, backend.most)
		// Cost of a page of 25.
		require.Len(t, backend.asked, 25)
		require.Len(t, backend.elements, 24)
		require.Empty(t, backend.jobs)
	})
	synctest.Test(t, func(t *testing.T) {
		backend.wait = 3 * time.Second
		start := time.Now()
		seen, notRead := ask(t)
		require.Equal(t, worklistHeadlineTimeout, time.Since(start))
		require.Len(t, seen, 7) // two rounds of four, less the failure
		require.Len(t, notRead, 18)
	})
	require.Contains(t, logged.String(), "asked=25 left_out=1")
	require.NotContains(t, logged.String(), headlineRoot)
}

// When something was not read, notRead is every study without an entry: a private upload, a
// study that does not exist, one without a result and one that failed look the same.
func TestWorklistHeadlinesTellNothingOfTheStudiesNotRead(t *testing.T) {
	upload, failing, open, unknown, empty, wrong := headlineStudy(1), headlineStudy(2), headlineStudy(3), headlineStudy(4), headlineStudy(5), headlineStudy(6)
	service, backend := newHeadlineService(t, map[string]string{upload: "severe", failing: "severe", open: "severe", empty: "severe", wrong: "severe"})
	service.ResultVisibility = &orthancRepository.UploadResultVisibility{Uploads: headlineUploads{{TenantID: "tenant-a", StudyInstanceUID: upload, UploadedByUserID: "user-a"}}}
	backend.latest = func(study string, results []serviceTypes.StudyServiceLatestResult) []serviceTypes.StudyServiceLatestResult {
		if study == empty {
			return nil
		}
		return results
	}
	refused := errors.New("refused")
	ask := func(user string, studies ...string) serviceTypes.WorklistHeadlines {
		ctx := accessctx.WithAccess(context.WithValue(context.Background(), iamTypes.UserIDCtx, user), accessEntity.ForRole(iamEntity.UserRole, nil))
		answer, err := service.GetWorklistHeadlines(ctx, serviceTypes.GetWorklistHeadlines{TenantID: "tenant-a", StudyInstanceUIDs: studies})
		require.NoError(t, err)
		require.NotNil(t, answer.NotRead)
		return answer
	}

	// Everything was read: nothing is named.
	require.Empty(t, ask("user-b", empty, upload, unknown, open).NotRead)
	// One failed: all of those without an entry, in the order asked.
	backend.err = map[string]error{failing: refused}
	answer := ask("user-b", empty, upload, failing, open, unknown)
	require.Len(t, answer.Studies, 1)
	require.Equal(t, []string{empty, upload, failing, unknown}, answer.NotRead)
	require.Equal(t, []string{empty, failing, unknown}, ask("user-a", empty, upload, failing, open, unknown).NotRead) // the uploader has the result
	// The answer of another study is a failed read.
	backend.resolved = func(study, answer string) string {
		if study == wrong {
			return `{}`
		}
		return answer
	}
	require.Equal(t, []string{wrong}, ask("user-b", wrong, open).NotRead)

	// Asked alone, with study-service failing or slow: the private upload and a study that
	// does not exist give the same answer, after the same time and the same calls.
	for name, prepare := range map[string]func(){
		"answers": func() { backend.err, backend.wait = nil, time.Second },
		"fails": func() {
			backend.err, backend.wait = map[string]error{upload: refused, unknown: refused}, time.Second
		},
		"too slow": func() { backend.err, backend.wait = nil, time.Minute },
		"no slot": func() {
			backend.err, backend.wait = nil, 0
			worklistHeadlineSlot = make(chan struct{})
		},
	} {
		slots := worklistHeadlineSlot
		synctest.Test(t, func(t *testing.T) {
			prepare()
			seen := map[string]string{}
			for _, study := range []string{upload, unknown} {
				backend.asked, backend.elements = nil, nil
				start := time.Now()
				answer := ask("user-b", study)
				require.Empty(t, answer.Studies, name)
				require.Equal(t, name != "answers", len(answer.NotRead) == 1, name)
				seen[study] = fmt.Sprint(len(answer.NotRead), time.Since(start), len(backend.asked), len(backend.elements))
			}
			require.Equal(t, seen[unknown], seen[upload], name)
		})
		worklistHeadlineSlot = slots
	}
}

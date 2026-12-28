package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// study-service's GET /jobs/{id} names the phase run_phase; a job without it
// (an older study-service) is a diagnostic one.
func TestStudyServiceJobPhaseIsReadFromRunPhase(t *testing.T) {
	var job serviceTypes.StudyServiceJobResult
	require.NoError(t, json.Unmarshal([]byte(`{"job_id":"job-pci-2","run_phase":"post_pci","phase_plan":{"phase":"post_pci"}}`), &job))
	require.Equal(t, "post_pci", job.Phase())
	var older serviceTypes.StudyServiceJobResult
	require.NoError(t, json.Unmarshal([]byte(`{"job_id":"job-1"}`), &older))
	require.Equal(t, "", older.RunPhase)
	require.Equal(t, "diagnostic", older.Phase())
}

// A post-PCI run is never an upstream input: its result is not passed on, and
// the preview is refused instead of computed without it.
func TestUpstreamInputsRefuseARunOfAnotherPhase(t *testing.T) {
	service, _, _ := viewerResultsService()
	info := renderingModelInfo(true)
	info.UpstreamInputs = upstreamInputsFixture()
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	postPCI := jobResultFixture("DeepCORO-JEPA", "completed", "tenant-a")
	postPCI.job.RunPhase = "post_pci"
	service.ProcessingResultProviderInterface = postPCI
	deriver := &fakeUpstreamDeriver{}
	service.UpstreamInputsDeriver = deriver
	ctx := context.Background()

	results := service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", upstreamInputsFixture(), map[string]string{"jepa": "job-1"}, nil)
	requireRefused(t, results, "jepa", "wrong_phase")
	role, refused := UpstreamPhaseRefused(results)
	require.True(t, refused)
	require.Equal(t, "jepa", role)

	_, err := service.DeriveUpstreamInputs(ctx, serviceTypes.DeriveUpstreamInputs{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "deepcoro-jepa", UpstreamRuns: map[string]string{"jepa": "job-1"},
	})
	require.EqualError(t, err, apiError.InvalidPayload)
	require.Empty(t, deriver.container, "nothing is sent to the model")

	// The stored result of the job is still read by its id, phase known.
	stored, err := service.GetStudyJobResult(ctx, serviceTypes.GetStudyJobResult{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", StudyServiceJobID: "job-1"})
	require.NoError(t, err)
	require.Equal(t, "post_pci", stored.RunPhase)
	body, err := json.Marshal(stored)
	require.NoError(t, err)
	require.NotContains(t, string(body), "post_pci", "the route's response is the one of before phases")

	// The diagnostic run, named or not (older study-service), is accepted.
	for _, phase := range []string{"", "diagnostic"} {
		postPCI.job.RunPhase = phase
		results = service.ResolveUpstreamResults(ctx, "tenant-a", "1.2.3", upstreamInputsFixture(), map[string]string{"jepa": "job-1"}, nil)
		require.Empty(t, results["jepa"].Error, phase)
		require.NotEmpty(t, results["jepa"].Result, phase)
		_, refused = UpstreamPhaseRefused(results)
		require.False(t, refused, phase)
	}
	_, refused = UpstreamPhaseRefused(map[string]dockerInferenceTypes.UpstreamResult{"jepa": {Error: "not_found"}})
	require.False(t, refused, "the other refusals still reach the model as a code")
}

func jobVote(jobID string, feedbackType entity.FeedbackType) serviceTypes.UpdateModelFeedback {
	return serviceTypes.UpdateModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", InferenceModelID: "inference-model-a",
		ModelID: "inference-model-a-1.0.0", FeedbackType: feedbackType, StudyServiceJobID: jobID,
	}
}

// A report with no execution (the post-PCI run of a model) is voted on under
// its own job: not with the vote without a report, not with the post-PCI
// report of another exam, not with the diagnostic report of the same exam.
func TestVotesOnJobOnlyReportsAreKeptPerJob(t *testing.T) {
	store := newFeedbackStore()
	command, query := feedbackStoreServices(store)
	ctx := context.Background()
	legacy := reportVote("", entity.ApproveFeedbackType)
	legacy.RunID = ""
	require.NoError(t, command.UpdateModelFeedback(ctx, legacy))
	require.NoError(t, command.UpdateModelFeedback(ctx, reportVote("execution-1", entity.ApproveFeedbackType)))

	require.NoError(t, command.UpdateModelFeedback(ctx, jobVote("job-pci-a", entity.RejectFeedbackType)))
	require.NoError(t, command.UpdateModelFeedback(ctx, jobVote("job-pci-b", entity.ApproveFeedbackType)))
	require.NoError(t, command.UpdateModelFeedback(ctx, jobVote("job-pci-b", entity.RejectFeedbackType)))

	require.Len(t, store.feedbacks, 4)
	read := func(key string) entity.FeedbackType {
		got, err := query.GetModelFeedBackByUser(ctx, serviceTypes.GetModelFeedbackByUser{
			TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0", ExecutionID: key,
		})
		require.NoError(t, err, key)
		return got.FeedbackType
	}
	keyA := serviceTypes.FeedbackReportKey("", "", "job-pci-a")
	keyB := serviceTypes.FeedbackReportKey("", "", " job-pci-b ")
	require.Equal(t, medlog.RunPrefixStudyService+"job-pci-a", keyA)
	require.Equal(t, "ss:job-pci-b", keyB)
	require.Equal(t, entity.ApproveFeedbackType, read(""), "the vote without a report is untouched")
	require.Equal(t, entity.ApproveFeedbackType, read("execution-1"))
	require.Equal(t, entity.RejectFeedbackType, read(keyA))
	require.Equal(t, entity.RejectFeedbackType, read(keyB))
	stored, ok := store.feedbackFor(keyA)
	require.True(t, ok)
	require.Equal(t, "job-pci-a", stored.StudyServiceJobID)

	require.NoError(t, command.RemoveModelFeedback(ctx, serviceTypes.RemoveModelFeedback{
		TenantID: "tenant-a", UserID: "user-a", ModelID: "inference-model-a-1.0.0", ExecutionID: keyA,
	}))
	require.Len(t, store.feedbacks, 3)
	_, ok = store.feedbackFor(keyB)
	require.True(t, ok, "withdrawing one job's vote leaves the other's")

	// A named execution or run keeps its key.
	require.Equal(t, "execution-1", serviceTypes.FeedbackReportKey("run-1", "execution-1", "job-1"))
	require.Equal(t, "ss:job-1", serviceTypes.FeedbackReportKey("", "ss:job-1", "job-1"))
	require.Equal(t, "", serviceTypes.FeedbackReportKey("run-1", "", "job-1"))
	require.Equal(t, "", serviceTypes.FeedbackReportKey("", "", ""))
}

// A run and its plan that name different phases: never the diagnostic result
// of a request without phases; with every phase, the plan is left out.
func TestLatestResultsReadThePhaseOfThePlanAndDropContradictions(t *testing.T) {
	payload := `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-a","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","runPhase":"",
  "phasePlan":{"phase":"post_pci","planned":true}},
 {"jobId":"job-b","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","runPhase":"diagnostic",
  "phasePlan":{"phase":"post_pci","planned":true}},
 {"jobId":"job-c","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","runPhase":"diagnostic",
  "phasePlan":{"planned":true}}]}`

	response, _ := latestResults(t, payload, "")
	require.Len(t, response.Results, 1)
	require.Equal(t, "job-c", response.Results[0].StudyServiceJobID)

	response, _ = latestResults(t, payload, "all")
	require.Len(t, response.Results, 3)
	require.Equal(t, "post_pci", response.Results[0].RunPhase)
	require.JSONEq(t, `{"phase":"post_pci","planned":true}`, string(response.Results[0].PhasePlan))
	require.Equal(t, "diagnostic", response.Results[1].RunPhase)
	require.Nil(t, response.Results[1].PhasePlan, "a plan of another phase is not forwarded")
	require.Equal(t, "diagnostic", response.Results[2].RunPhase)
	require.JSONEq(t, `{"planned":true}`, string(response.Results[2].PhasePlan))
}

// The runs of a result are those of its phase, and a run of another phase
// takes no place in the list before it is cut.
func TestLatestResultsListOnlyTheRunsOfTheResultPhase(t *testing.T) {
	runs := []string{}
	for index := 0; index < maximumViewerResultRuns; index++ {
		runs = append(runs, fmt.Sprintf(`{"jobId":"job-pci-%d","runPhase":"post_pci"}`, index))
	}
	runs = append(runs, `{"jobId":"job-1","best":true,"runPhase":"diagnostic"}`, `{"jobId":"job-0"}`,
		`{"jobId":"job-plan","phasePlan":{"phase":"post_pci"}}`)
	payload := `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-1","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","runPhase":"diagnostic",
  "runs":[` + strings.Join(runs, ",") + `]}]}`

	for _, phases := range []string{"", "all"} {
		response, _ := latestResults(t, payload, phases)
		require.Len(t, response.Results, 1, phases)
		listed := []string{}
		for _, run := range response.Results[0].Runs {
			listed = append(listed, run.StudyServiceJobID)
		}
		require.Equal(t, []string{"job-1", "job-0"}, listed, phases)
	}
}

// A run of another phase has no execution in api-pacs: it is addressed by its
// job alone, even should study-service name a processing run for it.
func TestLatestResultsGiveNoRunToAnotherPhaseWithoutExecution(t *testing.T) {
	payload := `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-1","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","processingRunId":"run-1","runPhase":"diagnostic"},
 {"jobId":"job-pci-2","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","processingRunId":"run-1","runPhase":"post_pci"}]}`

	response, _ := latestResults(t, payload, "all")

	require.Len(t, response.Results, 2)
	require.Equal(t, "run-1", *response.Results[0].RunID)
	require.Equal(t, "execution-1", *response.Results[0].ExecutionID)
	require.Nil(t, response.Results[1].RunID)
	require.Nil(t, response.Results[1].Trigger)
	require.Nil(t, response.Results[1].ExecutionID)
	require.Equal(t, "job-pci-2", response.Results[1].StudyServiceJobID)
}

// A transport failure names the URL, and the URL the study: only the cause
// is returned, so the study does not reach the log.
func TestStudyServiceDispatcherLatestResultsErrorDoesNotNameTheStudy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	client, baseURL := server.Client(), server.URL
	server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: baseURL, StudyServiceOperatorToken: "operator", StudyServiceClient: client}

	_, _, err := dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.840.99999.7", "", "", "all")

	require.Error(t, err)
	require.NotContains(t, err.Error(), "1.2.840.99999.7")
	require.NotContains(t, err.Error(), "latest-results")
}

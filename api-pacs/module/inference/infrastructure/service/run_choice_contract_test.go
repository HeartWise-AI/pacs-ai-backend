package service

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// studyServiceRunChoices is what study-service answers for labelled and chosen
// runs of an invented exam: testdata/run_choice/study_service.json is the file
// its own test (tests/unit/test_run_choice_contract.py) keeps.
type studyServiceRunChoices struct {
	StudyInstanceUID string `json:"study_instance_uid"`
	Cases            map[string]struct {
		Latest map[string]json.RawMessage       `json:"latest"`
		Jobs   map[string]types.StudyServiceJob `json:"jobs"`
	} `json:"cases"`
}

type runChoiceJobs struct {
	application.ProcessingDispatcherInterface
	jobs map[string]types.StudyServiceJob
}

func (service *runChoiceJobs) GetJobByID(_ context.Context, _, jobID string) (types.StudyServiceJob, bool, error) {
	job, found := service.jobs[jobID]
	return job, found, nil
}

// The answers of the viewer to the answers of study-service, for each case and
// question. testdata/run_choice/api_pacs.json is read by the viewer's tests
// (runChoiceContract.test.tsx, __fixtures__/runChoiceAnswers.json): after a
// wanted change, run this test with RUN_CHOICE_ANSWERS_OUT=<file> and copy the
// file to both.
func TestTheViewerIsAnsweredWhatStudyServiceSaysOfLabelledAndChosenRuns(t *testing.T) {
	raw, err := os.ReadFile("testdata/run_choice/study_service.json")
	require.NoError(t, err)
	var said studyServiceRunChoices
	require.NoError(t, json.Unmarshal(raw, &said))
	require.Len(t, said.Cases, 9)

	// The jobs of each answer: the results, each with its listed runs.
	want := map[string]map[string]string{
		"chosen":                      {"default": "job-few(job-many job-few)", "label=POST-PCI": ""},
		"choice replaced":             {"default": "job-many(job-many job-few)", "label=POST-PCI": ""},
		"choice before a label":       {"default": "job-chosen-then-moved(job-other job-chosen-then-moved)", "label=POST-PCI": ""},
		"chosen provisional":          {"default": "job-part(job-whole job-part)", "label=POST-PCI": ""},
		"labelled post-PCI":           {"default": "job-diagnostic(job-diagnostic)", "label=POST-PCI": "job-moved(job-post job-moved)"},
		"dispatched post-PCI is best": {"default": "", "label=POST-PCI": "job-post(job-post job-moved)"},
		"labelled diagnostic":         {"default": "job-relabelled(job-relabelled)", "label=POST-PCI": ""},
		"both labels":                 {"default": "job-both(job-both)", "label=POST-PCI": "job-both(job-both)"},
		"choice ended by a label":     {"default": "job-other(job-other)", "label=POST-PCI": "job-chosen-then-moved(job-chosen-then-moved)"},
	}
	answers := map[string]map[string]types.StudyLatestModelResults{}
	for name, exam := range said.Cases {
		service, provider, runs := viewerResultsService()
		executions := []entity.InferenceIngestionProcessingJob{}
		for jobID, job := range exam.Jobs {
			runID, stored := *job.ProcessingRunID, runs.executions["run-1"][0]
			run := runs.runs["run-1"]
			run.ID = runID
			runs.runs[runID] = run
			id := jobID
			stored.ID, stored.ProcessingRunID, stored.StudyServiceJobID, stored.ProcedurePhase = strings.Replace(jobID, "job-", "exec-", 1), &runID, &id, job.RunPhase
			runs.executions[runID] = []entity.InferenceIngestionProcessingJob{stored}
			executions = append(executions, stored)
		}
		answers[name] = map[string]types.StudyLatestModelResults{}
		for question, payload := range exam.Latest {
			provider.results = types.StudyServiceLatestResults{}
			require.NoError(t, json.Unmarshal(payload, &provider.results))
			ask := types.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: said.StudyInstanceUID}
			ask.Label, _ = strings.CutPrefix(question, "label=")
			if ask.Label == question {
				ask.Label = ""
			}
			if question == "phases=all" {
				ask.Phases = types.AllRunPhases
			}
			answer, err := service.GetStudyLatestModelResults(context.Background(), ask)
			require.NoError(t, err)
			answers[name][question] = answer

			var shown []string
			for _, result := range answer.Results {
				var listed []string
				for _, run := range result.Runs {
					listed = append(listed, run.StudyServiceJobID)
				}
				shown = append(shown, result.StudyServiceJobID+"("+strings.Join(listed, " ")+")")
				for _, run := range append([]types.StudyLatestModelResult{result}, result.Runs...) {
					counts := exam.Jobs[run.StudyServiceJobID].EffectiveRunPhase
					if counts != types.DefaultRunPhase || question == "phases=all" {
						require.Equal(t, counts, run.RunPhase, "%s, %s: %s never reads as another phase", name, question, run.StudyServiceJobID)
						require.NotEmpty(t, run.PhaseSource)
					}
					require.Equal(t, counts == types.DefaultRunPhase, run.ExecutionID != nil, "%s: %s", name, run.StudyServiceJobID)
				}
			}
			if expected, ok := want[name][question]; ok {
				require.Equal(t, expected, strings.Join(shown, " "), "%s, %s", name, question)
			}
		}

		// A vote is taken on exactly the runs that count as diagnostic, by
		// each way of naming the run.
		for jobID, job := range exam.Jobs {
			for _, ids := range [][3]string{
				{*job.ProcessingRunID, strings.Replace(jobID, "job-", "exec-", 1), jobID},
				{*job.ProcessingRunID, "", jobID}, {"", strings.Replace(jobID, "job-", "exec-", 1), ""},
			} {
				store := newFeedbackStore()
				command, _ := feedbackStoreServices(store)
				command.ResultVisibility = privateUploadOf("7.1")
				command.ProcessingDispatcherInterface = &runChoiceJobs{jobs: exam.Jobs}
				command.InferenceProcessingRunRepositoryInterface = &declaredPhaseRunRepository{executions: executions}
				data := reportVote(ids[1], entity.ApproveFeedbackType)
				data.RunID, data.StudyServiceJobID = ids[0], ids[2]
				err := command.UpdateModelFeedback(signedInAs("user-a"), data)
				if job.EffectiveRunPhase == types.DefaultRunPhase {
					require.NoError(t, err, "%s: %v", name, ids)
				} else {
					require.EqualError(t, err, apiError.FeedbackPhaseNotSupported, "%s: %v", name, ids)
					require.Empty(t, store.feedbacks)
				}
			}
		}
	}

	var made bytes.Buffer
	encoder := json.NewEncoder(&made)
	encoder.SetIndent("", " ")
	require.NoError(t, encoder.Encode(map[string]any{"study_instance_uid": said.StudyInstanceUID, "cases": answers}))
	if out := os.Getenv("RUN_CHOICE_ANSWERS_OUT"); out != "" {
		require.NoError(t, os.WriteFile(out, made.Bytes(), 0o644))
		return
	}
	kept, err := os.ReadFile("testdata/run_choice/api_pacs.json")
	require.NoError(t, err)
	require.JSONEq(t, string(kept), made.String())
}

// The vote on a run dispatched for another phase is refused when study-service
// cannot say that a person labelled it diagnostic, and when only its own
// record, not a label, says so.
func TestOnlyAPersonsLabelOpensTheVoteOnARunOfAnotherPhase(t *testing.T) {
	job := "job-1"
	command, _ := feedbackStoreServices(newFeedbackStore())
	command.ResultVisibility = privateUploadOf("7.1")
	command.InferenceProcessingRunRepositoryInterface = &declaredPhaseRunRepository{executions: []entity.InferenceIngestionProcessingJob{
		{ID: "execution-1", ProcedurePhase: "post_pci", StudyServiceJobID: &job},
	}}
	jobs := &reclassifiedJobs{phase: "diagnostic"}
	command.ProcessingDispatcherInterface = jobs
	vote := func() error {
		data := reportVote("execution-1", entity.ApproveFeedbackType)
		data.RunID = "run-1"
		return command.UpdateModelFeedback(signedInAs("user-a"), data)
	}
	require.EqualError(t, vote(), apiError.FeedbackPhaseNotSupported)
	jobs.err = context.DeadlineExceeded
	require.EqualError(t, vote(), apiError.FeedbackPhaseNotSupported)
	require.Equal(t, 2, jobs.calls)
}

// The result of an execution counts as the phase a person's label says, so its
// report and its write to the study follow the label too.
func TestExecutionResultFollowsAPersonsLabel(t *testing.T) {
	for _, tc := range []struct{ stored, labelled, want string }{
		{"post_pci", "diagnostic", ""}, {"diagnostic", "post_pci", "post_pci"},
	} {
		repository, dispatcher, input := validExecutionResultFixture()
		repository.execution.ProcedurePhase, dispatcher.job.RunPhase = tc.stored, tc.stored
		dispatcher.job.EffectiveRunPhase, dispatcher.job.PhaseSource = tc.labelled, types.PhaseSourceLabel
		service := &InferenceQueryService{InferenceProcessingRunRepositoryInterface: repository, ProcessingResultProviderInterface: dispatcher}
		result, err := service.GetProcessingRunExecutionResult(context.Background(), input)
		require.NoError(t, err)
		require.Equal(t, tc.want, result.RunPhase)
	}
}

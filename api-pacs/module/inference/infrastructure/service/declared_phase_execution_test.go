package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// The execution of a viewer run records the phase the user declared, from its
// creation: study-service's callbacks name it only as a cross-check.
func TestCreateViewerModelRunStoresTheDeclaredPhaseOnItsExecution(t *testing.T) {
	fixture := newViewerRunFixture(t)
	input := viewerRunInput()
	input.SeriesInstanceUIDs = []string{"1.2.3.20"}
	input.RunPhase = "post_pci"

	_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

	require.NoError(t, err)
	require.Len(t, fixture.plans, 1)
	require.Equal(t, "post_pci", fixture.plans[0].Executions[0].ProcedurePhase)

	// Without a declaration the execution is a diagnostic one, as before.
	plain := newViewerRunFixture(t)
	input = viewerRunInput()
	input.SeriesInstanceUIDs = []string{"1.2.3.20"}
	_, err = plain.service.CreateViewerModelRun(context.Background(), input)
	require.NoError(t, err)
	require.Empty(t, plain.plans[0].Executions[0].ProcedurePhase)
}

func TestCreateViewerModelRunRefusesAPhaseThatIsNotOne(t *testing.T) {
	for name, phase := range map[string]string{"every phase": "all", "blank": "   "} {
		t.Run(name, func(t *testing.T) {
			fixture := newViewerRunFixture(t)
			input := viewerRunInput()
			input.SeriesInstanceUIDs = []string{"1.2.3.20"}
			input.RunPhase = phase

			_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

			require.EqualError(t, err, apiError.InvalidPayload)
			require.Empty(t, fixture.plans)
		})
	}
	require.False(t, serviceTypes.ValidRunPhaseToken("all"))
}

type declaredPhaseRunRepository struct {
	domainRepository.InferenceProcessingRunRepositoryInterface
	executions []entity.InferenceIngestionProcessingJob
}

func (repository *declaredPhaseRunRepository) SelectReportStudy(context.Context, string, string, string, string) (string, error) {
	return "7.2", nil
}

func (repository *declaredPhaseRunRepository) ListProcessingRunExecutions(context.Context, string, string) ([]entity.InferenceIngestionProcessingJob, error) {
	return repository.executions, nil
}

func (repository *declaredPhaseRunRepository) SelectExecutionProcedurePhase(_ context.Context, _, executionID string) (string, string, error) {
	for _, execution := range repository.executions {
		if execution.ID == executionID {
			return execution.ProcedurePhase, trimmedPointerValue(execution.StudyServiceJobID), nil
		}
	}
	return "", "", errors.New(apiError.MissingRecord)
}

// A declared post-PCI run has a run and an execution here: a vote that names
// them is refused like a vote on any other post-PCI job, and stores nothing.
func TestFeedbackOnADeclaredPostPciExecutionIsRefused(t *testing.T) {
	job := "job-post"
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)
	command.ResultVisibility = privateUploadOf("7.1")
	command.InferenceProcessingRunRepositoryInterface = &declaredPhaseRunRepository{executions: []entity.InferenceIngestionProcessingJob{
		{ID: "execution-post", ProcedurePhase: "post_pci", StudyServiceJobID: &job},
		{ID: "execution-diagnostic", ProcedurePhase: "diagnostic"},
	}}
	vote := func(runID, executionID, jobID string) error {
		data := reportVote(executionID, entity.ApproveFeedbackType)
		data.RunID, data.ExecutionID, data.StudyServiceJobID = runID, executionID, jobID
		return command.UpdateModelFeedback(signedInAs("user-a"), data)
	}

	require.EqualError(t, vote("run-1", "execution-post", ""), apiError.FeedbackPhaseNotSupported)
	require.EqualError(t, vote("", "execution-post", ""), apiError.FeedbackPhaseNotSupported)
	require.EqualError(t, vote("run-1", "", "job-post"), apiError.FeedbackPhaseNotSupported)
	require.Empty(t, store.feedbacks)

	require.NoError(t, vote("run-1", "execution-diagnostic", ""))
	require.Len(t, store.feedbacks, 1)
}

func TestTheExportLeavesOutARunOfAnotherPhase(t *testing.T) {
	tenant := "tenant-a"
	row := &repositoryTypes.PredictionExecutionRow{StudyInstanceUID: "1.2.3", ModelName: "DeepCORO-JEPA"}
	job := serviceTypes.StudyServiceJob{JobID: "job-1", TenantID: &tenant, StudyInstanceUID: "1.2.3", ModelName: "DeepCORO-JEPA", Status: "completed"}
	require.True(t, exportJobMatches(job, tenant, "job-1", row))

	job.RunPhase = "post_pci"
	require.False(t, exportJobMatches(job, tenant, "job-1", row), "post-PCI predictions are not exported as the model's")
	job.RunPhase, job.PhasePlan = "", json.RawMessage(`{"phase":"post_pci"}`)
	require.False(t, exportJobMatches(job, tenant, "job-1", row))
}

func TestOtherProcedurePhaseNamesOnlyAnotherPhase(t *testing.T) {
	require.Empty(t, otherProcedurePhase(nil))
	require.Empty(t, otherProcedurePhase(&entity.InferenceIngestionProcessingJob{}))
	require.Empty(t, otherProcedurePhase(&entity.InferenceIngestionProcessingJob{ProcedurePhase: "diagnostic"}))
	require.Equal(t, "post_pci", otherProcedurePhase(&entity.InferenceIngestionProcessingJob{ProcedurePhase: " post_pci "}))
	body, err := json.Marshal(serviceTypes.ProcessingRunExecutionSummary{ExecutionID: "e"})
	require.NoError(t, err)
	require.NotContains(t, string(body), "runPhase")
}

// The phase advice never answers "no phases" for phases it could not confirm.
func TestSuggestViewerRunPhaseFailsClosedAndChecksWhatTheRunChecks(t *testing.T) {
	ctx := context.Background()
	input := serviceTypes.SuggestViewerRunPhase{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1", SeriesInstanceUIDs: []string{"1.2.3.10"},
	}
	warning := "model_not_validated_after_stenting"
	listed := serviceTypes.StudyServicePhaseSuggestion{Phases: []serviceTypes.StudyServicePhaseOption{
		{Phase: "diagnostic"}, {Phase: "post_pci", Warning: &warning},
	}, Reason: "untreated_side_only"}

	t.Run("a study study-service has not seen, nothing known: unavailable, never an empty list", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: false}
		_, err := service.SuggestViewerRunPhase(ctx, input)
		require.EqualError(t, err, apiError.InferenceModelUnavailable)
	})
	t.Run("the warning of a phase and a long reason code reach the viewer, and stay in memory", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: true, answer: listed}
		got, err := service.SuggestViewerRunPhase(ctx, input)
		require.NoError(t, err)
		require.Equal(t, warning, got.Phases[1].Warning)
		require.Empty(t, got.Phases[0].Warning)
		require.Equal(t, "untreated_side_only", got.Reason)
		body, err := json.Marshal(got)
		require.NoError(t, err)
		require.Contains(t, string(body), `"warning":"model_not_validated_after_stenting"`)

		service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: false}
		got, err = service.SuggestViewerRunPhase(ctx, input)
		require.NoError(t, err)
		require.Equal(t, warning, got.Phases[1].Warning)

		// Another workspace learns nothing from it.
		other := input
		other.TenantID = "tenant-b"
		_, err = service.SuggestViewerRunPhase(ctx, other)
		require.Error(t, err)
	})
	t.Run("a stopped container", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		service.RunPhaseSuggestions = suggestions
		// Its model info is known from when it ran: only "not running" refuses.
		service.rememberModelInfo(ctx, serviceTypes.GetInferenceAvailableModelResult{
			ContainerID: "container-1", ModelID: "deepcoro-jepa", ModelName: "DeepCORO-JEPA", Version: "2.2.6",
			SupportedDicomModalities: []string{"XA"},
		})
		service.DockerSDKInterface = &viewerResultsDocker{lifecycle: dockerTypes.LifecycleStopped}
		_, err := service.SuggestViewerRunPhase(ctx, input)
		require.EqualError(t, err, apiError.InferenceModelUnavailable)
		require.Zero(t, suggestions.calls)
	})
	t.Run("a study of another workspace", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		service.TenantStudies = retrievedTenantStudies{"tenant-b": {"1.2.3"}}
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		service.RunPhaseSuggestions = suggestions
		_, err := service.SuggestViewerRunPhase(ctx, input)
		require.EqualError(t, err, apiError.MissingRecord)
		require.Zero(t, suggestions.calls)

		service.TenantStudies = retrievedTenantStudies{"tenant-a": {"1.2.3"}}
		_, err = service.SuggestViewerRunPhase(ctx, input)
		require.NoError(t, err)
	})
	t.Run("a reference that names two registrations", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		service.InferenceQueryRepositoryInterface = &viewerRunQueryRepository{models: []entity.InferenceModel{
			{ID: "registration-1", TenantID: "tenant-a", ContainerID: "container-1", Name: "JEPA"},
			{ID: "registration-2", TenantID: "tenant-a", ContainerID: "container-1", Name: "JEPA"},
		}}
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		service.RunPhaseSuggestions = suggestions
		byContainer := input
		byContainer.ModelRef = "container-1"
		_, err := service.SuggestViewerRunPhase(ctx, byContainer)
		require.EqualError(t, err, apiError.InvalidPayload)
		require.Zero(t, suggestions.calls)

		// Its own registration ID names one of them.
		_, err = service.SuggestViewerRunPhase(ctx, input)
		require.NoError(t, err)
	})
	t.Run("another user's private upload: the refusal of the results route, and study-service is not asked", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		service.ResultVisibility = privateUploadOf("1.2.3")
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		service.RunPhaseSuggestions = suggestions

		_, err := service.SuggestViewerRunPhase(signedInAs("user-b"), input)
		// What the results and report routes of the study answer this user.
		sibling := service.requireStudyVisible(signedInAs("user-b"), "tenant-a", "1.2.3")
		require.Error(t, err)
		require.Error(t, sibling)
		require.Equal(t, sibling.Error(), err.Error())
		require.EqualError(t, err, apiError.MissingRecord)
		require.Zero(t, suggestions.calls)

		// Nothing was learnt for anyone: its owner is answered by study-service.
		got, err := service.SuggestViewerRunPhase(signedInAs("user-a"), input)
		require.NoError(t, err)
		require.Len(t, got.Phases, 2)
		require.Equal(t, 1, suggestions.calls)
	})
	t.Run("a modality the model does not read", func(t *testing.T) {
		service, _, _ := phaseAdviceService()
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		service.RunPhaseSuggestions = suggestions
		wrong := input
		wrong.Modality = "CT"
		_, err := service.SuggestViewerRunPhase(ctx, wrong)
		require.EqualError(t, err, apiError.InvalidPayload)
		require.Zero(t, suggestions.calls)
	})
}

// phaseAdviceService is viewerResultsService with a model that says which
// modality it reads, as every running model does.
// forgetRunPhases empties the process-wide memory of the phases read.
func forgetRunPhases() {
	runPhaseMemory.Range(func(key, _ interface{}) bool {
		runPhaseMemory.Delete(key)
		return true
	})
}

func phaseAdviceService() (*InferenceQueryService, *viewerStudyResultsProvider, *viewerResultsRunRepository) {
	forgetRunPhases()
	service, provider, runs := viewerResultsService()
	info := renderingModelInfo(true)
	info.SupportedDicomModalities = []string{"XA"}
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	return service, provider, runs
}

// A 200 that does not list phases says nothing of the model: it is neither
// answered as "no phases" nor remembered.
func TestSuggestViewerRunPhaseRefusesAnAnswerThatIsNotOne(t *testing.T) {
	ctx := context.Background()
	input := serviceTypes.SuggestViewerRunPhase{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1", SeriesInstanceUIDs: []string{"1.2.3.10"},
	}
	for name, body := range map[string]string{
		"empty object":         `{}`,
		"no list":              `{"phases":null}`,
		"phases without names": `{"phases":[{"name":"diagnostic"},{"name":"post_pci"}]}`,
		"one invalid name":     `{"phases":[{"id":"diagnostic"},{"id":"Post PCI"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			var answer serviceTypes.StudyServicePhaseSuggestion
			require.NoError(t, json.Unmarshal([]byte(body), &answer))
			service, _, _ := phaseAdviceService()
			service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: true, answer: answer}

			_, err := service.SuggestViewerRunPhase(ctx, input)
			require.EqualError(t, err, apiError.InferenceModelUnavailable)

			// Not remembered: a failure that follows is still a failure.
			service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{err: errors.New("timeout")}
			_, err = service.SuggestViewerRunPhase(ctx, input)
			require.EqualError(t, err, apiError.InferenceModelUnavailable)
		})
	}

	t.Run("video selection off is answered, not remembered", func(t *testing.T) {
		var off serviceTypes.StudyServicePhaseSuggestion
		require.NoError(t, json.Unmarshal([]byte(`{"phases":[],"reason":"video_selection_off"}`), &off))
		service, _, _ := phaseAdviceService()
		service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: true, answer: off}
		got, err := service.SuggestViewerRunPhase(ctx, input)
		require.NoError(t, err)
		require.Empty(t, got.Phases)

		service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{err: errors.New("timeout")}
		_, err = service.SuggestViewerRunPhase(ctx, input)
		require.EqualError(t, err, apiError.InferenceModelUnavailable)
	})
}

// The result of an execution names its phase when it is not the diagnostic
// one, from the phase stored at dispatch or from a job reclassified later.
// Such a report is never stored back to the PACS.
func TestExecutionResultNamesAnotherPhaseAndIsNotStoredBack(t *testing.T) {
	for name, test := range map[string]struct {
		stored, job string
		want        string
	}{
		"diagnostic":         {"diagnostic", "", ""},
		"declared post-PCI":  {"post_pci", "post_pci", "post_pci"},
		"stored only":        {"post_pci", "", "post_pci"},
		"reclassified later": {"diagnostic", "post_pci", "post_pci"},
	} {
		t.Run(name, func(t *testing.T) {
			repository, dispatcher, input := validExecutionResultFixture()
			repository.execution.ProcedurePhase = test.stored
			dispatcher.job.RunPhase = test.job
			service := &InferenceQueryService{
				InferenceProcessingRunRepositoryInterface: repository,
				ProcessingResultProviderInterface:         dispatcher,
			}

			result, err := service.GetProcessingRunExecutionResult(context.Background(), input)
			require.NoError(t, err)
			require.Equal(t, test.want, result.RunPhase)
			body, err := json.Marshal(result)
			require.NoError(t, err)
			require.Equal(t, test.want != "", strings.Contains(string(body), `"runPhase"`))

			if test.want != "" {
				reports := &StoreBackReports{Results: service, Studies: storeBackStudiesFake{}}
				_, _, _, _, _, pdf, _, err := reports.RegisteredStoreBackReport(context.Background(), input.TenantID, input.RunID+":"+input.ExecutionID)
				require.EqualError(t, err, apiError.ReportNotAvailable)
				require.Nil(t, pdf)
			}
		})
	}
}

type reclassifiedJobs struct {
	application.ProcessingDispatcherInterface
	phase string
	err   error
	calls int
}

func (jobs *reclassifiedJobs) GetJobByID(_ context.Context, tenantID, jobID string) (serviceTypes.StudyServiceJob, bool, error) {
	jobs.calls++
	return serviceTypes.StudyServiceJob{JobID: jobID, TenantID: &tenantID, StudyInstanceUID: "7.2", RunPhase: jobs.phase, Status: "completed"}, true, jobs.err
}

// An execution stored as diagnostic whose job was reclassified post-PCI in
// study-service: a vote that names the job is refused as for any post-PCI job.
func TestFeedbackOnAReclassifiedJobIsRefused(t *testing.T) {
	job := "job-1"
	store := newFeedbackStore()
	command, _ := feedbackStoreServices(store)
	command.ResultVisibility = privateUploadOf("7.1")
	command.InferenceProcessingRunRepositoryInterface = &declaredPhaseRunRepository{executions: []entity.InferenceIngestionProcessingJob{
		{ID: "execution-1", ProcedurePhase: "diagnostic", StudyServiceJobID: &job},
	}}
	jobs := &reclassifiedJobs{phase: "post_pci"}
	command.ProcessingDispatcherInterface = jobs
	vote := func() error {
		data := reportVote("execution-1", entity.ApproveFeedbackType)
		data.RunID, data.StudyServiceJobID = "run-1", job
		return command.UpdateModelFeedback(signedInAs("user-a"), data)
	}

	require.EqualError(t, vote(), apiError.FeedbackPhaseNotSupported)
	// The vote does not have to name the job: the one recorded on the
	// execution is asked, whatever the vote names.
	for _, ids := range [][2]string{{"run-1", "execution-1"}, {"", "execution-1"}, {"run-1", ""}} {
		data := reportVote(ids[1], entity.ApproveFeedbackType)
		data.RunID = ids[0]
		require.EqualError(t, command.UpdateModelFeedback(signedInAs("user-a"), data), apiError.FeedbackPhaseNotSupported, ids)
	}
	jobs.err = errors.New("timeout")
	require.EqualError(t, vote(), apiError.InferenceResultServiceUnavailable)
	require.Empty(t, store.feedbacks)

	// A user who cannot read the study learns nothing: study-service is not
	// asked, and its being down is not said.
	jobs.calls = 0
	command.ResultVisibility = privateUploadOf("7.2")
	stranger := reportVote("execution-1", entity.ApproveFeedbackType)
	stranger.RunID = "run-1"
	require.EqualError(t, command.UpdateModelFeedback(signedInAs("user-b"), stranger), apiError.MissingRecord)
	require.Zero(t, jobs.calls)
	require.EqualError(t, vote(), apiError.InferenceResultServiceUnavailable, "its owner is still told")

	jobs.phase, jobs.err = "diagnostic", nil
	require.NoError(t, vote())
	require.Len(t, store.feedbacks, 1)
}

// The report route of an execution is the diagnostic report's and names no
// phase: the report of another phase is not rendered there.
func TestExecutionReportOfAnotherPhaseIsRefused(t *testing.T) {
	for name, test := range map[string]struct{ stored, job string }{
		"declared post-PCI":  {"post_pci", "post_pci"},
		"reclassified later": {"diagnostic", "post_pci"},
	} {
		t.Run(name, func(t *testing.T) {
			repository, dispatcher, input := validExecutionResultFixture()
			repository.execution.ProcedurePhase = test.stored
			dispatcher.job.RunPhase = test.job
			renderer := &viewerReportRenderer{}
			service := &InferenceQueryService{
				InferenceProcessingRunRepositoryInterface: repository,
				ProcessingResultProviderInterface:         dispatcher,
				ModelReportRenderer:                       renderer,
			}

			_, err := service.GetProcessingRunExecutionReport(context.Background(), serviceTypes.GetProcessingRunExecutionReport{
				TenantID: input.TenantID, RunID: input.RunID, ExecutionID: input.ExecutionID,
			})

			require.EqualError(t, err, apiError.ReportNotAvailable)
			require.Zero(t, renderer.calls)
		})
	}
}

// A run on hand-picked series of a model with procedure phases must say its
// phase: api-pacs refuses it otherwise, whatever the client.
func TestARunOnPickedSeriesOfAModelWithPhasesMustDeclareOne(t *testing.T) {
	var listed, none serviceTypes.StudyServicePhaseSuggestion
	require.NoError(t, json.Unmarshal([]byte(`{"phases":[{"id":"diagnostic"},{"id":"post_pci","warning":"model_not_validated_after_stenting"}]}`), &listed))
	require.NoError(t, json.Unmarshal([]byte(`{"phases":[],"reason":"no_phase_registry"}`), &none))
	// Opt-in per deployment: the tests below are of the rule switched on.
	t.Setenv(RunPhaseRequiredEnv, "true")
	run := func(t *testing.T, suggestions *fakeRunPhaseSuggestions, mutate func(*serviceTypes.CreateViewerModelRun)) (*viewerRunFixture, error) {
		fixture := newViewerRunFixture(t)
		fixture.service.RunPhaseRule = &InferenceQueryService{RunPhaseSuggestions: suggestions}
		input := viewerRunInput()
		input.SeriesInstanceUIDs = []string{"1.2.3.20"}
		if mutate != nil {
			mutate(&input)
		}
		_, err := fixture.service.CreateViewerModelRun(context.Background(), input)
		return fixture, err
	}
	required := func(t *testing.T, err error) *serviceTypes.RunPhaseRequiredError {
		var refusal *serviceTypes.RunPhaseRequiredError
		require.ErrorAs(t, err, &refusal)
		require.EqualError(t, err, apiError.PhaseRequired)
		return refusal
	}

	t.Run("study-service lists phases: refused with the list, nothing stored", func(t *testing.T) {
		forgetRunPhases()
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		fixture, err := run(t, suggestions, nil)
		refusal := required(t, err)
		require.Len(t, refusal.Phases, 2)
		require.Equal(t, "model_not_validated_after_stenting", refusal.Phases[1].Warning)
		require.Empty(t, fixture.plans)
		require.Equal(t, "tenant-a", suggestions.tenant)
		require.Equal(t, []string{"1.2.3.20"}, suggestions.request.SeriesInstanceUIDs)
		require.NotEmpty(t, suggestions.request.ModelName)

		// The list last read is the one given when study-service then fails.
		outage := &fakeRunPhaseSuggestions{err: errors.New("timeout")}
		_, err = run(t, outage, nil)
		require.Len(t, required(t, err).Phases, 2)
	})
	t.Run("a declared phase, the whole exam: study-service is not asked", func(t *testing.T) {
		forgetRunPhases()
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		fixture, err := run(t, suggestions, func(input *serviceTypes.CreateViewerModelRun) { input.RunPhase = "post_pci" })
		require.NoError(t, err)
		require.Len(t, fixture.plans, 1)
		fixture, err = run(t, suggestions, func(input *serviceTypes.CreateViewerModelRun) { input.SeriesInstanceUIDs = nil })
		require.NoError(t, err)
		require.Len(t, fixture.plans, 1)
		require.Zero(t, suggestions.calls)
	})
	t.Run("a model study-service says has no phases runs, and is not remembered as such", func(t *testing.T) {
		forgetRunPhases()
		fixture, err := run(t, &fakeRunPhaseSuggestions{found: true, answer: none}, nil)
		require.NoError(t, err)
		require.Len(t, fixture.plans, 1)
		require.Equal(t, "diagnostic", repositoryTypes.ExecutionProcedurePhase(fixture.plans[0].Executions[0].ProcedurePhase))
	})
	t.Run("a single phase is nothing to declare", func(t *testing.T) {
		forgetRunPhases()
		var single serviceTypes.StudyServicePhaseSuggestion
		require.NoError(t, json.Unmarshal([]byte(`{"phases":[{"id":"diagnostic"}]}`), &single))
		fixture, err := run(t, &fakeRunPhaseSuggestions{found: true, answer: single}, nil)
		require.NoError(t, err)
		require.Len(t, fixture.plans, 1)
	})
	t.Run("study-service cannot say: the configured list decides", func(t *testing.T) {
		forgetRunPhases()
		t.Setenv(RunPhaseModelsEnv, "Another")
		probe := &fakeRunPhaseSuggestions{err: errors.New("timeout")}
		fixture, err := run(t, probe, nil)
		require.NoError(t, err, "a model that is not listed still runs")
		require.Len(t, fixture.plans, 1)

		t.Setenv(RunPhaseModelsEnv, "Another, "+strings.ToUpper(probe.request.ModelName))
		for name, suggestions := range map[string]*fakeRunPhaseSuggestions{
			"failure":         {err: errors.New("timeout")},
			"no route":        {found: false},
			"not an answer":   {found: true},
			"nameless phases": {found: true, answer: serviceTypes.StudyServicePhaseSuggestion{Phases: []serviceTypes.StudyServicePhaseOption{{}}}},
		} {
			// Nothing to choose from: never PHASE_REQUIRED with an empty list.
			fixture, err := run(t, suggestions, nil)
			require.EqualError(t, err, apiError.PhasesUnavailable, name)
			var refusal *serviceTypes.RunPhaseRequiredError
			require.False(t, errors.As(err, &refusal), name)
			require.Empty(t, fixture.plans, name)
		}
	})
	t.Run("the switch is off unless set on: the run is accepted as before the rule", func(t *testing.T) {
		for _, value := range []string{"", "false", "0", "off", "anything"} {
			forgetRunPhases()
			t.Setenv(RunPhaseRequiredEnv, value)
			suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
			fixture, err := run(t, suggestions, nil)
			require.NoError(t, err, value)
			require.Len(t, fixture.plans, 1)
			require.Zero(t, suggestions.calls, "study-service is not asked")
		}
		for _, value := range []string{"true", " ON ", "1", "yes"} {
			t.Setenv(RunPhaseRequiredEnv, value)
			require.True(t, RunPhaseRequired(), value)
		}
	})
	t.Run("only for a study the caller may run on, and a modality of the model", func(t *testing.T) {
		forgetRunPhases()
		for name, mutate := range map[string]func(*viewerRunFixture, *serviceTypes.CreateViewerModelRun) string{
			"a study that is not stored locally": func(fixture *viewerRunFixture, _ *serviceTypes.CreateViewerModelRun) string {
				fixture.service.OrthancAPIInterface = &manualReprocessOrthancAPI{local: false}
				fixture.service.OrthancCommandServiceInterface = storedExamGate(fixture.service.OrthancAPIInterface)
				return apiError.StudyNotAvailableLocally
			},
			"a study the caller cannot run on": func(fixture *viewerRunFixture, _ *serviceTypes.CreateViewerModelRun) string {
				fixture.service.TenantStudies = retrievedTenantStudies{"tenant-b": {"1.2.3"}}
				return apiError.StudyNotAvailableLocally
			},
			"a modality that is not the model's": func(_ *viewerRunFixture, input *serviceTypes.CreateViewerModelRun) string {
				input.Modality = "CT"
				return apiError.InvalidPayload
			},
		} {
			suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
			fixture := newViewerRunFixture(t)
			fixture.service.RunPhaseRule = &InferenceQueryService{RunPhaseSuggestions: suggestions}
			input := viewerRunInput()
			input.SeriesInstanceUIDs = []string{"1.2.3.20"}
			want := mutate(fixture, &input)

			_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

			require.EqualError(t, err, want, name)
			require.Zero(t, suggestions.calls, name)
			require.Empty(t, fixture.plans, name)
		}
	})
	t.Run("defaults", func(t *testing.T) {
		require.True(t, hasRunPhasesByConfig(" deepcoro-jepa "))
		require.False(t, hasRunPhasesByConfig("CathEF"))
		t.Setenv(RunPhaseModelsEnv, "")
		require.False(t, hasRunPhasesByConfig("DeepCORO-JEPA"), "an empty list is a list")
	})
}

// The phase stored on the execution at dispatch is the one a result is shown
// with, whatever study-service says of the job (one that does not know
// phases, or a later reclassification): a declared post-PCI run is never the
// diagnostic result, alone or in the runs of one.
func TestLatestResultsKeepThePhaseStoredAtDispatch(t *testing.T) {
	for name, said := range map[string]string{
		"study-service names no phase":  ``,
		"study-service says diagnostic": `,"runPhase":"diagnostic","phasePlan":{"phase":"diagnostic"}`,
	} {
		t.Run(name, func(t *testing.T) {
			payload := `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-1","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","processingRunId":"run-1"` + said + `,
  "runs":[{"jobId":"job-1","processingRunId":"run-1"` + said + `},{"jobId":"job-0"}]}]}`
			latest := func(phases, stored string) serviceTypes.StudyLatestModelResults {
				service, provider, runs := viewerResultsService()
				runs.executions["run-1"][0].ProcedurePhase = stored
				require.NoError(t, json.Unmarshal([]byte(payload), &provider.results))
				response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
					TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Modality: "angiogram", Phases: phases,
				})
				require.NoError(t, err)
				return response
			}

			require.Empty(t, latest("", "post_pci").Results, "never the diagnostic result")

			all := latest("all", "post_pci").Results
			require.Len(t, all, 1)
			require.Equal(t, "post_pci", all[0].RunPhase)
			require.Nil(t, all[0].PhasePlan, "no plan that says another phase")
			// Read through its job: the execution report is refused for it.
			require.Nil(t, all[0].ExecutionID)
			require.Equal(t, "run-1", *all[0].RunID)
			require.Equal(t, "job-1", all[0].StudyServiceJobID)
			require.Nil(t, all[0].Runs[0].ExecutionID)
			// Its runs are those of its phase: the diagnostic job-0 is not one.
			require.Len(t, all[0].Runs, 1)
			require.Equal(t, "job-1", all[0].Runs[0].StudyServiceJobID)
			require.Equal(t, "post_pci", all[0].Runs[0].RunPhase)
			require.Nil(t, all[0].Runs[0].PhasePlan)

			// A diagnostic execution is shown as before, and the declared run
			// is not among its runs.
			require.Len(t, latest("", "diagnostic").Results, 1)
		})
	}

	// The declared run listed among the runs of a diagnostic result.
	payload := `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-0","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed",
  "runs":[{"jobId":"job-0"},{"jobId":"job-1","processingRunId":"run-1","runPhase":"diagnostic"}]}]}`
	for _, phases := range []string{"", "all"} {
		service, provider, runs := viewerResultsService()
		runs.executions["run-1"][0].ProcedurePhase = "post_pci"
		require.NoError(t, json.Unmarshal([]byte(payload), &provider.results))
		response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
			TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Modality: "angiogram", Phases: phases,
		})
		require.NoError(t, err)
		require.Len(t, response.Results, 1)
		require.Len(t, response.Results[0].Runs, 1, phases)
		require.Equal(t, "job-0", response.Results[0].Runs[0].StudyServiceJobID)
	}
}

// A job read from study-service during reconciliation carries its phase like
// a callback does.
func TestReconciledCallbackCarriesTheRunPhase(t *testing.T) {
	callback := reconciledStudyServiceCallback("candidate-1", serviceTypes.StudyServiceJob{JobID: "job-1", RunPhase: " post_pci "})
	require.Equal(t, "post_pci", callback.RunPhase)
}

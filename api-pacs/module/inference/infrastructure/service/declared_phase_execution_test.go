package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	domainRepository "api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// The execution of a viewer run records the phase the user declared, from its
// creation: study-service's callbacks do not name it.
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

func (repository *declaredPhaseRunRepository) SelectExecutionProcedurePhase(_ context.Context, _, executionID string) (string, error) {
	for _, execution := range repository.executions {
		if execution.ID == executionID {
			return execution.ProcedurePhase, nil
		}
	}
	return "", errors.New(apiError.MissingRecord)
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
		service.DockerSDKInterface = &viewerResultsDocker{lifecycle: dockerTypes.LifecycleStopped}
		suggestions := &fakeRunPhaseSuggestions{found: true, answer: listed}
		service.RunPhaseSuggestions = suggestions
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
func phaseAdviceService() (*InferenceQueryService, *viewerStudyResultsProvider, *viewerResultsRunRepository) {
	service, provider, runs := viewerResultsService()
	info := renderingModelInfo(true)
	info.SupportedDicomModalities = []string{"XA"}
	service.DockerInferenceAPIInterface = &viewerModelInfoAPI{info: info}
	return service, provider, runs
}

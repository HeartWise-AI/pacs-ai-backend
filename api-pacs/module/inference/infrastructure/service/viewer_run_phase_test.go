package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func dispatchedViewerRun(t *testing.T, fixture *viewerRunFixture) serviceTypes.DispatchStudyRequest {
	t.Helper()
	select {
	case dispatched := <-fixture.dispatchCalls:
		return dispatched
	case <-time.After(5 * time.Second):
		t.Fatal("viewer run was not dispatched")
		return serviceTypes.DispatchStudyRequest{}
	}
}

func TestCreateViewerModelRunSendsTheDeclaredPhaseWithThePickedSeries(t *testing.T) {
	fixture := newViewerRunFixture(t)
	input := viewerRunInput()
	input.SeriesInstanceUIDs = []string{"1.2.3.20", "1.2.3.10"}
	input.RunPhase = " post_pci "

	_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

	require.NoError(t, err)
	dispatched := dispatchedViewerRun(t, fixture)
	require.Equal(t, "post_pci", dispatched.RunPhase)
	require.Equal(t, []string{"1.2.3.20", "1.2.3.10"}, dispatched.SeriesInstanceUIDs)
	body, err := json.Marshal(dispatched)
	require.NoError(t, err)
	var sent map[string]interface{}
	require.NoError(t, json.Unmarshal(body, &sent))
	require.Equal(t, "post_pci", sent["run_phase"], "the field study-service reads")
}

func TestCreateViewerModelRunWithoutADeclaredPhaseSendsWhatItSentBefore(t *testing.T) {
	fixture := newViewerRunFixture(t)
	input := viewerRunInput()
	input.SeriesInstanceUIDs = []string{"1.2.3.20"}

	_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

	require.NoError(t, err)
	body, err := json.Marshal(dispatchedViewerRun(t, fixture))
	require.NoError(t, err)
	require.NotContains(t, string(body), "run_phase")
	require.NotContains(t, string(body), "RunPhase")
}

func TestCreateViewerModelRunRefusesABadPhaseOrOneWithoutSeriesBeforeCreatingTheRun(t *testing.T) {
	for name, mutate := range map[string]func(*serviceTypes.CreateViewerModelRun){
		"not a token": func(input *serviceTypes.CreateViewerModelRun) {
			input.SeriesInstanceUIDs, input.RunPhase = []string{"1.2.3.20"}, "Post PCI"
		},
		"too long": func(input *serviceTypes.CreateViewerModelRun) {
			input.SeriesInstanceUIDs, input.RunPhase = []string{"1.2.3.20"}, "p12345678901234567890123456789012"
		},
		"automatic selection": func(input *serviceTypes.CreateViewerModelRun) { input.RunPhase = "post_pci" },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newViewerRunFixture(t)
			input := viewerRunInput()
			mutate(&input)

			_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

			require.EqualError(t, err, apiError.InvalidPayload)
			require.Empty(t, fixture.plans)
			require.Empty(t, fixture.quota.reserved)
		})
	}
}

func TestBuildDispatchStudyRequestCarriesTheDeclaredPhase(t *testing.T) {
	orthancID := "orthanc-1"
	dispatcher := &StudyServiceDispatcher{}
	input := serviceTypes.BuildStudyServiceDispatchRequestInput{OrthancStudyID: &orthancID, RunPhase: " post_pci "}
	input.IngestionJob.DICOMModality = "XA"
	input.IngestionJob.Modalities = []string{"XA"}
	input.Candidate.StudyInstanceUID = "1.2.3"

	request, err := dispatcher.BuildDispatchStudyRequest(context.Background(), input)
	require.NoError(t, err)
	require.Equal(t, "post_pci", request.RunPhase)
	body, err := json.Marshal(request)
	require.NoError(t, err)
	require.Contains(t, string(body), `"run_phase":"post_pci"`)
}

func TestSuggestRunPhaseAsksStudyServiceWithTheTenantAndTheOperatorToken(t *testing.T) {
	var path, tenant, authorization string
	var body map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, tenant, authorization = r.Method+" "+r.URL.Path, r.Header.Get("X-Tenant-ID"), r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_, _ = w.Write([]byte(`{"phases":[{"id":"diagnostic","label":{"fr":"Diagnostic","en":"Diagnostic"},"warning":null},{"id":"post_pci","label":{"fr":"Post-ICP","en":"Post-PCI"},"warning":"model_not_validated_after_stenting"}],"suggested_phase":"post_pci","reason":"before_and_after_pci"}`))
	}))
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceOperatorToken: "operator", StudyServiceClient: server.Client()}

	answer, found, err := dispatcher.SuggestRunPhase(context.Background(), "tenant-a", "1.2.3", serviceTypes.StudyServicePhaseSuggestionRequest{
		ModelName: "DeepCORO-JEPA", Modality: "angiogram", SeriesInstanceUIDs: []string{"1.2.3.10"},
	})

	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "POST /jobs/by-study/1.2.3/phase-advice", path)
	require.Equal(t, "tenant-a", tenant)
	require.Equal(t, "Bearer operator", authorization)
	require.Equal(t, map[string]interface{}{
		"model_name": "DeepCORO-JEPA", "modality": "angiogram", "series_instance_uids": []interface{}{"1.2.3.10"},
	}, body)
	require.Len(t, answer.Phases, 2)
	require.Equal(t, "post_pci", answer.Phases[1].Phase)
	require.Equal(t, "post_pci", *answer.SuggestedPhase)
	require.Equal(t, "before_and_after_pci", answer.Reason)
}

func TestSuggestRunPhaseOfAStudyServiceWithoutTheRouteFindsNothing(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
		_, found, err := dispatcher.SuggestRunPhase(context.Background(), "tenant-a", "1.2.3", serviceTypes.StudyServicePhaseSuggestionRequest{ModelName: "m"})
		server.Close()
		require.NoError(t, err, status)
		require.False(t, found, status)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceClient: server.Client()}
	_, _, err := dispatcher.SuggestRunPhase(context.Background(), "tenant-a", "1.2.3", serviceTypes.StudyServicePhaseSuggestionRequest{ModelName: "m"})
	require.Error(t, err)
	_, _, err = dispatcher.SuggestRunPhase(context.Background(), " ", "1.2.3", serviceTypes.StudyServicePhaseSuggestionRequest{ModelName: "m"})
	require.Error(t, err, "never without a tenant")
}

func TestViewerRunPhaseSuggestionKeepsValidPhasesAndASuggestionAmongThem(t *testing.T) {
	post, other := "post_pci", "staged"
	answer := serviceTypes.StudyServicePhaseSuggestion{
		Phases: []serviceTypes.StudyServicePhaseOption{
			{Phase: "diagnostic", Label: json.RawMessage(`{"fr":"Diagnostic","en":"Diagnostic"}`)},
			{Phase: "post_pci", Label: json.RawMessage(`{"fr":"Post-ICP","en":"Post-PCI"}`)},
			{Phase: "Not A Token"}, {Phase: "post_pci"},
		},
		SuggestedPhase: &post,
		Reason:         "before_and_after_pci",
	}

	body, err := json.Marshal(serviceTypes.ViewerRunPhaseSuggestionOf(answer))
	require.NoError(t, err)
	require.JSONEq(t, `{"phases":[{"phase":"diagnostic","label":{"fr":"Diagnostic","en":"Diagnostic"}},{"phase":"post_pci","label":{"fr":"Post-ICP","en":"Post-PCI"}}],"suggestedPhase":"post_pci","reason":"before_and_after_pci"}`, string(body))

	answer.SuggestedPhase = &other
	require.Nil(t, serviceTypes.ViewerRunPhaseSuggestionOf(answer).SuggestedPhase, "a phase the model does not have is not suggested")
	body, err = json.Marshal(serviceTypes.ViewerRunPhaseSuggestionOf(serviceTypes.StudyServicePhaseSuggestion{}))
	require.NoError(t, err)
	require.JSONEq(t, `{"phases":[],"suggestedPhase":null}`, string(body))
}

type fakeRunPhaseSuggestions struct {
	tenant, study string
	request       serviceTypes.StudyServicePhaseSuggestionRequest
	calls         int
	answer        serviceTypes.StudyServicePhaseSuggestion
	found         bool
	err           error
}

func (fake *fakeRunPhaseSuggestions) SuggestRunPhase(_ context.Context, tenantID, studyInstanceUID string, request serviceTypes.StudyServicePhaseSuggestionRequest) (serviceTypes.StudyServicePhaseSuggestion, bool, error) {
	fake.calls++
	fake.tenant, fake.study, fake.request = tenantID, studyInstanceUID, request
	return fake.answer, fake.found, fake.err
}

func TestSuggestViewerRunPhaseNamesTheModelItselfAndAnswersItsPhases(t *testing.T) {
	service, _, _ := phaseAdviceService()
	post := "post_pci"
	suggestions := &fakeRunPhaseSuggestions{found: true, answer: serviceTypes.StudyServicePhaseSuggestion{
		Phases:         []serviceTypes.StudyServicePhaseOption{{Phase: "diagnostic"}, {Phase: "post_pci"}},
		SuggestedPhase: &post,
	}}
	service.RunPhaseSuggestions = suggestions
	ctx := context.Background()
	input := serviceTypes.SuggestViewerRunPhase{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1", Modality: "xa",
		SeriesInstanceUIDs: []string{" 1.2.3.10 ", "1.2.3.20"},
	}

	got, err := service.SuggestViewerRunPhase(ctx, input)

	require.NoError(t, err)
	require.Equal(t, "tenant-a", suggestions.tenant)
	require.Equal(t, "1.2.3", suggestions.study)
	require.Equal(t, serviceTypes.StudyServicePhaseSuggestionRequest{
		ModelName: renderingModelInfo(true).ModelName, Modality: "angiogram", SeriesInstanceUIDs: []string{"1.2.3.10", "1.2.3.20"},
	}, suggestions.request)
	require.Len(t, got.Phases, 2)
	require.Equal(t, "post_pci", *got.SuggestedPhase)

	// A study-service that cannot say, asked first: unavailable, never "no phases".
	service, _, _ = phaseAdviceService()
	suggestions.found = false
	service.RunPhaseSuggestions = suggestions
	_, err = service.SuggestViewerRunPhase(ctx, input)
	require.EqualError(t, err, apiError.InferenceModelUnavailable)

	suggestions.err = errors.New("study-service down")
	_, err = service.SuggestViewerRunPhase(ctx, input)
	require.EqualError(t, err, apiError.InferenceModelUnavailable)
}

func TestSuggestViewerRunPhaseRefusesBeforeAskingStudyService(t *testing.T) {
	ctx := context.Background()
	base := serviceTypes.SuggestViewerRunPhase{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1", SeriesInstanceUIDs: []string{"1.2.3.10"},
	}
	for name, test := range map[string]struct {
		mutate func(*InferenceQueryService, *serviceTypes.SuggestViewerRunPhase)
		code   string
	}{
		"no series": {func(_ *InferenceQueryService, input *serviceTypes.SuggestViewerRunPhase) {
			input.SeriesInstanceUIDs = nil
		}, apiError.InvalidPayload},
		"a series that is not a UID": {func(_ *InferenceQueryService, input *serviceTypes.SuggestViewerRunPhase) {
			input.SeriesInstanceUIDs = []string{"1.2.bad"}
		}, apiError.InvalidPayload},
		"a series twice": {func(_ *InferenceQueryService, input *serviceTypes.SuggestViewerRunPhase) {
			input.SeriesInstanceUIDs = []string{"1.2.3.10", "1.2.3.10"}
		}, apiError.InvalidPayload},
		"a study the user may not see": {func(service *InferenceQueryService, _ *serviceTypes.SuggestViewerRunPhase) {
			service.ResultVisibility = &fakeResultVisibility{visible: map[string]bool{}}
		}, apiError.MissingRecord},
		"a model of another tenant": {func(_ *InferenceQueryService, input *serviceTypes.SuggestViewerRunPhase) {
			input.ModelRef = "registration-other"
		}, apiError.MissingRecord},
		"a model the role does not allow": {func(_ *InferenceQueryService, input *serviceTypes.SuggestViewerRunPhase) {
			input.AllowModel = func(string) bool { return false }
		}, apiError.ForbiddenAccess},
		"a model that is not running": {func(service *InferenceQueryService, _ *serviceTypes.SuggestViewerRunPhase) {
			service.DockerSDKInterface = &viewerResultsDocker{lifecycle: dockerTypes.LifecycleStopped}
		}, apiError.InferenceModelUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			service, _, _ := phaseAdviceService()
			suggestions := &fakeRunPhaseSuggestions{found: true, answer: serviceTypes.StudyServicePhaseSuggestion{
				Phases: []serviceTypes.StudyServicePhaseOption{},
			}}
			service.RunPhaseSuggestions = suggestions
			input := base
			test.mutate(service, &input)

			_, err := service.SuggestViewerRunPhase(ctx, input)

			require.EqualError(t, err, test.code)
			require.Zero(t, suggestions.calls)
		})
	}

	service, _, _ := phaseAdviceService()
	_, err := service.SuggestViewerRunPhase(ctx, base)
	require.EqualError(t, err, apiError.InferenceModelUnavailable, "no provider")
}

func TestSuggestViewerRunPhaseKeepsAskingWhenStudyServiceCannotAnswer(t *testing.T) {
	ctx := context.Background()
	input := serviceTypes.SuggestViewerRunPhase{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1", SeriesInstanceUIDs: []string{"1.2.3.10"},
	}
	post := "post_pci"
	listed := serviceTypes.StudyServicePhaseSuggestion{
		Phases:         []serviceTypes.StudyServicePhaseOption{{Phase: "diagnostic"}, {Phase: "post_pci"}},
		SuggestedPhase: &post,
		Reason:         "after_pci_on_treated_side",
	}

	for name, failure := range map[string]*fakeRunPhaseSuggestions{
		"study-service fails":              {err: errors.New("timeout")},
		"no run of the model on this exam": {found: false},
	} {
		t.Run(name, func(t *testing.T) {
			service, _, _ := phaseAdviceService()

			// Nothing known yet: the phases cannot be confirmed either way.
			service.RunPhaseSuggestions = failure
			got, err := service.SuggestViewerRunPhase(ctx, input)
			require.EqualError(t, err, apiError.InferenceModelUnavailable)
			require.Empty(t, got.Phases)

			service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: true, answer: listed}
			got, err = service.SuggestViewerRunPhase(ctx, input)
			require.NoError(t, err)
			require.Len(t, got.Phases, 2)
			require.Equal(t, "post_pci", *got.SuggestedPhase)

			// The phases last listed for the model are asked; the hint is not kept.
			service.RunPhaseSuggestions = failure
			got, err = service.SuggestViewerRunPhase(ctx, input)
			require.NoError(t, err)
			require.Equal(t, []string{"diagnostic", "post_pci"}, []string{got.Phases[0].Phase, got.Phases[1].Phase})
			require.Nil(t, got.SuggestedPhase)
			require.Empty(t, got.Reason)
		})
	}
}

func TestStudyServicePhaseAnswerIsReadUnderBothFieldNamesAndWithoutPhases(t *testing.T) {
	for name, body := range map[string]string{
		"id":    `{"phases":[{"id":"diagnostic","label":{"fr":"Diagnostic","en":"Diagnostic"},"warning":null},{"id":"post_pci"}],"suggested_phase":null,"reason":"no_classification"}`,
		"phase": `{"phases":[{"phase":"diagnostic","label":{"fr":"Diagnostic","en":"Diagnostic"}},{"phase":"post_pci"}],"suggested_phase":null,"reason":"no_classification"}`,
	} {
		t.Run(name, func(t *testing.T) {
			var answer serviceTypes.StudyServicePhaseSuggestion
			require.NoError(t, json.Unmarshal([]byte(body), &answer))
			got := serviceTypes.ViewerRunPhaseSuggestionOf(answer)
			require.Equal(t, []string{"diagnostic", "post_pci"}, []string{got.Phases[0].Phase, got.Phases[1].Phase})
			require.JSONEq(t, `{"fr":"Diagnostic","en":"Diagnostic"}`, string(got.Phases[0].Label))
			require.Nil(t, got.SuggestedPhase)
			require.Equal(t, "no_classification", got.Reason)
		})
	}

	// A model without phases: 200 with an empty list, kept as "nothing to ask"
	// when study-service then fails.
	var none serviceTypes.StudyServicePhaseSuggestion
	require.NoError(t, json.Unmarshal([]byte(`{"phases":[],"suggested_phase":null,"reason":"no_classification"}`), &none))
	service, _, _ := phaseAdviceService()
	ctx := context.Background()
	input := serviceTypes.SuggestViewerRunPhase{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", ModelRef: "registration-1", SeriesInstanceUIDs: []string{"1.2.3.10"},
	}
	service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{found: true, answer: none}
	got, err := service.SuggestViewerRunPhase(ctx, input)
	require.NoError(t, err)
	require.Empty(t, got.Phases)
	service.RunPhaseSuggestions = &fakeRunPhaseSuggestions{err: errors.New("timeout")}
	got, err = service.SuggestViewerRunPhase(ctx, input)
	require.NoError(t, err)
	require.Empty(t, got.Phases)
	body, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, `{"phases":[],"suggestedPhase":null}`, string(body))
}

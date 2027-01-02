package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	apiError "api-pacs/internal/errors"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

type fakeRunPhaseSuggester struct {
	input  serviceTypes.SuggestViewerRunPhase
	calls  int
	answer serviceTypes.ViewerRunPhaseSuggestion
	err    error
}

func (fake *fakeRunPhaseSuggester) SuggestViewerRunPhase(_ context.Context, data serviceTypes.SuggestViewerRunPhase) (serviceTypes.ViewerRunPhaseSuggestion, error) {
	fake.calls++
	fake.input = data
	return fake.answer, fake.err
}

var runPhaseRoute = map[string]string{"studyInstanceUID": "1.2.3", "modelId": "registration-1"}

func TestRunStudyModelPassesTheDeclaredPhase(t *testing.T) {
	service := &viewerRunCommandService{}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}
	recorder := httptest.NewRecorder()

	controller.RunStudyModel(recorder, viewerRequest(http.MethodPost, "/run",
		`{"seriesInstanceUIDs":["1.2.3.4"],"modality":"XA","runPhase":"post_pci"}`, runPhaseRoute))

	require.Equal(t, http.StatusCreated, recorder.Code)
	require.Equal(t, "post_pci", service.input.RunPhase)
	require.Equal(t, []string{"1.2.3.4"}, service.input.SeriesInstanceUIDs)
}

func TestRunStudyModelRefusesABadDeclaredPhase(t *testing.T) {
	for name, body := range map[string]string{
		"not a token":      `{"seriesInstanceUIDs":["1.2.3.4"],"runPhase":"Post PCI"}`,
		"every phase":      `{"seriesInstanceUIDs":["1.2.3.4"],"runPhase":"all"}`,
		"blank":            `{"seriesInstanceUIDs":["1.2.3.4"],"runPhase":"  "}`,
		"too long":         `{"seriesInstanceUIDs":["1.2.3.4"],"runPhase":"p12345678901234567890123456789012"}`,
		"not a string":     `{"seriesInstanceUIDs":["1.2.3.4"],"runPhase":2}`,
		"without a series": `{"runPhase":"post_pci"}`,
	} {
		t.Run(name, func(t *testing.T) {
			service := &viewerRunCommandService{}
			controller := InferenceCommandController{InferenceCommandServiceInterface: service}
			recorder := httptest.NewRecorder()

			controller.RunStudyModel(recorder, viewerRequest(http.MethodPost, "/run", body, runPhaseRoute))

			require.Equal(t, http.StatusBadRequest, recorder.Code)
			require.Empty(t, service.input.TenantID, "no run is asked for")
		})
	}
}

func TestSuggestRunPhaseAnswersThePhasesOfTheModel(t *testing.T) {
	post := "post_pci"
	suggester := &fakeRunPhaseSuggester{answer: serviceTypes.ViewerRunPhaseSuggestion{
		Phases: []serviceTypes.ViewerRunPhaseOption{
			{Phase: "diagnostic", Label: []byte(`{"fr":"Diagnostic","en":"Diagnostic"}`)},
			{Phase: "post_pci", Label: []byte(`{"fr":"Post-ICP","en":"Post-PCI"}`)},
		},
		SuggestedPhase: &post,
	}}
	controller := InferenceCommandController{RunPhaseSuggestions: suggester}
	recorder := httptest.NewRecorder()

	controller.SuggestRunPhase(recorder, viewerRequest(http.MethodPost, "/phase-advice",
		`{"seriesInstanceUIDs":["1.2.3.4"],"modality":"XA"}`, runPhaseRoute))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
	require.Equal(t, "tenant-a", suggester.input.TenantID)
	require.Equal(t, "1.2.3", suggester.input.StudyInstanceUID)
	require.Equal(t, "registration-1", suggester.input.ModelRef)
	require.Equal(t, "XA", suggester.input.Modality)
	require.Equal(t, []string{"1.2.3.4"}, suggester.input.SeriesInstanceUIDs)
	require.JSONEq(t, `{"phases":[{"phase":"diagnostic","label":{"fr":"Diagnostic","en":"Diagnostic"}},{"phase":"post_pci","label":{"fr":"Post-ICP","en":"Post-PCI"}}],"suggestedPhase":"post_pci"}`,
		string(decodeViewerData(t, recorder)))
}

func TestSuggestRunPhaseRefusals(t *testing.T) {
	suggester := &fakeRunPhaseSuggester{}
	controller := InferenceCommandController{RunPhaseSuggestions: suggester}

	recorder := httptest.NewRecorder()
	controller.SuggestRunPhase(recorder, viewerRequest(http.MethodPost, "/phase-advice", `{"modelName":"another"}`, runPhaseRoute))
	require.Equal(t, http.StatusBadRequest, recorder.Code, "the model is never named by the caller")
	require.Zero(t, suggester.calls)

	recorder = httptest.NewRecorder()
	controller.SuggestRunPhase(recorder, viewerRequest(http.MethodPost, "/phase-advice",
		`{"seriesInstanceUIDs":["1.2.3.4"]} {"seriesInstanceUIDs":["1.2.3.5"]}`, runPhaseRoute))
	require.Equal(t, http.StatusBadRequest, recorder.Code, "one JSON value, nothing after it")
	require.Zero(t, suggester.calls)

	recorder = httptest.NewRecorder()
	controller.SuggestRunPhase(recorder, httptest.NewRequest(http.MethodPost, "/phase-advice", nil))
	require.Equal(t, http.StatusUnauthorized, recorder.Code)
	require.Zero(t, suggester.calls)

	recorder = httptest.NewRecorder()
	(&InferenceCommandController{}).SuggestRunPhase(recorder, viewerRequest(http.MethodPost, "/phase-advice", "", runPhaseRoute))
	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)

	suggester.err = errors.New(apiError.MissingRecord)
	recorder = httptest.NewRecorder()
	controller.SuggestRunPhase(recorder, viewerRequest(http.MethodPost, "/phase-advice", "", runPhaseRoute))
	require.Equal(t, http.StatusNotFound, recorder.Code)
}

// PHASE_REQUIRED: 400 with the phases to choose from.
func TestRunStudyModelAnswersPhaseRequiredWithThePhases(t *testing.T) {
	for name, test := range map[string]struct {
		phases []serviceTypes.ViewerRunPhaseOption
		want   string
	}{
		"known": {[]serviceTypes.ViewerRunPhaseOption{{Phase: "diagnostic"}, {Phase: "post_pci", Warning: "model_not_validated_after_stenting"}}, `["diagnostic","post_pci"]`},
	} {
		t.Run(name, func(t *testing.T) {
			service := &viewerRunCommandService{err: &serviceTypes.RunPhaseRequiredError{Phases: test.phases}}
			controller := InferenceCommandController{InferenceCommandServiceInterface: service}
			recorder := httptest.NewRecorder()

			controller.RunStudyModel(recorder, viewerRequest(http.MethodPost, "/run",
				`{"seriesInstanceUIDs":["1.2.3.4"],"modality":"XA"}`, runPhaseRoute))

			require.Equal(t, http.StatusBadRequest, recorder.Code)
			var body struct {
				Success   bool   `json:"success"`
				ErrorCode string `json:"errorCode"`
				Data      struct {
					Phases []struct {
						Phase string `json:"phase"`
					} `json:"phases"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.False(t, body.Success)
			require.Equal(t, apiError.PhaseRequired, body.ErrorCode)
			require.NotNil(t, body.Data.Phases)
			names := []string{}
			for _, phase := range body.Data.Phases {
				names = append(names, phase.Phase)
			}
			got, _ := json.Marshal(names)
			require.JSONEq(t, test.want, string(got))
		})
	}
}

// A model listed as having phases whose phases cannot be read: its own code,
// never PHASE_REQUIRED with nothing to choose.
func TestRunStudyModelAnswersPhasesUnavailable(t *testing.T) {
	service := &viewerRunCommandService{err: errors.New(apiError.PhasesUnavailable)}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}
	recorder := httptest.NewRecorder()

	controller.RunStudyModel(recorder, viewerRequest(http.MethodPost, "/run",
		`{"seriesInstanceUIDs":["1.2.3.4"],"modality":"XA"}`, runPhaseRoute))

	require.Equal(t, http.StatusServiceUnavailable, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"errorCode":"PHASES_UNAVAILABLE"`)
}

// A run asked on an exam that is not complete, for a model that runs on a
// partial exam: the refusal carries the two numbers the viewer words.
func TestRunStudyModelSaysHowManySeriesAreNeededAndStored(t *testing.T) {
	service := &viewerRunCommandService{err: &serviceTypes.NotEnoughSeriesStoredError{Needed: 4, Stored: 3}}
	controller := InferenceCommandController{InferenceCommandServiceInterface: service}
	recorder := httptest.NewRecorder()

	controller.RunStudyModel(recorder, viewerRequest(http.MethodPost, "/run", `{"modality":"XA"}`, runPhaseRoute))

	require.Equal(t, http.StatusConflict, recorder.Code)
	var body struct {
		Success   bool   `json:"success"`
		ErrorCode string `json:"errorCode"`
		Data      struct {
			Needed int `json:"needed"`
			Stored int `json:"stored"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
	require.False(t, body.Success)
	require.Equal(t, apiError.NotEnoughSeriesStored, body.ErrorCode)
	require.Equal(t, []int{4, 3}, []int{body.Data.Needed, body.Data.Stored})
}

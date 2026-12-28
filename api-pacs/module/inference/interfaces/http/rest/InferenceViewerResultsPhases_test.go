package rest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/module/access/accessctx"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

func TestGetStudyLatestModelResultsPassesPhases(t *testing.T) {
	service := &viewerResultsQueryService{latest: serviceTypes.StudyLatestModelResults{StudyInstanceUID: "1.2.3"}}
	controller := InferenceQueryController{InferenceQueryServiceInterface: service}

	recorder := httptest.NewRecorder()
	controller.GetStudyLatestModelResults(recorder, viewerRequest(http.MethodGet, "/latest-results?modality=angiogram&phases=all", "", map[string]string{"studyInstanceUID": "1.2.3"}))

	require.Equal(t, http.StatusOK, recorder.Code)
	require.Equal(t, serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Modality: "angiogram", Phases: "all"}, service.latestInput)
}

// A role limited to some models keeps both phase results of an allowed model.
func TestLatestResultsKeepBothPhasesOfAnAllowedModel(t *testing.T) {
	jepa, other := "DeepCORO-JEPA", "CathEF"
	plan := json.RawMessage(`{"phase":"post_pci","planned":true}`)
	service := &viewerResultsQueryService{latest: serviceTypes.StudyLatestModelResults{StudyInstanceUID: "1.2.3", Results: []serviceTypes.StudyLatestModelResult{
		{ModelName: "DeepCORO-JEPA", StudyServiceJobID: "job-1", ArtifactModelID: &jepa, RunPhase: "diagnostic",
			Runs: []serviceTypes.StudyLatestModelResult{{ModelName: "DeepCORO-JEPA", StudyServiceJobID: "job-1", ArtifactModelID: &jepa, RunPhase: "diagnostic"}}},
		{ModelName: "DeepCORO-JEPA", StudyServiceJobID: "job-pci-2", ArtifactModelID: &jepa, RunPhase: "post_pci", PhasePlan: plan,
			Runs: []serviceTypes.StudyLatestModelResult{{ModelName: "DeepCORO-JEPA", StudyServiceJobID: "job-pci-2", ArtifactModelID: &jepa, RunPhase: "post_pci", PhasePlan: plan}}},
		{ModelName: "CathEF", StudyServiceJobID: "job-ef", ArtifactModelID: &other, RunPhase: "diagnostic"},
		{ModelName: "CathEF", StudyServiceJobID: "job-ef-pci", ArtifactModelID: &other, RunPhase: "post_pci", PhasePlan: plan},
	}}}
	controller := InferenceQueryController{InferenceQueryServiceInterface: service}
	request := viewerRequest(http.MethodGet, "/latest-results?phases=all", "", map[string]string{"studyInstanceUID": "1.2.3"})
	request = request.WithContext(accessctx.WithAccess(request.Context(), restrictedAccess("DeepCORO-JEPA")))
	recorder := httptest.NewRecorder()

	controller.GetStudyLatestModelResults(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	raw := decodeViewerData(t, recorder)
	var data serviceTypes.StudyLatestModelResults
	require.NoError(t, json.Unmarshal(raw, &data))
	require.Len(t, data.Results, 2)
	require.Equal(t, []string{"job-1", "job-pci-2"}, []string{data.Results[0].StudyServiceJobID, data.Results[1].StudyServiceJobID})
	require.Equal(t, []string{"diagnostic", "post_pci"}, []string{data.Results[0].RunPhase, data.Results[1].RunPhase})
	require.Nil(t, data.Results[0].PhasePlan)
	require.Equal(t, string(plan), string(data.Results[1].PhasePlan))
	require.Equal(t, "post_pci", data.Results[1].Runs[0].RunPhase)
	require.Contains(t, string(raw), `"runPhase":"post_pci","phasePlan":{"phase":"post_pci","planned":true}`)
}

// GET and DELETE feedback name a report without an execution by its job: the
// key is the one the update stores the vote under.
func TestFeedbackExecutionIDIsTheJobOfAReportWithoutExecution(t *testing.T) {
	for target, want := range map[string]string{
		"/feedback":                                               "",
		"/feedback?executionId=execution-1":                       "execution-1",
		"/feedback?studyServiceJobId=job-pci-2":                   "ss:job-pci-2",
		"/feedback?executionId=&studyServiceJobId=%20job-pci-2":   "ss:job-pci-2",
		"/feedback?executionId=execution-1&studyServiceJobId=j-1": "execution-1",
		"/feedback?executionId=ss:job-pci-2":                      "ss:job-pci-2",
	} {
		got, ok := feedbackExecutionID(httptest.NewRequest(http.MethodGet, target, nil))
		require.True(t, ok, target)
		require.Equal(t, want, got, target)
	}
	_, ok := feedbackExecutionID(httptest.NewRequest(http.MethodGet, "/feedback?studyServiceJobId="+strings.Repeat("j", 126), nil))
	require.False(t, ok, "the key is bounded like an execution id")
}

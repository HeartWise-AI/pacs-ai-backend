package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const (
	diagnosticPlan = `{"phase":"diagnostic","label":{"fr":"Diagnostique","en":"Diagnostic"},"warning":null,"planned":true,"otherPhases":["post_pci"]}`
	// Key order is study-service's: the plan is forwarded, not rebuilt.
	postPCIPlan = `{"phase":"post_pci","label":{"fr":"Post-ICP","en":"Post-PCI"},"warning":{"fr":"w","en":"w"},` +
		`"planned":true,"reason":null,"reasons":[],"sides":{"left":{"videos":4,"treated":true,"reason":null},` +
		`"right":{"videos":1,"treated":false,"reason":"few_videos"}},"eligibleVideos":5,"maxVideos":12,` +
		`"classifierVersion":"2.0.0","minDeviceProbability":0.5,"minDeviceRuns":2,"deviceViews":[3,4],"otherPhases":["diagnostic"]}`
)

// twoPhasePayload is study-service's answer to ?phase=all for an angiogram
// with a PCI: DeepCORO-JEPA has a diagnostic and a post-PCI result. The
// post-PCI job carries no api-pacs run or execution. Invented data.
func twoPhasePayload() string {
	return `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-1","modelName":"DeepCORO-JEPA","modelVersion":"1.3.0","modality":"angiogram","status":"completed",
  "completedAt":"2026-11-13T10:00:00Z","processingRunId":"run-1","processingExecutionId":"execution-1",
  "selectedViews":[{"sopInstanceUID":"1","order":0}],"labels":["DIAGNOSTIC"],
  "runPhase":"diagnostic","phasePlan":` + diagnosticPlan + `,
  "runs":[{"jobId":"job-1","processingRunId":"run-1","processingExecutionId":"execution-1","best":true,
           "runPhase":"diagnostic","phasePlan":` + diagnosticPlan + `}]},
 {"jobId":"job-pci-2","modelName":"DeepCORO-JEPA","modelVersion":"1.3.0","modality":"angiogram","status":"completed",
  "completedAt":"2026-11-13T10:05:00Z","processingRunId":null,"processingExecutionId":null,
  "selectedViews":[{"sopInstanceUID":"7","order":0}],
  "runPhase":"post_pci","phasePlan":` + postPCIPlan + `,
  "runs":[{"jobId":"job-pci-2","best":true,"runPhase":"post_pci","phasePlan":` + postPCIPlan + `},
          {"jobId":"job-pci-1","completedAt":"2026-11-13T10:02:00Z"}]}]}`
}

func latestResults(t *testing.T, payload, phases string) (serviceTypes.StudyLatestModelResults, *viewerStudyResultsProvider) {
	t.Helper()
	service, provider, _ := viewerResultsService()
	require.NoError(t, json.Unmarshal([]byte(payload), &provider.results))
	response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Modality: "angiogram", Phases: phases,
	})
	require.NoError(t, err)
	return response, provider
}

func TestLatestResultsWithoutPhasesAskNoPhase(t *testing.T) {
	for _, phases := range []string{"", "ALL", "post_pci", "diagnostic"} {
		response, provider := latestResults(t, phaseAwareDiagnosticPayload, phases)

		require.Equal(t, "", provider.phase, phases)
		body, err := json.Marshal(response)
		require.NoError(t, err)
		require.Equal(t, latestResultsBeforePhases, string(body), phases)
	}
}

func TestLatestResultsWithAllPhasesKeepBothResultsOfAModel(t *testing.T) {
	response, provider := latestResults(t, twoPhasePayload(), " all ")

	require.Equal(t, "all", provider.phase)
	require.Len(t, response.Results, 2)
	diagnostic, postPCI := response.Results[0], response.Results[1]

	require.Equal(t, "DeepCORO-JEPA", diagnostic.ModelName)
	require.Equal(t, "job-1", diagnostic.StudyServiceJobID)
	require.Equal(t, "diagnostic", diagnostic.RunPhase)
	require.Equal(t, diagnosticPlan, string(diagnostic.PhasePlan))
	require.Equal(t, "execution-1", *diagnostic.ExecutionID)
	require.Len(t, diagnostic.Runs, 1)
	require.Equal(t, "diagnostic", diagnostic.Runs[0].RunPhase)
	require.Equal(t, diagnosticPlan, string(diagnostic.Runs[0].PhasePlan))

	// Same model and registration, its own job: the report and the stored
	// result of the post-PCI run are read by this job id, since it has no
	// run or execution here.
	require.Equal(t, "DeepCORO-JEPA", postPCI.ModelName)
	require.Equal(t, *diagnostic.ModelID, *postPCI.ModelID)
	require.Equal(t, "job-pci-2", postPCI.StudyServiceJobID)
	require.Nil(t, postPCI.RunID)
	require.Nil(t, postPCI.ExecutionID)
	require.True(t, postPCI.ReportAvailable)
	require.Equal(t, "post_pci", postPCI.RunPhase)
	require.Equal(t, postPCIPlan, string(postPCI.PhasePlan))
	require.JSONEq(t, `[{"sopInstanceUID":"7","order":0}]`, string(postPCI.SelectedViews))

	// The runs of a result are the runs of its phase; one that names no
	// phase has the phase of its result, and no plan.
	require.Len(t, postPCI.Runs, 2)
	require.Equal(t, []string{"job-pci-2", "job-pci-1"}, []string{postPCI.Runs[0].StudyServiceJobID, postPCI.Runs[1].StudyServiceJobID})
	require.Equal(t, []bool{true, false}, []bool{*postPCI.Runs[0].BestRun, *postPCI.Runs[1].BestRun})
	require.Equal(t, "post_pci", postPCI.Runs[0].RunPhase)
	require.Equal(t, postPCIPlan, string(postPCI.Runs[0].PhasePlan))
	require.Equal(t, "post_pci", postPCI.Runs[1].RunPhase)
	require.Nil(t, postPCI.Runs[1].PhasePlan)

	// On the wire: the plan is study-service's object, keys in its order.
	body, err := json.Marshal(response)
	require.NoError(t, err)
	require.Contains(t, string(body), `"runPhase":"post_pci","phasePlan":`+postPCIPlan+`}`)
	require.Contains(t, string(body), `"runPhase":"diagnostic","phasePlan":`+diagnosticPlan+`}`)
}

func TestLatestResultsWithAllPhasesFromAnOlderStudyService(t *testing.T) {
	// No runPhase, no phasePlan: a study-service that ignores ?phase=.
	payload := `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-1","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","processingRunId":"run-1",
  "runs":[{"jobId":"job-1","processingRunId":"run-1","best":true},{"jobId":"job-0"}]},
 {"jobId":"job-ef","modelName":"UnknownModel","modality":"angiogram","status":"completed","phasePlan":null}]}`

	response, provider := latestResults(t, payload, "all")

	require.Equal(t, "all", provider.phase)
	require.Len(t, response.Results, 2)
	for _, result := range response.Results {
		require.Equal(t, "diagnostic", result.RunPhase)
		require.Nil(t, result.PhasePlan)
		for _, run := range result.Runs {
			require.Equal(t, "diagnostic", run.RunPhase)
			require.Nil(t, run.PhasePlan)
		}
	}
	require.Len(t, response.Results[0].Runs, 2)
	body, err := json.Marshal(response)
	require.NoError(t, err)
	require.NotContains(t, string(body), "phasePlan")
	require.Contains(t, string(body), `"labels":[],"runPhase":"diagnostic"}`)
}

func TestLatestResultsWithoutPhasesNeverShowAnotherPhase(t *testing.T) {
	// Should study-service answer every phase to a request that asked none,
	// an older viewer still gets the diagnostic result only.
	response, provider := latestResults(t, twoPhasePayload(), "")

	require.Equal(t, "", provider.phase)
	require.Len(t, response.Results, 1)
	require.Equal(t, "job-1", response.Results[0].StudyServiceJobID)
	body, err := json.Marshal(response)
	require.NoError(t, err)
	require.NotContains(t, string(body), "runPhase")
	require.NotContains(t, string(body), "phasePlan")
	require.NotContains(t, string(body), "job-pci")
}

func TestPassThroughPhasePlanKeepsObjectsOnly(t *testing.T) {
	for raw, want := range map[string]string{
		``: ``, `null`: ``, `[]`: ``, `"post_pci"`: ``, `{"phase":`: ``,
		` {"phase": "post_pci"} `: `{"phase": "post_pci"}`, `{}`: `{}`,
	} {
		require.Equal(t, want, string(passThroughPhasePlan(json.RawMessage(raw))), raw)
	}
}

func TestStudyServiceDispatcherGetLatestStudyResultsSendsThePhaseOnlyWhenAsked(t *testing.T) {
	var gotQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(twoPhasePayload()))
	}))
	defer server.Close()
	dispatcher := &StudyServiceDispatcher{StudyServiceBaseURL: server.URL, StudyServiceOperatorToken: "operator", StudyServiceClient: server.Client()}

	results, found, err := dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.3", "angiogram", "", "all")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "modality=angiogram&phase=all", gotQuery)
	require.Len(t, results.Results, 2)
	require.Equal(t, "post_pci", results.Results[1].RunPhase)
	require.Equal(t, postPCIPlan, string(results.Results[1].PhasePlan))
	require.Equal(t, "post_pci", results.Results[1].Runs[0].RunPhase)
	require.Equal(t, "", results.Results[1].Runs[1].RunPhase)

	_, _, err = dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.3", "angiogram", "", " ")
	require.NoError(t, err)
	require.Equal(t, "modality=angiogram", gotQuery)
	_, _, err = dispatcher.GetLatestStudyResults(context.Background(), "tenant-a", "1.2.3", "", "", "")
	require.NoError(t, err)
	require.Equal(t, "", gotQuery)
}

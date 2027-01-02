package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const notShownStudy = "1.2.826.0.1.3680043.8.498.1"

// notShownAnswer is study-service's answer, all of it invented: results is a
// JSON list, entries the notShown list.
func notShownAnswer(t *testing.T, results, entries string, data serviceTypes.GetStudyLatestModelResults) serviceTypes.StudyLatestModelResults {
	t.Helper()
	service, provider, _ := viewerResultsService()
	require.NoError(t, json.Unmarshal([]byte(`{"studyInstanceUID":"`+notShownStudy+`","results":`+results+`,"notShown":`+entries+`}`), &provider.results))
	data.TenantID, data.StudyInstanceUID = "tenant-a", notShownStudy
	response, err := service.GetStudyLatestModelResults(context.Background(), data)
	require.NoError(t, err)
	return response
}

func notShownEntry(model, phase, kind string) string {
	return `{"modelName":"` + model + `","modality":"angiogram","runPhase":"` + phase + `","jobId":"job-` + phase + `","kind":"` + kind +
		`","reasonCode":"PREREQUISITE_NOT_MET","reason":{"fr":"pas d'occlusion signalée.","en":"no occlusion flagged."},"createdAt":"2027-01-02T10:00:00Z"}`
}

func TestAModelNotShownReachesTheViewerWithItsReasonAndRegistration(t *testing.T) {
	for _, kind := range []string{"withheld", "skipped"} {
		response := notShownAnswer(t, `[]`, `[`+notShownEntry("DeepCORO-JEPA", "diagnostic", kind)+`]`, serviceTypes.GetStudyLatestModelResults{})
		body, err := json.Marshal(response)
		require.NoError(t, err)
		require.JSONEq(t, `{"studyInstanceUID":"`+notShownStudy+`","results":[],"notShown":[{"modelName":"DeepCORO-JEPA","modality":"angiogram","runPhase":"diagnostic",
			"jobId":"job-diagnostic","kind":"`+kind+`","reasonCode":"PREREQUISITE_NOT_MET","reason":{"fr":"pas d'occlusion signalée.","en":"no occlusion flagged."},
			"createdAt":"2027-01-02T10:00:00Z","modelId":"registration-1","artifactModelId":"deepcoro-jepa","containerId":"container-1"}]}`, string(body))
	}
}

func TestWithoutModelsNotShownTheAnswerHasNoSuchField(t *testing.T) {
	service, provider, _ := viewerResultsService()
	for _, answer := range []string{`{"results":[]}`, `{"results":[],"notShown":[]}`, `{"results":[{"jobId":"job-1","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed"}]}`} {
		provider.results = serviceTypes.StudyServiceLatestResults{}
		require.NoError(t, json.Unmarshal([]byte(answer), &provider.results))
		response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{TenantID: "tenant-a", StudyInstanceUID: notShownStudy})
		require.NoError(t, err)
		body, err := json.Marshal(response)
		require.NoError(t, err)
		require.NotContains(t, string(body), "notShown", answer)
	}
}

func TestModelsNotShownFollowThePhasesTheLabelAndTheHiddenModels(t *testing.T) {
	t.Setenv(retiredModelsVariable, siteHiddenModels)
	entries := `[` + notShownEntry("DeepCORO-JEPA", "", "withheld") + `,` + notShownEntry("DeepCORO-JEPA", "post_pci", "skipped") + `,` + notShownEntry("CardioSyntax", "diagnostic", "skipped") + `]`
	said := func(data serviceTypes.GetStudyLatestModelResults) []string {
		found := []string{}
		for _, model := range notShownAnswer(t, `[]`, entries, data).NotShown {
			found = append(found, model.ModelName+" "+model.RunPhase)
		}
		return found
	}
	require.Equal(t, []string{"DeepCORO-JEPA diagnostic"}, said(serviceTypes.GetStudyLatestModelResults{}))
	require.Equal(t, []string{"DeepCORO-JEPA diagnostic", "DeepCORO-JEPA post_pci"}, said(serviceTypes.GetStudyLatestModelResults{Phases: "all"}))
	require.Empty(t, said(serviceTypes.GetStudyLatestModelResults{Label: "DIAGNOSTIC"}), "a label asks about its runs, not about the exam")
}

func TestAModelHasNoResultAndReasonForOnePhase(t *testing.T) {
	result := `[{"jobId":"job-9","modelName":"DeepCORO-JEPA","modality":"angiogram","status":"completed","runPhase":"diagnostic"}]`
	entries := `[` + notShownEntry("DeepCORO-JEPA", "diagnostic", "withheld") + `,` + notShownEntry("DeepCORO-JEPA", "post_pci", "skipped") + `]`
	response := notShownAnswer(t, result, entries, serviceTypes.GetStudyLatestModelResults{Phases: "all"})
	require.Len(t, response.Results, 1)
	require.Len(t, response.NotShown, 1)
	require.Equal(t, "post_pci", response.NotShown[0].RunPhase)
}

func TestTheOtherReadersOfAnExamWithOnlyModelsNotShown(t *testing.T) {
	for entry, pci := range map[string]bool{
		notShownEntry("DeepCORO-JEPA", "post_pci", "withheld"):   true, // a completed run on the images from after a PCI
		notShownEntry("DeepCORO-JEPA", "post_pci", "skipped"):    false,
		notShownEntry("DeepCORO-JEPA", "diagnostic", "withheld"): false,
	} {
		service, provider, _ := viewerResultsService()
		require.NoError(t, json.Unmarshal([]byte(`{"studyInstanceUID":"`+notShownStudy+`","results":[],"notShown":[`+entry+`]}`), &provider.results))

		headline, err := service.worklistHeadline(context.Background(), "tenant-a", notShownStudy, nil, func() viewerModelDirectory { return viewerModelDirectory{} })
		require.NoError(t, err)
		require.Nil(t, headline, "no result: the study list says nothing")

		provisional, says, err := service.ProvisionalResults(context.Background(), "tenant-a", notShownStudy, []string{"job-post_pci"})
		require.NoError(t, err)
		require.Empty(t, provisional)
		require.Equal(t, pci, says, entry)
	}
}

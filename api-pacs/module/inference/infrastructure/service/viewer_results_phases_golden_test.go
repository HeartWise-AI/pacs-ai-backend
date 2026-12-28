package service

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// phaseAwareDiagnosticPayload is what a study-service with procedure phases
// answers to a request without ?phase=: the diagnostic results, each with its
// phase fields. Invented data.
const phaseAwareDiagnosticPayload = `{"studyInstanceUID":"1.2.3","results":[
 {"jobId":"job-1","modelName":"DeepCORO-JEPA","modelVersion":"1.3.0","modality":"angiogram","status":"completed",
  "completedAt":"2026-11-13T10:00:00Z","processingRunId":"run-1","processingExecutionId":"execution-1",
  "selectedViews":[{"sopInstanceUID":"1","order":0}],"dispatchSeriesInstanceUIDs":null,
  "inputVideoCount":14,"eligibleVideoCount":12,"labels":["DIAGNOSTIC"],
  "runPhase":"diagnostic","phasePlan":{"phase":"diagnostic","planned":true,"otherPhases":["post_pci"]},
  "runs":[
   {"jobId":"job-1","completedAt":"2026-11-13T10:00:00Z","processingRunId":"run-1","processingExecutionId":"execution-1",
    "selectedViews":[{"sopInstanceUID":"1","order":0}],"inputVideoCount":14,"eligibleVideoCount":12,"best":true,
    "labels":["DIAGNOSTIC"],"runPhase":"diagnostic","phasePlan":{"phase":"diagnostic","planned":true,"otherPhases":["post_pci"]}},
   {"jobId":"job-0","completedAt":"2026-11-12T09:00:00Z","selectedViews":null,"inputVideoCount":3,"eligibleVideoCount":2,
    "runPhase":"diagnostic","phasePlan":null}]},
 {"jobId":"job-ef","modelName":"UnknownModel","modality":"angiogram","status":"completed","selectedViews":null,
  "runPhase":"diagnostic","phasePlan":null}]}`

// latestResultsBeforePhases is the viewer response to that payload as api-pacs
// produced it before procedure phases (checked against the code of that time).
const latestResultsBeforePhases = `{"studyInstanceUID":"1.2.3","results":[` +
	`{"modelName":"DeepCORO-JEPA","modelVersion":"1.3.0","modality":"angiogram","modelId":"registration-1",` +
	`"artifactModelId":"deepcoro-jepa","containerId":"container-1","runId":"run-1","executionId":"execution-1",` +
	`"studyServiceJobId":"job-1","completedAt":"2026-11-13T10:00:00Z","trigger":"VIEWER_REQUEST",` +
	`"selectedViews":[{"sopInstanceUID":"1","order":0}],"reportAvailable":true,"dispatchSeriesInstanceUIDs":null,` +
	`"inputVideoCount":14,"eligibleVideoCount":12,"runs":[` +
	`{"modelName":"DeepCORO-JEPA","modelVersion":null,"modality":"angiogram","modelId":"registration-1",` +
	`"artifactModelId":"deepcoro-jepa","containerId":"container-1","runId":"run-1","executionId":"execution-1",` +
	`"studyServiceJobId":"job-1","completedAt":"2026-11-13T10:00:00Z","trigger":"VIEWER_REQUEST",` +
	`"selectedViews":[{"sopInstanceUID":"1","order":0}],"reportAvailable":true,` +
	`"inputVideoCount":14,"eligibleVideoCount":12,"bestRun":true,"labels":["DIAGNOSTIC"]},` +
	`{"modelName":"DeepCORO-JEPA","modelVersion":null,"modality":"angiogram","modelId":"registration-1",` +
	`"artifactModelId":"deepcoro-jepa","containerId":"container-1","runId":null,"executionId":null,` +
	`"studyServiceJobId":"job-0","completedAt":"2026-11-12T09:00:00Z","trigger":null,` +
	`"selectedViews":null,"reportAvailable":true,` +
	`"inputVideoCount":3,"eligibleVideoCount":2,"bestRun":false,"labels":[]}],"labels":["DIAGNOSTIC"]},` +
	`{"modelName":"UnknownModel","modelVersion":null,"modality":"angiogram","modelId":null,` +
	`"artifactModelId":null,"containerId":null,"runId":null,"executionId":null,` +
	`"studyServiceJobId":"job-ef","completedAt":null,"trigger":null,` +
	`"selectedViews":null,"reportAvailable":false,"labels":[]}]}`

// Without ?phases= the viewer response is byte for byte the one of before
// procedure phases, whatever phase fields study-service sends. This file uses
// nothing added with phases, so it also runs on the code of before.
func TestLatestResultsWithoutPhasesAreUnchanged(t *testing.T) {
	service, provider, _ := viewerResultsService()
	require.NoError(t, json.Unmarshal([]byte(phaseAwareDiagnosticPayload), &provider.results))

	response, err := service.GetStudyLatestModelResults(context.Background(), serviceTypes.GetStudyLatestModelResults{
		TenantID: "tenant-a", StudyInstanceUID: "1.2.3", Modality: "angiogram",
	})

	require.NoError(t, err)
	body, err := json.Marshal(response)
	require.NoError(t, err)
	require.Equal(t, latestResultsBeforePhases, string(body))
}

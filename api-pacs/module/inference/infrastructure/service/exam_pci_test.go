package service

import (
	"context"
	"encoding/json"
	"testing"

	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"

	"github.com/stretchr/testify/require"
)

// The PCI of an exam is read with the finality of its results, in the same two answers.
func TestWhetherAnExamHasAPCI(t *testing.T) {
	plan := func(phase, treated string) json.RawMessage {
		return json.RawMessage(`{"phase":"` + phase + `","sides":{"left":{"treated":` + treated + `},"right":{"treated":false}}}`)
	}
	postPCI := serviceTypes.StudyServiceLatestResult{RunPhase: "post_pci"}
	for name, test := range map[string]struct {
		run      serviceTypes.StudyServiceLatestResult
		listed   bool
		of       string
		recorded string
		pci      bool
	}{
		"a run of after the PCI":             {run: postPCI, pci: true},
		"one among the other runs":           {run: postPCI, listed: true, pci: true},
		"a plan of after the PCI":            {run: serviceTypes.StudyServiceLatestResult{PhasePlan: plan("post_pci", "false")}, pci: true},
		"a diagnostic run, a treated artery": {run: serviceTypes.StudyServiceLatestResult{PhasePlan: plan("diagnostic", "true")}, pci: true},
		"declared here, not known there":     {recorded: "post_pci", pci: true},
		"a diagnostic run here":              {recorded: "diagnostic"},
		"a diagnostic plan without a PCI":    {run: serviceTypes.StudyServiceLatestResult{PhasePlan: plan("diagnostic", "false")}},
		"a plan that is no JSON":             {run: serviceTypes.StudyServiceLatestResult{PhasePlan: json.RawMessage(`x`)}},
		"results of another exam":            {run: postPCI, of: "9.9.9"},
	} {
		t.Run(name, func(t *testing.T) {
			service, provider, _ := viewerResultsService()
			result := test.run
			if test.listed {
				result = serviceTypes.StudyServiceLatestResult{Runs: []serviceTypes.StudyServiceLatestResult{{}, test.run}}
			}
			if test.of == "" {
				test.of = "1.2.3"
			}
			provider.results = serviceTypes.StudyServiceLatestResults{StudyInstanceUID: test.of, Results: []serviceTypes.StudyServiceLatestResult{result}}
			records := &coverageRecordsFake{}
			if test.recorded != "" {
				records.rows = []repositoryTypes.ExecutionExamCoverage{{ExecutionID: "e", ProcessingRunID: "r", StudyServiceJobID: "j", ProcedurePhase: test.recorded}}
			}
			service.ExamCoverageRecords = records
			provisional, pci, err := service.ProvisionalResults(context.Background(), "tenant-a", "1.2.3", []string{"j"})
			require.NoError(t, err)
			require.Equal(t, test.pci, pci)
			require.Empty(t, provisional, "the phase of a run makes no result provisional")
			require.Equal(t, "tenant-a 1.2.3", records.asked)
		})
	}
}

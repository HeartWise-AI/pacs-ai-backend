package service

import (
	"encoding/json"
	"strings"

	"api-pacs/module/inference/infrastructure/service/types"
)

// resultsSayPCI tells whether study-service knows a PCI in this exam: a completed run of the
// post-PCI phase, or an artery the phase plan of a run calls treated. False is not "no PCI":
// it is also what an exam that was never classified has. Results of another exam say nothing.
func resultsSayPCI(latest types.StudyServiceLatestResults, studyInstanceUID string) bool {
	if strings.TrimSpace(latest.StudyInstanceUID) != studyInstanceUID {
		return false
	}
	for _, result := range latest.Results {
		for _, run := range append([]types.StudyServiceLatestResult{result}, result.Runs...) {
			if strings.TrimSpace(run.RunPhase) == types.PostPCIRunPhase || strings.TrimSpace(run.StoredRunPhase) == types.PostPCIRunPhase || planSaysPCI(run.PhasePlan) {
				return true
			}
		}
	}
	for _, entry := range latest.NotShown {
		// A withheld result is of a completed run; a skipped run read nothing.
		if entry.Kind == types.WithheldResult && strings.TrimSpace(entry.RunPhase) == types.PostPCIRunPhase {
			return true
		}
	}
	return false
}

// planSaysPCI tells whether a phase plan is of the post-PCI phase or has a treated artery.
func planSaysPCI(raw json.RawMessage) bool {
	if types.PhasePlanPhase(raw) == types.PostPCIRunPhase {
		return true
	}
	var plan struct {
		Sides map[string]struct {
			Treated bool `json:"treated"`
		} `json:"sides"`
	}
	if json.Unmarshal(raw, &plan) != nil {
		return false
	}
	for _, side := range plan.Sides {
		if side.Treated {
			return true
		}
	}
	return false
}

package service

import (
	"strings"
	"time"

	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// shownResult is one completed result of a model on an exam, of one
// procedure phase, as the rule of which to show needs it.
type shownResult struct {
	// Provisional: made on a part of the exam (entity.ExamCoverage).
	Provisional bool
	// Best: the one study-service reports as the model's result.
	Best bool
	// CompletedAt as study-service writes it (RFC 3339).
	CompletedAt string
}

// resultToShow is the one rule of which completed result of a model stands
// as its result on an exam: a result made on the whole exam always comes
// before one made on a part of it; among those made on the whole exam the
// one study-service reports (its best-run rule), else the first listed
// (they are listed newest first); among those made on a part of the exam
// the newest, whatever study-service reports. The index of the one to show,
// -1 for none.
//
// A run a person chose stands before the rule (shownAmongListedRuns): api-pacs
// does not store the choice, study-service says it with the results.
//
// The work list and the AI Predictions page apply the same rule in SQL
// (InferenceQueryRepository.ListWorklistStudyStatuses,
// InferencePredictionsRepository.ListPredictionExecutions).
func resultToShow(results []shownResult) int {
	shown := -1
	for index, result := range results {
		if result.Provisional {
			continue
		}
		if result.Best {
			return index
		}
		if shown < 0 {
			shown = index
		}
	}
	if shown >= 0 {
		return shown
	}
	for index, result := range results {
		if shown < 0 || completedAfter(result.CompletedAt, results[shown].CompletedAt) {
			shown = index
		}
	}
	return shown
}

// completedAfter compares two completion times as times: as text they
// misorder across time zone offsets and fractions of a second. One that
// cannot be read is not after one that can; two that cannot compare as text.
func completedAfter(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	timeA, errA := time.Parse(time.RFC3339Nano, a)
	timeB, errB := time.Parse(time.RFC3339Nano, b)
	switch {
	case errA == nil && errB == nil:
		return timeA.After(timeB)
	case errA != nil && errB != nil:
		return a > b
	}
	return errA == nil
}

// shownAmongListedRuns returns the result to show among the one
// study-service reports and the runs it lists with it (resultToShow). When
// that is a listed run, it is returned with the list, as the reported one
// is: the reported one stays in the list, as any run. coverageOf says what
// a listed run was made on; samePhase tells whether it is a run of the
// result's phase (one of another phase never stands for it).
func shownAmongListedRuns(
	reported types.StudyServiceLatestResult,
	coverageOf func(types.StudyServiceLatestResult) *entity.ExamCoverage,
	samePhase func(types.StudyServiceLatestResult) bool,
) types.StudyServiceLatestResult {
	if reported.ChosenByPerson() {
		// A person's choice stands, one made on a part of the exam too: it
		// stays marked provisional.
		return reported
	}
	completedAt := func(result types.StudyServiceLatestResult) string {
		if result.CompletedAt == nil {
			return ""
		}
		return *result.CompletedAt
	}
	reportedJob := strings.TrimSpace(reported.JobID)
	candidates := []types.StudyServiceLatestResult{reported}
	results := []shownResult{{Provisional: coverageOf(reported).IsProvisional(), Best: true, CompletedAt: completedAt(reported)}}
	for _, listed := range reported.Runs {
		if job := strings.TrimSpace(listed.JobID); job == "" || job == reportedJob || !samePhase(listed) {
			continue
		}
		candidates = append(candidates, listed)
		results = append(results, shownResult{Provisional: coverageOf(listed).IsProvisional(), CompletedAt: completedAt(listed)})
	}
	chosen := resultToShow(results)
	if chosen <= 0 {
		return reported
	}
	shown := candidates[chosen]
	shown.ModelName, shown.Modality, shown.Status = reported.ModelName, reported.Modality, reported.Status
	if strings.TrimSpace(shown.RunPhase) == "" {
		shown.RunPhase = reported.RunPhase
	}
	shown.Runs = reported.Runs
	shown.SelectedBy, shown.Choice = reported.SelectedBy, nil
	return shown
}

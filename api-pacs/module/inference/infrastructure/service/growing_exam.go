package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/inference/infrastructure/service/types"
)

// A run someone asks for, without picking series, on an angiogram that is
// not whole here: during a procedure the PACS gets new videos while the
// first ones are already on this server. The run is made on what is stored,
// once the model has its own minimum of series (dicomUploadMin of its model
// info, at least one). Automatic runs still wait for the whole exam, and
// never reuse the result of such a run (study-service leaves the runs of a
// user out of its search for an earlier job).
//
// Angiograms only. Each of their videos is one image, stored whole or not at
// all, so an exam under way is an exam with fewer videos: one that arrives
// between this look and the reading is one video more. A series of many
// images (CT, MR, echo) could be read half stored: those exams must be whole.

// growingExamModality is the modality of the exams read while they grow.
const growingExamModality = "XA"

// While a retrieval is under way the run is refused, for the seconds it
// takes: its series come in no order (the videos after a stent before the
// one of the stent), and an old exam opened again would get a newer result
// from its first videos than the one of the whole exam.

// mayRunOnGrowingExam reports whether a refusal of the gate is one that a run
// without picked series can pass on the stored part of the exam. modality is
// the one asked for, "" when the request leaves it to the model.
func mayRunOnGrowingExam(refusal error, pickedSeries []string, modality string) bool {
	return refusal != nil && examCompleteGateEnabled() && len(pickedSeries) == 0 &&
		refusal.Error() == apiError.StudyNotCompleteLocally &&
		(modality == "" || strings.EqualFold(modality, growingExamModality))
}

// requireStoredVideos refuses a run on a growing angiogram that has fewer
// stored series than the model needs, with the code of the exam as it is now.
func (service *InferenceCommandService) requireStoredVideos(ctx context.Context, tenantID, studyInstanceUID string, minimum int) error {
	query, err := service.requestedExamQuery(tenantID, studyInstanceUID)
	if err != nil {
		return err
	}
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		return err
	}
	if decision.Complete { // the last image came since the first look
		return nil
	}
	stored := storedVideoSeries(facts)
	if partialExamEnabled() { // the run is sent with these alone (growingPartialExam)
		stored = len(modelSeriesOf(facts, []string{growingExamModality}).Complete)
	}
	if decision.Reason != examImagesMissing || stored < max(1, minimum) {
		return errors.New(examRefusal(decision))
	}
	log.Printf("[Exam gate] run asked on the stored part of an angiogram study=%s stored=%d announced=%d",
		logredact.UID(studyInstanceUID), stored, len(facts.SeriesFacts))
	return nil
}

// storedVideoSeries counts the angiogram series with an image stored.
func storedVideoSeries(facts orthancAPITypes.StudyStoredFacts) int {
	stored := 0
	for _, series := range facts.SeriesFacts {
		if series.Stored > 0 && strings.EqualFold(strings.TrimSpace(series.Modality), growingExamModality) {
			stored++
		}
	}
	return stored
}

// growingExamError keeps a refusal's code and wraps any other error, as for
// the first look at the exam.
func growingExamError(err error) error {
	if slices.Contains(types.ExamRefusalCodes, err.Error()) {
		return err
	}
	return fmt.Errorf("cannot verify local study before viewer run: %w", err)
}

// growingPartialExam records a run on a growing angiogram as one on a part
// of the exam, while such runs are recorded (partial_exam.go): it is sent
// with the wholly stored videos and its result is provisional. Nil while they
// are not, and when the exam became complete meanwhile.
func (service *InferenceCommandService) growingPartialExam(ctx context.Context, tenantID, studyInstanceUID string, minimum int) (*types.PartialExamDispatch, modelSeries, error) {
	if !partialExamEnabled() {
		return nil, modelSeries{}, nil
	}
	query, err := service.requestedExamQuery(tenantID, studyInstanceUID)
	if err != nil {
		return nil, modelSeries{}, err
	}
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil || decision.Complete {
		return nil, modelSeries{}, err
	}
	counts := modelSeriesOf(facts, []string{growingExamModality})
	if decision.Reason != examImagesMissing || len(counts.Complete) < max(1, minimum) {
		return nil, counts, errors.New(examRefusal(decision))
	}
	return &types.PartialExamDispatch{SeriesInstanceUIDs: counts.Complete, MinimumEligibleViews: max(1, minimum)}, counts, nil
}

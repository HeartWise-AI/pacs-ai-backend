package service

import (
	"context"
	"log"
	"slices"
	"strings"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
)

// A run someone asks for, without picking series, on an exam that is not
// whole here: during a procedure the PACS gets new series while the first
// ones are already on this server. The run is made on what is stored, once
// the model has its own minimum number of series (dicomUploadMin of its
// model info, at least one). It is the user's run and the user sees which
// series are here; automatic runs still wait for the whole exam.
//
// A series stored in part is never read: while one is, the run is refused
// as before. So is an exam that is being uploaded, that is not stored at
// all, or that cannot be compared with its PACS.

// growingExamRefusals: the refusals of an exam that lacks series.
var growingExamRefusals = []string{apiError.StudyNotCompleteLocally, apiError.StudyStillBeingRetrieved}

// storedSeriesOfGrowingExam counts the wholly stored series of the exam that
// a model of this modality can read ("" for any). False when a run cannot be
// made on the stored part of the exam.
func (service *InferenceCommandService) storedSeriesOfGrowingExam(ctx context.Context, tenantID, studyInstanceUID, modality string) (int, bool, error) {
	query, err := service.requestedExamQuery(tenantID, studyInstanceUID)
	if err != nil {
		return 0, false, err
	}
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		return 0, false, err
	}
	stored, usable := growingExamSeries(facts, modality)
	switch {
	case decision.Complete: // the last image came between the two looks
		return max(stored, facts.LocalSeries), true, nil
	case decision.Reason != examImagesMissing && decision.Reason != examMoveUnderWay:
		return 0, false, nil
	}
	if usable && stored > 0 {
		log.Printf("[Exam gate] run asked on the stored part of an exam study=%s stored=%d announced=%d",
			logredact.UID(studyInstanceUID), stored, len(facts.SeriesFacts))
	}
	return stored, usable, nil
}

// growingExamSeries counts the wholly stored series of the modality. Not
// usable while a series the model could be sent is stored in part, or may be
// a moment from now: one of several images that is being moved. A series of
// one image (a cine) is either here or not.
func growingExamSeries(facts orthancAPITypes.StudyStoredFacts, modality string) (stored int, usable bool) {
	for _, series := range facts.SeriesFacts {
		of := strings.TrimSpace(series.Modality)
		if modality != "" && of != "" && !strings.EqualFold(of, modality) {
			continue
		}
		switch {
		case series.Complete:
			stored++
		case series.Stored > 0:
			return 0, false
		case series.Moving && !(series.Counted && series.Announced == 1):
			return 0, false
		}
	}
	return stored, true
}

// mayRunOnGrowingExam reports whether a refusal of the gate is one that a run
// without picked series can pass on the stored part of the exam.
func mayRunOnGrowingExam(refusal error, pickedSeries []string) bool {
	return refusal != nil && examCompleteGateEnabled() && len(pickedSeries) == 0 && slices.Contains(growingExamRefusals, refusal.Error())
}

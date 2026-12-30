package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"

	"github.com/stretchr/testify/require"
)

// growingExam: an angiogram of which the first series are stored; the PACS has more.
func growingExam(stored, announced int, change func(*orthancAPITypes.StudyStoredFacts)) orthancAPITypes.StudyStoredFacts {
	facts := orthancAPITypes.StudyStoredFacts{
		PACSSource: true, Series: announced, AnnouncedSeries: announced, Announced: announced,
		Missing: announced - stored, LocalSeries: stored, LocalInstances: stored, Stable: true,
	}
	for index := 0; index < announced; index++ {
		series := orthancAPITypes.SeriesStoredFacts{SeriesInstanceUID: fmt.Sprintf("1.2.3.%d", index+1), Modality: "XA", Announced: 1, Counted: true}
		if index < stored {
			series.Stored, series.Complete = 1, true
		}
		facts.SeriesFacts = append(facts.SeriesFacts, series)
	}
	if change != nil {
		change(&facts)
	}
	return facts
}

func TestARunSomeoneAsksForOnAGrowingExam(t *testing.T) {
	moving := func(images int) func(*orthancAPITypes.StudyStoredFacts) {
		return func(facts *orthancAPITypes.StudyStoredFacts) {
			facts.MovesActive = true
			facts.SeriesFacts[len(facts.SeriesFacts)-1].Moving = true
			facts.SeriesFacts[len(facts.SeriesFacts)-1].Announced = images
		}
	}
	for name, test := range map[string]struct {
		facts    orthancAPITypes.StudyStoredFacts
		minimum  int
		modality string
		picked   []string
		refused  string
	}{
		"8 of 23, no minimum declared": {facts: growingExam(8, 23, nil)},
		"8 of 23, a minimum of 8":      {facts: growingExam(8, 23, nil), minimum: 8},
		"8 of 23, a minimum of 9":      {facts: growingExam(8, 23, nil), minimum: 9, refused: apiError.StudyNotCompleteLocally},
		"a retrieval is under way":     {facts: growingExam(8, 23, moving(1)), refused: apiError.StudyStillBeingRetrieved},
		"a model of another modality":  {facts: growingExam(8, 23, nil), modality: "US", refused: apiError.StudyNotCompleteLocally},
		"no video stored yet":          {facts: growingExam(0, 23, nil), refused: apiError.StudyNotAvailableLocally},
		"none stored of the model's modality": {facts: growingExam(8, 23, func(facts *orthancAPITypes.StudyStoredFacts) {
			for index := range facts.SeriesFacts {
				if facts.SeriesFacts[index].Complete {
					facts.SeriesFacts[index].Modality = "SR"
				}
			}
		}), refused: apiError.StudyNotCompleteLocally},
		"picked series that are not here": {facts: growingExam(8, 23, func(facts *orthancAPITypes.StudyStoredFacts) { facts.Picked = true }),
			picked: []string{"1.2.3.20"}, refused: apiError.StudyNotCompleteLocally},
		"an upload is under way": {facts: growingExam(8, 23, func(facts *orthancAPITypes.StudyStoredFacts) {
			facts.Upload = orthancAPITypes.UploadUnderWay
		}), refused: apiError.StudyStillBeingUploaded},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newViewerRunFixture(t)
			fixture.service.OrthancCommandServiceInterface = &gateOrthanc{facts: []orthancAPITypes.StudyStoredFacts{test.facts}}
			fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).info.DicomUploadMin = test.minimum
			if test.modality != "" {
				fixture.service.DockerInferenceAPIInterface.(*viewerModelInfoAPI).info.SupportedDicomModalities = []string{test.modality}
			}
			input := viewerRunInput()
			input.SeriesInstanceUIDs = test.picked

			_, err := fixture.service.CreateViewerModelRun(context.Background(), input)

			if test.refused != "" {
				require.EqualError(t, err, test.refused)
				require.Empty(t, fixture.plans)
				require.Empty(t, fixture.quota.reserved)
				return
			}
			require.NoError(t, err)
			select {
			case dispatched := <-fixture.dispatchCalls:
				require.Empty(t, dispatched.SeriesInstanceUIDs) // the server selects among the stored ones
			case <-time.After(5 * time.Second):
				t.Fatal("viewer run was not dispatched")
			}
		})
	}
}

func TestAnAutomaticRunStillWaitsForTheWholeExam(t *testing.T) {
	require.False(t, decideExamCompleteness(growingExam(8, 23, nil)).Complete)
}

package service

import (
	"context"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	orthancApplication "api-pacs/module/orthanc/application"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

// storedExamGate lets a test written before the exam completeness gate run
// with the gate on. Those tests describe the local store with a fake that
// only says whether the study is stored; the gate reads it through this
// adapter as what such a test means: a study the store holds is a complete
// exam at rest, one it does not hold is not stored, and a store that fails
// fails the gate.
func storedExamGate(store orthancAPITypes.OrthancAPIInterface) orthancApplication.OrthancCommandServiceInterface {
	return storedExamGateOrthanc{store: store}
}

type storedExamGateOrthanc struct {
	orthancApplication.OrthancCommandServiceInterface
	store orthancAPITypes.OrthancAPIInterface
}

func (orthanc storedExamGateOrthanc) StudyStoredFacts(ctx context.Context, data orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	resources, err := orthanc.store.FindLocalResources(ctx, orthancAPITypes.QueryLocalResourceRequest{
		Level:  "Study",
		Query:  orthancAPITypes.QueryLocalResource{StudyInstanceUID: data.StudyInstanceUID},
		Expand: true,
	})
	if err != nil && err.Error() != apiError.MissingRecord {
		return orthancAPITypes.StudyStoredFacts{}, err
	}
	if len(resources) == 0 {
		return orthancAPITypes.StudyStoredFacts{}, nil
	}
	return orthancAPITypes.StudyStoredFacts{LocalSeries: 1, LocalInstances: 1, Stable: true, Fingerprint: "1/1/"}, nil
}

// completeExamGate is for a test of what happens after the gate (a direct
// prediction, a job route): its exam is complete and at rest.
func completeExamGate() orthancApplication.OrthancCommandServiceInterface {
	return completeExamGateOrthanc{}
}

type completeExamGateOrthanc struct {
	orthancApplication.OrthancCommandServiceInterface
}

func (completeExamGateOrthanc) StudyStoredFacts(context.Context, orthancServiceTypes.StudyStoredFactsQuery) (orthancAPITypes.StudyStoredFacts, error) {
	return orthancAPITypes.StudyStoredFacts{LocalSeries: 1, LocalInstances: 1, Stable: true, Fingerprint: "1/1/"}, nil
}

package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

const archivePatient = "9990002"

func archiveAnswer(uid, date, modality, patient string) orthancAPITypes.QueryModalityStudyAnswersResponse {
	return orthancAPITypes.QueryModalityStudyAnswersResponse{
		StudyInstanceUID: uid, StudyDate: date, ModalitiesInStudy: modality, PatientID: patient,
		PatientName: "INVENTED^NAME", StudyDescription: "invented",
	}
}

func archiveService(state *realtimeWorklistE2EState, query *manualBootstrapOrthancQuery) *InferenceCommandService {
	store := &manualBootstrapOrthancAPI{err: errors.New(apiError.MissingRecord)}
	return &InferenceCommandService{
		InferenceQueryRepositoryInterface: state, InferenceCommandRepositoryInterface: state,
		InferenceProcessingRunRepositoryInterface: state,
		InferenceQuotaManagerInterface:            &recordingInferenceQuotaManager{},
		OrthancAPIInterface:                       store,
		OrthancCommandServiceInterface:            storedExamGate(store),
		OrthancQueryServiceInterface:              query,
	}
}

func listArchive(service *InferenceCommandService, patient string) (serviceTypes.PatientArchiveStudies, error) {
	return service.ListPatientArchiveStudies(context.Background(), serviceTypes.ListPatientArchiveStudies{
		TenantID: "tenant-a", PatientID: patient, UserID: "user-a",
	})
}

func startArchive(service *InferenceCommandService, uid string) (serviceTypes.CreateStudyProcessingRunResult, error) {
	return service.StartArchiveStudyRun(context.Background(), serviceTypes.StartArchiveStudyRun{
		TenantID: "tenant-a", PatientID: archivePatient, StudyInstanceUID: uid, UserID: "user-a",
	})
}

func TestArchiveListKeepsThePatientsStudiesNewestFirstAndLogsNoPatientNumber(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	query := &manualBootstrapOrthancQuery{studies: map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{
		"PACS_QUERY": {
			archiveAnswer("2.25.1", "20130102", "XA", archivePatient),
			archiveAnswer("2.25.2", "20140102", `US\SR`, "000"+archivePatient),
			archiveAnswer("2.25.3", "20150102", "CT", archivePatient),
			archiveAnswer("2.25.4", "20160102", "XA", "9990003"),
			archiveAnswer("2.25.1", "20130102", "XA", archivePatient),
		},
	}}

	archive, err := listArchive(archiveService(manualBootstrapState(), query), archivePatient)

	require.NoError(t, err)
	require.False(t, archive.Truncated)
	uids, runnable := []string{}, []bool{}
	for _, study := range archive.Studies {
		uids, runnable = append(uids, study.StudyInstanceUID), append(runnable, study.Runnable)
	}
	require.Equal(t, []string{"2.25.3", "2.25.2", "2.25.1"}, uids, "another patient's study never passes")
	require.Equal(t, []bool{false, true, true}, runnable, "no model reads the CT")
	require.Len(t, query.requests, 1, "one query for the one source of the tenant's jobs, none for viewer or foreign jobs")
	require.Equal(t, "tenant-a", query.requests[0].TenantID)
	require.Equal(t, "user-a", *query.requests[0].UserID, "the search is logged under the user")
	require.NotContains(t, logs.String(), archivePatient)
}

func TestArchiveListIsBounded(t *testing.T) {
	answers := make([]orthancAPITypes.QueryModalityStudyAnswersResponse, 0, maxArchiveStudies+1)
	for index := 0; index <= maxArchiveStudies; index++ {
		answers = append(answers, archiveAnswer(fmt.Sprintf("2.25.%d", index+1), "20130102", "XA", archivePatient))
	}
	service := archiveService(manualBootstrapState(), &manualBootstrapOrthancQuery{
		studies: map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{"PACS_QUERY": answers},
	})
	archive, err := listArchive(service, archivePatient)
	require.NoError(t, err)
	require.Len(t, archive.Studies, maxArchiveStudies)
	require.True(t, archive.Truncated)

	// The oldest one, that the list leaves out, can still be run.
	_, err = startArchive(service, fmt.Sprintf("2.25.%d", maxArchiveStudies+1))
	require.NoError(t, err)
}

func TestArchiveListRefusesAnInexactPatientBeforeAnyQuery(t *testing.T) {
	for _, patient := range []string{"", " ", "999*", "999?", `9990002\9990003`, " 9990002", "0", "000", "999\n"} {
		query := &manualBootstrapOrthancQuery{}
		_, err := listArchive(archiveService(manualBootstrapState(), query), patient)
		require.EqualError(t, err, apiError.InvalidPayload, "%q", patient)
		require.Empty(t, query.requests)
	}
}

func TestArchiveListNeverReadsAFailedSourceAsNoStudy(t *testing.T) {
	// FindModalityStudies answers no study with an empty list: every error is a failure.
	for _, cause := range []string{apiError.OrthancError, apiError.MissingRecord, apiError.ForbiddenAccess} {
		_, err := listArchive(archiveService(manualBootstrapState(), &manualBootstrapOrthancQuery{err: errors.New(cause)}), archivePatient)
		require.ErrorIs(t, err, ErrArchiveSearchFailed, cause)
	}
	state := manualBootstrapState()
	state.jobs = map[string]entity.InferenceIngestionJob{}
	_, err := listArchive(archiveService(state, &manualBootstrapOrthancQuery{}), archivePatient)
	require.EqualError(t, err, apiError.MissingConfiguration)
}

func TestArchiveRunQueuesTheRetrievalOfTheChosenStudy(t *testing.T) {
	state := manualBootstrapState()
	study := remoteXAStudy()
	study.PatientID = archivePatient
	service := archiveService(state, &manualBootstrapOrthancQuery{studies: map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{
		"PACS_QUERY": {study},
	}})

	result, err := startArchive(service, "1.2.3")

	require.NoError(t, err)
	require.Len(t, result.Executions, 2, "every current model for this kind of study")
	for _, candidate := range state.candidates {
		require.Equal(t, entity.InferenceIngestionCandidateStatusRetrievalQueued, candidate.Status)
	}
	_, err = startArchive(service, "1.2.3")
	require.EqualError(t, err, apiError.DuplicateRecord, "a second start while the first runs")
}

func TestArchiveRunRefusesAStudyThatIsNotThePatientsOrThatNoModelReads(t *testing.T) {
	other, unread := remoteXAStudy(), remoteXAStudy()
	other.PatientID = "9990003"
	unread.PatientID, unread.ModalitiesInStudy = archivePatient, "CT"
	for name, study := range map[string]orthancAPITypes.QueryModalityStudyAnswersResponse{"other patient": other, "no model": unread} {
		state := manualBootstrapState()
		_, err := startArchive(archiveService(state, &manualBootstrapOrthancQuery{
			studies: map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{"PACS_QUERY": {study}},
		}), "1.2.3")
		require.EqualError(t, err, apiError.MissingRecord, name)
		require.Empty(t, state.candidates, name)
	}
	_, err := startArchive(archiveService(manualBootstrapState(), &manualBootstrapOrthancQuery{}), "1.2.3/../4")
	require.EqualError(t, err, apiError.InvalidPayload)
}

type archiveEarlierRun struct {
	*realtimeWorklistE2EState
	phase entity.InferenceIngestionProcessingRunPhase
}

func (state archiveEarlierRun) SelectLatestStudyWideProcessingRun(context.Context, string, string) (entity.InferenceIngestionProcessingRun, error) {
	return entity.InferenceIngestionProcessingRun{Phase: state.phase}, nil
}

func TestArchiveRunNeverRepeatsAnEarlierRun(t *testing.T) {
	study := remoteXAStudy()
	study.PatientID = archivePatient
	for phase, want := range map[entity.InferenceIngestionProcessingRunPhase]string{
		entity.InferenceIngestionProcessingRunPhaseTerminal:   ErrArchiveStudyAlreadyRun.Error(),
		entity.InferenceIngestionProcessingRunPhaseProcessing: apiError.DuplicateRecord,
	} {
		state := manualBootstrapState()
		service := archiveService(state, &manualBootstrapOrthancQuery{
			studies: map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{"PACS_QUERY": {study}},
		})
		service.InferenceProcessingRunRepositoryInterface = archiveEarlierRun{state, phase}
		_, err := startArchive(service, "1.2.3")
		require.EqualError(t, err, want)
		require.Empty(t, state.candidates)
	}
}

func TestArchiveRunThatLosesTheRaceToAFinishedRunIsRefused(t *testing.T) {
	study := remoteXAStudy()
	study.PatientID = archivePatient
	state := manualBootstrapState()
	// The other start's run ended after this one's check (the double's
	// SelectLatestStudyWideProcessingRun sees no run) and before its plan.
	state.runs["other"] = entity.InferenceIngestionProcessingRun{
		ID: "other", TenantID: "tenant-a", StudyInstanceUID: "1.2.3", RunNumber: 1,
		Phase: entity.InferenceIngestionProcessingRunPhaseTerminal,
	}
	_, err := startArchive(archiveService(state, &manualBootstrapOrthancQuery{
		studies: map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{"PACS_QUERY": {study}},
	}), "1.2.3")
	require.EqualError(t, err, apiError.DuplicateRecord)
	require.Len(t, state.runs, 1)
}

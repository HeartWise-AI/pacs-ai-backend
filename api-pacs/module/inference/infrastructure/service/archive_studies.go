package service

import (
	"context"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
)

const (
	// maxArchiveStudies bounds one patient's list, the newest studies first.
	maxArchiveStudies = 200
	// maxArchivePatientIDLength is the length of a DICOM LO value.
	maxArchivePatientIDLength = 64
	// archiveSearchAuditWindow keeps the search's context alive for the log
	// entry that FindModalityStudies writes after it has answered.
	archiveSearchAuditWindow = 2 * time.Minute
	// archiveRunOrigin marks these runs in the AI usage log.
	archiveRunOrigin = "chat-archive"
)

// ErrArchiveStudyAlreadyRun: the study had a study-wide run before, whatever its
// outcome. A second one is a person's decision, taken in the viewer.
var ErrArchiveStudyAlreadyRun = errors.New("archive_study_already_run")

// ErrArchiveSearchFailed: a source could not be searched. Never "no study".
var ErrArchiveSearchFailed = errors.New("archive_search_failed")

// validArchivePatientID accepts one exact patient ID: C-FIND reads * and ? as
// wildcards and \ as a separator between values.
func validArchivePatientID(patientID string) bool {
	if patientID == "" || patientID != strings.TrimSpace(patientID) || len(patientID) > maxArchivePatientIDLength ||
		strings.Trim(patientID, "0") == "" {
		return false
	}
	for _, character := range patientID {
		if character < 0x20 || character == 0x7f || strings.ContainsRune(`*?\`, character) {
			return false
		}
	}
	return true
}

// sameArchivePatient compares patient IDs as study-service does: leading zeros
// do not count.
func sameArchivePatient(left, right string) bool {
	return strings.TrimLeft(strings.TrimSpace(left), "0") == strings.TrimLeft(strings.TrimSpace(right), "0")
}

// ListPatientArchiveStudies lists one patient's studies in the PACS sources of
// the tenant's running ingestion jobs. Every source must answer: a list with a
// source missing would read as "no other study". Errors and logs never hold the
// patient ID.
func (service *InferenceCommandService) ListPatientArchiveStudies(ctx context.Context, data types.ListPatientArchiveStudies) (types.PatientArchiveStudies, error) {
	studies, err := service.patientArchiveStudies(ctx, data)
	if err != nil {
		return types.PatientArchiveStudies{}, err
	}
	if len(studies) > maxArchiveStudies {
		return types.PatientArchiveStudies{Studies: studies[:maxArchiveStudies], Truncated: true}, nil
	}
	return types.PatientArchiveStudies{Studies: studies}, nil
}

// patientArchiveStudies is every study of the patient, the newest first.
func (service *InferenceCommandService) patientArchiveStudies(ctx context.Context, data types.ListPatientArchiveStudies) ([]types.ArchiveStudy, error) {
	tenantID, patientID := strings.TrimSpace(data.TenantID), data.PatientID
	if tenantID == "" || strings.TrimSpace(data.UserID) == "" || !validArchivePatientID(patientID) {
		return nil, errors.New(apiError.InvalidPayload)
	}
	if service.OrthancQueryServiceInterface == nil {
		return nil, ErrArchiveSearchFailed
	}
	jobs, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(&tenantID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return nil, errors.New(apiError.MissingConfiguration)
		}
		return nil, err
	}
	jobsBySource := make(map[string][]entity.InferenceIngestionJob)
	sources := make([]string, 0)
	for _, job := range jobs {
		source := strings.TrimSpace(job.DICOMModality)
		if job.TenantID != tenantID || job.Status != entity.InferenceIngestionJobStatusRunning ||
			source == "" || strings.EqualFold(source, viewerIngestionJobSource) {
			continue
		}
		if _, known := jobsBySource[source]; !known {
			sources = append(sources, source)
		}
		jobsBySource[source] = append(jobsBySource[source], job)
	}
	if len(sources) == 0 {
		return nil, errors.New(apiError.MissingConfiguration)
	}
	slices.Sort(sources)

	// The search is logged under the user after it has answered, with this
	// context: the end of the request must not cancel that entry.
	searchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	time.AfterFunc(archiveSearchAuditWindow, cancel)

	userID := data.UserID
	index := make(map[string]int)
	found := make([]types.ArchiveStudy, 0)
	for _, source := range sources {
		if ctx.Err() != nil { // the caller left: no more queries on the archive
			return nil, ErrArchiveSearchFailed
		}
		studies, _, findErr := service.OrthancQueryServiceInterface.FindModalityStudies(searchCtx, orthancServiceTypes.FindModalityStudies{
			TenantID: tenantID, ModalityID: source, PatientID: patientID, UserID: &userID,
		})
		if findErr != nil {
			log.Printf("[Archive] search failed tenant_id=%s source=%s", tenantID, source)
			return nil, ErrArchiveSearchFailed
		}
		for _, study := range studies {
			studyInstanceUID := strings.TrimSpace(study.StudyInstanceUID)
			// A PACS may ignore a key it does not support: only this patient's studies pass.
			if !inputlimits.ValidDICOMUID(studyInstanceUID) || !sameArchivePatient(study.PatientID, patientID) {
				continue
			}
			modalities := parseCandidateModalities(nonEmptyStringPointer(strings.TrimSpace(study.ModalitiesInStudy)))
			modalitySet := make(map[string]struct{}, len(modalities))
			for _, modality := range modalities {
				modalitySet[modality] = struct{}{}
			}
			runnable := slices.ContainsFunc(jobsBySource[source], func(job entity.InferenceIngestionJob) bool {
				return ingestionJobSupportsStudyModality(job, modalitySet)
			})
			if position, known := index[studyInstanceUID]; known {
				found[position].Runnable = found[position].Runnable || runnable
				continue
			}
			index[studyInstanceUID] = len(found)
			found = append(found, types.ArchiveStudy{
				StudyInstanceUID: studyInstanceUID,
				StudyDate:        strings.TrimSpace(study.StudyDate),
				StudyTime:        strings.TrimSpace(study.StudyTime),
				StudyDescription: strings.TrimSpace(study.StudyDescription),
				Modalities:       modalities,
				Runnable:         runnable,
			})
		}
	}
	slices.SortStableFunc(found, func(left, right types.ArchiveStudy) int {
		return strings.Compare(right.StudyDate+right.StudyTime, left.StudyDate+left.StudyTime)
	})
	log.Printf("[Archive] searched tenant_id=%s user_id=%s sources=%d studies=%d", tenantID, userID, len(sources), len(found))
	return found, nil
}

// StartArchiveStudyRun retrieves one study of the patient and runs the site's
// models on it: the manual study run of the viewer, for a study that never had
// one.
func (service *InferenceCommandService) StartArchiveStudyRun(ctx context.Context, data types.StartArchiveStudyRun) (types.CreateStudyProcessingRunResult, error) {
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	if !inputlimits.ValidDICOMUID(studyInstanceUID) {
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}
	studies, err := service.patientArchiveStudies(ctx, types.ListPatientArchiveStudies{
		TenantID: data.TenantID, PatientID: data.PatientID, UserID: data.UserID,
	})
	if err != nil {
		return types.CreateStudyProcessingRunResult{}, err
	}
	if !slices.ContainsFunc(studies, func(study types.ArchiveStudy) bool {
		return study.StudyInstanceUID == studyInstanceUID && study.Runnable
	}) {
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.MissingRecord)
	}

	tenantID, userID := strings.TrimSpace(data.TenantID), data.UserID
	latest, err := service.InferenceProcessingRunRepositoryInterface.SelectLatestStudyWideProcessingRun(ctx, tenantID, studyInstanceUID)
	switch {
	case err == nil && latest.Phase == entity.InferenceIngestionProcessingRunPhaseTerminal:
		return types.CreateStudyProcessingRunResult{}, ErrArchiveStudyAlreadyRun
	case err == nil:
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.DuplicateRecord)
	case err.Error() != apiError.MissingRecord:
		return types.CreateStudyProcessingRunResult{}, err
	}
	return service.CreateManualStudyProcessingRun(ctx, types.CreateStudyProcessingRun{
		TenantID: tenantID, StudyInstanceUID: studyInstanceUID, UserID: &userID, RunOrigin: archiveRunOrigin,
		FirstRunOnly: true, // two starts at once: the study's lock lets one through
	})
}

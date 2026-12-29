package types

import (
	"context"
	"time"

	"api-pacs/internal/inputlimits"
)

// OrthancAPIInterface list of implementable methods for orthanc api
type OrthancAPIInterface interface {
	// DeleteDICOMModality deletes a DICOM modality
	DeleteDICOMModality(ctx context.Context, modalityID string) error
	// DeleteLocalResources deletes local resources
	DeleteLocalResources(ctx context.Context, request DeleteLocalResourcesRequest) error
	// DownloadDICOM downloads a DICOM file
	DownloadDICOM(ctx context.Context, queryID string) ([]byte, error)
	// FindLocalResources finds local resources
	FindLocalResources(ctx context.Context, request QueryLocalResourceRequest) ([]GetLocalResourceResponse, error)
	// FindLocalSOPInstance finds local SOP instances
	FindLocalSOPInstance(ctx context.Context, sopInstanceUID string) ([]string, error)
	// FindModalitySeriesByStudy finds modality series by study
	FindModalitySeriesByStudy(ctx context.Context, modalityID, localAET, studyInstanceUID string) ([]QueryModalitySeriesAnswersResponse, error)
	// StudyStoredFacts compares the stored copy of a study with what a
	// modality announces for it, series by series; an empty modalityID reads
	// the local store only
	StudyStoredFacts(ctx context.Context, modalityID, localAET, studyInstanceUID string) (StudyStoredFacts, error)
	// FindModalityStudies finds modality studies
	FindModalityStudies(ctx context.Context, modalityID string, request QueryModalitiesRequest) ([]QueryModalityStudyAnswersResponse, string, error)
	// GetJobInfo gets job info
	GetJobInfo(ctx context.Context, jobID string) (GetJobResponse, error)
	// GetDICOMWebSeriesInstances gets DICOM web series instances, refusing a series of more than maxInstances
	GetDICOMWebSeriesInstances(ctx context.Context, studyInstanceUID, seriesInstanceUID string, maxInstances int) ([]map[string]interface{}, error)
	// ListDICOMModalities lists DICOM modalities
	ListDICOMModalities(ctx context.Context) (map[string]ListDICOMModalitiesResponse, error)
	// RetrieveModalityStudy retrieves modality study
	RetrieveModalityStudy(ctx context.Context, queryID string, answerIndex uint, request RetrieveQueryModalityAnswerRequest) (QueryModalityResponse, error)
	// RetrieveModalityStudyBySeries retrieves a study with one C-MOVE per series,
	// first series first; interactive when someone is waiting in the viewer
	RetrieveModalityStudyBySeries(ctx context.Context, modalityID, localAet, studyInstanceUID string, interactive bool) ([]QueryModalityResponse, error)
	// RetrieveDICOMWebInstanceFile retrieves DICOM web instance file within budget
	RetrieveDICOMWebInstanceFile(ctx context.Context, studyInstanceUID, seriesInstanceUID, sopInstanceUID string, budget inputlimits.ReadBudget) ([]byte, error)
	// RetrieveDICOMWebInstanceMetadata retrieves DICOM web instance metadata within budget
	RetrieveDICOMWebInstanceMetadata(ctx context.Context, studyInstanceUID, seriesInstanceUID, sopInstanceUID string, budget inputlimits.ReadBudget) ([]map[string]interface{}, error)
	// StraightDICOMStoreSCU straight DICOM store SCU
	StraightDICOMStoreSCU(ctx context.Context, modalityID string, dicomInstances []byte) (StraightDICOMStoreSCUResponse, error)
	// TriggerDICOMEchoSCU trigger dicom C-ECHO SCU
	TriggerDICOMEchoSCU(ctx context.Context, modalityID string) error
	// UpdateDICOMModality updates a DICOM modality
	UpdateDICOMModality(ctx context.Context, modalityID string, request UpdateDICOMModalityRequest) error
	// UploadDICOMInstances uploads DICOM instances
	UploadDICOMInstances(ctx context.Context, dicomInstances []byte) (UploadDICOMInstancesResponse, error)
	// UploadDICOMInstanceToStudy uploads one DICOM instance that Orthanc stores only if it belongs to the study
	UploadDICOMInstanceToStudy(ctx context.Context, studyInstanceUID string, dicomInstance []byte) (UploadDICOMInstancesResponse, error)
}

// StudyStoredFacts is what is known about the stored copy of a study when
// someone must decide whether every image of it has arrived.
type StudyStoredFacts struct {
	// PACSSource is false when no modality was asked, or the modality asked
	// does not list the study: the counts below then describe nothing.
	PACSSource bool
	// Series the modality announces; Missing those of them stored with fewer
	// images than announced, or not stored at all; Uncounted those stored for
	// which the modality gave no image count.
	Series, Missing, Uncounted int
	// What the local store holds of the study.
	LocalSeries, LocalInstances int
	// LastUpdate is when the local store last received an image of the
	// study; zero when it does not say.
	LastUpdate time.Time
	// MovesActive: a move of a series of the study, sent or waiting, started
	// by the viewer or in the background, has no final state yet.
	MovesActive bool
}

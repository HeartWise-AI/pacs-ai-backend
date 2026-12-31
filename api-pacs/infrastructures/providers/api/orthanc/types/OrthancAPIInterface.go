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
	// StudyStoredFacts compares the stored copy of a study with what the
	// modalities given announce for it, series by series; with no modality
	// it reads the local store only. Only the local store failing is an error
	// With series given, only those series are described
	StudyStoredFacts(ctx context.Context, modalityIDs []string, localAET, studyInstanceUID string, seriesInstanceUIDs []string) (StudyStoredFacts, error)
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
	// PACSSource: at least one modality asked lists the study. False, the
	// counts below describe nothing.
	PACSSource bool
	// SourceUnanswered: no modality asked lists the study and at least one
	// could not answer, so whether a PACS has it is not known.
	SourceUnanswered bool
	// Series the modalities require: those announced with at least one image,
	// or with no image count. Missing: those of them not stored, or stored
	// with fewer images than announced. Uncounted: those stored for which no
	// image count was given. Announced: the images announced, all series.
	Series, Missing, Uncounted, Announced int
	// AnnouncedSeries counts every series the modalities announce, those
	// announced with no image included.
	AnnouncedSeries int
	// Picked: the facts describe the series someone picked, not the study.
	Picked bool
	// What the local store holds of the study.
	LocalSeries, LocalInstances int
	// Stable: the store itself says no stored series of the study received
	// an image lately (Orthanc's IsStable). False when it does not say.
	Stable bool
	// ShortVerified: some series hold fewer images than announced, and
	// every PACS that announces them, asked image by image, lists no image
	// of them that is not stored. An empty or failed answer leaves it false.
	ShortVerified bool
	// SeriesFacts describes each required series (those counted in Series).
	SeriesFacts []SeriesStoredFacts
	// IncompleteAnnounced and IncompleteStored: the images announced and
	// stored of the counted series that are not complete.
	IncompleteAnnounced, IncompleteStored int
	// MovesActive: a move of a series of the study, sent or waiting, started
	// by the viewer or in the background, has no final state yet.
	MovesActive bool
	// FollowUps is when series that came late were fetched in the last day,
	// after the exam had rested, and LastFollowUp the highest number of these;
	// FollowUpsWhileGrowing is how many times they were while it still grew
	// (follow_up_moves.go).
	FollowUps             []time.Time
	LastFollowUp          int
	FollowUpsWhileGrowing int
	// Upload is set by the service that knows uploads: UploadFinished for a
	// finished upload of the asking tenant, UploadUnderWay while an upload
	// of the study is receiving images or being deleted, UploadSettling for
	// the tenant's upload whose last request ended a moment ago (another
	// may follow).
	Upload StudyUploadState
}

// SeriesStoredFacts is one required series of a study against the store.
type SeriesStoredFacts struct {
	SeriesInstanceUID string
	// Modality as the PACS announces it, or as stored; may be empty.
	Modality string
	// Announced images (the highest count given), when Counted.
	Announced int
	Counted   bool
	Stored    int
	// Moving: a move of the series has no final state yet.
	Moving bool
	// Complete: proven wholly stored, and not moving. Stored with at least
	// the announced count, or holding every image its PACS lists
	// (ShortVerified's rule, for this series). A series with no count, one
	// stored in part whose PACS gave no list, and one being moved are not
	// complete.
	Complete bool
}

// StudyUploadState is what an open upload means for the stored copy of a study.
type StudyUploadState string

// States of StudyStoredFacts.Upload.
const (
	UploadNone     StudyUploadState = ""
	UploadFinished StudyUploadState = "finished"
	UploadUnderWay StudyUploadState = "under_way"
	UploadSettling StudyUploadState = "settling"
)

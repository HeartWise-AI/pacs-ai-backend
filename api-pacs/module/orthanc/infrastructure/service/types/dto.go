package types

type FindModalityStudies struct {
	TenantID                      string
	ModalityID                    string
	AccessionNumber               string
	InstitutionName               string
	ModalitiesInStudy             string
	NumberOfStudyRelatedSeries    string
	NumberOfStudyRelatedInstances string
	PatientBirthDate              string
	PatientID                     string
	PatientName                   string
	PatientSex                    string
	ReferringPhysicianName        string
	RequestingPhysician           string
	StudyDate                     string
	StudyDescription              string
	StudyID                       string
	StudyInstanceUID              string
	StudyTime                     string
	UserID                       *string
}

type ListDICOMModalityResult struct {
	AET                 string
	AllowEcho           bool
	AllowFind           bool
	AllowFindWorklist   bool
	AllowGet            bool
	AllowMove           bool
	AllowStore          bool
	AllowTranscoding    bool
	Host                string
	Port                uint
	Timeout             uint
	UseDicomTLS         bool
	TargetCFindEnabled  bool
	TargetCMoveEnabled  bool
	TargetCStoreEnabled bool
}

type RetrieveModalityStudyBySeries struct {
	TenantID         string
	ModalityID       string
	StudyInstanceUID string
	ModalityType     string
	UserID           *string
}

// StudyStoredFactsQuery asks what is stored of a study, compared with the
// tenant's modalities given.
type StudyStoredFactsQuery struct {
	TenantID         string
	StudyInstanceUID string
	// ModalityIDs are the modalities the study may have come from.
	ModalityIDs []string
	// SeriesInstanceUIDs, when given, limit the question to those series.
	SeriesInstanceUIDs []string
	// UploadStandsAlone: a finished upload of the tenant is taken as it is,
	// without asking any modality (someone asked to run on what they uploaded).
	UploadStandsAlone bool
}

// StoreStudyCustomSeries asks to C-STORE one registered model-run report.
// Identity, study and PDF come from the report registered for ExecutionID,
// never from the request.
type StoreStudyCustomSeries struct {
	TenantID    string
	UserID      string
	ModalityID  string
	ExecutionID string
}

type UpdateDICOMModality struct {
	TenantID      string
	ModalityID    string
	AET           string
	Host          string
	Port          uint
	UseDicomTLS   bool
	CFindEnabled  bool
	CMoveEnabled  bool
	CStoreEnabled bool
}

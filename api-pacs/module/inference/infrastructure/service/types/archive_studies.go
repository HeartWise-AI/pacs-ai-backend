package types

// ListPatientArchiveStudies asks for one patient's studies in the PACS.
type ListPatientArchiveStudies struct {
	TenantID  string
	PatientID string
	UserID    string
}

// ArchiveStudy is one study of the PACS, without patient identity.
type ArchiveStudy struct {
	StudyInstanceUID string
	StudyDate        string
	StudyTime        string
	StudyDescription string
	Modalities       []string
	// Runnable: a running ingestion job of its source reads one of its modalities.
	Runnable bool
}

// PatientArchiveStudies lists the newest studies first. Truncated: there are more.
type PatientArchiveStudies struct {
	Studies   []ArchiveStudy
	Truncated bool
}

// StartArchiveStudyRun asks to retrieve one study of a patient and run the site's models.
type StartArchiveStudyRun struct {
	TenantID         string
	PatientID        string
	StudyInstanceUID string
	UserID           string
}

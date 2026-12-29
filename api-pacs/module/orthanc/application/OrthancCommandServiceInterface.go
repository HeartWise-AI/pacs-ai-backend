package application

import (
	"context"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	"api-pacs/module/orthanc/infrastructure/service/types"
)

// OrthancCommandServiceInterface holds the implementable methods for the Orthanc command service
type OrthancCommandServiceInterface interface {
	// ClearLocalStudiesCache clear local studies cache
	ClearLocalStudiesCache(ctx context.Context) error
	// RemoveDICOMModality remove dicom modality
	RemoveDICOMModality(ctx context.Context, tenantID string, modalityID string) error
	// RestrictDICOMModalityRights restrict every Orthanc modality to inbound C-STORE and C-ECHO
	RestrictDICOMModalityRights(ctx context.Context) error
	// RetrieveModalityStudyBySeries retrieve modality study by series
	RetrieveModalityStudyBySeries(ctx context.Context, data types.RetrieveModalityStudyBySeries) ([]orthancAPITypes.QueryModalityResponse, error)
	// StudyStoredFacts compares the stored copy of a study with the tenant's
	// modality, series by series; without a modality, or for an uploaded
	// study, it reads the local store only
	StudyStoredFacts(ctx context.Context, data types.RetrieveModalityStudyBySeries) (orthancAPITypes.StudyStoredFacts, error)
	// StoreStudyCustomSeries store study custom series
	StoreStudyCustomSeries(ctx context.Context, data types.StoreStudyCustomSeries) error
	// TriggerDICOMEchoSCU trigger dicom echo scu
	TriggerDICOMEchoSCU(ctx context.Context, tenantID, modalityID string) error
	// UpdateDICOMModality update dicom modality
	UpdateDICOMModality(ctx context.Context, data types.UpdateDICOMModality) error
}

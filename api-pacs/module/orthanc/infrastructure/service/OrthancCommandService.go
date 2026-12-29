package service

import (
	"context"
	"errors"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	hashUtils "api-pacs/internal/hash"
	elasticsearchApplication "api-pacs/module/elasticsearch/application"
	elasticsearchTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	repositoryTypes "api-pacs/module/orthanc/infrastructure/repository/types"
	"api-pacs/module/orthanc/infrastructure/service/types"
	tenantApplication "api-pacs/module/tenant/application"
	userApplication "api-pacs/module/user/application"
)

// OrthancCommandService handles the Orthanc command service logic
type OrthancCommandService struct {
	repository.OrthancCommandRepositoryInterface
	repository.OrthancQueryRepositoryInterface
	repository.OrthancTenantStudyRepositoryInterface
	orthancAPITypes.OrthancAPIInterface
	tenantApplication.TenantQueryServiceInterface
	elasticsearchApplication.ElasticsearchCommandServiceInterface
	userApplication.UserQueryServiceInterface
	// StoreBackReports looks up the model-run report a store-back may send.
	// Nil refuses every store-back.
	StoreBackReports StoreBackReportSource
	// LiveUploads names the studies users uploaded that are still kept: the
	// local cache purge leaves them to the upload retention job. Nil skips
	// the purge, so an upload is never deleted early.
	LiveUploads LiveUploadSource
	// MedLog logs a Write to Study as the user's acceptance of the result in
	// the AI usage log. Nil logs nothing.
	MedLog StoreBackAcceptanceRecorder
}

// LiveUploadSource returns the open uploads of the studies, any tenant.
type LiveUploadSource interface {
	SelectOpenUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error)
	SelectPrivateUploads(ctx context.Context, studyInstanceUIDs []string) ([]entity.StudyUpload, error)
}

const (
	customSeriesInstanceUIDHashFormat string = "%s:%s:%s" // <tenant_id>:<series_instance_uids_asc_order>:<model_name>_<model_version>
	customSOPInstanceUIDHashFormat    string = "%s:%s"    // <tenant_id>:<derived_series_instance_uid>
)

// modalityWrites serializes writes to Orthanc's modality table so that
// RestrictDICOMModalityRights never rewrites a modality from a stale listing.
var modalityWrites sync.Mutex

// inboundDICOMModality is what a remote PACS may do on Orthanc's DICOM port:
// C-STORE studies into it and C-ECHO it. C-FIND and C-MOVE that Orthanc
// issues to the PACS do not depend on these flags.
func inboundDICOMModality(aet, host string, port uint, useDicomTLS bool) orthancAPITypes.UpdateDICOMModalityRequest {
	return orthancAPITypes.UpdateDICOMModalityRequest{
		AET:                    aet,
		AllowEcho:              true,
		AllowFind:              false,
		AllowFindWorklist:      false,
		AllowGet:               false,
		AllowMove:              false,
		AllowStorageCommitment: false,
		AllowStore:             true,
		AllowTranscoding:       true,
		Host:                   host,
		Port:                   port,
		UseDicomTLS:            useDicomTLS,
	}
}

// ClearLocalStudiesCache clear local studies cache
func (service *OrthancCommandService) ClearLocalStudiesCache(ctx context.Context) error {
	// get all local studies
	if service.LiveUploads == nil {
		return errors.New("local studies cache purge has no upload source")
	}
	localResources, err := service.OrthancAPIInterface.FindLocalResources(ctx, orthancAPITypes.QueryLocalResourceRequest{
		Level:         "Study",
		Expand:        true,
		RequestedTags: []string{"StudyInstanceUID"},
	})
	if err != nil {
		log.Println(err)
		return err
	}

	var expiredResources []string

	// get local cache expiration config
	localCacheExpiration, err := strconv.Atoi(os.Getenv("ORTHANC_LOCAL_CACHE_EXPIRATION_IN_HOURS"))
	if err != nil || localCacheExpiration <= 0 {
		// override to 24h if invalid or <=0
		log.Println("[Cache] invalid cache expiration config, using default 24h")
		localCacheExpiration = 24
	}

	// Uploads are kept UPLOAD_RETENTION_DAYS by the upload retention job,
	// not the cache expiration: they have no PACS to be retrieved from again.
	studyInstanceUIDs := make([]string, 0, len(localResources))
	for _, resource := range localResources {
		if uid := resource.RequestedTags["StudyInstanceUID"]; uid != "" {
			studyInstanceUIDs = append(studyInstanceUIDs, uid)
		}
	}
	liveUploads, err := service.LiveUploads.SelectOpenUploads(ctx, studyInstanceUIDs)
	if err != nil {
		log.Println(err)
		return err
	}
	uploaded := make(map[string]bool, len(liveUploads))
	for _, upload := range liveUploads {
		uploaded[upload.StudyInstanceUID] = true
	}

	for _, resource := range localResources {
		uid := resource.RequestedTags["StudyInstanceUID"]
		if uid == "" || uploaded[uid] {
			continue
		}
		lastUpdateTime, err := time.Parse("20060102T150405", resource.LastUpdate)
		if err != nil {
			log.Println(err)
			return err
		}

		// check if last update time is more than local cache expiration
		expirationTime := lastUpdateTime.Add(time.Hour * time.Duration(localCacheExpiration))

		// if true, include the resource for bulk delete
		if time.Now().After(expirationTime) {
			expiredResources = append(expiredResources, resource.ID)
		}
	}

	if len(expiredResources) > 0 {
		err := service.OrthancAPIInterface.DeleteLocalResources(ctx, orthancAPITypes.DeleteLocalResourcesRequest{
			Resources: expiredResources,
		})
		if err != nil {
			log.Println(err)
			return err
		}

		log.Println("[Cache] deleted resources:", expiredResources)
	}

	return nil
}

// RestrictDICOMModalityRights rewrites every modality registered in Orthanc
// that still allows more than inbound C-STORE and C-ECHO, such as those saved
// before UpdateDICOMModality narrowed its rights.
func (service *OrthancCommandService) RestrictDICOMModalityRights(ctx context.Context) error {
	modalityWrites.Lock()
	defer modalityWrites.Unlock()

	modalities, err := service.OrthancAPIInterface.ListDICOMModalities(ctx)
	if err != nil {
		return err
	}

	for modalityID, modality := range modalities {
		if !modality.AllowFind && !modality.AllowFindWorklist && !modality.AllowGet && !modality.AllowMove &&
			!modality.AllowNAction && !modality.AllowEventReport {
			continue
		}

		err := service.OrthancAPIInterface.UpdateDICOMModality(ctx, modalityID, inboundDICOMModality(modality.AET, modality.Host, modality.Port, modality.UseDicomTLS))
		if err != nil {
			return err
		}
		log.Println("[Modalities] restricted to inbound C-STORE and C-ECHO:", modalityID)
	}

	return nil
}

// RemoveDICOMModality remove dicom modality
func (service *OrthancCommandService) RemoveDICOMModality(ctx context.Context, tenantID string, modalityID string) error {
	dicomModality, err := authorizeDICOMModality(ctx, service.OrthancCommandRepositoryInterface, tenantID, modalityID)
	if err != nil {
		return err
	}

	modalityWrites.Lock()
	err = service.OrthancAPIInterface.DeleteDICOMModality(ctx, dicomModality.ModalityID)
	modalityWrites.Unlock()
	if err != nil {
		log.Println(err)
		return err
	}

	// delete dicom modality in database
	err = service.OrthancCommandRepositoryInterface.DeleteDICOMModality(ctx, dicomModality.TenantID, dicomModality.ModalityID)
	if err != nil {
		log.Println(err)
		return err
	}

	return nil
}

// StudyStoredFacts gathers what decides whether every image of a study has
// arrived (see the provider). The modality is the tenant's own. A study a
// user uploaded is never asked of a modality, and neither is a study with no
// modality given: both are read from the local store only.
func (service *OrthancCommandService) StudyStoredFacts(ctx context.Context, data types.RetrieveModalityStudyBySeries) (orthancAPITypes.StudyStoredFacts, error) {
	modalityID := strings.TrimSpace(data.ModalityID)
	if modalityID != "" {
		uploaded, err := service.wasUploaded(ctx, data.StudyInstanceUID)
		if err != nil {
			return orthancAPITypes.StudyStoredFacts{}, errors.New(apiError.DatabaseError)
		}
		if uploaded {
			modalityID = ""
		}
	}
	if modalityID != "" {
		dicomModality, err := authorizeDICOMModality(ctx, service.OrthancCommandRepositoryInterface, data.TenantID, modalityID)
		if err != nil {
			return orthancAPITypes.StudyStoredFacts{}, err
		}
		modalityID = dicomModality.ModalityID
	}
	return service.OrthancAPIInterface.StudyStoredFacts(ctx, modalityID, os.Getenv("ORTHANC_AET"), data.StudyInstanceUID)
}

// RetrieveModalityStudyBySeries retrieve modality study by series
func (service *OrthancCommandService) RetrieveModalityStudyBySeries(ctx context.Context, data types.RetrieveModalityStudyBySeries) ([]orthancAPITypes.QueryModalityResponse, error) {
	// Only what the local store lacks is moved: series that are not stored,
	// and the missing images of partly stored ones. Nothing missing answers
	// DuplicateRecord, as an up-to-date local copy did before.
	// Every modality, ultrasound included, is retrieved series by series:
	// one C-MOVE per series, first series first, a few at a time. Ultrasound
	// used one C-MOVE per image, which opened up to one association per image
	// against the PACS and got refused under load.
	// Someone waiting in the viewer (a user ID) goes before automatic ingestion.
	dicomModality, err := authorizeDICOMModality(ctx, service.OrthancCommandRepositoryInterface, data.TenantID, data.ModalityID)
	if err != nil {
		return nil, err
	}
	if !dicomModality.CMoveEnabled {
		return nil, errors.New(apiError.ForbiddenAccess)
	}
	data.ModalityID = dicomModality.ModalityID

	// A study someone uploaded may be on its way out of Orthanc: nothing is
	// moved before the tenant owns it, which keeps it, and any deletion under
	// way is over.
	uploaded, err := service.wasUploaded(ctx, data.StudyInstanceUID)
	if err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	if uploaded {
		// Only a modality that has the study makes it the tenant's.
		if _, err := service.OrthancAPIInterface.FindModalitySeriesByStudy(ctx, data.ModalityID, os.Getenv("ORTHANC_AET"), data.StudyInstanceUID); err != nil {
			log.Println(err)
			return nil, err
		}
		if err := service.recordTenantStudy(ctx, data.TenantID, data.StudyInstanceUID); err != nil {
			return nil, err
		}
		if err := service.waitForPurge(ctx, data.StudyInstanceUID); err != nil {
			return nil, err
		}
	}

	res, err := service.OrthancAPIInterface.RetrieveModalityStudyBySeries(ctx, data.ModalityID, os.Getenv("ORTHANC_AET"), data.StudyInstanceUID, data.UserID != nil)
	if err != nil && err.Error() != apiError.DuplicateRecord {
		log.Println(err)
		return nil, err
	}

	// The modality has the study and the tenant moves from it, so the tenant
	// may read it from the shared Orthanc.
	if recordErr := service.recordTenantStudy(ctx, data.TenantID, data.StudyInstanceUID); recordErr != nil {
		return nil, recordErr
	}
	if err != nil {
		return nil, err // halt and proceed: the local copy is complete
	}

	// logs to elasticsearch
	if data.UserID != nil {
		go func() {
			user, err := service.UserQueryServiceInterface.GetTenantUserByID(ctx, data.TenantID, *data.UserID)
			if err != nil {
				log.Println(err)
				return
			}

			tenant, err := service.TenantQueryServiceInterface.GetTenantByID(ctx, data.TenantID)
			if err != nil {
				log.Println(err)
				return
			}

			_, err = service.ElasticsearchCommandServiceInterface.CreateRetrieveStudyLog(ctx, elasticsearchTypes.CreateRetrieveStudyLog{
				TenantID:         data.TenantID,
				TenantName:       tenant.Name,
				ModalityID:       data.ModalityID,
				UserID:           *data.UserID,
				Email:            user.Email,
				Name:             user.Name,
				StudyInstanceUID: data.StudyInstanceUID,
			})
			if err != nil {
				log.Println(err)
				return
			}
		}()
	}

	return res, nil
}

func (service *OrthancCommandService) recordTenantStudy(ctx context.Context, tenantID, studyInstanceUID string) error {
	if service.OrthancTenantStudyRepositoryInterface == nil {
		return nil
	}
	if err := service.OrthancTenantStudyRepositoryInterface.InsertTenantStudy(ctx, tenantID, studyInstanceUID); err != nil {
		return errors.New(apiError.DatabaseError)
	}
	return nil
}

func (service *OrthancCommandService) wasUploaded(ctx context.Context, studyInstanceUID string) (bool, error) {
	if service.LiveUploads == nil {
		return false, nil
	}
	uploads, err := service.LiveUploads.SelectPrivateUploads(ctx, []string{studyInstanceUID})
	return len(uploads) > 0, err
}

// purgePoll is how often a retrieve looks whether a purge ended. It waits
// purgeWait for one, then asks to be tried again.
const purgePoll = 200 * time.Millisecond

var purgeWait = 20 * time.Second

// waitForPurge returns once no upload of the study is being purged. Call it
// after recording the tenant as owner: a purge that starts, or is resumed, later
// sees the owner and keeps the study. One past its lease was
// interrupted and deletes nothing any more. It fails when a purge outlasts
// purgeWait: the study may still be being deleted.
func (service *OrthancCommandService) waitForPurge(ctx context.Context, studyInstanceUID string) error {
	for deadline := time.Now().Add(purgeWait); ; {
		uploads, err := service.LiveUploads.SelectPrivateUploads(ctx, []string{studyInstanceUID})
		if err != nil {
			log.Println("[study-uploads] cannot check for a purge of a retrieved study:", err)
			return errors.New(apiError.DatabaseError)
		}
		now := time.Now()
		if !slices.ContainsFunc(uploads, func(upload entity.StudyUpload) bool { return upload.Deleting(now) }) {
			return nil
		}
		if now.After(deadline) {
			log.Println("[study-uploads] uploaded images of a retrieved study are still being deleted, retrieve again later")
			return errors.New(apiError.OrthancError)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(purgePoll):
		}
	}
}

// TriggerDICOMEchoSCU trigger dicom echo scu
func (service *OrthancCommandService) TriggerDICOMEchoSCU(ctx context.Context, tenantID, modalityID string) error {
	dicomModality, err := authorizeDICOMModality(ctx, service.OrthancCommandRepositoryInterface, tenantID, modalityID)
	if err != nil {
		return err
	}

	err = service.OrthancAPIInterface.TriggerDICOMEchoSCU(ctx, dicomModality.ModalityID)
	if err != nil {
		log.Println(err)
		return err
	}

	return nil
}

// UpdateDICOMModality update dicom modality
func (service *OrthancCommandService) UpdateDICOMModality(ctx context.Context, data types.UpdateDICOMModality) error {
	dicomModality, err := authorizeDICOMModality(ctx, service.OrthancCommandRepositoryInterface, data.TenantID, data.ModalityID)
	if err != nil {
		return err
	}
	data.TenantID = dicomModality.TenantID
	data.ModalityID = dicomModality.ModalityID

	modalityWrites.Lock()
	err = service.OrthancAPIInterface.UpdateDICOMModality(ctx, data.ModalityID, inboundDICOMModality(data.AET, data.Host, data.Port, data.UseDicomTLS))
	modalityWrites.Unlock()
	if err != nil {
		log.Println(err)
		return err
	}

	// perform upsert
	err = service.OrthancCommandRepositoryInterface.UpsertDICOMModality(ctx, repositoryTypes.UpsertDICOMModality{
		TenantID:      data.TenantID,
		ModalityID:    data.ModalityID,
		AET:           data.AET,
		HostHash:      hashUtils.GetMD5Hash(data.Host), // hash host using md5
		CFindEnabled:  data.CFindEnabled,
		CMoveEnabled:  data.CMoveEnabled,
		CStoreEnabled: data.CStoreEnabled,
	})
	if err != nil {
		log.Println(err)
		return err
	}

	return nil
}

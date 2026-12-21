package service

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// UploadEventModalityChanged records a change of the exam type of an upload.
const UploadEventModalityChanged = "study_upload_modality_changed"

// UploadModalities are the exam types an uploaded study may be given.
var UploadModalities = map[string]bool{"DX": true, "CR": true, "US": true, "XA": true, "OT": true}

// Errors of UploadModality.ChangeModality.
var (
	// ErrUploadModalityInvalid: the exam type is not one of UploadModalities.
	ErrUploadModalityInvalid = errors.New("invalid exam type")
	// ErrUploadNotFound: no readable upload of the study the caller may change.
	ErrUploadNotFound = errors.New("upload not found")
	// ErrUploadNotChangeable: a tenant owns the study, it holds instances the
	// upload did not store, or the upload is still receiving instances.
	ErrUploadNotChangeable = errors.New("upload cannot be changed")
)

// UploadModality changes the exam type (Modality) of every instance of an
// uploaded study in Orthanc. The study keeps its StudyInstanceUID, so its
// upload record, links and expiry stay; its series and instances get new UIDs
// (Orthanc's OverwriteInstances is off) and the originals are deleted.
type UploadModality struct {
	Uploads        repository.OrthancStudyUploadRepositoryInterface
	Owners         StudyOwners
	OrthancBaseURL string
	Client         *http.Client
	Audit          UploadAuditLogger
}

func (changer *UploadModality) requests() *UploadRequests {
	client := changer.Client
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	return &UploadRequests{Uploads: changer.Uploads, Owners: changer.Owners, OrthancBaseURL: changer.OrthancBaseURL, Client: client}
}

// ChangeModality sets the exam type of the caller's uploaded study (any
// upload of the tenant with viewAll).
func (changer *UploadModality) ChangeModality(ctx context.Context, tenantID, userID string, viewAll bool, studyInstanceUID, modality string) (failure error) {
	modality = strings.ToUpper(strings.TrimSpace(modality))
	if !UploadModalities[modality] {
		return ErrUploadModalityInvalid
	}
	studyInstanceUID = strings.TrimSpace(studyInstanceUID)
	if studyInstanceUID == "" {
		return ErrUploadNotFound
	}
	uploads, err := changer.Uploads.SelectOpenUploads(ctx, []string{studyInstanceUID})
	if err != nil {
		return err
	}
	var upload *entity.StudyUpload
	for i := range uploads {
		candidate := uploads[i]
		if candidate.TenantID == tenantID && candidate.Readable() && (viewAll || candidate.IsBy(tenantID, userID)) {
			upload = &candidate
			break
		}
	}
	if upload == nil {
		return ErrUploadNotFound
	}
	if upload.Status != entity.UploadLive {
		return ErrUploadNotChangeable // what it stored is not known yet
	}
	owned, err := changer.Owners.SelectOwnedStudies(ctx, []string{studyInstanceUID})
	if err != nil {
		return err
	}
	if len(owned) > 0 {
		return ErrUploadNotChangeable
	}

	requests := changer.requests()
	own, others, _, err := requests.instances().split(ctx, *upload, false)
	if err != nil {
		return err
	}
	if len(others) > 0 {
		return ErrUploadNotChangeable
	}
	if len(own) == 0 {
		return ErrUploadNotFound
	}
	// Orthanc stores the changed instances as new ones: the retention job must
	// not purge the study meanwhile.
	replaced := instanceIDs(own)
	accepted, err := changer.Uploads.TransitionUpload(ctx, entity.ChangeUpload(upload.ID, replaced, time.Now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return ErrUploadNotFound // expired, closed, or changing
	}
	if err != nil {
		return err
	}
	modifyErr := errors.New("the exam type change did not finish")
	defer func() { // on a panic too: the upload must not stay open
		endCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		// Only the instances modified from the upload's are its own; others
		// may have arrived meanwhile.
		listed, listErr := requests.instances().list(endCtx, studyInstanceUID, "")
		var now, gone []string
		for _, instance := range listed {
			if slices.Contains(replaced, instance.ID) || slices.Contains(replaced, instance.Metadata.ModifiedFrom) {
				now = append(now, instance.ID)
			}
		}
		if listErr == nil {
			gone = slices.DeleteFunc(slices.Clone(replaced), func(id string) bool { return slices.Contains(now, id) })
		}
		_, err := requests.end(endCtx, accepted, now, gone, listErr == nil && answeredByOrthanc(modifyErr))
		if errors.Is(err, ErrUploadRefused) && failure == nil {
			failure = ErrUploadNotFound // it ended meanwhile
		}
		if err = errors.Join(err, listErr); err != nil {
			log.Printf("[study-uploads] cannot settle upload %s after an exam type change: %v", upload.ID, err)
		}
	}()
	modifyCtx, cancel := context.WithTimeout(ctx, entity.UploadRequestLimit)
	defer cancel()
	for _, series := range bySeries(own) {
		if modifyErr = modifySeries(modifyCtx, requests.instances(), series, modality); modifyErr != nil {
			return modifyErr
		}
	}
	if changer.Audit != nil {
		changer.Audit.LogUpload(ctx, UploadAuditEvent{
			Event:          UploadEventModalityChanged,
			TenantID:       upload.TenantID,
			UserID:         userID,
			UploadID:       upload.ID,
			StudyHash:      StudyUIDHash(studyInstanceUID),
			StudyPseudonym: StudyPseudonym(upload.TenantID, studyInstanceUID),
			InstanceCount:  len(own),
			Reason:         "modality " + modality,
		})
	}
	return nil
}

// answeredByOrthanc reports whether Orthanc itself ended a synchronous call,
// so that it stores nothing more for it. A gateway answers 502 to 504 for it.
func answeredByOrthanc(err error) bool {
	var status orthancStatusError
	return err == nil || (errors.As(err, &status) && (status.status < http.StatusBadGateway || status.status > http.StatusGatewayTimeout))
}

// bySeries groups the instances by Orthanc series.
func bySeries(instances []orthancInstance) map[string][]string {
	series := map[string][]string{}
	for _, instance := range instances {
		series[instance.ParentSeries] = append(series[instance.ParentSeries], instance.ID)
	}
	return series
}

// modifySeries replaces the instances of a series, named one by one so that
// none that arrives meanwhile is touched, by copies in a new series: Orthanc
// takes the Modality of a series from its first instance.
func modifySeries(ctx context.Context, instances *uploadInstances, ids []string, modality string) error {
	unique := make([]byte, 16)
	if _, err := rand.Read(unique); err != nil {
		return err
	}
	return instances.post(ctx, "/tools/bulk-modify", map[string]interface{}{
		"Resources": ids,
		"Level":     "Instance",
		"Replace": map[string]string{
			"Modality":          modality,
			"SeriesInstanceUID": "2.25." + new(big.Int).SetBytes(unique).String(),
		},
		"Keep":        []string{"StudyInstanceUID"},
		"Force":       true,
		"KeepSource":  false,
		"Synchronous": true,
	}, nil)
}

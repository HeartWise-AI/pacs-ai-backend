package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// UploadRetention deletes from Orthanc the studies whose upload expired
// (UPLOAD_RETENTION_DAYS after the first instance) and closes their record.
// A study is never deleted when a tenant owns it (a retrieve, ingestion
// records of another tenant) or when it holds more instances than the upload
// stored: the record is closed and the study follows tenant rules.
//
// A first upload that stored nothing (instance_count 0) for an hour is
// closed so it does not hold the study UID; when Orthanc does hold its
// instances (a lost count update), its count is repaired instead.
type UploadRetention struct {
	Uploads        repository.OrthancStudyUploadRepositoryInterface
	Owners         StudyOwners
	OrthancBaseURL string
	Client         *http.Client
	Audit          UploadAuditLogger
	Now            func() time.Time
	// BatchSize is the number of expired uploads read at a time.
	BatchSize int
}

// StudyOwners names the studies some tenant owns.
type StudyOwners interface {
	SelectOwnedStudies(ctx context.Context, studyInstanceUIDs []string) ([]string, error)
}

// UploadRetentionReport counts what a retention pass did.
type UploadRetentionReport struct {
	Expired int `json:"expired"`
	Deleted int `json:"deleted"`
	Kept    int `json:"kept"`
	Missing int `json:"missing"`
	// Abandoned counts the empty uploads closed; Repaired those whose
	// instances were found in Orthanc.
	Abandoned int `json:"abandoned"`
	Repaired  int `json:"repaired"`
	Failed    int `json:"failed"`
}

func (job *UploadRetention) now() time.Time {
	if job.Now != nil {
		return job.Now()
	}
	return time.Now()
}

func (job *UploadRetention) client() *http.Client {
	if job.Client != nil {
		return job.Client
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

// RunOnce handles every upload expired now, then every abandoned one.
func (job *UploadRetention) RunOnce(ctx context.Context) (UploadRetentionReport, error) {
	report, err := job.expireAll(ctx)
	if err != nil {
		return report, err
	}
	return report, job.closeAbandoned(ctx, &report)
}

func (job *UploadRetention) batchSize() int {
	if job.BatchSize <= 0 {
		return 100
	}
	return job.BatchSize
}

// closeAbandoned closes the uploads that stored nothing for AbandonedUploadAge.
func (job *UploadRetention) closeAbandoned(ctx context.Context, report *UploadRetentionReport) error {
	batch := job.batchSize()
	for {
		abandoned, err := job.Uploads.SelectAbandonedUploads(ctx, job.now().Add(-entity.AbandonedUploadAge), batch)
		if err != nil {
			return err
		}
		handled := 0
		for _, upload := range abandoned {
			if err := job.abandon(ctx, upload, report); err != nil {
				report.Failed++
				log.Printf("[study-uploads] cannot close abandoned upload %s: %v", upload.ID, err)
				continue
			}
			handled++
		}
		if len(abandoned) < batch || handled == 0 {
			return nil
		}
	}
}

func (job *UploadRetention) abandon(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	studies, err := job.lookupStudies(ctx, upload.StudyInstanceUID)
	if err != nil {
		return err
	}
	total := 0
	for _, id := range studies {
		count, err := job.countInstances(ctx, id)
		if err != nil {
			return err
		}
		total += count
	}
	if total > 0 {
		report.Repaired++
		return job.Uploads.UpdateInstanceCount(ctx, upload.ID, total)
	}
	if _, err := job.close(ctx, upload, UploadAuditEvent{
		Event:          UploadEventAbandoned,
		TenantID:       upload.TenantID,
		UserID:         upload.UploadedByUserID,
		UploadID:       upload.ID,
		StudyHash:      StudyUIDHash(upload.StudyInstanceUID),
		StudyPseudonym: StudyPseudonym(upload.TenantID, upload.StudyInstanceUID),
	}); err != nil {
		return err
	}
	report.Abandoned++
	return nil
}

func (job *UploadRetention) expireAll(ctx context.Context) (UploadRetentionReport, error) {
	var report UploadRetentionReport
	batch := job.batchSize()
	for {
		expired, err := job.Uploads.SelectExpiredUploads(ctx, job.now(), batch)
		if err != nil {
			return report, err
		}
		closed := 0
		for _, upload := range expired {
			report.Expired++
			outcome, err := job.expire(ctx, upload)
			switch {
			case err != nil:
				report.Failed++
				log.Printf("[study-uploads] cannot expire upload %s: %v", upload.ID, err)
				continue
			case outcome == UploadEventExpiredDeleted:
				report.Deleted++
			case outcome == UploadEventExpiredMissing:
				report.Missing++
			default:
				report.Kept++
			}
			closed++
		}
		// A full batch that closed nothing would be read again as is.
		if len(expired) < batch || closed == 0 {
			return report, nil
		}
	}
}

func (job *UploadRetention) expire(ctx context.Context, upload entity.StudyUpload) (string, error) {
	event := UploadAuditEvent{
		TenantID:       upload.TenantID,
		UserID:         upload.UploadedByUserID,
		UploadID:       upload.ID,
		StudyHash:      StudyUIDHash(upload.StudyInstanceUID),
		StudyPseudonym: StudyPseudonym(upload.TenantID, upload.StudyInstanceUID),
		InstanceCount:  upload.InstanceCount,
	}
	owned, err := job.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return "", err
	}
	if len(owned) > 0 {
		event.Event, event.Reason = UploadEventExpiredKept, "owned by a tenant"
		return job.close(ctx, upload, event)
	}

	studies, err := job.lookupStudies(ctx, upload.StudyInstanceUID)
	if err != nil {
		return "", err
	}
	if len(studies) == 0 {
		event.Event = UploadEventExpiredMissing
		return job.close(ctx, upload, event)
	}
	total := 0
	for _, id := range studies {
		count, err := job.countInstances(ctx, id)
		if err != nil {
			return "", err
		}
		total += count
	}
	if upload.InstanceCount > 0 && total > upload.InstanceCount {
		event.Event, event.Reason = UploadEventExpiredKept, fmt.Sprintf("study holds %d instances, upload stored %d", total, upload.InstanceCount)
		return job.close(ctx, upload, event)
	}
	for _, id := range studies {
		if err := job.deleteStudy(ctx, id); err != nil {
			return "", err
		}
	}
	event.Event = UploadEventExpiredDeleted
	return job.close(ctx, upload, event)
}

func (job *UploadRetention) close(ctx context.Context, upload entity.StudyUpload, event UploadAuditEvent) (string, error) {
	if err := job.Uploads.MarkUploadDeleted(ctx, upload.ID, job.now()); err != nil {
		return "", err
	}
	if job.Audit != nil {
		job.Audit.LogUpload(ctx, event)
	}
	return event.Event, nil
}

func (job *UploadRetention) endpoint(path string) string {
	return strings.TrimSuffix(job.OrthancBaseURL, "/") + path
}

// lookupStudies returns the Orthanc IDs of the studies with the UID.
func (job *UploadRetention) lookupStudies(ctx context.Context, studyInstanceUID string) ([]string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, job.endpoint("/tools/lookup"), strings.NewReader(studyInstanceUID))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "text/plain")
	response, err := job.client().Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil, orthancStatusError{path: "/tools/lookup", status: response.StatusCode}
	}
	var resources []struct {
		ID   string `json:"ID"`
		Type string `json:"Type"`
	}
	if err := json.NewDecoder(response.Body).Decode(&resources); err != nil {
		return nil, err
	}
	var studies []string
	for _, resource := range resources {
		if resource.Type == "Study" && resource.ID != "" {
			studies = append(studies, resource.ID)
		}
	}
	return studies, nil
}

func (job *UploadRetention) countInstances(ctx context.Context, orthancID string) (int, error) {
	path := "/studies/" + url.PathEscape(orthancID) + "/statistics"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, job.endpoint(path), nil)
	if err != nil {
		return 0, err
	}
	response, err := job.client().Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return 0, orthancStatusError{path: "/studies/{id}/statistics", status: response.StatusCode}
	}
	var statistics struct {
		CountInstances json.Number `json:"CountInstances"`
	}
	if err := json.NewDecoder(response.Body).Decode(&statistics); err != nil {
		return 0, err
	}
	count, err := statistics.CountInstances.Int64()
	return int(count), err
}

func (job *UploadRetention) deleteStudy(ctx context.Context, orthancID string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, job.endpoint("/studies/"+url.PathEscape(orthancID)), nil)
	if err != nil {
		return err
	}
	response, err := job.client().Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusNotFound {
		return orthancStatusError{path: "DELETE /studies/{id}", status: response.StatusCode}
	}
	return nil
}

// Run expires uploads once, then every interval.
func (job *UploadRetention) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		report, err := job.RunOnce(ctx)
		if err != nil {
			log.Printf("[study-uploads] retention pass failed: %v", err)
		} else if report.Expired > 0 || report.Abandoned > 0 || report.Repaired > 0 || report.Failed > 0 {
			log.Printf("[study-uploads] retention expired=%d deleted=%d kept=%d missing=%d abandoned=%d repaired=%d failed=%d",
				report.Expired, report.Deleted, report.Kept, report.Missing, report.Abandoned, report.Repaired, report.Failed)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

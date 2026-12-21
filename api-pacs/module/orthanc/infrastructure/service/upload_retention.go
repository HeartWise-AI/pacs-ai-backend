package service

import (
	"context"
	"encoding/json"
	"errors"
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
// An expired upload moves to purging before Orthanc is touched, so no instance
// is accepted into it any more; a purge that fails or is interrupted is taken
// up by the next pass.
//
// A study is never deleted when a tenant owns it (a retrieve, ingestion
// records of another tenant) or when it holds more instances than the upload
// stored: the record is closed as kept. Unowned, such a study stays out of the
// default tenant's reach (UploadAwareTenantStudies) until a tenant retrieves it.
//
// The job is also the timed exit of the other states: an upload left in
// receiving past its lease is counted and settled, and one that stored nothing
// for an hour is closed so it does not hold the study UID.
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
	// Resumed counts the purges a previous pass left unfinished.
	Resumed int `json:"resumed"`
	// Abandoned counts the empty uploads closed; Repaired those settled with
	// the instances found in Orthanc.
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

// RunOnce finishes interrupted purges, settles the uploads left in receiving,
// purges those expired now, then closes the abandoned ones.
func (job *UploadRetention) RunOnce(ctx context.Context) (UploadRetentionReport, error) {
	var report UploadRetentionReport
	for _, step := range []struct {
		name   string
		next   func(limit int, skip []string) ([]entity.StudyUpload, error)
		handle func(upload entity.StudyUpload) error
	}{
		{
			name: "finish the purge of",
			next: func(limit int, skip []string) ([]entity.StudyUpload, error) {
				return job.Uploads.SelectPurgingUploads(ctx, job.now(), limit, skip)
			},
			handle: func(upload entity.StudyUpload) error {
				return job.takeAndPurge(ctx, entity.ResumePurge(upload.ID, job.now()), &report.Resumed, &report)
			},
		},
		{
			name: "settle",
			next: func(limit int, skip []string) ([]entity.StudyUpload, error) {
				return job.Uploads.SelectIdleUploads(ctx, job.now(), limit, skip)
			},
			handle: func(upload entity.StudyUpload) error { return job.settle(ctx, upload, &report) },
		},
		{
			name: "expire",
			next: func(limit int, skip []string) ([]entity.StudyUpload, error) {
				return job.Uploads.SelectExpiredUploads(ctx, job.now(), limit, skip)
			},
			handle: func(upload entity.StudyUpload) error {
				return job.takeAndPurge(ctx, entity.PurgeUpload(upload.ID, job.now()), &report.Expired, &report)
			},
		},
		{
			name: "close abandoned",
			next: func(limit int, skip []string) ([]entity.StudyUpload, error) {
				return job.Uploads.SelectAbandonedUploads(ctx, job.now().Add(-entity.AbandonedUploadAge), limit, skip)
			},
			handle: func(upload entity.StudyUpload) error { return job.abandon(ctx, upload, &report) },
		},
	} {
		if err := job.sweep(step.name, step.next, step.handle, &report); err != nil {
			return report, err
		}
	}
	return report, nil
}

// sweep handles every upload next returns, a batch at a time and each once:
// one that fails neither is tried again in this pass nor hides those after it.
func (job *UploadRetention) sweep(name string, next func(int, []string) ([]entity.StudyUpload, error), handle func(entity.StudyUpload) error, report *UploadRetentionReport) error {
	batch := job.BatchSize
	if batch <= 0 {
		batch = 100
	}
	tried := []string{}
	for {
		uploads, err := next(batch, tried)
		if err != nil {
			return err
		}
		for _, upload := range uploads {
			tried = append(tried, upload.ID)
			if err := handle(upload); err != nil {
				report.Failed++
				log.Printf("[study-uploads] cannot %s upload %s: %v", name, upload.ID, err)
			}
		}
		if len(uploads) < batch {
			return nil
		}
	}
}

// takeAndPurge purges the upload if this pass gets hold of it.
func (job *UploadRetention) takeAndPurge(ctx context.Context, take entity.UploadTransition, taken *int, report *UploadRetentionReport) error {
	upload, err := job.Uploads.TransitionUpload(ctx, take)
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return nil // promoted, or taken by another pass
	}
	if err != nil {
		return err
	}
	*taken++
	ctx, cancel := context.WithTimeout(ctx, entity.UploadPurgeLimit)
	defer cancel()
	return job.purge(ctx, upload, report)
}

// countStudy returns the Orthanc studies with the UID and their instances.
func (job *UploadRetention) countStudy(ctx context.Context, studyInstanceUID string) ([]string, int, error) {
	studies, err := job.lookupStudies(ctx, studyInstanceUID)
	if err != nil {
		return nil, 0, err
	}
	total := 0
	for _, id := range studies {
		count, err := job.countInstances(ctx, id)
		if err != nil {
			return nil, 0, err
		}
		total += count
	}
	return studies, total, nil
}

func uploadAuditEvent(name string, upload entity.StudyUpload) UploadAuditEvent {
	return UploadAuditEvent{
		Event:          name,
		TenantID:       upload.TenantID,
		UserID:         upload.UploadedByUserID,
		UploadID:       upload.ID,
		StudyHash:      StudyUIDHash(upload.StudyInstanceUID),
		StudyPseudonym: StudyPseudonym(upload.TenantID, upload.StudyInstanceUID),
	}
}

// settle records what an upload left in receiving holds.
func (job *UploadRetention) settle(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	_, total, err := job.countStudy(ctx, upload.StudyInstanceUID)
	if err != nil {
		return err
	}
	_, err = job.Uploads.TransitionUpload(ctx, entity.SettleIdleUpload(upload, total, job.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return nil // a new request was accepted, or the upload was closed
	}
	if err == nil && total > 0 {
		report.Repaired++
	}
	return err
}

// abandon closes a claimed upload. Nothing was stored through it: images
// Orthanc holds for the study came some other way and are left alone, neither
// shown to the uploader nor deleted, until a tenant retrieves the study.
func (job *UploadRetention) abandon(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	_, total, err := job.countStudy(ctx, upload.StudyInstanceUID)
	if err != nil {
		return err
	}
	if _, err := job.Uploads.TransitionUpload(ctx, entity.AbandonUpload(upload.ID, job.now())); err != nil {
		if errors.Is(err, entity.ErrUploadTransitionLost) {
			return nil // its uploader is storing instances after all
		}
		return err
	}
	report.Abandoned++
	event := uploadAuditEvent(UploadEventAbandoned, upload)
	if total > 0 {
		event.Reason = fmt.Sprintf("study holds %d instances the upload did not store", total)
	}
	if job.Audit != nil {
		job.Audit.LogUpload(ctx, event)
	}
	return nil
}

// purge deletes the study of a purging upload from Orthanc and closes the
// upload. On an error it stays in purging and the next pass starts over.
//
// The owners are read after the upload became purging, and again before each
// deletion. A retrieve records its owner first and looks for a purge next
// (OrthancCommandService.waitForPurge), so either this keeps the study, or
// the retrieve waits and fetches it again.
func (job *UploadRetention) purge(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	owned := func() (bool, error) {
		owners, err := job.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
		return len(owners) > 0, err
	}
	studies, total, err := job.countStudy(ctx, upload.StudyInstanceUID)
	if err != nil {
		return err
	}
	if len(studies) == 0 {
		return job.finish(ctx, upload, entity.UploadClosedMissing, "", report)
	}
	if kept, err := owned(); err != nil {
		return err
	} else if kept {
		return job.finish(ctx, upload, entity.UploadClosedKept, "owned by a tenant", report)
	}
	if total > upload.InstanceCount {
		return job.finish(ctx, upload, entity.UploadClosedKept,
			fmt.Sprintf("study holds %d instances, upload stored %d", total, upload.InstanceCount), report)
	}
	for _, id := range studies {
		if kept, err := owned(); err != nil {
			return err
		} else if kept {
			return job.finish(ctx, upload, entity.UploadClosedKept, "owned by a tenant", report)
		}
		if err := job.deleteStudy(ctx, id); err != nil {
			return err
		}
	}
	left, err := job.lookupStudies(ctx, upload.StudyInstanceUID)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return errors.New("instances arrived during the purge")
	}
	return job.finish(ctx, upload, entity.UploadClosedDeleted, "", report)
}

func (job *UploadRetention) finish(ctx context.Context, upload entity.StudyUpload, closed entity.UploadClosedReason, detail string, report *UploadRetentionReport) error {
	_, err := job.Uploads.TransitionUpload(ctx, entity.FinishPurge(upload, closed, job.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return errors.New("instances landed during the purge")
	}
	if err != nil {
		return err
	}
	event := uploadAuditEvent(UploadEventExpiredKept, upload)
	switch closed {
	case entity.UploadClosedDeleted:
		event.Event = UploadEventExpiredDeleted
		report.Deleted++
	case entity.UploadClosedMissing:
		event.Event = UploadEventExpiredMissing
		report.Missing++
	default:
		report.Kept++
	}
	event.InstanceCount, event.Reason = upload.InstanceCount, detail
	if job.Audit != nil {
		job.Audit.LogUpload(ctx, event)
	}
	return nil
}

// States describes how many uploads are in each state, and how many of them
// the job should have moved on at an earlier pass.
func (job *UploadRetention) States(ctx context.Context) (string, error) {
	counts, err := job.Uploads.CountUploadsByStatus(ctx, job.now())
	if err != nil {
		return "", err
	}
	byStatus := map[entity.UploadStatus]entity.UploadStateCount{}
	for _, count := range counts {
		byStatus[count.Status] = count
	}
	var line []string
	for _, status := range entity.UploadStatuses {
		line = append(line, fmt.Sprintf("%s=%d", status, byStatus[status].Uploads))
	}
	for _, status := range entity.UploadStatuses {
		if status != entity.UploadClosed {
			line = append(line, fmt.Sprintf("%s_overdue=%d", status, byStatus[status].Overdue))
		}
	}
	return strings.Join(line, " "), nil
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
		} else if report.Expired > 0 || report.Abandoned > 0 || report.Repaired > 0 || report.Resumed > 0 || report.Failed > 0 {
			log.Printf("[study-uploads] retention expired=%d deleted=%d kept=%d missing=%d abandoned=%d repaired=%d resumed=%d failed=%d",
				report.Expired, report.Deleted, report.Kept, report.Missing, report.Abandoned, report.Repaired, report.Resumed, report.Failed)
		}
		if states, err := job.States(ctx); err != nil {
			log.Printf("[study-uploads] cannot count the uploads: %v", err)
		} else {
			log.Printf("[study-uploads] states %s", states)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

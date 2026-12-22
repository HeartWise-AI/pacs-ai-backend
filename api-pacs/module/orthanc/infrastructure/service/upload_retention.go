package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// UploadRetention deletes from Orthanc the instances of the uploads that
// expired (UPLOAD_RETENTION_DAYS after the first one) and closes their record.
// An expired upload moves to purging before Orthanc is touched, so no instance
// is accepted into it any more; a purge that fails or is interrupted is taken
// up by the next pass.
//
// Only the instances the upload's own requests stored are deleted, and none
// when a tenant owns the study (a retrieve, ingestion records of another
// tenant). A study that holds others is closed as kept: unowned, it stays out
// of the default tenant's reach (UploadAwareTenantStudies) until a tenant
// retrieves it.
//
// The job is also the timed exit of the other states: an upload left in
// receiving past its lease is settled, one that stored nothing for an hour is
// closed so it does not hold the study UID, and instances stored after their
// upload ended are deleted if the request could not.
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
	// Abandoned counts the empty uploads closed; Repaired those left in
	// receiving that were settled with instances.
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

func (job *UploadRetention) instances() *uploadInstances {
	return &uploadInstances{uploads: job.Uploads, owners: job.Owners, orthancBaseURL: job.OrthancBaseURL, client: job.Client}
}

// RunOnce deletes refused instances, finishes interrupted purges, settles the
// uploads left in receiving, purges those expired now, then closes the
// abandoned ones.
func (job *UploadRetention) RunOnce(ctx context.Context) (UploadRetentionReport, error) {
	var report UploadRetentionReport
	for _, step := range []struct {
		name   string
		next   func(limit int, skip []string) ([]entity.StudyUpload, error)
		handle func(upload entity.StudyUpload) error
	}{
		{
			name: "delete the refused instances of",
			next: func(limit int, skip []string) ([]entity.StudyUpload, error) {
				return job.Uploads.SelectRefusingUploads(ctx, limit, skip)
			},
			handle: func(upload entity.StudyUpload) error { return job.instances().deleteRefused(ctx, upload, job.now()) },
		},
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

// settle records what an upload left in receiving stored.
func (job *UploadRetention) settle(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	own, _, gone, err := job.instances().split(ctx, upload, true)
	if err != nil {
		return err
	}
	_, err = job.Uploads.TransitionUpload(ctx, entity.SettleIdleUpload(upload, instanceIDs(own), gone, job.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return nil // a new request was accepted, or the upload was closed
	}
	if err == nil && len(own) > 0 {
		report.Repaired++
	}
	return err
}

func instanceIDs(instances []orthancInstance) []string {
	ids := make([]string, 0, len(instances))
	for _, instance := range instances {
		ids = append(ids, instance.ID)
	}
	return ids
}

// abandon closes a claimed upload. Nothing was stored through it: images
// Orthanc holds for the study came some other way and are left alone, neither
// shown to the uploader nor deleted, until a tenant retrieves the study.
func (job *UploadRetention) abandon(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	others, err := job.instances().list(ctx, upload.StudyInstanceUID)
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
	if len(others) > 0 {
		event.Reason = foreignInstances(others)
	}
	if job.Audit != nil {
		job.Audit.LogUpload(ctx, event)
	}
	return nil
}

func foreignInstances(others []orthancInstance) string {
	return fmt.Sprintf("study holds %d instances the upload did not store", len(others))
}

// purge deletes the instances of a purging upload from Orthanc and closes the
// upload. On an error it stays in purging and the next pass starts over.
//
// The owners are read after the upload became purging, just before the
// deletion. A retrieve records its owner first and looks for a purge next
// (OrthancCommandService.waitForPurge), so either this keeps the study, or
// the retrieve starts once the deletion is over.
func (job *UploadRetention) purge(ctx context.Context, upload entity.StudyUpload, report *UploadRetentionReport) error {
	own, others, _, err := job.instances().split(ctx, upload, true)
	if err != nil {
		return err
	}
	owned, err := job.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	switch {
	case err != nil:
		return err
	case len(own)+len(others) == 0:
		return job.finish(ctx, upload, entity.UploadClosedMissing, "", report)
	case len(owned) > 0:
		return job.finish(ctx, upload, entity.UploadClosedKept, "owned by a tenant", report)
	}
	if len(own) > 0 {
		if err := job.instances().delete(ctx, instanceIDs(own)); err != nil {
			return err
		}
		left, foreign, _, err := job.instances().split(ctx, upload, true)
		if err != nil {
			return err
		}
		if len(left) > 0 {
			return fmt.Errorf("%d instances are still in Orthanc", len(left))
		}
		others = foreign
	}
	if len(others) > 0 {
		return job.finish(ctx, upload, entity.UploadClosedKept, foreignInstances(others), report)
	}
	return job.finish(ctx, upload, entity.UploadClosedDeleted, "", report)
}

func (job *UploadRetention) finish(ctx context.Context, upload entity.StudyUpload, closed entity.UploadClosedReason, detail string, report *UploadRetentionReport) error {
	_, err := job.Uploads.TransitionUpload(ctx, entity.FinishPurge(upload.ID, closed, job.now()))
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

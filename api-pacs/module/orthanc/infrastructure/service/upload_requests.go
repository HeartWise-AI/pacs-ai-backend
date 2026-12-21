package service

import (
	"context"
	"errors"
	"log"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// ErrUploadRefused: the upload ended while the request was storing instances.
// What landed is private to the uploader and is purged by the next retention
// pass; the client must be told that nothing was accepted.
var ErrUploadRefused = errors.New("the upload ended before the request did")

// UploadRequests follows the requests that change what an upload holds in
// Orthanc. Each one is accepted with entity.AcceptUploadRequest before
// Orthanc is touched, and ended with End.
type UploadRequests struct {
	Uploads repository.OrthancStudyUploadRepositoryInterface
	Owners  StudyOwners
	Now     func() time.Time
}

func (requests *UploadRequests) now() time.Time {
	if requests.Now != nil {
		return requests.Now()
	}
	return time.Now()
}

// End records that the accepted request ended and returns how many instances
// the study holds. The last open request settles the upload; its count is
// taken with no request open, so a live upload's count can be trusted. With
// certain false (Orthanc did not answer: it may still be storing), or when a
// step fails, the upload stays in receiving until the retention job settles it.
func (requests *UploadRequests) End(ctx context.Context, upload entity.StudyUpload, certain bool, count func(context.Context) (int, error)) (int, error) {
	current, err := requests.Uploads.TransitionUpload(ctx, entity.EndUploadRequest(upload.ID, requests.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		current, err = requests.read(ctx, upload)
	}
	if err != nil {
		return 0, err
	}
	for {
		if !current.Readable() {
			return requests.ended(ctx, current, count)
		}
		stored, err := count(ctx)
		if err != nil {
			return 0, err
		}
		change := entity.SettleUpload(current.ID, stored, current.AcceptedRequests, requests.now())
		if current.Status == entity.UploadReceiving && (current.OpenRequests > 0 || !certain) {
			change = entity.CountUploadInProgress(current.ID, stored, requests.now())
		} else if stored == 0 && current.Status != entity.UploadReceiving {
			return 0, nil
		}
		_, err = requests.Uploads.TransitionUpload(ctx, change)
		if !errors.Is(err, entity.ErrUploadTransitionLost) {
			return stored, err
		}
		// Another request or the retention job moved the upload: count again.
		if ctx.Err() != nil {
			return stored, ctx.Err()
		}
		if current, err = requests.read(ctx, upload); err != nil {
			return stored, err
		}
	}
}

// read returns the upload as it is now, closed when it is no longer open.
func (requests *UploadRequests) read(ctx context.Context, upload entity.StudyUpload) (entity.StudyUpload, error) {
	open, err := requests.Uploads.SelectOpenUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, err
	}
	for _, candidate := range open {
		if candidate.ID == upload.ID {
			return candidate, nil
		}
	}
	upload.Status = entity.UploadClosed
	return upload, nil
}

// ended handles a request that outlived its upload. The receiving lease
// prevents it, unless the tenant came to own the study: then the instances are
// the tenant's, like any store into its studies.
func (requests *UploadRequests) ended(ctx context.Context, upload entity.StudyUpload, count func(context.Context) (int, error)) (int, error) {
	owned, err := requests.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return 0, errors.Join(ErrUploadRefused, err)
	}
	stored, err := count(ctx)
	if len(owned) > 0 {
		return stored, err
	}
	if upload.Status == entity.UploadPurging {
		return 0, ErrUploadRefused // the purge deletes what landed
	}
	if err != nil {
		return 0, errors.Join(ErrUploadRefused, err)
	}
	if stored == 0 {
		return 0, ErrUploadRefused
	}
	// Give what landed an upload of its own that is already expired.
	now := requests.now()
	late := upload
	late.UploadedAt, late.ExpiresAt = now, now
	claimed, created, err := requests.Uploads.ClaimUpload(ctx, late)
	if err == nil && created {
		_, err = requests.Uploads.TransitionUpload(ctx, entity.SettleIdleUpload(claimed.ID, stored, now))
	}
	if err != nil {
		return 0, errors.Join(ErrUploadRefused, err)
	}
	log.Printf("[study-uploads] instances landed after upload %s closed, kept private as upload %s until the next purge", upload.ID, claimed.ID)
	return 0, ErrUploadRefused
}

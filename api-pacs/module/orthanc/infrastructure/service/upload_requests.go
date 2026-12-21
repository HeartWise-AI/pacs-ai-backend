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

// End records that a request ended and returns how many instances the study
// holds. upload is the row returned when the request was accepted. The last
// open request settles the upload; its count is taken with no request open, so
// a live upload's count can be trusted. With certain false (Orthanc did not
// answer: it may still be storing), or when a step fails, the upload stays in
// receiving until the retention job settles it, whatever later requests do.
func (requests *UploadRequests) End(ctx context.Context, upload entity.StudyUpload, certain bool, count func(context.Context) (int, error)) (int, error) {
	current, err := requests.close(ctx, upload, certain)
	for attempt := 0; ; attempt++ {
		if err != nil {
			return 0, err
		}
		select { // another request won: give it a moment, longer each time
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(min(time.Duration(attempt)*10*time.Millisecond, time.Second)):
		}
		if !current.Readable() {
			stored, retry, err := requests.ended(ctx, current, count)
			if !retry {
				return stored, err
			}
			current, err = requests.read(ctx, upload)
			if err != nil {
				return 0, err
			}
			continue
		}
		stored, err := count(ctx)
		if err != nil {
			return 0, err
		}
		now := requests.now()
		change := entity.SettleUpload(current, stored, now)
		unsettled := current.OpenRequests > 0 || (current.UncertainUntil != nil && current.UncertainUntil.After(now))
		switch {
		case current.Status == entity.UploadReceiving && unsettled:
			change = entity.CountUploadInProgress(current.ID, stored, now)
		case current.Status != entity.UploadReceiving && stored == 0:
			return 0, nil
		case current.Status == entity.UploadClaimed && current.Accepts(now):
			// Settled as empty by the retention job past this request's
			// lease, before its instances landed: count them as a new request.
			change = entity.AcceptUploadRequest(current.ID, now)
		case current.Status == entity.UploadClaimed:
			change = entity.AbandonUpload(current.ID, now) // expired: they are late
		}
		changed, err := requests.Uploads.TransitionUpload(ctx, change)
		if err == nil && change.Requests > 0 {
			return requests.End(ctx, changed, true, count)
		}
		if !errors.Is(err, entity.ErrUploadTransitionLost) && (err != nil || change.To != entity.UploadClosed) {
			return stored, err
		}
		// Another request or the retention job moved the upload: count again.
		current, err = requests.read(ctx, upload)
		if err != nil {
			return stored, err
		}
	}
}

// close takes the request off the open ones. Past its lease the retention job
// may have settled the upload without it, and the open requests are others'.
func (requests *UploadRequests) close(ctx context.Context, upload entity.StudyUpload, certain bool) (entity.StudyUpload, error) {
	now := requests.now()
	if upload.LeaseUntil == nil || !upload.LeaseUntil.After(now) {
		return requests.read(ctx, upload)
	}
	current, err := requests.Uploads.TransitionUpload(ctx, entity.EndUploadRequest(upload.ID, certain, now))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return requests.read(ctx, upload)
	}
	return current, err
}

// read returns the upload as it is now.
func (requests *UploadRequests) read(ctx context.Context, upload entity.StudyUpload) (entity.StudyUpload, error) {
	private, err := requests.Uploads.SelectPrivateUploads(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return entity.StudyUpload{}, err
	}
	for _, candidate := range private {
		if candidate.ID == upload.ID {
			return candidate, nil
		}
	}
	upload.Status, upload.ClosedReason = entity.UploadClosed, entity.UploadClosedPromoted
	return upload, nil
}

// ended handles a request that outlived its upload. The receiving lease
// prevents it, unless the tenant came to own the study: then the instances are
// the tenant's, like any store into its studies. retry asks to read the
// upload again.
func (requests *UploadRequests) ended(ctx context.Context, upload entity.StudyUpload, count func(context.Context) (int, error)) (stored int, retry bool, err error) {
	owned, err := requests.Owners.SelectOwnedStudies(ctx, []string{upload.StudyInstanceUID})
	if err != nil {
		return 0, false, errors.Join(ErrUploadRefused, err)
	}
	if len(owned) > 0 {
		stored, err := count(ctx)
		return stored, false, err
	}
	if upload.Status == entity.UploadPurging {
		return requests.landed(ctx, upload)
	}
	stored, err = count(ctx)
	if err != nil {
		return 0, false, errors.Join(ErrUploadRefused, err)
	}
	if stored == 0 {
		return 0, false, ErrUploadRefused
	}
	if upload.ClosedReason == entity.UploadClosedKept || upload.ClosedReason == entity.UploadClosedPromoted {
		// The study holds images that are not the upload's: it is not ours to
		// delete. The closed upload keeps it private.
		log.Printf("[study-uploads] instances landed after upload %s closed as %s, left private", upload.ID, upload.ClosedReason)
		return 0, false, ErrUploadRefused
	}
	late, created, err := requests.Uploads.ClaimUpload(ctx, entity.LateUpload(upload, stored, requests.now()))
	switch {
	case errors.Is(err, entity.ErrUploadTransitionLost):
		return 0, true, nil
	case err != nil:
		return 0, false, errors.Join(ErrUploadRefused, err)
	case created:
		log.Printf("[study-uploads] instances landed after upload %s closed, private as upload %s until the next purge", upload.ID, late.ID)
		return 0, false, ErrUploadRefused
	case late.Status == entity.UploadPurging:
		return requests.landed(ctx, late)
	case late.IsBy(upload.TenantID, upload.UploadedByUserID) && late.Accepts(requests.now()):
		// The uploader started over meanwhile: the instances are part of that
		// upload, which must count them to stay readable and be purged.
		accepted, err := requests.Uploads.TransitionUpload(ctx, entity.AcceptUploadRequest(late.ID, requests.now()))
		if errors.Is(err, entity.ErrUploadTransitionLost) {
			return 0, true, nil
		}
		if err == nil {
			_, err = requests.End(ctx, accepted, true, count)
		}
		log.Printf("[study-uploads] instances landed after upload %s closed, counted in upload %s", upload.ID, late.ID)
		return 0, false, errors.Join(ErrUploadRefused, err)
	default:
		log.Printf("[study-uploads] instances landed after upload %s closed, in the study of upload %s: not purged before it", upload.ID, late.ID)
		return 0, false, ErrUploadRefused
	}
}

// landed makes the purge under way look at the study again. Nobody reads it
// meanwhile.
func (requests *UploadRequests) landed(ctx context.Context, purging entity.StudyUpload) (int, bool, error) {
	_, err := requests.Uploads.TransitionUpload(ctx, entity.LandDuringPurge(purging.ID, requests.now()))
	if errors.Is(err, entity.ErrUploadTransitionLost) {
		return 0, true, nil // the purge just closed it
	}
	return 0, false, errors.Join(ErrUploadRefused, err)
}

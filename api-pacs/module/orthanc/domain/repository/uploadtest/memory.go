// Package uploadtest is an in-memory tenant_study_uploads for tests. The
// repository's PostgreSQL test checks that both answer every transition alike.
package uploadtest

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// Memory follows OrthancStudyUploadRepository.
type Memory struct {
	mu      sync.Mutex
	rows    []*entity.StudyUpload
	counter int
	// Owned names the studies some tenant owns (HasUploadsHiddenFrom).
	Owned func(studyInstanceUID string) bool
	// BeforeTransition runs before each transition, unlocked (races).
	BeforeTransition func(change entity.UploadTransition)
}

// Add stores a row as given; without a status, one that fits its count.
func (store *Memory) Add(upload entity.StudyUpload) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if upload.Status == "" {
		upload.Status = entity.UploadClaimed
		if upload.InstanceCount > 0 {
			upload.Status = entity.UploadLive
		}
	}
	store.rows = append(store.rows, &upload)
}

// Get returns the row with the ID.
func (store *Memory) Get(id string) entity.StudyUpload {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.ID == id {
			return *row
		}
	}
	return entity.StudyUpload{}
}

func (store *Memory) filter(keep func(entity.StudyUpload) bool) []entity.StudyUpload {
	store.mu.Lock()
	defer store.mu.Unlock()
	out := []entity.StudyUpload{}
	for _, row := range store.rows {
		if keep(*row) {
			out = append(out, *row)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UploadedAt.After(out[j].UploadedAt) })
	return out
}

func first(uploads []entity.StudyUpload, limit int) ([]entity.StudyUpload, error) {
	return uploads[:min(limit, len(uploads))], nil
}

// SelectOpenUploads implements the repository.
func (store *Memory) SelectOpenUploads(_ context.Context, studies []string) ([]entity.StudyUpload, error) {
	return store.filter(func(row entity.StudyUpload) bool {
		return row.Status != entity.UploadClosed && slices.Contains(studies, row.StudyInstanceUID)
	}), nil
}

// SelectPrivateUploads implements the repository.
func (store *Memory) SelectPrivateUploads(_ context.Context, studies []string) ([]entity.StudyUpload, error) {
	return store.filter(func(row entity.StudyUpload) bool {
		return row.ClosedReason != entity.UploadClosedPromoted && slices.Contains(studies, row.StudyInstanceUID)
	}), nil
}

// ClaimUpload implements the repository.
func (store *Memory) ClaimUpload(_ context.Context, upload entity.StudyUpload) (entity.StudyUpload, bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, open := range []bool{true, false} {
		for _, row := range store.rows {
			if row.StudyInstanceUID != upload.StudyInstanceUID || open != (row.Status != entity.UploadClosed) {
				continue
			}
			if open || (row.TenantID == upload.TenantID && row.UploadedByUserID != upload.UploadedByUserID &&
				row.ClosedReason != entity.UploadClosedAbandoned && row.ClosedReason != entity.UploadClosedPromoted) {
				return *row, false, nil
			}
		}
	}
	store.counter++
	created := entity.StudyUpload{
		ID: fmt.Sprintf("upload-%d", store.counter), TenantID: upload.TenantID, StudyInstanceUID: upload.StudyInstanceUID,
		UploadedByUserID: upload.UploadedByUserID, UploadedByName: upload.UploadedByName,
		UploadedAt: upload.UploadedAt, ExpiresAt: upload.ExpiresAt, Status: entity.UploadClaimed, StatusChangedAt: upload.UploadedAt,
	}
	store.rows = append(store.rows, &created)
	return created, true, nil
}

// TransitionUpload implements the repository.
func (store *Memory) TransitionUpload(_ context.Context, change entity.UploadTransition) (entity.StudyUpload, error) {
	if store.BeforeTransition != nil {
		store.BeforeTransition(change)
	}
	if err := change.Validate(); err != nil {
		return entity.StudyUpload{}, err
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, row := range store.rows {
		if row.ID != change.ID {
			continue
		}
		lapsed := row.ReceivingUntil != nil && !row.ReceivingUntil.After(change.At)
		expired := !row.ExpiresAt.After(change.At)
		if !slices.Contains(change.From, row.Status) ||
			(change.Requests > 0 && expired) ||
			(change.To == entity.UploadPurging && !expired) ||
			(change.Reason == entity.UploadClosedAbandoned && row.InstanceCount != 0) ||
			(change.SettledAfter != nil && (row.OpenRequests != 0 || row.AcceptedRequests != *change.SettledAfter)) ||
			(change.Idle && row.Status == entity.UploadReceiving && !lapsed) {
			break
		}
		if row.Status != change.To {
			row.StatusChangedAt = change.At
		}
		row.Status, row.ClosedReason = change.To, change.Reason
		if change.To == entity.UploadClosed {
			at := change.At
			row.DeletedAt = &at
		}
		if change.InstanceCount != nil {
			row.InstanceCount = *change.InstanceCount
		}
		if change.To == entity.UploadReceiving {
			row.OpenRequests = max(row.OpenRequests+change.Requests, 0)
		} else {
			row.OpenRequests = 0
		}
		if change.Requests > 0 {
			row.AcceptedRequests += change.Requests
			until := change.At.Add(entity.UploadReceivingLease)
			if row.ReceivingUntil == nil || until.After(*row.ReceivingUntil) {
				row.ReceivingUntil = &until
			}
		}
		return *row, nil
	}
	return entity.StudyUpload{}, entity.ErrUploadTransitionLost
}

// ListUploads implements the repository.
func (store *Memory) ListUploads(_ context.Context, tenantID, userID string) ([]entity.StudyUpload, error) {
	return store.filter(func(row entity.StudyUpload) bool {
		return row.TenantID == tenantID && row.Readable() && row.InstanceCount > 0 && (userID == "" || row.UploadedByUserID == userID)
	}), nil
}

// HasUploadsHiddenFrom implements the repository.
func (store *Memory) HasUploadsHiddenFrom(_ context.Context, tenantID, userID string, viewAll bool) (bool, error) {
	return len(store.filter(func(row entity.StudyUpload) bool {
		visible := row.Readable() && row.TenantID == tenantID && (viewAll || row.UploadedByUserID == userID)
		return row.ClosedReason != entity.UploadClosedPromoted && !visible && (store.Owned == nil || !store.Owned(row.StudyInstanceUID))
	})) > 0, nil
}

// SelectExpiredUploads implements the repository.
func (store *Memory) SelectExpiredUploads(_ context.Context, now time.Time, limit int) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadLive && !row.ExpiresAt.After(now)
	}), limit)
}

// SelectAbandonedUploads implements the repository.
func (store *Memory) SelectAbandonedUploads(_ context.Context, startedBefore time.Time, limit int) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadClaimed && !row.UploadedAt.After(startedBefore)
	}), limit)
}

// SelectIdleUploads implements the repository.
func (store *Memory) SelectIdleUploads(_ context.Context, now time.Time, limit int) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadReceiving && row.ReceivingUntil != nil && !row.ReceivingUntil.After(now)
	}), limit)
}

// SelectPurgingUploads implements the repository.
func (store *Memory) SelectPurgingUploads(_ context.Context, limit int) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool { return row.Status == entity.UploadPurging }), limit)
}

// CountUploadsByStatus implements the repository.
func (store *Memory) CountUploadsByStatus(_ context.Context, now time.Time) ([]entity.UploadStateCount, error) {
	before := now.Add(-entity.UploadSweepInterval)
	var counts []entity.UploadStateCount
	for _, status := range entity.UploadStatuses {
		count := entity.UploadStateCount{Status: status}
		for _, row := range store.filter(func(row entity.StudyUpload) bool { return row.Status == status }) {
			count.Uploads++
			if (status == entity.UploadPurging && row.StatusChangedAt.Before(before)) ||
				(status == entity.UploadReceiving && row.ReceivingUntil != nil && row.ReceivingUntil.Before(before)) ||
				(status == entity.UploadLive && row.ExpiresAt.Before(before)) ||
				(status == entity.UploadClaimed && row.UploadedAt.Before(before.Add(-entity.AbandonedUploadAge))) {
				count.Overdue++
			}
		}
		if count.Uploads > 0 {
			counts = append(counts, count)
		}
	}
	return counts, nil
}

var _ repository.OrthancStudyUploadRepositoryInterface = (*Memory)(nil)

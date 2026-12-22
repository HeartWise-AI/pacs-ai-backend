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
	// instances holds, by upload, the instances recorded and whether refused.
	instances map[string]map[string]bool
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
	if upload.LeaseUntil == nil && (upload.Status == entity.UploadReceiving || upload.Status == entity.UploadPurging) {
		lapsed := upload.StatusChangedAt
		upload.LeaseUntil = &lapsed
	}
	mustBeLegal(upload)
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

// mustBeLegal fails like the CHECK constraints of migration 000026.
func mustBeLegal(row entity.StudyUpload) {
	closed, receiving := row.Status == entity.UploadClosed, row.Status == entity.UploadReceiving
	leased := receiving || row.Status == entity.UploadPurging
	if !slices.Contains(entity.UploadStatuses, row.Status) ||
		closed != (row.ClosedReason != "") || closed != (row.DeletedAt != nil) ||
		row.InstanceCount < 0 || (row.Status == entity.UploadLive && row.InstanceCount == 0) ||
		(row.Status == entity.UploadClaimed && row.InstanceCount != 0) ||
		row.OpenRequests < 0 || (!receiving && row.OpenRequests != 0) ||
		leased != (row.LeaseUntil != nil) || (!receiving && row.UncertainUntil != nil) {
		panic(fmt.Sprintf("violates check constraint: %+v", row))
	}
}

func later(current, next *time.Time) *time.Time {
	if current == nil || (next != nil && next.After(*current)) {
		return next
	}
	return current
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
			if open || (row.TenantID == upload.TenantID && row.HoldsStudyFrom(upload.UploadedByUserID)) {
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
	mustBeLegal(created)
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
		held := row.LeaseUntil != nil && row.LeaseUntil.After(change.At)
		uncertain := row.UncertainUntil != nil
		expired := !row.ExpiresAt.After(change.At)
		stored := row.InstanceCount > 0
		if !slices.Contains(change.From, row.Status) ||
			(change.Requests > 0 && expired) ||
			(change.To == entity.UploadPurging && row.Status != entity.UploadPurging && !expired) ||
			((change.Reason == entity.UploadClosedAbandoned || change.To == entity.UploadClaimed) && stored) ||
			(change.To == entity.UploadLive && !stored && len(change.Stored)+len(change.Found) == 0) ||
			(change.Epoch != nil && !change.Epoch.Equal(row.StatusChangedAt)) ||
			(change.SettledAfter != nil && (row.OpenRequests != 0 || row.AcceptedRequests != *change.SettledAfter || uncertain)) ||
			(change.Idle && held) {
			break
		}
		if row.Status == change.To {
			row.LeaseUntil = later(row.LeaseUntil, change.Lease())
		} else {
			row.StatusChangedAt, row.LeaseUntil = change.At, change.Lease()
		}
		row.Status, row.ClosedReason = change.To, change.Reason
		if change.To == entity.UploadClosed {
			at := change.At
			row.DeletedAt = &at
		}
		if count := store.record(row.ID, change.Stored, change.Found, change.Dropped); count > 0 {
			row.InstanceCount = count
		}
		if change.To == entity.UploadClosed {
			store.forget(row.ID, false, nil)
		}
		if change.To == entity.UploadReceiving {
			row.OpenRequests = max(row.OpenRequests+change.Requests, 0)
			if change.Uncertain {
				row.UncertainUntil = later(row.UncertainUntil, change.Lease())
			}
		} else {
			row.OpenRequests, row.UncertainUntil = 0, nil
		}
		row.AcceptedRequests += max(change.Requests, 0)
		mustBeLegal(*row)
		return *row, nil
	}
	return entity.StudyUpload{}, entity.ErrUploadTransitionLost
}

// record adds and drops instances of the upload and returns how many it has.
func (store *Memory) record(uploadID string, stored, found, dropped []string) int {
	if store.instances == nil {
		store.instances = map[string]map[string]bool{}
	}
	own := store.instances[uploadID]
	if own == nil {
		own = map[string]bool{}
		store.instances[uploadID] = own
	}
	for _, id := range dropped {
		if refused := own[id]; !refused {
			delete(own, id)
		}
	}
	for _, id := range stored {
		if holder, refused := store.holder(id); holder == "" || refused {
			delete(store.instances[holder], id)
			own[id] = false
		}
	}
	for _, id := range found {
		if holder, _ := store.holder(id); holder == "" {
			own[id] = false
		}
	}
	count := 0
	for _, refused := range own {
		if !refused {
			count++
		}
	}
	return count
}

// holder returns the upload that has the instance, and whether it refused it.
func (store *Memory) holder(id string) (string, bool) {
	for uploadID, held := range store.instances {
		if refused, ok := held[id]; ok {
			return uploadID, refused
		}
	}
	return "", false
}

// forget removes the upload's recorded or refused instances, all without ids.
func (store *Memory) forget(uploadID string, refused bool, ids []string) {
	for id, isRefused := range store.instances[uploadID] {
		if isRefused == refused && (ids == nil || slices.Contains(ids, id)) {
			delete(store.instances[uploadID], id)
		}
	}
}

// SelectUploadInstances implements the repository.
func (store *Memory) SelectUploadInstances(_ context.Context, uploadID string, refused bool) ([]string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	ids := []string{}
	for id, isRefused := range store.instances[uploadID] {
		if isRefused == refused {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// RefuseInstances implements the repository.
func (store *Memory) RefuseInstances(_ context.Context, uploadID string, ids []string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.record(uploadID, nil, nil, nil)
	for _, id := range ids {
		if holder, refused := store.holder(id); holder == "" || refused || holder == uploadID {
			delete(store.instances[holder], id)
			store.instances[uploadID][id] = true
		}
	}
	return nil
}

// LeaseRefusedDeletion implements the repository.
func (store *Memory) LeaseRefusedDeletion(_ context.Context, uploadID string, at, until time.Time) (bool, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	var leased *entity.StudyUpload
	for _, row := range store.rows {
		if row.ID == uploadID {
			leased = row
		}
	}
	if leased == nil || (leased.DeletingUntil != nil && leased.DeletingUntil.After(at)) {
		return false, nil
	}
	for _, row := range store.rows {
		if row.StudyInstanceUID == leased.StudyInstanceUID && row.Status == entity.UploadReceiving {
			return false, nil
		}
	}
	leased.DeletingUntil = &until
	return true, nil
}

// ForgetRefusedInstances implements the repository.
func (store *Memory) ForgetRefusedInstances(_ context.Context, uploadID string, ids []string) error {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.forget(uploadID, true, append([]string{}, ids...))
	for _, row := range store.rows {
		if row.ID == uploadID {
			row.DeletingUntil = nil
		}
	}
	return nil
}

// SelectRefusingUploads implements the repository.
func (store *Memory) SelectRefusingUploads(_ context.Context, limit int, skip []string) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		for _, refused := range store.instances[row.ID] {
			if refused {
				return !slices.Contains(skip, row.ID)
			}
		}
		return false
	}), limit)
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
func (store *Memory) SelectExpiredUploads(_ context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadLive && !row.ExpiresAt.After(now) && !slices.Contains(skip, row.ID)
	}), limit)
}

// SelectAbandonedUploads implements the repository.
func (store *Memory) SelectAbandonedUploads(_ context.Context, startedBefore time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadClaimed && !row.UploadedAt.After(startedBefore) && !slices.Contains(skip, row.ID)
	}), limit)
}

// SelectIdleUploads implements the repository.
func (store *Memory) SelectIdleUploads(_ context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadReceiving && !row.LeaseUntil.After(now) && !slices.Contains(skip, row.ID)
	}), limit)
}

// SelectPurgingUploads implements the repository.
func (store *Memory) SelectPurgingUploads(_ context.Context, now time.Time, limit int, skip []string) ([]entity.StudyUpload, error) {
	return first(store.filter(func(row entity.StudyUpload) bool {
		return row.Status == entity.UploadPurging && !row.LeaseUntil.After(now) && !slices.Contains(skip, row.ID)
	}), limit)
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
				(status == entity.UploadReceiving && row.LeaseUntil != nil && row.LeaseUntil.Before(before)) ||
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

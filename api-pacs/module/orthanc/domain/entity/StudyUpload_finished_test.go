package entity

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// An upload is finished only in its own live state, once no request was
// accepted for UploadSettleAfter: never while instances are being written
// (receiving, a request open, a request that did not tell what it stored)
// or deleted (purging), and not once it is closed.
func TestAnUploadIsFinishedOnlyWhenNothingIsWrittenOrDeleted(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := now.Add(time.Hour)
	live := StudyUpload{Status: UploadLive, InstanceCount: 4, StatusChangedAt: now.Add(-UploadSettleAfter)}
	require.True(t, live.Finished(now))

	for name, change := range map[string]func(*StudyUpload){
		"claimed":                     func(u *StudyUpload) { u.Status = UploadClaimed },
		"receiving":                   func(u *StudyUpload) { u.Status = UploadReceiving },
		"being deleted":               func(u *StudyUpload) { u.Status = UploadPurging },
		"closed":                      func(u *StudyUpload) { u.Status = UploadClosed },
		"a request storing":           func(u *StudyUpload) { u.OpenRequests = 1 },
		"a request of unknown result": func(u *StudyUpload) { u.UncertainUntil = &later },
		"its last request just ended": func(u *StudyUpload) { u.StatusChangedAt = now.Add(-UploadSettleAfter + time.Millisecond) },
	} {
		t.Run(name, func(t *testing.T) {
			upload := live
			change(&upload)
			require.False(t, upload.Finished(now))
		})
	}

	// Every state that writes or deletes instances is one of those above.
	for _, status := range UploadStatuses {
		upload := live
		upload.Status = status
		require.Equal(t, status == UploadLive, upload.Finished(now), string(status))
	}
}

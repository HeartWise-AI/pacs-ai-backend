package entity

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUploadTransitionsAreTheTablesOnly(t *testing.T) {
	allowed := map[[2]UploadStatus]bool{
		{UploadClaimed, UploadReceiving}:   true,
		{UploadClaimed, UploadLive}:        true,
		{UploadClaimed, UploadClosed}:      true,
		{UploadReceiving, UploadReceiving}: true,
		{UploadReceiving, UploadLive}:      true,
		{UploadReceiving, UploadClaimed}:   true,
		{UploadReceiving, UploadClosed}:    true,
		{UploadLive, UploadReceiving}:      true,
		{UploadLive, UploadLive}:           true,
		{UploadLive, UploadPurging}:        true,
		{UploadLive, UploadClosed}:         true,
		{UploadPurging, UploadClosed}:      true,
	}
	for _, from := range append([]UploadStatus{"", "unknown"}, UploadStatuses...) {
		for _, to := range append([]UploadStatus{"", "unknown"}, UploadStatuses...) {
			require.Equal(t, allowed[[2]UploadStatus{from, to}], from.CanBecome(to), "%s to %s", from, to)
			change := UploadTransition{ID: "u", From: []UploadStatus{from}, To: to, At: time.Now()}
			if to == UploadClosed {
				change.Reason = UploadClosedKept
			}
			err := change.Validate()
			if allowed[[2]UploadStatus{from, to}] {
				require.NoError(t, err, "%s to %s", from, to)
			} else {
				require.ErrorIs(t, err, ErrUploadTransitionInvalid, "%s to %s", from, to)
			}
		}
	}
}

func TestEveryUploadChangeFollowsTheTable(t *testing.T) {
	now := time.Now()
	for _, change := range []UploadTransition{
		AcceptUploadRequest("u", now), EndUploadRequest("u", now), CountUploadInProgress("u", 1, now),
		SettleUpload("u", 0, 1, now), SettleUpload("u", 1, 1, now), SettleIdleUpload("u", 0, now), SettleIdleUpload("u", 1, now),
		PurgeUpload("u", now), FinishPurge("u", UploadClosedDeleted, now), AbandonUpload("u", now), PromoteUpload("u", now),
	} {
		require.NoError(t, change.Validate(), "%+v", change)
	}
	for name, change := range map[string]UploadTransition{
		"closed without a reason":   {ID: "u", From: []UploadStatus{UploadLive}, To: UploadClosed, At: now},
		"open with a reason":        {ID: "u", From: []UploadStatus{UploadLive}, To: UploadPurging, At: now, Reason: UploadClosedKept},
		"request outside receiving": {ID: "u", From: []UploadStatus{UploadClaimed}, To: UploadLive, At: now, Requests: 1},
		"no expected state":         {ID: "u", To: UploadLive, At: now},
	} {
		require.ErrorIs(t, change.Validate(), ErrUploadTransitionInvalid, name)
	}
	require.Greater(t, UploadReceivingLease, UploadRequestLimit, "a request ends before retention may judge its upload")
}

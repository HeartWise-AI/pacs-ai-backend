package entity

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUploadTransitionsAreTheTablesOnly(t *testing.T) {
	allowed := map[[2]UploadStatus]bool{
		{UploadClaimed, UploadReceiving}:   true,
		{UploadClaimed, UploadClosed}:      true,
		{UploadReceiving, UploadReceiving}: true,
		{UploadReceiving, UploadLive}:      true,
		{UploadReceiving, UploadClaimed}:   true,
		{UploadReceiving, UploadClosed}:    true,
		{UploadLive, UploadReceiving}:      true,
		{UploadLive, UploadLive}:           true,
		{UploadLive, UploadPurging}:        true,
		{UploadLive, UploadClosed}:         true,
		{UploadPurging, UploadPurging}:     true,
		{UploadPurging, UploadClosed}:      true,
	}
	for _, from := range append([]UploadStatus{"", "unknown"}, UploadStatuses...) {
		for _, to := range append([]UploadStatus{"", "unknown"}, UploadStatuses...) {
			require.Equal(t, allowed[[2]UploadStatus{from, to}], from.CanBecome(to), "%s to %s", from, to)
			change := UploadTransition{ID: "u", From: []UploadStatus{from}, To: to, At: time.Now()}
			switch to {
			case UploadReceiving:
				change.Requests = 1
			case UploadClosed:
				change.Reason, change.Idle = UploadClosedKept, true
				if from == UploadClaimed || from == UploadReceiving {
					change.Reason = UploadClosedAbandoned
				} else if from == UploadLive {
					change.Reason = UploadClosedPromoted
				}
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
	empty, stored := StudyUpload{ID: "u", Status: UploadReceiving}, StudyUpload{ID: "u", Status: UploadReceiving, InstanceCount: 2}
	one := []string{"i"}
	for _, change := range []UploadTransition{
		AcceptUploadRequest("u", now), ChangeUpload("u", one, now), EndUploadRequest(empty, nil, nil, true, now), EndUploadRequest(empty, one, one, false, now),
		FindInstances(empty, one, one, now), RecordInstances(empty, one, nil, now), RecordInstances(StudyUpload{ID: "u", Status: UploadLive}, one, one, now),
		SettleUpload(empty, now), SettleUpload(stored, now),
		SettleIdleUpload(empty, nil, nil, now), SettleIdleUpload(empty, one, nil, now), SettleIdleUpload(stored, nil, one, now), SettleIdleUpload(stored, one, nil, now),
		PurgeUpload("u", now), ResumePurge("u", now),
		FinishPurge("u", UploadClosedDeleted, now), FinishPurge("u", UploadClosedKept, now), FinishPurge("u", UploadClosedMissing, now),
		AbandonUpload("u", now), PromoteUpload("u", now),
	} {
		require.NoError(t, change.Validate(), "%+v", change)
	}
	for name, change := range map[string]UploadTransition{
		"closed without a reason":       {ID: "u", From: []UploadStatus{UploadLive}, To: UploadClosed, At: now},
		"open with a reason":            {ID: "u", From: []UploadStatus{UploadLive}, To: UploadPurging, At: now, Reason: UploadClosedKept},
		"request outside receiving":     {ID: "u", From: []UploadStatus{UploadClaimed}, To: UploadLive, At: now, Requests: 1},
		"no expected state":             {ID: "u", To: UploadLive, At: now},
		"live deleted without a purge":  {ID: "u", From: []UploadStatus{UploadLive}, To: UploadClosed, At: now, Reason: UploadClosedDeleted},
		"live abandoned":                {ID: "u", From: []UploadStatus{UploadLive}, To: UploadClosed, At: now, Reason: UploadClosedAbandoned, Idle: true},
		"abandoned while requests run":  {ID: "u", From: []UploadStatus{UploadReceiving}, To: UploadClosed, At: now, Reason: UploadClosedAbandoned},
		"promoted during a purge":       {ID: "u", From: []UploadStatus{UploadPurging}, To: UploadClosed, At: now, Reason: UploadClosedPromoted},
		"closed for the legacy reason":  {ID: "u", From: []UploadStatus{UploadPurging}, To: UploadClosed, At: now, Reason: UploadClosedLegacy},
		"closed for an unknown reason":  {ID: "u", From: []UploadStatus{UploadPurging}, To: UploadClosed, At: now, Reason: "other"},
		"receiving without a request":   {ID: "u", From: []UploadStatus{UploadClaimed}, To: UploadReceiving, At: now},
		"receiving by ending a request": {ID: "u", From: []UploadStatus{UploadLive}, To: UploadReceiving, At: now, Requests: -1},
		"two requests at once":          {ID: "u", From: []UploadStatus{UploadClaimed}, To: UploadReceiving, At: now, Requests: 2},
		"claimed with instances":        {ID: "u", From: []UploadStatus{UploadReceiving}, To: UploadClaimed, At: now, Stored: one},
		"claimed with found instances":  {ID: "u", From: []UploadStatus{UploadReceiving}, To: UploadClaimed, At: now, Found: one},
		"stored into a purge":           {ID: "u", From: []UploadStatus{UploadLive}, To: UploadPurging, At: now, Stored: one},
	} {
		require.ErrorIs(t, change.Validate(), ErrUploadTransitionInvalid, name)
	}
	require.Greater(t, UploadReceivingLease, UploadRequestLimit, "a request ends before retention may judge its upload")
	require.Greater(t, UploadPurgeLease, UploadPurgeLimit, "a purge ends before another pass may take it over")
	require.Greater(t, UploadSweepInterval, UploadPurgeLease, "the next pass resumes a failed purge")
}

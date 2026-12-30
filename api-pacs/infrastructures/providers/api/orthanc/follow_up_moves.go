package orthanc

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"

	"api-pacs/infrastructures/providers/api/orthanc/types"
)

// A follow-up move fetches the series an exam got in the PACS after it was
// retrieved. It is a background move that comes after all the others, one at
// a time. A follow-up starts only when no other background move waits or
// runs. What of it still waits for its turn holds nobody back: it does not
// count as a move of the exam (unfinishedForStudy), and a retrieval or a run
// someone asks for drops it (DropWaitingFollowUps).
//
// Its number (first follow-up of the exam, second, ...) is kept in the saved
// request of the move (move_store.go), so the count outlives a restart of
// api-pacs for as long as a move is remembered (trackedMoveLifetime). It is
// taken out of what is sent to Orthanc.
const (
	followUpField        = "FollowUp"
	followUpMovePriority = 0 // below every other move in Orthanc
)

// ErrFollowUpMustWait: the follow-up cannot start now. Nothing was kept of it.
var ErrFollowUpMustWait = errors.New("the follow-up waits for the other background moves")

type followUpKey struct{}

// WithFollowUp marks a background retrieve as the nth follow-up of its exam.
func WithFollowUp(ctx context.Context, number int) context.Context {
	return context.WithValue(ctx, followUpKey{}, number)
}

// FollowUpNumber is the number WithFollowUp gave; 0 without one.
func FollowUpNumber(ctx context.Context) int {
	number, _ := ctx.Value(followUpKey{}).(int)
	return number
}

// markFollowUp writes the number of the follow-up ctx stands for, if any, in
// a move request.
func markFollowUp(ctx context.Context, request map[string]interface{}) {
	if number := FollowUpNumber(ctx); number > 0 {
		request[followUpField] = number
		request["Priority"] = followUpMovePriority
	}
}

// requestFollowUp reads the number, as written here (int) or read back from
// JSON (float64); 0 for any other move.
func requestFollowUp(request map[string]interface{}) int {
	switch value := request[followUpField].(type) {
	case int:
		return value
	case float64:
		return int(value)
	}
	return 0
}

// withoutFollowUp is the request as Orthanc knows it.
func withoutFollowUp(request map[string]interface{}) map[string]interface{} {
	if _, marked := request[followUpField]; !marked {
		return request
	}
	request = maps.Clone(request)
	delete(request, followUpField)
	return request
}

// waitingFollowUp reports whether the move is one of a follow-up that waits
// for its turn, or to be sent again, and moves nothing now.
func (move *trackedMove) waitingFollowUp() bool {
	return requestFollowUp(move.request) > 0 && !move.done && (move.queued || !move.retryAt.IsZero())
}

// BackgroundMovesUnfinished reports whether a background move of any study
// waits or runs.
func BackgroundMovesUnfinished() bool {
	seriesMoves.mu.Lock()
	defer seriesMoves.mu.Unlock()
	for _, move := range seriesMoves.moves {
		if move.background && !move.done {
			return true
		}
	}
	return false
}

// followUpMayStart also asks Orthanc, which has background moves api-pacs did
// not send.
func (o *OrthancAPI) followUpMayStart(ctx context.Context) bool {
	if BackgroundMovesUnfinished() {
		return false
	}
	busy, err := o.backgroundMovesInOrthanc(ctx)
	return err == nil && busy == 0
}

// DropWaitingFollowUps gives up the follow-up moves of a study that wait:
// someone asked for the study, and the normal way brings what is missing.
func DropWaitingFollowUps(studyInstanceUID string) {
	if dropped := seriesMoves.dropWaitingFollowUps(studyInstanceUID); dropped > 0 {
		log.Printf("[retrieve] %d waiting follow-up moves dropped: the exam was asked for", dropped)
	}
}

func (t *moveTracker) dropWaitingFollowUps(studyInstanceUID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	dropped := 0
	for id, move := range t.moves {
		if move.waitingFollowUp() && slices.ContainsFunc(move.parts, func(part movePart) bool { return part.studyInstanceUID == studyInstanceUID }) {
			t.finishLocked(id, move, string(types.JobFailure), "Dropped: the exam was asked for", "")
			dropped++
		}
	}
	return dropped
}

// followUps is how many follow-ups the study had: those of which a move was
// sent.
func (t *moveTracker) followUps(studyInstanceUID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	highest := 0
	for _, move := range t.moves {
		for _, part := range move.parts {
			if part.studyInstanceUID == studyInstanceUID && move.attempts > 0 {
				highest = max(highest, requestFollowUp(move.request))
			}
		}
	}
	return highest
}

// followUpUnderWay reports whether a follow-up move was sent to Orthanc and
// has no final state yet.
func (t *moveTracker) followUpUnderWay() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, move := range t.moves {
		if requestFollowUp(move.request) > 0 && !move.done && !move.queued {
			return true
		}
	}
	return false
}

package orthanc

import (
	"context"
	"errors"
	"log"
	"maps"
	"slices"
	"strings"
	"time"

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
//
// One made while the exam still grows is marked so, and counted apart: it takes
// nothing from the follow-ups of an exam that rested.
const (
	followUpField        = "FollowUp"
	followUpGrowingField = "FollowUpWhileGrowing"
	followUpMovePriority = 0 // below every other move in Orthanc
)

// ErrFollowUpMustWait: the follow-up cannot start now. Nothing was kept of it.
var ErrFollowUpMustWait = errors.New("the follow-up waits for the other background moves")

type followUpKey struct{}

type followUpMark struct {
	number  int
	growing bool
}

// WithFollowUp marks a background retrieve as the nth follow-up of its exam.
func WithFollowUp(ctx context.Context, number int) context.Context {
	return context.WithValue(ctx, followUpKey{}, followUpMark{number: number})
}

// WithFollowUpWhileGrowing marks one as the nth made while its exam grows. It
// moves the angiogram series of which nothing is stored, and only these: the
// PACS may still be receiving the others, which wait for the exam to rest.
func WithFollowUpWhileGrowing(ctx context.Context, number int) context.Context {
	return context.WithValue(ctx, followUpKey{}, followUpMark{number: number, growing: true})
}

// FollowUpNumber is the number the context was marked with; 0 without one.
func FollowUpNumber(ctx context.Context) int {
	mark, _ := ctx.Value(followUpKey{}).(followUpMark)
	return mark.number
}

// FollowUpWhileGrowing reports a mark of WithFollowUpWhileGrowing.
func FollowUpWhileGrowing(ctx context.Context) bool {
	mark, _ := ctx.Value(followUpKey{}).(followUpMark)
	return mark.growing
}

// markFollowUp writes the number of the follow-up ctx stands for, if any, in
// a move request.
func markFollowUp(ctx context.Context, request map[string]interface{}) {
	if number := FollowUpNumber(ctx); number > 0 {
		request[followUpField] = number
		if FollowUpWhileGrowing(ctx) {
			request[followUpGrowingField] = true
		}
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
	delete(request, followUpGrowingField)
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

// wholeAngiogramSeries keeps what a follow-up made while the exam grows moves.
func wholeAngiogramSeries(plan []plannedMove) []plannedMove {
	return slices.DeleteFunc(plan, func(move plannedMove) bool {
		return move.kind != moveWholeSeries || !strings.EqualFold(strings.TrimSpace(move.series.Modality), "XA")
	})
}

// followUps gives the follow-ups the study had, those of which a move was
// sent: when each was asked for once the exam had rested, in order, the highest
// number of these, and how many there were while it grew. The number is not their
// count: the first ones are forgotten (trackedMoveLifetime) before the others.
func (t *moveTracker) followUps(studyInstanceUID string) (rested []time.Time, last, growing int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	asked := map[int]time.Time{}
	for _, move := range t.moves {
		number := requestFollowUp(move.request)
		if number == 0 || move.attempts == 0 ||
			!slices.ContainsFunc(move.parts, func(part movePart) bool { return part.studyInstanceUID == studyInstanceUID }) {
			continue
		}
		if whileGrowing, _ := move.request[followUpGrowingField].(bool); whileGrowing {
			growing = max(growing, number)
			continue
		}
		last = max(last, number)
		if at, known := asked[number]; !known || move.trackedAt.Before(at) {
			asked[number] = move.trackedAt
		}
	}
	return slices.SortedFunc(maps.Values(asked), time.Time.Compare), last, growing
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

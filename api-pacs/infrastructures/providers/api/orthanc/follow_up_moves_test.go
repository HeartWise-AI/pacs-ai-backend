package orthanc

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"api-pacs/infrastructures/providers/api/orthanc/types"
)

func movedSeries(move map[string]interface{}) string {
	uid, _ := move["Resources"].([]interface{})[0].(map[string]interface{})["SeriesInstanceUID"].(string)
	return uid
}

// followUpFixture is an exam with one stored series and two that came to the
// PACS after it was retrieved.
func followUpFixture(t *testing.T) (*OrthancAPI, *diffOrthanc, *memoryStore, *time.Time) {
	t.Helper()
	now := time.Unix(1000, 0)
	withTracker(t, &now)
	lists, answers := seriesInstanceLists, studySeriesAnswers
	seriesInstanceLists = &instanceListCache{lists: map[string]instanceList{}, failures: map[string]instanceList{}, now: time.Now}
	studySeriesAnswers = &seriesAnswerCache{answers: map[string]seriesAnswer{}, failures: map[string]seriesAnswer{}, now: time.Now}
	t.Cleanup(func() { seriesInstanceLists, studySeriesAnswers = lists, answers })
	seriesMoves.now = func() time.Time { now = now.Add(time.Millisecond); return now }
	store := newMemoryStore()
	_ = seriesMoves.useStore(store)
	fake := &diffOrthanc{
		remote: map[string][]string{"s1": {"a"}, "s2": {"b"}, "s3": {"c"}},
		local:  map[string][]string{"s1": {"a"}},
	}
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)
	return Init(server.URL), fake, store, &now
}

func fetchLate(t *testing.T, api *OrthancAPI, number int) []types.QueryModalityResponse {
	t.Helper()
	answers, err := api.RetrieveModalityStudyBySeries(WithFollowUp(context.Background(), number), "PACS", "LOCAL", "1.2.3", false)
	if err != nil || len(answers) != 2 {
		t.Fatalf("answers = %+v, err = %v; want the two missing series", answers, err)
	}
	return answers
}

func restedFollowUps(studyInstanceUID string) int {
	asked, _, _ := seriesMoves.followUps(studyInstanceUID)
	return len(asked)
}

func dispatchMoves(t *testing.T, api *OrthancAPI) {
	t.Helper()
	if err := api.DispatchBackgroundMoves(); err != nil {
		t.Fatal(err)
	}
}

func TestAFollowUpThatCannotStartLeavesNothing(t *testing.T) {
	api, fake, _, _ := followUpFixture(t)
	refused := func(why string, kept int) {
		t.Helper()
		_, err := api.RetrieveModalityStudyBySeries(WithFollowUp(context.Background(), 1), "PACS", "LOCAL", "1.2.3", false)
		if !errors.Is(err, ErrFollowUpMustWait) || len(seriesMoves.moves) != kept || len(fake.moves) != 0 || restedFollowUps("1.2.3") != 0 {
			t.Fatalf("%s: err = %v, moves kept = %d, sent = %d", why, err, len(seriesMoves.moves), len(fake.moves))
		}
	}
	fake.jobs = []types.GetJobResponse{backgroundJob("Running", 3)}
	refused("a move someone else sent to Orthanc", 0)
	fake.jobs = nil
	other := types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: "9.9", SeriesInstanceUID: "new"}
	seriesMoves.enqueue("queued-new", "PACS", seriesMoveRequest(other, "LOCAL", 1), other)
	refused("a background move that waits", 1)
	seriesMoves.dispatched("queued-new", "job-new")
	refused("a background move under way", 1)
	seriesMoves.finish("queued-new", types.GetJobResponse{State: "Success"})
	if answers := fetchLate(t, api, 1); len(answers) != 2 {
		t.Fatal("not started although nothing else moves")
	}
}

func TestFollowUpMovesComeLastOneAtATimeAndAreCounted(t *testing.T) {
	api, fake, store, now := followUpFixture(t)
	answers := fetchLate(t, api, 2)
	if len(fake.moves) != 0 || restedFollowUps("1.2.3") != 0 {
		t.Fatalf("moves = %+v; want them sent by the supervisor, and counted once sent", fake.moves)
	}

	// Another exam, asked for later, is sent first.
	*now = now.Add(time.Minute)
	other := types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: "9.9", SeriesInstanceUID: "new"}
	seriesMoves.enqueue("queued-new", "PACS", seriesMoveRequest(other, "LOCAL", 1), other)
	dispatchMoves(t, api)
	if len(fake.moves) != 2 || movedSeries(fake.moves[0]) != "new" || movedSeries(fake.moves[1]) != "s2" {
		t.Fatalf("moves = %+v; want the new exam, then one follow-up although a slot is free", fake.moves)
	}
	if _, sent := fake.moves[1][followUpField]; sent || fake.moves[1]["Priority"].(float64) != 0 {
		t.Fatalf("follow-up sent as %+v; want priority 0 and no field Orthanc does not know", fake.moves[1])
	}

	for range 2 { // as it is, then after a restart
		if got := restedFollowUps("1.2.3"); got != 1 || restedFollowUps("9.9") != 0 {
			t.Fatalf("follow-ups = %d; want the one that was sent, and none of the other exam", got)
		}
		if !seriesMoves.followUpUnderWay() || !BackgroundMovesUnfinished() {
			t.Fatal("the follow-up sent is not seen as under way")
		}
		restart(t, store, now)
	}

	seriesMoves.verifiedCount(answers[0].ID, 1) // its image is stored
	seriesMoves.finish(answers[0].ID, types.GetJobResponse{State: "Success"})
	dispatchMoves(t, api)
	if len(fake.moves) != 3 || movedSeries(fake.moves[2]) != "s3" {
		t.Fatalf("moves = %+v; want the next series once the first is over", fake.moves)
	}
}

func TestFollowUpsWhileTheExamGrowsAreCountedApart(t *testing.T) {
	api, fake, store, now := followUpFixture(t)
	var sent []map[string]interface{}
	finish := func(answers []types.QueryModalityResponse) {
		for _, answer := range answers {
			dispatchMoves(t, api)
			seriesMoves.verifiedCount(answer.ID, 1)
			seriesMoves.finish(answer.ID, types.GetJobResponse{State: "Success"})
		}
		sent, fake.moves = append(sent, fake.moves...), nil // over in Orthanc
	}
	growing, err := api.RetrieveModalityStudyBySeries(WithFollowUpWhileGrowing(context.Background(), 4), "PACS", "LOCAL", "1.2.3", false)
	if err != nil {
		t.Fatal(err)
	}
	finish(growing)
	for _, field := range []string{followUpField, followUpGrowingField} {
		if _, known := sent[0][field]; known {
			t.Fatalf("sent as %+v; Orthanc does not know %s", sent[0], field)
		}
	}
	asked := now.Add(time.Hour)
	*now = asked
	finish(fetchLate(t, api, 1)) // the fake store kept nothing: the same series again
	for range 2 {                // and after a restart
		facts, err := api.StudyStoredFacts(context.Background(), []string{"PACS"}, "LOCAL", "1.2.3", nil)
		if err != nil || facts.FollowUpsWhileGrowing != 4 || len(facts.FollowUps) != 1 || facts.FollowUps[0].Sub(asked).Abs() > time.Second {
			t.Fatalf("while growing %d, rested %v, err %v; want 4, and one at %s", facts.FollowUpsWhileGrowing, facts.FollowUps, err, asked)
		}
		restart(t, store, now)
	}
}

func TestAFollowUpThatWaitsIsNoMoveOfTheExam(t *testing.T) {
	api, _, _, _ := followUpFixture(t)
	active := func() bool {
		facts, err := api.StudyStoredFacts(context.Background(), []string{"PACS"}, "LOCAL", "1.2.3", nil)
		if err != nil {
			t.Fatal(err)
		}
		return facts.MovesActive
	}
	answers := fetchLate(t, api, 1)
	if active() {
		t.Fatal("nothing moves yet: a run must not wait for it")
	}
	dispatchMoves(t, api)
	if !active() {
		t.Fatal("a series is being moved")
	}
	seriesMoves.failed(answers[0].ID) // waits to be sent again
	if active() {
		t.Fatal("one move waits for its next attempt, the other for its turn")
	}
}

func TestARetrievalOrARunSomeoneAskedForDropsWhatWaits(t *testing.T) {
	for name, asked := range map[string]func(*testing.T, *OrthancAPI) int{
		"a run": func(*testing.T, *OrthancAPI) int { DropWaitingFollowUps("1.2.3"); return 1 },
		"the viewer": func(t *testing.T, api *OrthancAPI) int {
			if _, err := api.RetrieveModalityStudyBySeries(context.Background(), "PACS", "LOCAL", "1.2.3", true); err != nil {
				t.Fatal(err)
			}
			return 3
		},
	} {
		t.Run(name, func(t *testing.T) {
			api, fake, store, now := followUpFixture(t)
			fetchLate(t, api, 1)
			dispatchMoves(t, api) // s2 is on its way, s3 waits
			DropWaitingFollowUps("9.9")
			if len(seriesMoves.waiting()) != 1 {
				t.Fatal("dropped for another exam")
			}
			sent := asked(t, api)
			for range 2 { // and after a restart
				if waiting := seriesMoves.waiting(); len(waiting) != 0 || len(fake.moves) != sent {
					t.Fatalf("waiting = %+v, sent = %d; want none and %d", waiting, len(fake.moves), sent)
				}
				if !seriesMoves.followUpUnderWay() || restedFollowUps("1.2.3") != 1 {
					t.Fatal("the move that was sent goes on, and counts")
				}
				restart(t, store, now)
			}
		})
	}
}

func TestTheSeriesOfAStudyAreAskedForAsLongAsTheCallerWaits(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		select {
		case <-release:
		case <-request.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := Init(server.URL).FindModalitySeriesByStudy(ctx, "PACS", "LOCAL", "1.2.3")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > 5*time.Second {
		t.Fatalf("err = %v after %s; want the end of the caller's time", err, time.Since(started))
	}
}

func TestTheNumberOfAFollowUpDoesNotComeBackOnceTheFirstIsForgotten(t *testing.T) {
	_, _, _, now := followUpFixture(t)
	start := *now
	one := series("s9", "9", "1")
	ask := func(at time.Duration) {
		*now = start.Add(at)
		_, last, _ := seriesMoves.followUps("1.2.3")
		request := seriesMoveRequest(one, "LOCAL", 0)
		markFollowUp(WithFollowUp(context.Background(), last+1), request)
		id := at.String()
		seriesMoves.enqueue(id, "PACS", request, one)
		seriesMoves.dispatched(id, "job-"+id)
	}
	for _, at := range []time.Duration{0, 90 * time.Minute, 24*time.Hour + 5*time.Minute, 24*time.Hour + 15*time.Minute} {
		ask(at)
	}
	asked, last, _ := seriesMoves.followUps("1.2.3")
	if last != 4 || len(asked) != 3 {
		t.Fatalf("highest number %d, times %v; want 4, and the three of the last day", last, asked)
	}
}

func TestAFollowUpWhileTheExamGrowsMovesWholeAngiogramSeriesOnly(t *testing.T) {
	api, fake, _, _ := followUpFixture(t)
	fake.remote["s1"] = []string{"a", "a2"} // stored in part
	fake.modality = map[string]string{"s1": "XA", "s2": "XA", "s3": "SR"}
	retrieve := func(ctx context.Context) []types.QueryModalityResponse {
		answers, err := api.RetrieveModalityStudyBySeries(ctx, "PACS", "LOCAL", "1.2.3", false)
		if err != nil {
			t.Fatal(err)
		}
		return answers
	}
	answers := retrieve(WithFollowUpWhileGrowing(context.Background(), 1))
	if len(answers) != 1 || answers[0].SeriesInstanceUID != "s2" || fake.instanceQueries != 0 {
		t.Fatalf("answers = %+v, image lists asked = %d; want the one missing angiogram series, and no list", answers, fake.instanceQueries)
	}
	DropWaitingFollowUps("1.2.3")
	if answers = retrieve(WithFollowUp(context.Background(), 1)); len(answers) != 3 {
		t.Fatalf("answers = %+v; want all three once the exam rested", answers)
	}
}

// The most C-MOVE requests the follow-ups of one exam can make, with the limits
// of late_images.go (8 while it grows, 12 once it rested): every move fails and
// is sent four times, and each fetch has as many jobs as it can.
func TestTheMostMovesTheFollowUpsOfAnExamCanSend(t *testing.T) {
	api, fake, _, now := followUpFixture(t)
	fake.jobState = "Failure"
	fake.remote = map[string][]string{"s1": {"a", "a2"}, "s2": {"b", "b2"}, "s3": {"c", "c2"}}
	fake.local = map[string][]string{"s1": {"a"}, "s2": {"b"}, "s3": {"c"}}
	fake.unlisted = "s3"
	for _, uid := range []string{"s4", "s5", "s6", "s7", "s8", "s9"} {
		fake.remote[uid] = []string{uid}
	}
	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "true")
	fetch := func(ctx context.Context) int {
		before := len(fake.moves)
		if _, err := api.RetrieveModalityStudyBySeries(ctx, "PACS", "LOCAL", "1.2.3", false); err != nil {
			t.Fatal(err)
		}
		for range 200 {
			if !BackgroundMovesUnfinished() {
				return len(fake.moves) - before
			}
			api.superviseOnce(context.Background())
			*now = now.Add(31 * time.Second)
		}
		t.Fatal("the moves do not end")
		return 0
	}
	total := 0
	for number := 1; number <= 8; number++ {
		sent := fetch(WithFollowUpWhileGrowing(context.Background(), number))
		if total += sent; sent != 16 {
			t.Fatalf("%d moves while growing; want 4 jobs, 4 times each", sent)
		}
	}
	for number := 1; number <= 12; number++ {
		sent := fetch(WithFollowUp(context.Background(), number))
		if total += sent; sent != 20 {
			t.Fatalf("%d moves once rested; want 5 jobs, 4 times each", sent)
		}
	}
	if total != 368 {
		t.Fatalf("%d moves in all; want 368", total)
	}
}

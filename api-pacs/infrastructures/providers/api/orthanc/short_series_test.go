package orthanc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"

	"github.com/stretchr/testify/require"
)

func shortExamFake(listed map[string][]string) *factsOrthanc {
	nine := []string{"i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9"}
	return &factsOrthanc{
		pacsSeries:   map[string][]map[string]string{"pacs": {pacsSeries("s1", "10"), pacsSeries("s2", "10")}},
		pacsImages:   listed,
		stored:       []map[string]interface{}{storedOrthancSeries("s1", 10, "", true), storedOrthancSeries("s2", 9, "", true)},
		storedImages: map[string][]string{"s2": nine},
	}
}

func finishedMove(t *testing.T, jobID, seriesUID, state string) {
	t.Helper()
	trackMove(jobID, types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: factsStudy, SeriesInstanceUID: seriesUID, NumberOfSeriesRelatedInstances: "10"})
	seriesMoves.mu.Lock()
	seriesMoves.finishLocked(jobID, seriesMoves.moves[jobID], state, "", "")
	seriesMoves.mu.Unlock()
}

// Third review, major 7: the image-level answer is kept like the
// series-level one, and a PACS whose image-level query fails is not asked
// again decision after decision.
func TestTheImagesOfAShortSeriesAreAskedOnceForTheDecisionsMadeInARow(t *testing.T) {
	nine := []string{"i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9"}
	fake := shortExamFake(map[string][]string{"pacs/s2": nine})
	api := factsAPI(t, fake)

	for range 4 { // four models of one exam, one after the other
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.True(t, facts.ShortVerified)
	}

	require.Equal(t, 1, fake.imageQueries)
	require.Equal(t, 1, fake.queries("pacs"))
}

func TestAPACSWhoseImageLevelQueryFailsIsNotAskedDecisionAfterDecision(t *testing.T) {
	fake := shortExamFake(nil)
	fake.pacsImagesDown = true
	api := factsAPI(t, fake)

	for range 4 {
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.False(t, facts.ShortVerified)
		require.False(t, facts.SourceUnanswered, "the series-level answer stands")
	}

	require.Equal(t, 1, fake.imageQueries)
}

// Third review, blocker 2: a PACS that cannot list the images of a series.
func TestAShortSeriesItsPACSCannotListIsAcceptedOnlyAfterAMoveThatEndedWell(t *testing.T) {
	t.Run("never moved: incomplete, a retrieval moves it whole first", func(t *testing.T) {
		api := factsAPI(t, shortExamFake(nil))
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.False(t, facts.ShortVerified)
		require.False(t, facts.ShortUnlisted)
	})

	t.Run("its move failed: incomplete", func(t *testing.T) {
		api := factsAPI(t, shortExamFake(nil))
		finishedMove(t, "job-s2", "s2", string(types.JobFailure))
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.False(t, facts.ShortUnlisted)
	})

	t.Run("moved with success, and the PACS announces the same count again", func(t *testing.T) {
		fake := shortExamFake(nil)
		api := factsAPI(t, fake)
		finishedMove(t, "job-s2", "s2", string(types.JobSuccess))
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.False(t, facts.ShortVerified)
		require.True(t, facts.ShortUnlisted)
		require.Equal(t, 2, fake.queries("pacs"), "the counts are asked a second time, not read from the kept answer")
	})

	t.Run("moved with success, but the PACS now announces another count", func(t *testing.T) {
		fake := shortExamFake(nil)
		api := factsAPI(t, fake)
		finishedMove(t, "job-s2", "s2", string(types.JobSuccess))
		_, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		fake.mu.Lock()
		fake.pacsSeries["pacs"] = []map[string]string{pacsSeries("s1", "10"), pacsSeries("s2", "12")}
		fake.mu.Unlock()
		studySeriesAnswers.forget()
		// The first answer of this decision says 12, as the second does;
		// the exam is short of 12 and was moved when 10 were announced.
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.Equal(t, 1, facts.Missing)
		require.True(t, facts.ShortUnlisted, "same count twice in this decision")

		// The count changes between the two questions of one decision.
		studySeriesAnswers.forget()
		fake.mu.Lock()
		fake.changeCountAfter = fake.pacsQueries["pacs"] + 1
		fake.mu.Unlock()
		facts, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.Equal(t, 1, facts.Missing)
		require.False(t, facts.ShortUnlisted)
	})
}

// Third review, blocker 1: counts decide for a copy that received images a
// moment ago, so they are not read from an answer kept for longer.
func TestCountsOfACopyThatIsNotAtRestAreNotReadFromAnOldAnswer(t *testing.T) {
	fake := &factsOrthanc{
		pacsSeries: map[string][]map[string]string{"pacs": {pacsSeries("s1", "10")}},
		stored:     []map[string]interface{}{storedOrthancSeries("s1", 10, "", false)},
	}
	api := factsAPI(t, fake)
	now := time.Unix(5000, 0)
	studySeriesAnswers.now = func() time.Time { return now }
	t.Cleanup(func() { studySeriesAnswers.now = time.Now })

	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Zero(t, facts.Missing)
	require.Equal(t, 1, fake.queries("pacs"))

	// A moment later: the kept answer is recent enough.
	now = now.Add(unstableSeriesAnswerLifetime - time.Second)
	_, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, 1, fake.queries("pacs"))

	// Later, the PACS has a second series: an answer kept for longer than
	// the images are old is asked again, and the new series is seen.
	now = now.Add(2 * time.Second)
	fake.mu.Lock()
	fake.pacsSeries["pacs"] = append(fake.pacsSeries["pacs"], pacsSeries("s2", "10"))
	fake.mu.Unlock()
	facts, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, 2, fake.queries("pacs"))
	require.Equal(t, 1, facts.Missing)
}

// --- the mover applies the same rule ---

// shortMoveOrthanc answers for one series "s1" of study 1.2.3 that the PACS
// announces with three images.
type shortMoveOrthanc struct {
	t *testing.T
	// storedAfter: the images stored once each attempt ended, the last one
	// for good.
	storedAfter [][]string
	listed      []string // the images the PACS lists; nil: it lists none
	moves       []map[string]interface{}
	attempts    int
}

func (fake *shortMoveOrthanc) stored() []string {
	return fake.storedAfter[min(max(fake.attempts-1, 0), len(fake.storedAfter)-1)]
}

func (fake *shortMoveOrthanc) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/jobs/"):
		_ = json.NewEncoder(w).Encode(types.GetJobResponse{ID: strings.TrimPrefix(r.URL.Path, "/jobs/"), State: "Success", Progress: 100})
	case r.Method == http.MethodGet && r.URL.Path == "/jobs":
		_ = json.NewEncoder(w).Encode([]types.GetJobResponse{})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query"):
		var request struct{ Level string }
		_ = json.NewDecoder(r.Body).Decode(&request)
		_ = json.NewEncoder(w).Encode(types.QueryModalityResponse{ID: strings.ToLower(request.Level)})
	case r.Method == http.MethodGet && r.URL.Path == "/queries/instance/answers":
		answers := []map[string]string{}
		for _, uid := range fake.listed {
			answers = append(answers, map[string]string{"SOPInstanceUID": uid})
		}
		_ = json.NewEncoder(w).Encode(answers)
	case r.Method == http.MethodGet && r.URL.Path == "/queries/series/answers":
		_ = json.NewEncoder(w).Encode([]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "3")})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/move"):
		var body map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		fake.moves = append(fake.moves, body)
		fake.attempts++
		_ = json.NewEncoder(w).Encode(types.QueryModalityResponse{ID: "attempt"})
	case r.Method == http.MethodPost && r.URL.Path == "/tools/find":
		stored := []map[string]interface{}{}
		if len(fake.stored()) > 0 {
			stored = append(stored, map[string]interface{}{
				"ID": "orthanc-s1", "Instances": fake.stored(), "IsStable": false,
				"MainDicomTags": map[string]string{"SeriesInstanceUID": "s1"},
			})
		}
		_ = json.NewEncoder(w).Encode(stored)
	case r.Method == http.MethodGet && r.URL.Path == "/series/orthanc-s1/instances":
		images := []map[string]interface{}{}
		for _, uid := range fake.stored() {
			images = append(images, map[string]interface{}{"MainDicomTags": map[string]string{"SOPInstanceUID": uid}})
		}
		_ = json.NewEncoder(w).Encode(images)
	default:
		fake.t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// endOfMove polls the move of s1 until it has a final state.
func endOfMove(t *testing.T, fake *shortMoveOrthanc) types.GetJobResponse {
	t.Helper()
	now := time.Unix(1000, 0)
	withTracker(t, &now)
	seriesInstanceLists.forget()
	t.Cleanup(seriesInstanceLists.forget)
	fake.t, fake.attempts = t, 1
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	api := Init(server.URL)
	trackMove("job-1", series("s1", "1", "3"))

	var job types.GetJobResponse
	for range 20 {
		job, _ = api.GetJobInfo(context.Background(), "job-1")
		now = now.Add(time.Minute)
		if job.State == "Failure" || job.State == "Success" {
			break
		}
	}
	return job
}

// Third review, blocker 2: the PACS announces three images and has two. The
// move that brought both is complete, as the gate says of the stored exam.
func TestAMoveShortOfAnInflatedCountIsCompleteWhenThePACSListsNoOtherImage(t *testing.T) {
	fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1", "i2"}}, listed: []string{"i1", "i2"}}

	job := endOfMove(t, fake)

	require.Equal(t, "Success", job.State)
	require.Empty(t, fake.moves, "nothing is moved again")
	require.True(t, seriesMoves.movedWithSuccess("1.2.3", "s1"))
}

func TestAMoveThatLeftAListedImageBehindIsRetriedAndFails(t *testing.T) {
	fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1", "i2"}}, listed: []string{"i1", "i2", "i3"}}

	job := endOfMove(t, fake)

	require.Equal(t, "Failure", job.State)
	require.Contains(t, job.ErrorDescription, "2 of 3")
	require.Len(t, fake.moves, maxSeriesMoveAttempts-1)
	require.False(t, seriesMoves.movedWithSuccess("1.2.3", "s1"))
}

func TestAMoveShortOnAPACSThatListsNoImage(t *testing.T) {
	t.Run("every attempt ends with the same images: ended, left to the gate", func(t *testing.T) {
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1", "i2"}}}

		job := endOfMove(t, fake)

		require.Equal(t, "Success", job.State)
		require.Len(t, fake.moves, maxSeriesMoveAttempts-1, "the series is moved again first")
		require.True(t, seriesMoves.movedWithSuccess("1.2.3", "s1"))
	})

	t.Run("the last attempt still brought an image: a transfer that loses images fails", func(t *testing.T) {
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1"}, {"i1"}, {"i1"}, {"i1", "i2"}}}

		job := endOfMove(t, fake)

		require.Equal(t, "Failure", job.State)
		require.Contains(t, job.ErrorDescription, "2 of 3")
	})

	t.Run("with the gate off: failed on the count, as before", func(t *testing.T) {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1", "i2"}}, listed: []string{"i1", "i2"}}

		job := endOfMove(t, fake)

		require.Equal(t, "Failure", job.State)
		require.Contains(t, job.ErrorDescription, "2 of 3")
	})
}

// Third review, major 4: a partly stored series of a PACS that lists no
// image is moved whole; before, it was skipped and never completed.
func TestRetrieveMovesAPartlyStoredSeriesWholeWhenThePACSListsNoImage(t *testing.T) {
	retrieve := func(t *testing.T, fake *shortMoveOrthanc) ([]types.QueryModalityResponse, error) {
		now := time.Unix(1000, 0)
		withTracker(t, &now)
		seriesInstanceLists.forget()
		t.Cleanup(seriesInstanceLists.forget)
		fake.t, fake.attempts = t, 1
		server := httptest.NewServer(fake)
		t.Cleanup(server.Close)
		return Init(server.URL).RetrieveModalityStudyBySeries(context.Background(), "PACS", "LOCAL", "1.2.3", true)
	}

	t.Run("no list: the series is moved whole", func(t *testing.T) {
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1"}}}
		answers, err := retrieve(t, fake)
		require.NoError(t, err)
		require.Len(t, answers, 1)
		require.Len(t, fake.moves, 1)
		require.Equal(t, "Series", fake.moves[0]["Level"])
	})

	t.Run("a list: only the missing images are moved", func(t *testing.T) {
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1"}}, listed: []string{"i1", "i2", "i3"}}
		_, err := retrieve(t, fake)
		require.NoError(t, err)
		require.Len(t, fake.moves, 1)
		require.Equal(t, "Instance", fake.moves[0]["Level"])
		require.Len(t, fake.moves[0]["Resources"], 2)
	})

	t.Run("with the gate off: skipped, as before", func(t *testing.T) {
		t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1"}}}
		_, err := retrieve(t, fake)
		require.EqualError(t, err, apiError.DuplicateRecord)
		require.Empty(t, fake.moves)
	})
}

// Gate-off parity: a series announced with no image is moved when it is not
// stored, as before the gate; with the gate it is never moved, and an exam
// of such series only, of which nothing is stored, is not there to have.
func TestASeriesAnnouncedWithNoImageIsMovedOnlyWithTheGateOff(t *testing.T) {
	stub := []types.QueryModalitySeriesAnswersResponse{series("stub", "1", "0")}

	require.Empty(t, planStudyMoves(stub, nil))

	t.Setenv("EXAM_COMPLETE_GATE_ENABLED", "false")
	plan := planStudyMoves(stub, nil)
	require.Len(t, plan, 1)
	require.Equal(t, moveWholeSeries, plan[0].kind)
}

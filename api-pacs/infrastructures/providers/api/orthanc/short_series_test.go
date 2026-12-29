package orthanc

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

// Fourth review, blocker 1: a series stored with fewer images than
// announced is complete only on a positive answer of its PACS. No list, an
// empty list, a failure: the series is not complete, whatever happened to it
// before (a move that ended well, a copy at rest), and that is never read as
// "the PACS has no more images".
func TestAShortSeriesIsNeverCompleteWithoutAListFromItsPACS(t *testing.T) {
	requireIncomplete := func(t *testing.T, fake *factsOrthanc) {
		t.Helper()
		api := factsAPI(t, fake)
		finishedMove(t, "job-s2", "s2", string(types.JobSuccess))
		for range 2 {
			facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
			require.NoError(t, err)
			require.True(t, facts.Stable)
			require.Equal(t, 1, facts.Missing)
			require.False(t, facts.ShortVerified)
			require.Equal(t, 10, facts.IncompleteAnnounced)
			require.Equal(t, 9, facts.IncompleteStored)
			for _, series := range facts.SeriesFacts {
				require.Equal(t, series.SeriesInstanceUID == "s1", series.Complete, series.SeriesInstanceUID)
			}
		}
	}

	t.Run("the PACS lists no image", func(t *testing.T) { requireIncomplete(t, shortExamFake(nil)) })

	t.Run("the image-level query fails", func(t *testing.T) {
		fake := shortExamFake(map[string][]string{"pacs/s2": {"i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9"}})
		fake.pacsImagesDown = true
		requireIncomplete(t, fake)
	})

	t.Run("the series was moved when fewer images were announced", func(t *testing.T) {
		fake := shortExamFake(nil)
		fake.pacsSeries["pacs"] = []map[string]string{pacsSeries("s1", "10"), pacsSeries("s2", "12")}
		api := factsAPI(t, fake)
		finishedMove(t, "job-s2", "s2", string(types.JobSuccess))
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.Equal(t, 1, facts.Missing)
		require.False(t, facts.ShortVerified)
		require.Equal(t, 12, facts.IncompleteAnnounced)
	})

	t.Run("a positive list: complete", func(t *testing.T) {
		api := factsAPI(t, shortExamFake(map[string][]string{"pacs/s2": {"i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9"}}))
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.True(t, facts.ShortVerified)
		require.Zero(t, facts.IncompleteAnnounced)
		for _, series := range facts.SeriesFacts {
			require.True(t, series.Complete, series.SeriesInstanceUID)
		}
	})
}

// A caller who leaves while a PACS is asked gets its own error, not facts.
func TestStudyStoredFactsOfACallerWhoLeftAreNotADecision(t *testing.T) {
	nine := []string{"i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9"}
	fake := shortExamFake(map[string][]string{"pacs/s2": nine})
	ctx, cancel := context.WithCancel(context.Background())
	fake.onImageQuery = cancel // the caller leaves while the PACS lists the images
	api := factsAPI(t, fake)

	_, err := api.StudyStoredFacts(ctx, []string{"pacs"}, "LOCAL", factsStudy, nil)

	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, fake.imageQueries)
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
	listFails   bool     // the image-level query fails
	mu          sync.Mutex
	moves       []map[string]interface{}
	attempts    int
}

func (fake *shortMoveOrthanc) stored() []string {
	fake.mu.Lock()
	defer fake.mu.Unlock()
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
	case r.Method == http.MethodGet && r.URL.Path == "/queries/instance/answers" && fake.listFails:
		w.WriteHeader(http.StatusInternalServerError)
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
		fake.mu.Lock()
		fake.moves = append(fake.moves, body)
		fake.attempts++
		fake.mu.Unlock()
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
}

func TestAMoveThatLeftAListedImageBehindIsRetriedAndFails(t *testing.T) {
	fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1", "i2"}}, listed: []string{"i1", "i2", "i3"}}

	job := endOfMove(t, fake)

	require.Equal(t, "Failure", job.State)
	require.Contains(t, job.ErrorDescription, "2 of 3")
	require.Len(t, fake.moves, maxSeriesMoveAttempts-1)
}

// Fourth review, blocker 1: a move that ends short on a PACS that gives no
// list, or whose list cannot be read, fails after its attempts. It is never
// accepted for having ended twice with the same images.
func TestAMoveShortOnAPACSThatGivesNoListFails(t *testing.T) {
	for name, fake := range map[string]*shortMoveOrthanc{
		"it lists no image":               {storedAfter: [][]string{{"i1", "i2"}}},
		"the image-level query fails":     {storedAfter: [][]string{{"i1", "i2"}}, listed: []string{"i1", "i2"}, listFails: true},
		"the transfer still loses images": {storedAfter: [][]string{{"i1"}, {"i1"}, {"i1"}, {"i1", "i2"}}},
	} {
		t.Run(name, func(t *testing.T) {
			job := endOfMove(t, fake)

			require.Equal(t, "Failure", job.State)
			require.Contains(t, job.ErrorDescription, "2 of 3")
			require.Len(t, fake.moves, maxSeriesMoveAttempts-1, "the series is moved again first")
		})
	}

	// Two readers of the same move at its last attempt reach the same end.
	t.Run("read by several at once", func(t *testing.T) {
		fake := &shortMoveOrthanc{storedAfter: [][]string{{"i1", "i2"}}}
		now := time.Unix(1000, 0)
		withTracker(t, &now)
		seriesInstanceLists.forget()
		t.Cleanup(seriesInstanceLists.forget)
		fake.t, fake.attempts = t, 1
		server := httptest.NewServer(fake)
		t.Cleanup(server.Close)
		api := Init(server.URL)
		trackMove("job-1", series("s1", "1", "3"))
		states := make(chan string, 64)
		for range 16 {
			var readers sync.WaitGroup
			for range 4 {
				readers.Add(1)
				go func() {
					defer readers.Done()
					job, _ := api.GetJobInfo(context.Background(), "job-1")
					states <- job.State
				}()
			}
			readers.Wait()
			seriesMoves.mu.Lock()
			now = now.Add(time.Minute)
			seriesMoves.mu.Unlock()
		}
		close(states)
		for state := range states {
			require.NotEqual(t, "Success", state)
		}
		job, _ := api.GetJobInfo(context.Background(), "job-1")
		require.Equal(t, "Failure", job.State)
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

// Fourth review, minor: a move of more short series than a PACS is asked
// about for one decision is not verified image by image, and no PACS is asked.
func TestAMoveOfManyShortSeriesIsNotVerifiedImageByImage(t *testing.T) {
	asked := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked = true
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	short := make([]movePart, maxShortSeriesChecked+1)

	require.Equal(t, shortUnknown, Init(server.URL).shortPartsState("job-many", short))
	require.False(t, asked)
}

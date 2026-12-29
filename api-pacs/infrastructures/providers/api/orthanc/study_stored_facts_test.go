package orthanc

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/orthanc/types"
)

// Invented identifier: no exam of a real site.
const factsStudy = "1.2.826.0.1.3680043.8.498.999900010001"

func storedCounts(remote []types.QueryModalitySeriesAnswersResponse, counts ...int) map[string]storedSeries {
	local := map[string]storedSeries{}
	for index, count := range counts {
		if count > 0 {
			local[remote[index].SeriesInstanceUID] = storedSeries{instances: count, lastUpdate: "20260102T030405", stable: true}
		}
	}
	return local
}

func TestStudyStoredFactsComparesEverySeriesWithThePACS(t *testing.T) {
	remote := []types.QueryModalitySeriesAnswersResponse{
		series("s1", "1", "10"), series("s2", "2", "4"), series("s3", "3", "7"),
	}
	withStub := []types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "0")}
	withExtra := storedCounts(remote, 10, 4, 7)
	withExtra["report"] = storedSeries{instances: 1, lastUpdate: "20260102T040000", stable: true}
	arriving := storedCounts(remote, 10, 4, 7)
	arriving["s3"] = storedSeries{instances: 7, lastUpdate: "20260102T050000"}

	for name, tc := range map[string]struct {
		remote []types.QueryModalitySeriesAnswersResponse
		local  map[string]storedSeries
		picked []string
		want   types.StudyStoredFacts
	}{
		"every series with every image": {remote, storedCounts(remote, 10, 4, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 21, Stable: true, Fingerprint: "3/21/20260102T030405"}},
		"one image short in one series": {remote, storedCounts(remote, 10, 3, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 1, LocalSeries: 3, LocalInstances: 20, Stable: true, Fingerprint: "3/20/20260102T030405"}},
		"one series not stored": {remote, storedCounts(remote, 10, 4, 0), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 1, LocalSeries: 2, LocalInstances: 14, Stable: true, Fingerprint: "2/14/20260102T030405"}},
		"nothing stored": {remote, storedCounts(remote), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 3, Fingerprint: "0/0/"}},
		"more stored than announced is enough": {remote, storedCounts(remote, 10, 5, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 22, Stable: true, Fingerprint: "3/22/20260102T030405"}},
		"a stored series the PACS does not list (a report written back) is not counted against it": {remote, withExtra, nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 4, LocalInstances: 22, Stable: true, Fingerprint: "4/22/20260102T040000"}},
		"a series that received an image lately: the store does not call the exam stable": {remote, arriving, nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 21, Fingerprint: "3/21/20260102T050000"}},
		"a stored series without an announced count": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "")},
			storedCounts(remote, 10, 4), nil,
			types.StudyStoredFacts{Series: 2, AnnouncedSeries: 2, Announced: 10, Uncounted: 1, LocalSeries: 2, LocalInstances: 14, Stable: true, Fingerprint: "2/14/20260102T030405"}},
		"a series without a count that is not stored is missing": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "")},
			storedCounts(remote, 10), nil,
			types.StudyStoredFacts{Series: 2, AnnouncedSeries: 2, Announced: 10, Missing: 1, LocalSeries: 1, LocalInstances: 10, Stable: true, Fingerprint: "1/10/20260102T030405"}},
		// Review blocker 1: the complete exam below used to count one series missing, for ever.
		"a series announced with no image is not required, stored or not": {withStub, storedCounts(withStub, 10, 0), nil,
			types.StudyStoredFacts{Series: 1, AnnouncedSeries: 2, Announced: 10, LocalSeries: 1, LocalInstances: 10, Stable: true, Fingerprint: "1/10/20260102T030405"}},
		"an exam announced with no image at all requires no series": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "0"), series("s2", "2", "0")}, storedCounts(remote), nil,
			types.StudyStoredFacts{AnnouncedSeries: 2, Fingerprint: "0/0/"}},
		"a series listed twice counts once, with its highest count": {
			append([]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "8")}, remote...), storedCounts(remote, 9, 4, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 1, LocalSeries: 3, LocalInstances: 20, Stable: true, Fingerprint: "3/20/20260102T030405"}},
		"an entry without a series identifier is ignored": {
			append([]types.QueryModalitySeriesAnswersResponse{series("", "9", "5")}, remote...), storedCounts(remote, 10, 4, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 21, Stable: true, Fingerprint: "3/21/20260102T030405"}},
		"no PACS answer: the store alone": {nil, storedCounts(remote, 10, 4), nil,
			types.StudyStoredFacts{LocalSeries: 2, LocalInstances: 14, Stable: true, Fingerprint: "2/14/20260102T030405"}},
		"picked series: only those are described, the missing rest is not held against them": {remote, storedCounts(remote, 10, 4, 0), []string{"s1", "s2"},
			types.StudyStoredFacts{Picked: true, Series: 2, AnnouncedSeries: 2, Announced: 14, LocalSeries: 2, LocalInstances: 14, Stable: true, Fingerprint: "2/14/20260102T030405"}},
		"a picked series short of its count": {remote, storedCounts(remote, 10, 3, 7), []string{"s2"},
			types.StudyStoredFacts{Picked: true, Series: 1, AnnouncedSeries: 1, Announced: 4, Missing: 1, LocalSeries: 1, LocalInstances: 3, Stable: true, Fingerprint: "1/3/20260102T030405"}},
		"a picked series neither stored nor announced is required": {remote, storedCounts(remote, 10, 4, 7), []string{"s1", "s9"},
			types.StudyStoredFacts{Picked: true, Series: 2, AnnouncedSeries: 2, Announced: 10, Missing: 1, LocalSeries: 1, LocalInstances: 10, Stable: true, Fingerprint: "1/10/20260102T030405"}},
		"a picked series stored and not announced (written here) is fine": {remote, withExtra, []string{"report"},
			types.StudyStoredFacts{Picked: true, LocalSeries: 1, LocalInstances: 1, Stable: true, Fingerprint: "1/1/20260102T040000"}},
	} {
		require.Equal(t, tc.want, studyStoredFacts(tc.remote, tc.local, tc.picked), name)
	}
}

func TestUnfinishedForStudyReadsTheMovesWithoutAFinalState(t *testing.T) {
	tracker := newMoveTracker()
	tracker.moves["job-other"] = &trackedMove{parts: []movePart{{studyInstanceUID: "1.2.3", seriesInstanceUID: "s1"}}}
	tracker.moves["job-done"] = &trackedMove{done: true, parts: []movePart{{studyInstanceUID: factsStudy, seriesInstanceUID: "s1"}}}
	require.False(t, tracker.unfinishedForStudy(factsStudy, nil), "another exam's move and an ended move do not count")

	tracker.moves["job-waiting"] = &trackedMove{background: true, queued: true, parts: []movePart{
		{studyInstanceUID: "1.2.3", seriesInstanceUID: "s2"},
		{studyInstanceUID: factsStudy, seriesInstanceUID: "s2"},
	}}
	require.True(t, tracker.unfinishedForStudy(factsStudy, nil), "a move waiting for a slot counts")
	require.False(t, tracker.unfinishedForStudy(factsStudy+".1", nil))
	require.True(t, tracker.unfinishedForStudy(factsStudy, []string{"s1", "s2"}), "a move of a picked series counts")
	require.False(t, tracker.unfinishedForStudy(factsStudy, []string{"s1"}), "a move of a series nobody picked does not")
}

// factsOrthanc is an Orthanc that answers the series-level query of its
// modalities and the stored series of a study. Like Orthanc, it returns at
// most findLimit stored series for one request and pages with Limit and Since.
type factsOrthanc struct {
	mu          sync.Mutex
	pacsQueries map[string]int
	pacsSeries  map[string][]map[string]string // by modality; missing: it does not have the study
	pacsDown    map[string]bool
	pacsHangs   map[string]bool
	stored      []map[string]interface{}
	findLimit   int
	finds       int
}

func (fake *factsOrthanc) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query"):
			modality := strings.Split(strings.TrimPrefix(r.URL.Path, "/modalities/"), "/")[0]
			fake.pacsQueries[modality]++
			down, hangs := fake.pacsDown[modality], fake.pacsHangs[modality]
			fake.mu.Unlock()
			if hangs {
				// The server sees the caller leave only once the body is read.
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
				return
			}
			if down {
				http.Error(w, "the modality does not answer", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"ID": "query-" + modality, "Path": "/queries/query-" + modality})
			return
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/queries/query-"):
			modality := strings.Split(strings.TrimPrefix(r.URL.Path, "/queries/query-"), "/")[0]
			answers := fake.pacsSeries[modality]
			if answers == nil {
				answers = []map[string]string{}
			}
			_ = json.NewEncoder(w).Encode(answers)
		case r.Method == http.MethodPost && r.URL.Path == "/tools/find":
			fake.finds++
			var request struct{ Limit, Since int }
			_ = json.NewDecoder(r.Body).Decode(&request)
			stored := fake.stored
			if request.Since < len(stored) {
				stored = stored[request.Since:]
			} else {
				stored = nil
			}
			limit := fake.findLimit
			if request.Limit > 0 && (limit == 0 || request.Limit < limit) {
				limit = request.Limit
			}
			if limit > 0 && len(stored) > limit {
				stored = stored[:limit]
			}
			if stored == nil {
				stored = []map[string]interface{}{}
			}
			_ = json.NewEncoder(w).Encode(stored)
		default:
			t.Errorf("unexpected Orthanc request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
		fake.mu.Unlock()
	})
}

func (fake *factsOrthanc) queries(modality string) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.pacsQueries[modality]
}

func pacsSeries(uid, count string) map[string]string {
	return map[string]string{"StudyInstanceUID": factsStudy, "SeriesInstanceUID": uid, "NumberOfSeriesRelatedInstances": count}
}

func storedOrthancSeries(uid string, instances int, lastUpdate string, stable bool) map[string]interface{} {
	return map[string]interface{}{
		"ID": "orthanc-" + uid, "Instances": make([]string, instances), "LastUpdate": lastUpdate, "IsStable": stable,
		"MainDicomTags": map[string]string{"SeriesInstanceUID": uid},
	}
}

func factsAPI(t *testing.T, fake *factsOrthanc) *OrthancAPI {
	t.Helper()
	now := time.Unix(1000, 0)
	withTracker(t, &now)
	studySeriesAnswers.forget()
	t.Cleanup(studySeriesAnswers.forget)
	if fake.pacsQueries == nil {
		fake.pacsQueries = map[string]int{}
	}
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)
	return Init(server.URL)
}

func TestStudyStoredFactsReadsThePACSTheStoreAndTheMoves(t *testing.T) {
	fake := &factsOrthanc{
		pacsSeries: map[string][]map[string]string{"pacs": {pacsSeries("s1", "10"), pacsSeries("s2", "4"), pacsSeries("s3", "0")}},
		stored: []map[string]interface{}{
			storedOrthancSeries("s1", 10, "20260102T030405", true), storedOrthancSeries("s2", 3, "20260102T030410", false),
		},
	}
	api := factsAPI(t, fake)

	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, types.StudyStoredFacts{
		PACSSource: true, Series: 2, AnnouncedSeries: 3, Announced: 14, Missing: 1, LocalSeries: 2, LocalInstances: 13,
		Fingerprint: "2/13/20260102T030410",
	}, facts)

	// A move of the exam under way, the viewer's included, is reported.
	trackMove("job-viewer", types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: factsStudy, SeriesInstanceUID: "s2"})
	facts, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.True(t, facts.MovesActive)
	// Picked series: only a move of one of them counts.
	facts, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, []string{"s1"})
	require.NoError(t, err)
	require.False(t, facts.MovesActive)
	require.Equal(t, 0, facts.Missing)
	require.True(t, facts.Stable)

	// The decisions of one exam made in a row cost one series-level query.
	for range 5 {
		_, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
	}
	require.Equal(t, 1, fake.queries("pacs"))
}

func TestStudyStoredFactsKeepsAnAnswerAcrossTwoWorkerPassesAndAsksAgainAfterwards(t *testing.T) {
	fake := &factsOrthanc{
		pacsSeries: map[string][]map[string]string{"pacs": {pacsSeries("s1", "10")}},
		stored:     []map[string]interface{}{storedOrthancSeries("s1", 10, "20260102T030405", true)},
	}
	api := factsAPI(t, fake)
	now := time.Unix(5000, 0)
	studySeriesAnswers.now = func() time.Time { return now }
	t.Cleanup(func() { studySeriesAnswers.now = time.Now })

	_, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	now = now.Add(61 * time.Second)
	_, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, 1, fake.queries("pacs"), "the pass a minute later does not ask the PACS again")
	now = now.Add(studySeriesAnswerLifetime)
	_, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, 2, fake.queries("pacs"))
}

// Review major 5: the modality asked first does not have the study, the
// second does. The exam is compared with the one that has it.
func TestStudyStoredFactsComparesWithWhicheverPACSHasTheStudy(t *testing.T) {
	fake := &factsOrthanc{
		pacsSeries: map[string][]map[string]string{"pacs-b": {pacsSeries("s1", "10"), pacsSeries("s2", "4")}},
		stored:     []map[string]interface{}{storedOrthancSeries("s1", 10, "20260102T030405", true)},
	}
	api := factsAPI(t, fake)

	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs-a", "pacs-b", "pacs-a"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.True(t, facts.PACSSource)
	require.False(t, facts.SourceUnanswered)
	require.Equal(t, 1, facts.Missing)
	require.Equal(t, 1, fake.queries("pacs-a"), "a modality named twice is asked once")

	// No modality has it: an exam no PACS lists, which is not an error.
	facts, err = api.StudyStoredFacts(context.Background(), []string{"pacs-a"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.False(t, facts.PACSSource)
	require.False(t, facts.SourceUnanswered)

	// No modality given: the PACS is not asked at all.
	facts, err = api.StudyStoredFacts(context.Background(), nil, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.False(t, facts.PACSSource)
}

// Review blocker 4: a PACS that does not answer is not a PACS without the
// study, and it is not asked again study after study.
func TestStudyStoredFactsDoesNotAskAFailingPACSStudyAfterStudy(t *testing.T) {
	fake := &factsOrthanc{
		pacsDown: map[string]bool{"pacs": true},
		stored:   []map[string]interface{}{storedOrthancSeries("s1", 6, "20260102T030405", true)},
	}
	api := factsAPI(t, fake)
	now := time.Unix(5000, 0)
	studySeriesAnswers.now = func() time.Time { return now }
	t.Cleanup(func() { studySeriesAnswers.now = time.Now })

	for study := range 10 {
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", fmt.Sprintf("%s.%d", factsStudy, study), nil)
		require.NoError(t, err, "the store answered: the facts say the PACS did not")
		require.False(t, facts.PACSSource)
		require.True(t, facts.SourceUnanswered)
		require.Equal(t, 6, facts.LocalInstances)
	}
	require.Equal(t, 1, fake.queries("pacs"))

	// Asked again once the failure is no longer kept, and believed when it answers.
	now = now.Add(modalityFailureLifetime + time.Second)
	fake.mu.Lock()
	fake.pacsDown, fake.pacsSeries = nil, map[string][]map[string]string{"pacs": {pacsSeries("s1", "6")}}
	fake.mu.Unlock()
	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.True(t, facts.PACSSource)
	require.Equal(t, 2, fake.queries("pacs"))
}

// One PACS has the study and answers; another is down: the exam is compared
// with the one that answers.
func TestStudyStoredFactsIgnoresAFailingPACSWhenAnotherHasTheStudy(t *testing.T) {
	fake := &factsOrthanc{
		pacsDown:   map[string]bool{"pacs-a": true},
		pacsSeries: map[string][]map[string]string{"pacs-b": {pacsSeries("s1", "6")}},
		stored:     []map[string]interface{}{storedOrthancSeries("s1", 6, "20260102T030405", true)},
	}
	api := factsAPI(t, fake)

	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs-a", "pacs-b"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.True(t, facts.PACSSource)
	require.False(t, facts.SourceUnanswered)
}

// Review blocker 4: a PACS that hangs does not hold the caller for the
// minutes of the HTTP client: the reading stops with the caller's context.
func TestStudyStoredFactsStopsWaitingForAHangingPACS(t *testing.T) {
	fake := &factsOrthanc{
		pacsHangs: map[string]bool{"pacs": true},
		stored:    []map[string]interface{}{storedOrthancSeries("s1", 6, "20260102T030405", true)},
	}
	api := factsAPI(t, fake)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	started := time.Now()
	_, _ = api.StudyStoredFacts(ctx, []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.Less(t, time.Since(started), 5*time.Second)
}

// Review major 6: Orthanc returns at most its LimitFindResults (200) series
// for one request. An exam of 220 stored series is read whole.
func TestStudyStoredFactsReadsAnExamOfMoreSeriesThanOrthancReturnsAtOnce(t *testing.T) {
	fake := &factsOrthanc{findLimit: 200, pacsSeries: map[string][]map[string]string{}}
	for index := range 220 {
		uid := fmt.Sprintf("s%03d", index)
		fake.pacsSeries["pacs"] = append(fake.pacsSeries["pacs"], pacsSeries(uid, "2"))
		fake.stored = append(fake.stored, storedOrthancSeries(uid, 2, "20260102T030405", true))
	}
	api := factsAPI(t, fake)

	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, 220, facts.LocalSeries)
	require.Equal(t, 440, facts.LocalInstances)
	require.Equal(t, 0, facts.Missing)
	require.True(t, facts.Stable)
}

// A store that ignores Limit and Since returns everything every time: the
// reading ends instead of asking for ever.
func TestStudyStoredFactsEndsOnAStoreThatDoesNotPage(t *testing.T) {
	fake := &factsOrthanc{}
	for index := range storedSeriesPage {
		fake.stored = append(fake.stored, storedOrthancSeries(fmt.Sprintf("s%03d", index), 1, "20260102T030405", true))
	}
	api := factsAPI(t, fake)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.finds++
		fake.mu.Unlock()
		_ = json.NewEncoder(w).Encode(fake.stored)
	}))
	t.Cleanup(server.Close)
	api = Init(server.URL)

	facts, err := api.StudyStoredFacts(context.Background(), nil, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, storedSeriesPage, facts.LocalSeries)
	require.Equal(t, 2, fake.finds)
}

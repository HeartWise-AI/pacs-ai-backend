package orthanc

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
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
			local[remote[index].SeriesInstanceUID] = storedSeries{instances: count, stable: true}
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
	withExtra["report"] = storedSeries{instances: 1, stable: true}
	arriving := storedCounts(remote, 10, 4, 7)
	arriving["s3"] = storedSeries{instances: 7}

	for name, tc := range map[string]struct {
		remote []types.QueryModalitySeriesAnswersResponse
		local  map[string]storedSeries
		picked []string
		want   types.StudyStoredFacts
	}{
		"every series with every image": {remote, storedCounts(remote, 10, 4, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 21, Stable: true}},
		"one image short in one series": {remote, storedCounts(remote, 10, 3, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 1, LocalSeries: 3, LocalInstances: 20, Stable: true}},
		"one series not stored": {remote, storedCounts(remote, 10, 4, 0), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 1, LocalSeries: 2, LocalInstances: 14, Stable: true}},
		"nothing stored": {remote, storedCounts(remote), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 3}},
		"more stored than announced is enough": {remote, storedCounts(remote, 10, 5, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 22, Stable: true}},
		"a stored series the PACS does not list (a report written back) is not counted against it": {remote, withExtra, nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 4, LocalInstances: 22, Stable: true}},
		"a series that received an image lately: the store does not call the exam stable": {remote, arriving, nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 21}},
		"a stored series without an announced count": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "")},
			storedCounts(remote, 10, 4), nil,
			types.StudyStoredFacts{Series: 2, AnnouncedSeries: 2, Announced: 10, Uncounted: 1, LocalSeries: 2, LocalInstances: 14, Stable: true}},
		"a series without a count that is not stored is missing": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "")},
			storedCounts(remote, 10), nil,
			types.StudyStoredFacts{Series: 2, AnnouncedSeries: 2, Announced: 10, Missing: 1, LocalSeries: 1, LocalInstances: 10, Stable: true}},
		// Review blocker 1: the complete exam below used to count one series missing, for ever.
		"a series announced with no image is not required, stored or not": {withStub, storedCounts(withStub, 10, 0), nil,
			types.StudyStoredFacts{Series: 1, AnnouncedSeries: 2, Announced: 10, LocalSeries: 1, LocalInstances: 10, Stable: true}},
		"an exam announced with no image at all requires no series": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "0"), series("s2", "2", "0")}, storedCounts(remote), nil,
			types.StudyStoredFacts{AnnouncedSeries: 2}},
		"a series listed twice counts once, with its highest count": {
			append([]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "8")}, remote...), storedCounts(remote, 9, 4, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, Missing: 1, LocalSeries: 3, LocalInstances: 20, Stable: true}},
		"an entry without a series identifier is ignored": {
			append([]types.QueryModalitySeriesAnswersResponse{series("", "9", "5")}, remote...), storedCounts(remote, 10, 4, 7), nil,
			types.StudyStoredFacts{Series: 3, AnnouncedSeries: 3, Announced: 21, LocalSeries: 3, LocalInstances: 21, Stable: true}},
		"no PACS answer: the store alone": {nil, storedCounts(remote, 10, 4), nil,
			types.StudyStoredFacts{LocalSeries: 2, LocalInstances: 14, Stable: true}},
		"picked series: only those are described, the missing rest is not held against them": {remote, storedCounts(remote, 10, 4, 0), []string{"s1", "s2"},
			types.StudyStoredFacts{Picked: true, Series: 2, AnnouncedSeries: 2, Announced: 14, LocalSeries: 2, LocalInstances: 14, Stable: true}},
		"a picked series short of its count": {remote, storedCounts(remote, 10, 3, 7), []string{"s2"},
			types.StudyStoredFacts{Picked: true, Series: 1, AnnouncedSeries: 1, Announced: 4, Missing: 1, LocalSeries: 1, LocalInstances: 3, Stable: true}},
		"a picked series neither stored nor announced is required": {remote, storedCounts(remote, 10, 4, 7), []string{"s1", "s9"},
			types.StudyStoredFacts{Picked: true, Series: 2, AnnouncedSeries: 2, Announced: 10, Missing: 1, LocalSeries: 1, LocalInstances: 10, Stable: true}},
		"a picked series stored and not announced (written here) is fine": {remote, withExtra, []string{"report"},
			types.StudyStoredFacts{Picked: true, LocalSeries: 1, LocalInstances: 1, Stable: true}},
	} {
		facts, _ := studyStoredFacts(tc.remote, tc.local, tc.picked)
		require.Len(t, facts.SeriesFacts, tc.want.Series, name)
		require.Equal(t, tc.want, totalsOnly(facts), name)
	}

	// The series stored in part are named: only those can be compared with
	// the PACS image by image.
	_, short := studyStoredFacts(remote, storedCounts(remote, 10, 3, 0), nil)
	require.Equal(t, []string{"s2"}, short)

	// A picked series two modalities announce keeps its highest count.
	twice := []types.QueryModalitySeriesAnswersResponse{series("s1", "1", "8"), series("s1", "1", "10")}
	facts, _ := studyStoredFacts(twice, storedCounts(remote, 9), []string{"s1"})
	require.Equal(t, 1, facts.Missing)
}

// A series announced with no image is never moved: a PACS that refuses to
// move an empty series must not fail the exam (review major 8).
func TestPlanStudyMovesNeverMovesASeriesAnnouncedWithNoImage(t *testing.T) {
	plan := planStudyMoves([]types.QueryModalitySeriesAnswersResponse{
		series("s1", "1", "10"), series("stub", "2", "0"), series("s3", "3", ""),
	}, map[string]localSeries{})
	require.Len(t, plan, 2)
	require.Equal(t, "s1", plan[0].series.SeriesInstanceUID)
	require.Equal(t, "s3", plan[1].series.SeriesInstanceUID)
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

// factsOrthanc is an Orthanc that answers the series-level and the
// instance-level queries of its modalities, the stored series of a study and
// the stored images of a series. Like Orthanc, it returns at most findLimit
// stored series for one request and pages with Limit and Since.
type factsOrthanc struct {
	mu          sync.Mutex
	pacsQueries map[string]int
	pacsSeries  map[string][]map[string]string // by modality; missing: it does not have the study
	pacsDown    map[string]bool
	pacsHangs   map[string]bool
	// pacsImages: the images a modality lists for a series, by
	// "modality/series". Missing: it lists none.
	pacsImages     map[string][]string
	pacsImagesDown bool
	onImageQuery   func() // called when a modality is asked for images
	imageQueries   int
	stored         []map[string]interface{}
	storedImages   map[string][]string // by series UID
	findLimit      int
	// changeCountAfter: once a modality answered that many series-level
	// queries, it announces one image more for every series. 0: never.
	changeCountAfter int
	finds            int
	answers          map[string]interface{}
}

func (fake *factsOrthanc) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query"):
			modality := strings.Split(strings.TrimPrefix(r.URL.Path, "/modalities/"), "/")[0]
			var request struct {
				Level string
				Query map[string]string
			}
			_ = json.NewDecoder(r.Body).Decode(&request)
			if fake.answers == nil {
				fake.answers = map[string]interface{}{}
			}
			id := fmt.Sprintf("query-%d", len(fake.answers))
			if request.Level == "Instance" {
				fake.imageQueries++
				if fake.onImageQuery != nil {
					fake.onImageQuery()
				}
				if fake.pacsImagesDown {
					fake.mu.Unlock()
					http.Error(w, "no instance-level query", http.StatusInternalServerError)
					return
				}
				images := []map[string]string{}
				for _, uid := range fake.pacsImages[modality+"/"+request.Query["SeriesInstanceUID"]] {
					images = append(images, map[string]string{"SOPInstanceUID": uid})
				}
				fake.answers[id] = images
			} else {
				fake.pacsQueries[modality]++
				down, hangs := fake.pacsDown[modality], fake.pacsHangs[modality]
				if hangs {
					fake.mu.Unlock()
					<-r.Context().Done()
					return
				}
				if down {
					fake.mu.Unlock()
					http.Error(w, "the modality does not answer", http.StatusInternalServerError)
					return
				}
				series := fake.pacsSeries[modality]
				if series == nil {
					series = []map[string]string{}
				}
				if fake.changeCountAfter > 0 && fake.pacsQueries[modality] > fake.changeCountAfter {
					changed := make([]map[string]string, 0, len(series))
					for _, item := range series {
						count, _ := strconv.Atoi(item["NumberOfSeriesRelatedInstances"])
						changed = append(changed, pacsSeries(item["SeriesInstanceUID"], strconv.Itoa(count+1)))
					}
					series = changed
				}
				fake.answers[id] = series
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"ID": id, "Path": "/queries/" + id})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/queries/"):
			id := strings.Split(strings.TrimPrefix(r.URL.Path, "/queries/"), "/")[0]
			_ = json.NewEncoder(w).Encode(fake.answers[id])
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/series/"):
			uid := strings.TrimPrefix(strings.Split(strings.TrimPrefix(r.URL.Path, "/series/"), "/")[0], "orthanc-")
			images := []map[string]interface{}{}
			for _, sop := range fake.storedImages[uid] {
				images = append(images, map[string]interface{}{"MainDicomTags": map[string]string{"SOPInstanceUID": sop}})
			}
			_ = json.NewEncoder(w).Encode(images)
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

// totalsOnly drops the per-series description of the facts.
func totalsOnly(facts types.StudyStoredFacts) types.StudyStoredFacts {
	facts.SeriesFacts, facts.IncompleteAnnounced, facts.IncompleteStored = nil, 0, 0
	return facts
}

func pacsSeries(uid, count string) map[string]string {
	return map[string]string{"StudyInstanceUID": factsStudy, "SeriesInstanceUID": uid, "NumberOfSeriesRelatedInstances": count}
}

func storedOrthancSeries(uid string, instances int, _ string, stable bool) map[string]interface{} {
	return map[string]interface{}{
		"ID": "orthanc-" + uid, "Instances": make([]string, instances), "IsStable": stable,
		"MainDicomTags": map[string]string{"SeriesInstanceUID": uid},
	}
}

func factsAPI(t *testing.T, fake *factsOrthanc) *OrthancAPI {
	t.Helper()
	now := time.Unix(1000, 0)
	withTracker(t, &now)
	studySeriesAnswers.forget()
	t.Cleanup(studySeriesAnswers.forget)
	seriesInstanceLists.forget()
	t.Cleanup(seriesInstanceLists.forget)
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
	}, totalsOnly(facts))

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

// Third review, minor: "the PACS does not list the exam" is not kept as long
// as an answer. An exam that reaches the PACS is seen within a quarter of a
// minute, not a minute and a half.
func TestStudyStoredFactsSeesAnExamThatHasJustReachedThePACS(t *testing.T) {
	fake := &factsOrthanc{pacsSeries: map[string][]map[string]string{}}
	api := factsAPI(t, fake)
	now := time.Unix(5000, 0)
	studySeriesAnswers.now = func() time.Time { return now }
	t.Cleanup(func() { studySeriesAnswers.now = time.Now })

	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.False(t, facts.PACSSource)

	// The exam arrives on the PACS. Decisions made in a row still share the
	// first answer; the one after unstableSeriesAnswerLifetime asks again.
	fake.mu.Lock()
	fake.pacsSeries["pacs"] = []map[string]string{pacsSeries("s1", "10")}
	fake.mu.Unlock()
	now = now.Add(unstableSeriesAnswerLifetime)
	_, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Equal(t, 1, fake.queries("pacs"))

	now = now.Add(time.Second)
	facts, err = api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.True(t, facts.PACSSource)
	require.Equal(t, 1, facts.Missing)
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

// Second review, blocker 1. One modality hangs: it costs its own time only.
// The healthy modality behind it is asked, answers and is believed, the
// local store is read, and nothing is an error.
func TestStudyStoredFactsAHangingPACSCostsTheOthersNothing(t *testing.T) {
	fake := &factsOrthanc{
		pacsHangs:  map[string]bool{"pacs-a": true},
		pacsSeries: map[string][]map[string]string{"pacs-b": {pacsSeries("s1", "6")}},
		stored:     []map[string]interface{}{storedOrthancSeries("s1", 6, "", true)},
	}
	api := factsAPI(t, fake)
	previous := modalityQueryTimeout
	modalityQueryTimeout = 200 * time.Millisecond
	t.Cleanup(func() { modalityQueryTimeout = previous })

	started := time.Now()
	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs-a", "pacs-b"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.Less(t, time.Since(started), 5*time.Second)
	require.True(t, facts.PACSSource)
	require.Equal(t, 6, facts.LocalInstances)

	// The modality that hung is the one not asked again for a while.
	_, err = api.StudyStoredFacts(context.Background(), []string{"pacs-a", "pacs-b"}, "LOCAL", factsStudy+".2", nil)
	require.NoError(t, err)
	require.Equal(t, 1, fake.queries("pacs-a"))
	require.Equal(t, 2, fake.queries("pacs-b"))
}

// Second review, blocker 1. Someone leaves while the PACS is being asked:
// that says nothing about the PACS, which is asked again by the next caller.
func TestStudyStoredFactsACallerWhoLeavesDoesNotMarkThePACSAsFailing(t *testing.T) {
	fake := &factsOrthanc{
		pacsHangs: map[string]bool{"pacs": true},
		stored:    []map[string]interface{}{storedOrthancSeries("s1", 6, "", true)},
	}
	api := factsAPI(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	_, err := api.StudyStoredFacts(ctx, []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.Error(t, err, "the caller left: there is no answer for them")

	fake.mu.Lock()
	fake.pacsHangs, fake.pacsSeries = nil, map[string][]map[string]string{"pacs": {pacsSeries("s1", "6")}}
	fake.mu.Unlock()
	facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
	require.NoError(t, err)
	require.True(t, facts.PACSSource, "the PACS was asked again at once, and answered")
	require.False(t, facts.SourceUnanswered)
	require.Equal(t, 2, fake.queries("pacs"))
}

// Second review, blocker 3 and major 6. A series holds fewer images than
// announced, the store calls it stable and nothing moves: the PACS is asked
// for its images one by one. Only a list in which every image is stored
// shows that the count was wrong. No list, an empty list or a failed query
// is "not known".
func TestStudyStoredFactsChecksAShortSeriesImageByImage(t *testing.T) {
	nine := []string{"i1", "i2", "i3", "i4", "i5", "i6", "i7", "i8", "i9"}
	for name, tc := range map[string]struct {
		listed   map[string][]string
		down     bool
		stable   bool
		moving   bool
		verified bool
		asked    bool
	}{
		"the PACS lists nine images, all stored: the count of ten was wrong": {
			listed: map[string][]string{"pacs/s2": nine}, stable: true, verified: true, asked: true},
		"the PACS lists a tenth image that is not stored": {
			listed: map[string][]string{"pacs/s2": append([]string{"i10"}, nine...)}, stable: true, asked: true},
		"the PACS lists no image (no instance-level answers)": {stable: true, asked: true},
		"the instance-level query fails":                      {down: true, stable: true, asked: true},
		// Third review, blocker 1: the list proves it at once, at rest or not.
		"the stored copy is not stable: the list decides all the same": {
			listed: map[string][]string{"pacs/s2": nine}, verified: true, asked: true},
		"the series is being moved: not asked": {listed: map[string][]string{"pacs/s2": nine}, stable: true, moving: true},
	} {
		t.Run(name, func(t *testing.T) {
			fake := &factsOrthanc{
				pacsSeries:   map[string][]map[string]string{"pacs": {pacsSeries("s1", "10"), pacsSeries("s2", "10")}},
				pacsImages:   tc.listed,
				stored:       []map[string]interface{}{storedOrthancSeries("s1", 10, "", true), storedOrthancSeries("s2", 9, "", tc.stable)},
				storedImages: map[string][]string{"s2": nine},
			}
			fake.pacsImagesDown = tc.down
			api := factsAPI(t, fake)
			if tc.moving {
				trackMove("job-short", types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: factsStudy, SeriesInstanceUID: "s2"})
			}

			facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
			require.NoError(t, err)
			require.Equal(t, 1, facts.Missing)
			require.Equal(t, tc.verified, facts.ShortVerified)
			require.Equal(t, tc.asked, fake.imageQueries > 0)
		})
	}

	t.Run("a series that is not stored at all is never explained by a wrong count", func(t *testing.T) {
		fake := &factsOrthanc{
			pacsSeries:   map[string][]map[string]string{"pacs": {pacsSeries("s1", "10"), pacsSeries("s2", "10"), pacsSeries("s3", "5")}},
			pacsImages:   map[string][]string{"pacs/s2": nine},
			stored:       []map[string]interface{}{storedOrthancSeries("s1", 10, "", true), storedOrthancSeries("s2", 9, "", true)},
			storedImages: map[string][]string{"s2": nine},
		}
		api := factsAPI(t, fake)
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.Equal(t, 2, facts.Missing)
		require.False(t, facts.ShortVerified)
		// The short series is whole by its PACS's list; the exam is not.
		complete := map[string]bool{}
		for _, series := range facts.SeriesFacts {
			complete[series.SeriesInstanceUID] = series.Complete
		}
		require.Equal(t, map[string]bool{"s1": true, "s2": true, "s3": false}, complete)
	})

	t.Run("a move of another series is under way: the exam is not verified, the series is", func(t *testing.T) {
		fake := shortExamFake(map[string][]string{"pacs/s2": nine})
		api := factsAPI(t, fake)
		trackMove("job-other", types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: factsStudy, SeriesInstanceUID: "s1"})
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.True(t, facts.MovesActive)
		require.False(t, facts.ShortVerified)
		for _, series := range facts.SeriesFacts {
			require.Equal(t, series.SeriesInstanceUID == "s2", series.Complete, "a series being moved is not complete")
		}
	})

	t.Run("two PACS list the series: both must answer, and every image either lists must be stored", func(t *testing.T) {
		fake := &factsOrthanc{
			pacsSeries: map[string][]map[string]string{
				"pacs": {pacsSeries("s2", "10")}, "pacs-b": {pacsSeries("s2", "9")},
			},
			pacsImages:   map[string][]string{"pacs/s2": append([]string{"i10"}, nine...), "pacs-b/s2": nine},
			stored:       []map[string]interface{}{storedOrthancSeries("s2", 9, "", true)},
			storedImages: map[string][]string{"s2": nine},
		}
		api := factsAPI(t, fake)
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs-b", "pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.False(t, facts.ShortVerified)
	})

	// Third review, major 3: the PACS that announces ten images lists none
	// (it has no image-level query); the other lists the nine stored ones.
	// The tenth image may exist: not known, so not complete.
	t.Run("two PACS announce the series and the one with the higher count lists nothing", func(t *testing.T) {
		fake := &factsOrthanc{
			pacsSeries: map[string][]map[string]string{
				"pacs": {pacsSeries("s2", "10")}, "pacs-b": {pacsSeries("s2", "9")},
			},
			pacsImages:   map[string][]string{"pacs-b/s2": nine},
			stored:       []map[string]interface{}{storedOrthancSeries("s2", 9, "", true)},
			storedImages: map[string][]string{"s2": nine},
		}
		api := factsAPI(t, fake)
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs-b", "pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.Equal(t, 1, facts.Missing)
		require.False(t, facts.ShortVerified)
	})

	// A PACS that lists the study without that series is not asked about it.
	t.Run("only the PACS that announce the series are asked for its images", func(t *testing.T) {
		fake := &factsOrthanc{
			pacsSeries: map[string][]map[string]string{
				"pacs": {pacsSeries("s2", "10")}, "pacs-b": {pacsSeries("s1", "10")},
			},
			pacsImages:   map[string][]string{"pacs/s2": nine},
			stored:       []map[string]interface{}{storedOrthancSeries("s1", 10, "", true), storedOrthancSeries("s2", 9, "", true)},
			storedImages: map[string][]string{"s2": nine},
		}
		api := factsAPI(t, fake)
		facts, err := api.StudyStoredFacts(context.Background(), []string{"pacs-b", "pacs"}, "LOCAL", factsStudy, nil)
		require.NoError(t, err)
		require.True(t, facts.ShortVerified)
		require.Equal(t, 1, fake.imageQueries)
	})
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

package orthanc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
)

// Invented identifier: no exam of a real site.
const factsStudy = "1.2.826.0.1.3680043.8.498.999900010001"

func TestStudyStoredFactsComparesEverySeriesWithThePACS(t *testing.T) {
	remote := []types.QueryModalitySeriesAnswersResponse{
		series("s1", "1", "10"), series("s2", "2", "4"), series("s3", "3", "7"),
	}
	older, newer := time.Unix(1000, 0).UTC(), time.Unix(2000, 0).UTC()
	stored := func(counts ...int) map[string]localSeries {
		local := map[string]localSeries{}
		for index, count := range counts {
			if count > 0 {
				local[remote[index].SeriesInstanceUID] = localSeries{instances: count, lastUpdate: older}
			}
		}
		return local
	}
	withExtra := stored(10, 4, 7)
	withExtra["report"] = localSeries{instances: 1, lastUpdate: newer}

	for name, tc := range map[string]struct {
		remote []types.QueryModalitySeriesAnswersResponse
		local  map[string]localSeries
		want   types.StudyStoredFacts
	}{
		"every series with every image": {remote, stored(10, 4, 7),
			types.StudyStoredFacts{Series: 3, LocalSeries: 3, LocalInstances: 21, LastUpdate: older}},
		"one image short in one series": {remote, stored(10, 3, 7),
			types.StudyStoredFacts{Series: 3, Missing: 1, LocalSeries: 3, LocalInstances: 20, LastUpdate: older}},
		"one series not stored": {remote, stored(10, 4, 0),
			types.StudyStoredFacts{Series: 3, Missing: 1, LocalSeries: 2, LocalInstances: 14, LastUpdate: older}},
		"nothing stored": {remote, stored(),
			types.StudyStoredFacts{Series: 3, Missing: 3}},
		"more stored than announced is enough": {remote, stored(10, 5, 7),
			types.StudyStoredFacts{Series: 3, LocalSeries: 3, LocalInstances: 22, LastUpdate: older}},
		"a stored series the PACS does not list (a report written back) is not counted against it": {remote, withExtra,
			types.StudyStoredFacts{Series: 3, LocalSeries: 4, LocalInstances: 22, LastUpdate: newer}},
		"a stored series without an announced count": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "")}, stored(10, 4),
			types.StudyStoredFacts{Series: 2, Uncounted: 1, LocalSeries: 2, LocalInstances: 14, LastUpdate: older}},
		"an announced count of zero says nothing": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "0")}, stored(10, 4),
			types.StudyStoredFacts{Series: 2, Uncounted: 1, LocalSeries: 2, LocalInstances: 14, LastUpdate: older}},
		"a series without a count that is not stored is missing": {
			[]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10"), series("s2", "2", "")}, stored(10),
			types.StudyStoredFacts{Series: 2, Missing: 1, LocalSeries: 1, LocalInstances: 10, LastUpdate: older}},
		"a series listed twice counts once": {
			append([]types.QueryModalitySeriesAnswersResponse{series("s1", "1", "10")}, remote...), stored(10, 4, 7),
			types.StudyStoredFacts{Series: 3, LocalSeries: 3, LocalInstances: 21, LastUpdate: older}},
		"no PACS answer: the store alone": {nil, stored(10, 4),
			types.StudyStoredFacts{LocalSeries: 2, LocalInstances: 14, LastUpdate: older}},
	} {
		require.Equal(t, tc.want, studyStoredFacts(tc.remote, tc.local), name)
	}
}

func TestUnfinishedForStudyReadsTheMovesWithoutAFinalState(t *testing.T) {
	tracker := newMoveTracker()
	tracker.moves["job-other"] = &trackedMove{parts: []movePart{{studyInstanceUID: "1.2.3", seriesInstanceUID: "s1"}}}
	tracker.moves["job-done"] = &trackedMove{done: true, parts: []movePart{{studyInstanceUID: factsStudy, seriesInstanceUID: "s1"}}}
	require.False(t, tracker.unfinishedForStudy(factsStudy), "another exam's move and an ended move do not count")

	tracker.moves["job-waiting"] = &trackedMove{background: true, queued: true, parts: []movePart{
		{studyInstanceUID: "1.2.3", seriesInstanceUID: "s2"},
		{studyInstanceUID: factsStudy, seriesInstanceUID: "s2"},
	}}
	require.True(t, tracker.unfinishedForStudy(factsStudy), "a move waiting for a slot counts")
	require.False(t, tracker.unfinishedForStudy(factsStudy+".1"))
}

// factsOrthanc is an Orthanc that answers the series-level query of a
// modality and the stored series of a study.
type factsOrthanc struct {
	mu          sync.Mutex
	pacsQueries int
	pacsSeries  []map[string]string // nil: the modality does not have the study
	pacsDown    bool
	stored      []map[string]interface{}
}

func (fake *factsOrthanc) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/query"):
			fake.pacsQueries++
			if fake.pacsDown {
				http.Error(w, "the modality does not answer", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"ID": "query-1", "Path": "/queries/query-1"})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/queries/query-1/answers"):
			answers := fake.pacsSeries
			if answers == nil {
				answers = []map[string]string{}
			}
			_ = json.NewEncoder(w).Encode(answers)
		case r.Method == http.MethodPost && r.URL.Path == "/tools/find":
			stored := fake.stored
			if stored == nil {
				stored = []map[string]interface{}{}
			}
			_ = json.NewEncoder(w).Encode(stored)
		default:
			t.Errorf("unexpected Orthanc request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	})
}

func pacsSeries(uid, count string) map[string]string {
	return map[string]string{"StudyInstanceUID": factsStudy, "SeriesInstanceUID": uid, "NumberOfSeriesRelatedInstances": count}
}

func storedSeries(uid string, instances int, lastUpdate string) map[string]interface{} {
	ids := make([]string, instances)
	return map[string]interface{}{
		"ID": "orthanc-" + uid, "Instances": ids, "LastUpdate": lastUpdate,
		"MainDicomTags": map[string]string{"SeriesInstanceUID": uid},
	}
}

func factsAPI(t *testing.T, fake *factsOrthanc) *OrthancAPI {
	t.Helper()
	now := time.Unix(1000, 0)
	withTracker(t, &now)
	studySeriesAnswers.forget()
	t.Cleanup(studySeriesAnswers.forget)
	server := httptest.NewServer(fake.handler(t))
	t.Cleanup(server.Close)
	return Init(server.URL)
}

func TestStudyStoredFactsReadsThePACSTheStoreAndTheMoves(t *testing.T) {
	fake := &factsOrthanc{
		pacsSeries: []map[string]string{pacsSeries("s1", "10"), pacsSeries("s2", "4")},
		stored:     []map[string]interface{}{storedSeries("s1", 10, "20260102T030405"), storedSeries("s2", 3, "20260102T030410")},
	}
	api := factsAPI(t, fake)

	facts, err := api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.NoError(t, err)
	require.Equal(t, types.StudyStoredFacts{
		PACSSource: true, Series: 2, Missing: 1, LocalSeries: 2, LocalInstances: 13,
		LastUpdate: time.Date(2026, 1, 2, 3, 4, 10, 0, time.UTC),
	}, facts)

	// A move of the exam under way, the viewer's included, is reported.
	trackMove("job-viewer", types.QueryModalitySeriesAnswersResponse{StudyInstanceUID: factsStudy, SeriesInstanceUID: "s2"})
	facts, err = api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.NoError(t, err)
	require.True(t, facts.MovesActive)

	// The decisions of one exam made in a row cost one series-level query.
	for range 5 {
		_, err = api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
		require.NoError(t, err)
	}
	require.Equal(t, 1, fake.pacsQueries)
}

func TestStudyStoredFactsAsksThePACSAgainAfterTheAnswerExpires(t *testing.T) {
	fake := &factsOrthanc{
		pacsSeries: []map[string]string{pacsSeries("s1", "10")},
		stored:     []map[string]interface{}{storedSeries("s1", 10, "20260102T030405")},
	}
	api := factsAPI(t, fake)
	now := time.Unix(5000, 0)
	studySeriesAnswers.now = func() time.Time { return now }
	t.Cleanup(func() { studySeriesAnswers.now = time.Now })

	_, err := api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.NoError(t, err)
	now = now.Add(studySeriesAnswerLifetime + time.Second)
	_, err = api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.NoError(t, err)
	require.Equal(t, 2, fake.pacsQueries)
}

func TestStudyStoredFactsOfAStudyNoPACSHas(t *testing.T) {
	fake := &factsOrthanc{stored: []map[string]interface{}{storedSeries("s1", 6, "20260102T030405")}}
	api := factsAPI(t, fake)

	// The modality does not list the study: an upload, or a study pushed here.
	facts, err := api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.NoError(t, err)
	require.False(t, facts.PACSSource)
	require.Equal(t, 6, facts.LocalInstances)

	// No modality given: the PACS is not asked at all.
	before := fake.pacsQueries
	facts, err = api.StudyStoredFacts(context.Background(), "", "LOCAL", factsStudy+".2")
	require.NoError(t, err)
	require.False(t, facts.PACSSource)
	require.Equal(t, before, fake.pacsQueries)

	// A store that does not say when it last received an image.
	fake.stored = []map[string]interface{}{storedSeries("s1", 6, "")}
	facts, err = api.StudyStoredFacts(context.Background(), "", "LOCAL", factsStudy)
	require.NoError(t, err)
	require.True(t, facts.LastUpdate.IsZero())
}

func TestStudyStoredFactsFailsWhenThePACSDoesNotAnswerAndAsksAgainNextTime(t *testing.T) {
	fake := &factsOrthanc{pacsDown: true, stored: []map[string]interface{}{storedSeries("s1", 6, "20260102T030405")}}
	api := factsAPI(t, fake)

	_, err := api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.Error(t, err)
	require.False(t, errors.Is(err, nil))
	require.NotEqual(t, apiError.MissingRecord, err.Error(), "a PACS that does not answer is not a PACS without the study")

	fake.pacsDown, fake.pacsSeries = false, []map[string]string{pacsSeries("s1", "6")}
	facts, err := api.StudyStoredFacts(context.Background(), "pacs", "LOCAL", factsStudy)
	require.NoError(t, err)
	require.True(t, facts.PACSSource)
	require.Equal(t, 2, fake.pacsQueries, "a failed query is not kept")
}

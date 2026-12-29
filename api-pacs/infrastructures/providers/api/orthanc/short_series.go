package orthanc

import (
	"context"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
)

// ExamCompleteGateEnabled is the switch of the exam completeness gate
// (EXAM_COMPLETE_GATE_ENABLED, on unless set to false). Off, retrieving and
// starting models behave as before the gate, in this package too.
func ExamCompleteGateEnabled() bool {
	enabled, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("EXAM_COMPLETE_GATE_ENABLED")))
	return err != nil || enabled
}

// A series stored with fewer images than the PACS announces.
//
// The announced count can be wrong (some PACS count images they do not
// send), so the count alone does not say the series is incomplete. The one
// rule, for the gate (StudyStoredFacts) and for the mover (moveView), is
// shortSeriesState: the PACS is asked for the images of the series, one by
// one, and the series is complete when it lists none that is not stored.
type shortSeriesState int

const (
	// The PACS did not list the images of the series: an empty answer, no
	// answer, or a failure. Nothing is known.
	shortUnknown shortSeriesState = iota
	// A PACS lists an image of the series that is not stored.
	shortImagesMissing
	// Every PACS that announces the series lists its images, and all of
	// them are stored.
	shortNothingMissing
)

// shortSeriesState compares the stored images of a series with the images
// each modality that announces it lists. One listed image that is not stored
// is enough for shortImagesMissing. shortNothingMissing needs a list from
// every modality: one that lists nothing, or does not answer, leaves the
// series unknown, whatever the others list.
func (o *OrthancAPI) shortSeriesState(ctx context.Context, modalityIDs []string, localAet, studyInstanceUID, seriesInstanceUID, orthancID string) shortSeriesState {
	if len(modalityIDs) == 0 || orthancID == "" {
		return shortUnknown
	}
	localCtx, cancel := context.WithTimeout(ctx, localStoreReadTimeout)
	stored, err := o.storedSeriesInstances(localCtx, orthancID)
	cancel()
	if err != nil {
		return shortUnknown
	}
	state := shortNothingMissing
	for _, modalityID := range modalityIDs {
		listed, err := o.seriesInstanceList(ctx, modalityID, localAet, studyInstanceUID, seriesInstanceUID)
		if err != nil || len(listed) == 0 {
			state = shortUnknown
			continue
		}
		if len(missingInstances(listed, stored)) > 0 {
			return shortImagesMissing
		}
	}
	return state
}

// seriesInstanceList is the images a modality lists for a series. The answer
// is kept like the series-level one (studySeriesAnswerLifetime), an empty one
// included, and a modality whose image-level query failed is not asked that
// question again for modalityFailureLifetime: the decisions made in a row
// for one exam cost one image-level query per short series, and a modality
// that hangs on that question costs one timeout, not one per decision.
func (o *OrthancAPI) seriesInstanceList(ctx context.Context, modalityID, localAet, studyInstanceUID, seriesInstanceUID string) ([]string, error) {
	return seriesInstanceLists.get(ctx, modalityID, studyInstanceUID+"\x00"+seriesInstanceUID, func() ([]string, error) {
		modalityCtx, cancel := context.WithTimeout(ctx, modalityQueryTimeout)
		defer cancel()
		return o.listedSeriesInstances(modalityCtx, modalityID, localAet, studyInstanceUID, seriesInstanceUID)
	})
}

type instanceList struct {
	uids []string
	err  error
	at   time.Time
}

type instanceListCache struct {
	mu       sync.Mutex
	lists    map[string]instanceList
	failures map[string]instanceList // by modality
	now      func() time.Time
	asked    int // image-level queries sent (the tests)
}

var seriesInstanceLists = &instanceListCache{lists: map[string]instanceList{}, failures: map[string]instanceList{}, now: time.Now}

func (c *instanceListCache) get(ctx context.Context, modalityID, series string, ask func() ([]string, error)) ([]string, error) {
	key := modalityID + "\x00" + series
	c.mu.Lock()
	now := c.now()
	for kept, list := range c.lists {
		if now.Sub(list.at) > studySeriesAnswerLifetime {
			delete(c.lists, kept)
		}
	}
	for kept, failure := range c.failures {
		if now.Sub(failure.at) > modalityFailureLifetime {
			delete(c.failures, kept)
		}
	}
	if list, ok := c.lists[key]; ok {
		c.mu.Unlock()
		return list.uids, nil
	}
	if failure, ok := c.failures[modalityID]; ok {
		c.mu.Unlock()
		return nil, failure.err
	}
	c.asked++
	c.mu.Unlock()

	uids, err := ask()
	if err != nil && ctx.Err() != nil {
		// The caller left: that says nothing about the modality.
		return nil, err
	}
	c.mu.Lock()
	if err == nil {
		c.lists[key] = instanceList{uids: uids, at: c.now()}
	} else {
		log.Printf("[Exam gate] modality %s could not list the images of a series; not asked again for %s: %v", modalityID, modalityFailureLifetime, err)
		c.failures[modalityID] = instanceList{err: err, at: c.now()}
	}
	c.mu.Unlock()
	return uids, err
}

// forget drops what is kept (a test).
func (c *instanceListCache) forget() {
	c.mu.Lock()
	c.lists = map[string]instanceList{}
	c.failures = map[string]instanceList{}
	c.asked = 0
	c.mu.Unlock()
}

// highestAnnounced is the highest image count the answers give for a series;
// false when none gives one.
func highestAnnounced(remote []types.QueryModalitySeriesAnswersResponse, seriesInstanceUID string) (int, bool) {
	highest, known := 0, false
	for _, series := range remote {
		if strings.TrimSpace(series.SeriesInstanceUID) != seriesInstanceUID {
			continue
		}
		if images, ok := parseDICOMInt(series.NumberOfSeriesRelatedInstances); ok && images >= 0 && (!known || images > highest) {
			highest, known = images, true
		}
	}
	return highest, known
}

// announcedStudy is what the modalities asked say of a study.
type announcedStudy struct {
	series     []types.QueryModalitySeriesAnswersResponse
	sources    []string            // the modalities that list the study
	announcers map[string][]string // series -> the modalities that announce it
	unanswered bool                // a modality could not answer
}

// How old a kept series-level answer may be.
const (
	// For a copy the store does not call stable: images arrived lately, so
	// the counts they are compared with must be as recent.
	unstableSeriesAnswerLifetime = 15 * time.Second
	// Asked now, whatever is kept.
	askSeriesAnswerNow = time.Duration(-1)
)

// announcedSeries asks each modality for the series of the study, or takes
// its kept answer when it is younger than maxAge.
func (o *OrthancAPI) announcedSeries(ctx context.Context, modalityIDs []string, localAet, studyInstanceUID string, maxAge time.Duration) announcedStudy {
	announced := announcedStudy{announcers: map[string][]string{}}
	asked := map[string]bool{}
	for _, modalityID := range modalityIDs {
		modalityID = strings.TrimSpace(modalityID)
		if modalityID == "" || asked[modalityID] {
			continue
		}
		asked[modalityID] = true
		answers, err := studySeriesAnswers.get(ctx, modalityID, studyInstanceUID, maxAge, func() ([]types.QueryModalitySeriesAnswersResponse, error) {
			modalityCtx, cancel := context.WithTimeout(ctx, modalityQueryTimeout)
			defer cancel()
			return o.findModalitySeries(modalityCtx, modalityID, localAet, studyInstanceUID)
		})
		switch {
		case err == nil:
			announced.sources = append(announced.sources, modalityID)
			announced.series = append(announced.series, answers...)
			for _, series := range answers {
				uid := strings.TrimSpace(series.SeriesInstanceUID)
				announced.announcers[uid] = append(announced.announcers[uid], modalityID)
			}
		case err.Error() == apiError.MissingRecord:
			// The modality does not have the study.
		default:
			announced.unanswered = true
		}
	}
	return announced
}

// judgeShortSeries decides for the series stored with fewer images than
// announced (short), with shortSeriesState.
//
// ShortVerified: every one of them holds every image its PACS lists.
//
// ShortUnlisted: for those the PACS cannot list, the series was moved by
// this server and the move ended well, and the PACS, asked again now,
// announces the same count. Nothing more can be asked of such a PACS: the
// gate then accepts the exam once its stored copy is at rest, recorded as
// not verifiable. Without a finished move of the series the exam stays
// incomplete: a retrieval moves the series whole first.
func (o *OrthancAPI) judgeShortSeries(ctx context.Context, facts *types.StudyStoredFacts, short []string, announced announcedStudy, local map[string]storedSeries, modalityIDs []string, localAet, studyInstanceUID string) {
	var unknown []string
	for _, uid := range short {
		switch o.shortSeriesState(ctx, announced.announcers[uid], localAet, studyInstanceUID, uid, local[uid].orthancID) {
		case shortImagesMissing:
			return
		case shortUnknown:
			unknown = append(unknown, uid)
		}
	}
	if len(unknown) == 0 {
		facts.ShortVerified = true
		return
	}
	for _, uid := range unknown {
		if !seriesMoves.movedWithSuccess(studyInstanceUID, uid) {
			return
		}
	}
	again := o.announcedSeries(ctx, modalityIDs, localAet, studyInstanceUID, askSeriesAnswerNow)
	if again.unanswered {
		return
	}
	for _, uid := range unknown {
		before, known := highestAnnounced(announced.series, uid)
		now, knownNow := highestAnnounced(again.series, uid)
		if !known || !knownNow || before != now {
			return
		}
	}
	facts.ShortUnlisted = true
}

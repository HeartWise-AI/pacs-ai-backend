package orthanc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"api-pacs/infrastructures/providers/api/orthanc/types"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
	"github.com/segmentio/ksuid"
)

// TODO: try nginx-based header checks for orthanc? https://stackoverflow.com/a/58066868/10245760
type OrthancAPI struct {
	BaseURL string
}

var (
	client *http.Client = &http.Client{Timeout: 5 * time.Minute}

	// Orthanc's web server URL-decodes the path, turns backslashes into
	// slashes and removes dot segments before routing, so escaping cannot keep
	// an identifier inside its segment: only these characters are let through,
	// with a dot never first, last or next to another dot.
	orthancIdentifier = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)
)

const maxOrthancIdentifierLength = 64

// Init initialize orthanc connection
func Init(baseURL string) *OrthancAPI {
	return &OrthancAPI{
		BaseURL: baseURL,
	}
}

// resourceURL fills each %s of path with an identifier (modality, job, query,
// resource or DICOM UID) and refuses one that could leave its segment.
func (o *OrthancAPI) resourceURL(path string, identifiers ...string) (string, error) {
	segments := make([]any, len(identifiers))
	for i, identifier := range identifiers {
		if len(identifier) > maxOrthancIdentifierLength || !orthancIdentifier.MatchString(identifier) {
			return "", errors.New(apiError.InvalidRequestPayload)
		}
		segments[i] = identifier
	}
	return o.BaseURL + fmt.Sprintf(path, segments...), nil
}

// DeleteDICOMModality delete dicom modality
func (o *OrthancAPI) DeleteDICOMModality(ctx context.Context, modalityID string) error {
	endpoint, err := o.resourceURL("/modalities/%s", modalityID)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	return nil
}

// DeleteLocalResources delete local resources
func (o *OrthancAPI) DeleteLocalResources(ctx context.Context, request types.DeleteLocalResourcesRequest) error {
	buf := new(bytes.Buffer)
	err := json.NewEncoder(buf).Encode(request)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/tools/bulk-delete", o.BaseURL), buf)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	return nil
}

// DownloadDICOM download dicom by query ID
func (o *OrthancAPI) DownloadDICOM(ctx context.Context, queryID string) ([]byte, error) {
	endpoint, err := o.resourceURL("/instances/%s/file", queryID)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		errorMessage := string(response)
		log.Println("Error:", errorMessage)
		return nil, errors.New(apiError.OrthancError)
	}

	bodyBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	return bodyBytes, nil
}

// FindLocalResources find local resources from orthanc
func (o *OrthancAPI) FindLocalResources(ctx context.Context, request types.QueryLocalResourceRequest) ([]types.GetLocalResourceResponse, error) {
	var localResources []types.GetLocalResourceResponse
	err := o.findLocalResources(request, &localResources)
	if err != nil {
		return nil, err
	}

	if len(localResources) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return localResources, nil
}

// FindLocalSOPInstance find local SOP instance
func (o *OrthancAPI) FindLocalSOPInstance(ctx context.Context, sopInstanceUID string) ([]string, error) {
	var queryIDs []string
	err := o.findLocalResources(map[string]interface{}{
		"Level": "Instance",
		"Query": map[string]string{
			"SOPInstanceUID": sopInstanceUID,
		},
	}, &queryIDs)
	if err != nil {
		return nil, err
	}

	if len(queryIDs) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return queryIDs, nil
}

// FindModalityStudies find modality studies
func (o *OrthancAPI) FindModalityStudies(ctx context.Context, modalityID string, request types.QueryModalitiesRequest) ([]types.QueryModalityStudyAnswersResponse, string, error) {
	// query modalities
	var queryModalitiesResponse types.QueryModalityResponse
	if err := o.queryModalities(modalityID, request, &queryModalitiesResponse); err != nil {
		return nil, "", err
	}

	if len(queryModalitiesResponse.ID) == 0 { // not an answered query: MissingRecord would read as "no study"
		return nil, "", errors.New(apiError.OrthancError)
	}

	// query answers
	var queryModalitiesAnswersResponse []types.QueryModalityStudyAnswersResponse
	err := o.findQueryAnswers(queryModalitiesResponse.ID, &queryModalitiesAnswersResponse)
	if err != nil {
		return nil, "", err
	}

	if len(queryModalitiesAnswersResponse) == 0 {
		return nil, "", errors.New(apiError.MissingRecord)
	}

	return queryModalitiesAnswersResponse, queryModalitiesResponse.ID, nil
}

// FindModalitySeriesByStudy find modality series by study, for as long as ctx
// lasts
func (o *OrthancAPI) FindModalitySeriesByStudy(ctx context.Context, modalityID, localAET, studyInstanceUID string) ([]types.QueryModalitySeriesAnswersResponse, error) {
	return o.findModalitySeries(ctx, modalityID, localAET, studyInstanceUID)
}

// findModalitySeries asks a modality for the series of a study and stops
// waiting when ctx ends.
func (o *OrthancAPI) findModalitySeries(ctx context.Context, modalityID, localAET, studyInstanceUID string) ([]types.QueryModalitySeriesAnswersResponse, error) {
	// query modalities
	request := map[string]interface{}{
		"Level":     "Series",
		"LocalAet":  localAET,
		"Normalize": true,
		"Query": map[string]string{
			"StudyInstanceUID":               studyInstanceUID,
			"SeriesNumber":                   "",
			"Modality":                       "",
			"NumberOfSeriesRelatedInstances": "",
		},
		"Timeout": 0,
	}

	var queryModalitySeriesResponse types.QueryModalityResponse
	if err := o.queryModalitiesContext(ctx, modalityID, request, &queryModalitySeriesResponse); err != nil {
		return nil, err
	}

	if len(queryModalitySeriesResponse.ID) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	// query answers
	var queryModalitySeriesAnswersResponse []types.QueryModalitySeriesAnswersResponse
	err := o.findQueryAnswersContext(ctx, queryModalitySeriesResponse.ID, &queryModalitySeriesAnswersResponse)
	if err != nil {
		return nil, err
	}

	if len(queryModalitySeriesAnswersResponse) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return queryModalitySeriesAnswersResponse, nil
}

// GetJobInfo get job info. Series moves this process started are retried
// and checked here (see series_move.go), so every caller sees the same state.
func (o *OrthancAPI) GetJobInfo(ctx context.Context, jobID string) (types.GetJobResponse, error) {
	// A finished move, or a background move still waiting for a slot.
	if view, ok := seriesMoves.settledView(jobID); ok {
		return view, nil
	}
	job, err := o.getJobInfo(seriesMoves.current(jobID))
	if err != nil {
		return job, err
	}
	// Callers keep the ID they were given, whichever attempt answers.
	job.ID = jobID

	view := o.moveView(jobID, job)
	seriesMoves.finish(jobID, view)
	return view, nil
}

// moveView is the state reported for a move whose latest attempt is job:
// it retries a failed or incomplete move and checks a successful one.
func (o *OrthancAPI) moveView(jobID string, job types.GetJobResponse) types.GetJobResponse {
	action := seriesMoves.decide(jobID, job)
	if action == moveVerify {
		parts, expected, _ := seriesMoves.parts(jobID)
		local := 0
		var short []movePart
		absent := false
		for _, part := range parts {
			if part.expected == 0 {
				continue // the PACS gave no count for this series
			}
			count, err := o.countLocalSeriesInstances(part.studyInstanceUID, part.seriesInstanceUID)
			if err != nil {
				// The images are not checked: report the move as still
				// pending, not Orthanc's success, so the reader asks again and
				// the check is retried instead of an incomplete study passing.
				log.Printf("[retrieve] cannot count local images of move job %s: %v", jobID, err)
				return pendingView(job)
			}
			local += min(count, part.expected)
			if count < part.expected {
				short = append(short, part)
				absent = absent || count == 0
			}
		}
		if seriesMoves.verifiedCount(jobID, local) {
			return job
		}
		// Fewer images than announced. With the exam completeness gate, the
		// count alone does not fail the move: the rule is the gate's
		// (shortSeriesState).
		state := shortImagesMissing
		if ExamCompleteGateEnabled() && !absent {
			state = o.shortPartsState(jobID, short)
		}
		if state == shortNothingMissing {
			// A positive answer of the PACS: idempotent, so two readers of
			// the same move reach the same end.
			log.Printf("[retrieve] move job %s ended with %d of %d images, and the PACS lists no image that is not stored: complete", jobID, local, expected)
			seriesMoves.acceptShort(jobID)
			return job
		}
		// An image is missing, or the PACS did not say (no list, an error, a
		// timeout): the move is tried again and, after its attempts, fails.
		log.Printf("[retrieve] move job %s ended with %d of %d images", jobID, local, expected)
		action = seriesMoves.failed(jobID)
		if action == moveReport {
			return incompleteView(job, local, expected)
		}
	}

	switch action {
	case moveWaitRetry:
		return pendingView(job)
	case moveResubmit:
		retry, ok := seriesMoves.retry(jobID)
		if !ok {
			return job
		}
		if retry.background {
			// A background move waits for a background slot again.
			seriesMoves.requeue(jobID)
			log.Printf("[retrieve] series of move job %s queued again after: %s", jobID, job.ErrorDescription)
			return pendingView(job)
		}
		answer, err := o.submitSeriesMove(retry.modalityID, retry.request)
		if err != nil {
			log.Printf("[retrieve] cannot move series again for job %s: %v", jobID, err)
			seriesMoves.resubmitFailed(jobID)
			return pendingView(job)
		}
		seriesMoves.resubmitted(jobID, answer.ID)
		log.Printf("[retrieve] series of move job %s moved again as job %s after: %s", jobID, answer.ID, job.ErrorDescription)
		return pendingView(job)
	}

	return job
}

// shortPartsState is shortSeriesState for the series of a move that hold
// fewer images than announced: missing as soon as one of them misses an image
// its PACS lists, complete when none does, unknown otherwise.
func (o *OrthancAPI) shortPartsState(jobID string, short []movePart) shortSeriesState {
	modalityID, localAet := seriesMoves.source(jobID)
	ctx, cancel := context.WithTimeout(context.Background(), localStoreReadTimeout+modalityQueryTimeout)
	defer cancel()
	if len(short) > maxShortSeriesChecked {
		return shortUnknown // more than is asked of a PACS for one decision
	}
	state := shortNothingMissing
	byStudy := map[string]map[string]storedSeries{}
	for _, part := range short {
		stored, read := byStudy[part.studyInstanceUID]
		if !read {
			var err error
			if stored, err = o.storedSeriesOfStudy(ctx, part.studyInstanceUID); err != nil {
				return shortUnknown
			}
			byStudy[part.studyInstanceUID] = stored
		}
		switch o.shortSeriesState(ctx, []string{modalityID}, localAet, part.studyInstanceUID, part.seriesInstanceUID, stored[part.seriesInstanceUID].orthancID) {
		case shortImagesMissing:
			return shortImagesMissing
		case shortUnknown:
			state = shortUnknown
		}
	}
	return state
}

// countLocalSeriesInstances counts the images of a series in the local store.
// The series resource lists its instances, so the count is not cut by
// Orthanc's LimitFindResults.
func (o *OrthancAPI) countLocalSeriesInstances(studyInstanceUID, seriesInstanceUID string) (int, error) {
	var series []struct {
		Instances []string `json:"Instances"`
	}
	err := o.findLocalResources(map[string]interface{}{
		"Level":  "Series",
		"Expand": true,
		"Query": map[string]string{
			"StudyInstanceUID":  studyInstanceUID,
			"SeriesInstanceUID": seriesInstanceUID,
		},
	}, &series)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, item := range series {
		count += len(item.Instances)
	}
	return count, nil
}

func (o *OrthancAPI) getJobInfo(jobID string) (types.GetJobResponse, error) {
	endpoint, err := o.resourceURL("/jobs/%s", jobID)
	if err != nil {
		return types.GetJobResponse{}, err
	}

	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return types.GetJobResponse{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return types.GetJobResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return types.GetJobResponse{}, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return types.GetJobResponse{}, errors.New(apiError.OrthancError)
	}

	var job types.GetJobResponse
	if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
		log.Println("Error:", err)
		return types.GetJobResponse{}, err
	}

	return job, nil
}

// GetDICOMWebSeriesInstances get DICOM web series instances. A series with
// more than maxInstances instances is refused with inputlimits.ErrReadLimitExceeded.
func (o *OrthancAPI) GetDICOMWebSeriesInstances(ctx context.Context, studyInstanceUID, seriesInstanceUID string, maxInstances int) ([]map[string]interface{}, error) {
	endpoint, err := o.resourceURL("/dicom-web/studies/%s/series/%s/instances", studyInstanceUID, seriesInstanceUID)
	if err != nil {
		return nil, err
	}
	endpoint += "?limit=" + strconv.Itoa(maxInstances+1)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return nil, errors.New(apiError.OrthancError)
	}

	decoder := json.NewDecoder(resp.Body)
	if token, err := decoder.Token(); err != nil || token != json.Delim('[') {
		log.Println("[dicom-web] series instances are not a JSON array", err)
		return nil, errors.New(apiError.OrthancError)
	}
	var instances []map[string]interface{}
	for decoder.More() {
		if len(instances) == maxInstances {
			return nil, inputlimits.ErrReadLimitExceeded
		}
		var instance map[string]interface{}
		if err := decoder.Decode(&instance); err != nil {
			log.Println("Error:", err)
			return nil, err
		}
		instances = append(instances, instance)
	}

	return instances, nil
}

// ListDICOMModalities list dicom modalities
func (o *OrthancAPI) ListDICOMModalities(ctx context.Context) (map[string]types.ListDICOMModalitiesResponse, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s/modalities?expand=true", o.BaseURL), nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return nil, errors.New(apiError.OrthancError)
	}

	listDICOMModalitiesResponse := map[string]types.ListDICOMModalitiesResponse{}

	if err := json.NewDecoder(resp.Body).Decode(&listDICOMModalitiesResponse); err != nil {
		log.Println("Error:", err)
		return nil, err
	}

	return listDICOMModalitiesResponse, nil
}

// RetrieveModalityStudy retrieve modality study
// Retrieve entire study (old implementation)
func (o *OrthancAPI) RetrieveModalityStudy(ctx context.Context, queryID string, answerIndex uint, request types.RetrieveQueryModalityAnswerRequest) (types.QueryModalityResponse, error) {
	endpoint, err := o.resourceURL("/queries/%s/answers/%s/retrieve", queryID, strconv.FormatUint(uint64(answerIndex), 10))
	if err != nil {
		return types.QueryModalityResponse{}, err
	}

	buf := new(bytes.Buffer)
	err = json.NewEncoder(buf).Encode(request)
	if err != nil {
		return types.QueryModalityResponse{}, err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, buf)
	if err != nil {
		return types.QueryModalityResponse{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return types.QueryModalityResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return types.QueryModalityResponse{}, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return types.QueryModalityResponse{}, errors.New(apiError.OrthancError)
	}

	var answerResponse types.QueryModalityResponse
	if err := json.NewDecoder(resp.Body).Decode(&answerResponse); err != nil {
		log.Println("Error:", err)
		return types.QueryModalityResponse{}, err
	}

	return answerResponse, nil
}

// RetrieveModalityStudyBySeries retrieves from a modality what the local
// store lacks of a study: series that are not stored are moved whole, partly
// stored series have only their missing images moved, complete series are
// skipped (see series_move.go). The first series is a job of its own and goes
// first; the other series share a few jobs (batchMoves). interactive is true
// when someone is waiting for the study in the viewer.
// Returns DuplicateRecord when nothing is missing, and MissingRecord when the
// modality reports no series of the study, so success and DuplicateRecord
// both mean the modality has the study.
func (o *OrthancAPI) RetrieveModalityStudyBySeries(ctx context.Context, modalityID, localAet, studyInstanceUID string, interactive bool) ([]types.QueryModalityResponse, error) {
	followUp := FollowUpNumber(ctx) > 0
	if !followUp {
		DropWaitingFollowUps(studyInstanceUID) // this retrieve brings what they would
	}
	remote, err := o.FindModalitySeriesByStudy(ctx, modalityID, localAet, studyInstanceUID)
	if err != nil {
		return nil, err
	}
	gated := ExamCompleteGateEnabled()
	var local map[string]localSeries
	if gated {
		// Read page by page: Orthanc's LimitFindResults does not cut it.
		local, err = o.pagedSeriesInventory(ctx, studyInstanceUID)
	} else {
		local, err = o.localSeriesInventory(studyInstanceUID)
	}
	if err != nil {
		return nil, err
	}

	plan := planStudyMoves(orderSeriesForMove(remote), local)
	if FollowUpWhileGrowing(ctx) {
		plan = wholeAngiogramSeries(plan)
	}
	jobs := batchMoves(plan)
	results := make([]types.QueryModalityResponse, 0, len(jobs))
	// Partly stored series whose images the PACS does not list: moved whole.
	var unlisted []plannedMove

	// Submitting only queues the jobs in Orthanc, which runs them a few at a
	// time, highest priority first: the first series' job comes first.
	for index := 0; index < len(jobs); index++ {
		job := jobs[index]
		priority := seriesMovePriority(interactive, index, len(jobs))
		first := job[0]
		request := seriesBatchMoveRequest(job, localAet, priority)
		if first.kind == moveMissingInstances {
			// A job of partly stored series: move only their missing images.
			var items []seriesInstances
			var moved []plannedMove
			for _, move := range job {
				var missing []string
				if gated {
					listed, listErr := o.seriesInstanceList(ctx, modalityID, localAet, move.series.StudyInstanceUID, move.series.SeriesInstanceUID)
					if ctx.Err() != nil {
						return nil, ctx.Err() // the caller left: nothing is moved for it
					}
					if listErr != nil || len(listed) == 0 {
						// The PACS does not say which images it has: the
						// series is moved whole, or it would never be
						// completed.
						move.kind = moveWholeSeries
						unlisted = append(unlisted, move)
						continue
					}
					stored, storedErr := o.storedSeriesInstances(ctx, move.local.orthancID)
					if storedErr != nil {
						return nil, storedErr
					}
					missing = missingInstances(listed, stored)
				} else {
					missing, err = o.missingSeriesInstances(modalityID, localAet, move)
					if err != nil {
						return nil, err
					}
				}
				if len(missing) > 0 {
					items = append(items, seriesInstances{series: move.series, sopInstanceUIDs: missing})
					moved = append(moved, move)
				}
			}
			if len(items) == 0 {
				if index == len(jobs)-1 && len(unlisted) > 0 {
					jobs = append(jobs, unlisted)
					unlisted = nil
				}
				continue
			}
			job, first = moved, moved[0]
			request = instancesBatchMoveRequest(items, localAet, priority)
		}
		if index == len(jobs)-1 && len(unlisted) > 0 {
			jobs = append(jobs, unlisted)
			unlisted = nil
		}

		series := make([]types.QueryModalitySeriesAnswersResponse, 0, len(job))
		for _, move := range job {
			series = append(series, move.series)
		}

		var answer types.QueryModalityResponse
		if interactive {
			answer, err = o.submitSeriesMove(modalityID, request)
			if err != nil {
				return nil, err
			}
			seriesMoves.track(answer.ID, modalityID, request, series...)
		} else {
			// Background moves wait in api-pacs for a background slot; the
			// caller keeps this ID (see move_supervisor.go).
			if followUp && len(results) == 0 && !o.followUpMayStart(ctx) {
				return nil, ErrFollowUpMustWait
			}
			markFollowUp(ctx, request)
			id := queuedMoveIDPrefix + ksuid.New().String()
			seriesMoves.enqueue(id, modalityID, request, series...)
			answer = types.QueryModalityResponse{ID: id, Path: "/jobs/" + id}
		}
		answer.SeriesInstanceUID = first.series.SeriesInstanceUID
		answer.SeriesNumber = strings.TrimSpace(first.series.SeriesNumber)
		answer.Order = len(results)
		results = append(results, answer)
	}

	if len(results) == 0 {
		if gated && len(local) == 0 {
			// The PACS announces no image for the study and none is stored:
			// there is no study to have.
			return nil, errors.New(apiError.MissingRecord)
		}
		// Every series of the PACS is complete locally.
		return nil, errors.New(apiError.DuplicateRecord)
	}
	if !interactive && !followUp { // the supervisor sends a follow-up: its caller waits for nothing
		if err := o.DispatchBackgroundMoves(); err != nil {
			// The supervisor sends them on its next pass.
			log.Printf("[retrieve] cannot send background moves of study now: %v", err)
		}
	}

	return results, nil
}

// StudyStoredFacts gathers what decides whether every image of a study has
// arrived: the series the modalities announce against the stored ones,
// whether the store calls the stored copy stable, and whether a move of it
// is under way. A modality that does not list the study is not a source of
// it; one that cannot answer is told apart (SourceUnanswered). Each
// modality's answer is kept for studySeriesAnswerLifetime, so the decisions
// made for one study in a row cost one series-level query, and a modality
// that failed is not asked again for modalityFailureLifetime. Each modality
// has modalityQueryTimeout of its own to answer, and the local store
// localStoreReadTimeout: a modality that hangs costs the others nothing.
// Only the local store failing, or the caller leaving, is an error.
func (o *OrthancAPI) StudyStoredFacts(ctx context.Context, modalityIDs []string, localAet, studyInstanceUID string, seriesInstanceUIDs []string) (types.StudyStoredFacts, error) {
	announced := o.announcedSeries(ctx, modalityIDs, localAet, studyInstanceUID, studySeriesAnswerLifetime)
	localCtx, cancel := context.WithTimeout(ctx, localStoreReadTimeout)
	defer cancel()
	local, err := o.storedSeriesOfStudy(localCtx, studyInstanceUID)
	if err != nil {
		return types.StudyStoredFacts{}, err
	}
	facts, short := studyStoredFacts(announced.series, local, seriesInstanceUIDs)
	if !facts.Stable && facts.LocalInstances > 0 {
		// Images arrived lately. Counts decide for such a copy without
		// waiting for it to rest, so they must be as recent as the images:
		// an answer kept for longer is asked again.
		announced = o.announcedSeries(ctx, modalityIDs, localAet, studyInstanceUID, unstableSeriesAnswerLifetime)
		facts, short = studyStoredFacts(announced.series, local, seriesInstanceUIDs)
	}
	facts.PACSSource = len(announced.sources) > 0
	facts.SourceUnanswered = len(announced.sources) == 0 && announced.unanswered

	// Series short of their announced count: the count may be wrong, and
	// the images their PACS lists decide (short_series.go).
	var verified map[string]bool
	if len(short) > 0 && !announced.unanswered {
		verified = o.judgeShortSeries(ctx, short, announced, local, localAet, studyInstanceUID)
	}
	// Read last: a move that started while the store was read is seen.
	facts.MovesActive = seriesMoves.unfinishedForStudy(studyInstanceUID, seriesInstanceUIDs)
	facts.FollowUps, facts.LastFollowUp, facts.FollowUpsWhileGrowing = seriesMoves.followUps(studyInstanceUID)
	facts.ShortVerified = len(short) > 0 && len(short) == facts.Missing && len(verified) == len(short) && !facts.MovesActive
	for index := range facts.SeriesFacts {
		series := &facts.SeriesFacts[index]
		series.Moving = facts.MovesActive && seriesMoves.unfinishedForStudy(studyInstanceUID, []string{series.SeriesInstanceUID})
		series.Complete = !series.Moving && series.Stored > 0 && series.Counted &&
			(series.Stored >= series.Announced || verified[series.SeriesInstanceUID])
		if series.Counted && !series.Complete {
			facts.IncompleteAnnounced += series.Announced
			facts.IncompleteStored += series.Stored
		}
	}
	if err := ctx.Err(); err != nil {
		// The caller left while a PACS was asked: what was gathered is not
		// a decision.
		return types.StudyStoredFacts{}, err
	}
	return facts, nil
}

// listedSeriesInstances asks a modality for the images of one series.
func (o *OrthancAPI) listedSeriesInstances(ctx context.Context, modalityID, localAet, studyInstanceUID, seriesInstanceUID string) ([]string, error) {
	var query types.QueryModalityResponse
	err := o.queryModalitiesContext(ctx, modalityID, map[string]interface{}{
		"Level":     "Instance",
		"LocalAet":  localAet,
		"Normalize": true,
		"Query": map[string]string{
			"StudyInstanceUID":  studyInstanceUID,
			"SeriesInstanceUID": seriesInstanceUID,
			"SOPInstanceUID":    "",
		},
		"Timeout": 0,
	}, &query)
	if err != nil || query.ID == "" {
		return nil, err
	}
	var answers []struct {
		SOPInstanceUID string `json:"SOPInstanceUID"`
	}
	if err := o.findQueryAnswersContext(ctx, query.ID, &answers); err != nil {
		if err.Error() == apiError.MissingRecord {
			return nil, nil
		}
		return nil, err
	}
	var listed []string
	for _, answer := range answers {
		if uid := strings.TrimSpace(answer.SOPInstanceUID); uid != "" {
			listed = append(listed, uid)
		}
	}
	return listed, nil
}

// storedSeriesInstances lists the images of one stored series.
func (o *OrthancAPI) storedSeriesInstances(ctx context.Context, orthancID string) ([]string, error) {
	endpoint, err := o.resourceURL("/series/%s/instances", orthancID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errors.New(apiError.OrthancError)
	}
	var answers []struct {
		MainDicomTags struct {
			SOPInstanceUID string `json:"SOPInstanceUID"`
		} `json:"MainDicomTags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&answers); err != nil {
		return nil, err
	}
	stored := make([]string, 0, len(answers))
	for _, answer := range answers {
		stored = append(stored, answer.MainDicomTags.SOPInstanceUID)
	}
	return stored, nil
}

// storedSeries is one stored series as StudyStoredFacts reads it.
type storedSeries struct {
	orthancID string
	instances int
	stable    bool // Orthanc says the series received nothing lately
	modality  string
}

// studyStoredFacts compares the series the modalities announce with the
// stored ones. A series announced with no image (an empty stub) is not
// required. A series several modalities announce takes the highest count.
// With picked series, only those are described: each is required, announced
// or not. short lists the required series stored in part: with at least
// one image and fewer than announced.
func studyStoredFacts(remote []types.QueryModalitySeriesAnswersResponse, local map[string]storedSeries, picked []string) (facts types.StudyStoredFacts, short []string) {
	if len(picked) > 0 {
		chosen := map[string]bool{}
		for _, uid := range picked {
			chosen[strings.TrimSpace(uid)] = true
		}
		var keptRemote []types.QueryModalitySeriesAnswersResponse
		announcedPicked := map[string]bool{}
		for _, series := range remote {
			if uid := strings.TrimSpace(series.SeriesInstanceUID); chosen[uid] {
				keptRemote = append(keptRemote, series)
				announcedPicked[uid] = true
			}
		}
		keptLocal := map[string]storedSeries{}
		for _, uid := range picked {
			uid = strings.TrimSpace(uid)
			if series, stored := local[uid]; stored {
				keptLocal[uid] = series
			} else if !announcedPicked[uid] {
				announcedPicked[uid] = true
				// Picked, neither stored nor announced: required all the same.
				keptRemote = append(keptRemote, types.QueryModalitySeriesAnswersResponse{SeriesInstanceUID: uid})
			}
		}
		remote, local = keptRemote, keptLocal
	}

	facts = types.StudyStoredFacts{LocalSeries: len(local), Stable: len(local) > 0, Picked: len(picked) > 0}
	for _, series := range local {
		facts.LocalInstances += series.instances
		if !series.stable {
			facts.Stable = false
		}
	}

	type announced struct {
		images   int
		known    bool
		modality string
	}
	wanted := map[string]announced{}
	var order []string
	for _, series := range remote {
		uid := strings.TrimSpace(series.SeriesInstanceUID)
		if uid == "" {
			continue
		}
		images, known := parseDICOMInt(series.NumberOfSeriesRelatedInstances)
		if images < 0 {
			images, known = 0, false
		}
		kept, seen := wanted[uid]
		if !seen {
			order = append(order, uid)
		}
		modality := strings.TrimSpace(series.Modality)
		if modality == "" {
			modality = kept.modality
		}
		if !seen || (known && (!kept.known || images > kept.images)) {
			kept.images, kept.known = images, known
		}
		kept.modality = modality
		wanted[uid] = kept
	}
	for _, uid := range order {
		want := wanted[uid]
		facts.AnnouncedSeries++
		if want.known && want.images == 0 {
			continue
		}
		facts.Series++
		facts.Announced += want.images
		stored := local[uid].instances
		modality := want.modality
		if modality == "" {
			modality = local[uid].modality
		}
		facts.SeriesFacts = append(facts.SeriesFacts, types.SeriesStoredFacts{
			SeriesInstanceUID: uid, Modality: modality, Announced: want.images, Counted: want.known, Stored: stored,
		})
		switch {
		case stored == 0:
			facts.Missing++
		case !want.known:
			facts.Uncounted++
		case stored < want.images:
			facts.Missing++
			short = append(short, uid)
		}
	}
	return facts, short
}

const (
	// maxShortSeriesChecked bounds the series compared image by image with
	// the PACS in one reading of StudyStoredFacts.
	maxShortSeriesChecked = 20
	// studySeriesAnswerLifetime is how long a modality's series-level answer
	// for a study serves StudyStoredFacts: longer than the minute between two
	// passes of the ingestion workers, far below the minutes a candidate
	// must stay unchanged on the PACS before it is retrieved.
	studySeriesAnswerLifetime = 90 * time.Second
	// modalityFailureLifetime is how long a modality that could not answer
	// is not asked again.
	modalityFailureLifetime = 30 * time.Second
	// The stored series of a study are read in pages, so Orthanc's
	// LimitFindResults does not cut the list.
	storedSeriesPage     = 100
	storedSeriesMaxPages = 200
)

// How long one modality has to answer one query of StudyStoredFacts, and the
// local store to be read. Variables for the tests.
var (
	modalityQueryTimeout  = 10 * time.Second
	localStoreReadTimeout = 20 * time.Second
)

type seriesAnswer struct {
	series []types.QueryModalitySeriesAnswersResponse
	err    error
	at     time.Time
}

type seriesAnswerCache struct {
	mu       sync.Mutex
	answers  map[string]seriesAnswer
	failures map[string]seriesAnswer // by modality
	now      func() time.Time
}

var studySeriesAnswers = &seriesAnswerCache{answers: map[string]seriesAnswer{}, failures: map[string]seriesAnswer{}, now: time.Now}

// get returns the kept answer, or asks. An answer and "the modality does not
// have the study" are kept for the study; a failed query is kept for the
// modality, shortly, so a modality that is down is not asked study after
// study. A caller that left (its request was cancelled) says nothing about
// the modality: nothing is kept then.
func (c *seriesAnswerCache) get(ctx context.Context, modalityID, studyInstanceUID string, maxAge time.Duration, ask func() ([]types.QueryModalitySeriesAnswersResponse, error)) ([]types.QueryModalitySeriesAnswersResponse, error) {
	key := modalityID + "\x00" + studyInstanceUID
	c.mu.Lock()
	now := c.now()
	for kept, answer := range c.answers {
		if now.Sub(answer.at) > studySeriesAnswerLifetime {
			delete(c.answers, kept)
		}
	}
	for kept, failure := range c.failures {
		if now.Sub(failure.at) > modalityFailureLifetime {
			delete(c.failures, kept)
		}
	}
	if answer, ok := c.answers[key]; ok && now.Sub(answer.at) <= maxAge &&
		// "The PACS does not list the exam" is kept a short time only: an
		// exam that has just reached the PACS is seen without a long wait.
		(len(answer.series) > 0 || now.Sub(answer.at) <= unstableSeriesAnswerLifetime) {
		c.mu.Unlock()
		return answer.series, answer.err
	}
	if failure, ok := c.failures[modalityID]; ok {
		c.mu.Unlock()
		return nil, failure.err
	}
	c.mu.Unlock()

	series, err := ask()
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	c.mu.Lock()
	if err == nil || err.Error() == apiError.MissingRecord {
		c.answers[key] = seriesAnswer{series: series, err: err, at: c.now()}
	} else {
		log.Printf("[Exam gate] modality %s could not answer; not asked again for %s: %v", modalityID, modalityFailureLifetime, err)
		c.failures[modalityID] = seriesAnswer{err: err, at: c.now()}
	}
	c.mu.Unlock()
	return series, err
}

// forget drops what is kept (a test).
func (c *seriesAnswerCache) forget() {
	c.mu.Lock()
	c.answers = map[string]seriesAnswer{}
	c.failures = map[string]seriesAnswer{}
	c.mu.Unlock()
}

// storedSeriesOfStudy lists the stored series of a study, page by page.
func (o *OrthancAPI) storedSeriesOfStudy(ctx context.Context, studyInstanceUID string) (map[string]storedSeries, error) {
	stored := map[string]storedSeries{}
	for page := 0; page < storedSeriesMaxPages; page++ {
		var series []struct {
			ID            string   `json:"ID"`
			Instances     []string `json:"Instances"`
			IsStable      *bool    `json:"IsStable"`
			MainDicomTags struct {
				SeriesInstanceUID string `json:"SeriesInstanceUID"`
				Modality          string `json:"Modality"`
			} `json:"MainDicomTags"`
		}
		err := o.findLocalResourcesContext(ctx, map[string]interface{}{
			"Level":  "Series",
			"Expand": true,
			"Query":  map[string]string{"StudyInstanceUID": studyInstanceUID},
			"Limit":  storedSeriesPage,
			"Since":  page * storedSeriesPage,
		}, &series)
		if err != nil {
			return nil, err
		}
		added := 0
		for _, item := range series {
			uid := item.MainDicomTags.SeriesInstanceUID
			if _, seen := stored[uid]; !seen {
				added++
			}
			stored[uid] = storedSeries{
				orthancID: item.ID,
				instances: len(item.Instances),
				stable:    item.IsStable != nil && *item.IsStable,
				modality:  strings.TrimSpace(item.MainDicomTags.Modality),
			}
		}
		// A short page is the last one; a page that brings nothing new comes
		// from a store that does not page.
		if len(series) < storedSeriesPage || added == 0 {
			break
		}
	}
	return stored, nil
}

// IDs of background moves that wait in api-pacs before Orthanc has a job.
const queuedMoveIDPrefix = "pacsai-move-"

// pagedSeriesInventory is localSeriesInventory read page by page.
func (o *OrthancAPI) pagedSeriesInventory(ctx context.Context, studyInstanceUID string) (map[string]localSeries, error) {
	localCtx, cancel := context.WithTimeout(ctx, localStoreReadTimeout)
	defer cancel()
	stored, err := o.storedSeriesOfStudy(localCtx, studyInstanceUID)
	if err != nil {
		return nil, err
	}
	inventory := make(map[string]localSeries, len(stored))
	for uid, series := range stored {
		inventory[uid] = localSeries{orthancID: series.orthancID, instances: series.instances}
	}
	return inventory, nil
}

// localSeriesInventory lists the stored series of a study with their image counts.
func (o *OrthancAPI) localSeriesInventory(studyInstanceUID string) (map[string]localSeries, error) {
	var series []struct {
		ID            string   `json:"ID"`
		Instances     []string `json:"Instances"`
		MainDicomTags struct {
			SeriesInstanceUID string `json:"SeriesInstanceUID"`
		} `json:"MainDicomTags"`
	}
	err := o.findLocalResources(map[string]interface{}{
		"Level":  "Series",
		"Expand": true,
		"Query":  map[string]string{"StudyInstanceUID": studyInstanceUID},
	}, &series)
	if err != nil {
		return nil, err
	}
	inventory := make(map[string]localSeries, len(series))
	for _, item := range series {
		inventory[item.MainDicomTags.SeriesInstanceUID] = localSeries{orthancID: item.ID, instances: len(item.Instances)}
	}
	return inventory, nil
}

// missingSeriesInstances lists the images of a partly stored series that the
// PACS has and the local store lacks.
func (o *OrthancAPI) missingSeriesInstances(modalityID, localAet string, move plannedMove) ([]string, error) {
	var query types.QueryModalityResponse
	err := o.queryModalities(modalityID, map[string]interface{}{
		"Level":     "Instance",
		"LocalAet":  localAet,
		"Normalize": true,
		"Query": map[string]string{
			"StudyInstanceUID":  move.series.StudyInstanceUID,
			"SeriesInstanceUID": move.series.SeriesInstanceUID,
			"SOPInstanceUID":    "",
		},
		"Timeout": 0,
	}, &query)
	if err != nil {
		return nil, err
	}
	var remoteAnswers []struct {
		SOPInstanceUID string `json:"SOPInstanceUID"`
	}
	if query.ID != "" {
		if err := o.findQueryAnswers(query.ID, &remoteAnswers); err != nil {
			return nil, err
		}
	}

	endpoint, err := o.resourceURL("/series/%s/instances", move.local.orthancID)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errors.New(apiError.OrthancError)
	}
	var localAnswers []struct {
		MainDicomTags struct {
			SOPInstanceUID string `json:"SOPInstanceUID"`
		} `json:"MainDicomTags"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&localAnswers); err != nil {
		return nil, err
	}

	remote := make([]string, 0, len(remoteAnswers))
	for _, answer := range remoteAnswers {
		remote = append(remote, answer.SOPInstanceUID)
	}
	local := make([]string, 0, len(localAnswers))
	for _, answer := range localAnswers {
		local = append(local, answer.MainDicomTags.SOPInstanceUID)
	}
	return missingInstances(remote, local), nil
}

func (o *OrthancAPI) submitSeriesMove(modalityID string, request map[string]interface{}) (types.QueryModalityResponse, error) {
	endpoint, err := o.resourceURL("/modalities/%s/move", modalityID)
	if err != nil {
		return types.QueryModalityResponse{}, err
	}

	buf := new(bytes.Buffer)
	if err := json.NewEncoder(buf).Encode(withoutFollowUp(request)); err != nil {
		return types.QueryModalityResponse{}, err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, buf)
	if err != nil {
		return types.QueryModalityResponse{}, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return types.QueryModalityResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, _ := io.ReadAll(resp.Body)
		log.Println("Error:", string(response))
		return types.QueryModalityResponse{}, errors.New(apiError.OrthancError)
	}

	var answer types.QueryModalityResponse
	if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil {
		return types.QueryModalityResponse{}, err
	}
	return answer, nil
}

// RetrieveDICOMWebInstanceFile retrieve DICOM web instance file, keeping only
// the bytes budget accepts.
func (o *OrthancAPI) RetrieveDICOMWebInstanceFile(ctx context.Context, studyInstanceUID, seriesInstanceUID, sopInstanceUID string, budget inputlimits.ReadBudget) ([]byte, error) {
	endpoint, err := o.resourceURL("/dicom-web/studies/%s/series/%s/instances/%s", studyInstanceUID, seriesInstanceUID, sopInstanceUID)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return nil, errors.New(apiError.DICOMParseError)
	}

	// get content type and boundary
	contentType := resp.Header.Get("Content-Type")
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		log.Println("[dicom-web] error parsing content type", err)
		return nil, errors.New(apiError.DICOMParseError)
	}

	// check if content type is multipart/related
	if strings.HasPrefix(mediaType, "multipart/related") {
		boundary := params["boundary"]
		if len(boundary) == 0 {
			log.Println("[dicom-web] boundary is empty")
			return nil, errors.New(apiError.DICOMParseError)
		}

		mr := multipart.NewReader(resp.Body, boundary)
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				log.Println("[dicom-web] error reading part", err)
				return nil, errors.New(apiError.DICOMParseError)
			}

			if strings.HasPrefix(part.Header.Get("Content-Type"), "application/dicom") {
				data, err := inputlimits.ReadAll(part, part.Header.Get("Content-Length"), budget)
				if errors.Is(err, inputlimits.ErrReadLimitExceeded) {
					return nil, err
				}
				if err != nil {
					log.Println("[dicom-web] error reading image data", err)
					return nil, errors.New(apiError.DICOMParseError)
				}

				return data, nil
			}
		}
	}

	log.Println("[dicom-web] no application/dicom part found")
	return nil, errors.New(apiError.DICOMParseError)
}

// RetrieveDICOMWebInstanceMetadata retrieve DICOM web instance metadata,
// reading only the bytes budget accepts.
func (o *OrthancAPI) RetrieveDICOMWebInstanceMetadata(ctx context.Context, studyInstanceUID, seriesInstanceUID, sopInstanceUID string, budget inputlimits.ReadBudget) ([]map[string]interface{}, error) {
	endpoint, err := o.resourceURL("/dicom-web/studies/%s/series/%s/instances/%s/metadata", studyInstanceUID, seriesInstanceUID, sopInstanceUID)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return nil, errors.New(apiError.OrthancError)
	}

	body, err := inputlimits.ReadAll(resp.Body, resp.Header.Get("Content-Length"), budget)
	if err != nil {
		return nil, err
	}

	var instanceMetadata []map[string]interface{}
	if err := json.Unmarshal(body, &instanceMetadata); err != nil {
		log.Println("Error:", err)
		return nil, err
	}

	return instanceMetadata, nil
}

// StraightDICOMStoreSCU straight DICOM store SCU
func (o *OrthancAPI) StraightDICOMStoreSCU(ctx context.Context, modalityID string, dicomInstances []byte) (types.StraightDICOMStoreSCUResponse, error) {
	endpoint, err := o.resourceURL("/modalities/%s/store-straight", modalityID)
	if err != nil {
		return types.StraightDICOMStoreSCUResponse{}, err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(dicomInstances))
	if err != nil {
		return types.StraightDICOMStoreSCUResponse{}, err
	}

	// set headers
	req.Header.Set("Content-Type", "application/dicom")

	resp, err := client.Do(req)
	if err != nil {
		return types.StraightDICOMStoreSCUResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return types.StraightDICOMStoreSCUResponse{}, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return types.StraightDICOMStoreSCUResponse{}, errors.New(apiError.OrthancError)
	}

	var straightDICOMStoreSCUResponse types.StraightDICOMStoreSCUResponse
	if err := json.NewDecoder(resp.Body).Decode(&straightDICOMStoreSCUResponse); err != nil {
		log.Println("Error:", err)
		return types.StraightDICOMStoreSCUResponse{}, err
	}

	return straightDICOMStoreSCUResponse, nil
}

// TriggerDICOMEchoSCU trigger dicom C-ECHO SCU
func (o *OrthancAPI) TriggerDICOMEchoSCU(ctx context.Context, modalityID string) error {
	endpoint, err := o.resourceURL("/modalities/%s/echo", modalityID)
	if err != nil {
		return err
	}

	buf := new(bytes.Buffer)
	err = json.NewEncoder(buf).Encode(map[string]interface{}{
		"CheckFind": false,
		"Timeout":   0,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, endpoint, buf)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	return nil
}

// UpdateDICOMModality create or update dicom modality
func (o *OrthancAPI) UpdateDICOMModality(ctx context.Context, modalityID string, request types.UpdateDICOMModalityRequest) error {
	endpoint, err := o.resourceURL("/modalities/%s", modalityID)
	if err != nil {
		return err
	}

	buf := new(bytes.Buffer)
	err = json.NewEncoder(buf).Encode(request)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPut, endpoint, buf)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	return nil
}

// UploadDICOMInstances upload dicom instances
func (o *OrthancAPI) UploadDICOMInstances(ctx context.Context, dicomInstances []byte) (types.UploadDICOMInstancesResponse, error) {
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/instances", o.BaseURL), bytes.NewReader(dicomInstances))
	if err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}

	// set headers
	req.Header.Set("Content-Type", "application/dicom")

	resp, err := client.Do(req)
	if err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return types.UploadDICOMInstancesResponse{}, err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return types.UploadDICOMInstancesResponse{}, errors.New(apiError.OrthancError)
	}

	var uploadDICOMInstancesResponse types.UploadDICOMInstancesResponse
	if err := json.NewDecoder(resp.Body).Decode(&uploadDICOMInstancesResponse); err != nil {
		log.Println("Error:", err)
		return types.UploadDICOMInstancesResponse{}, err
	}

	return uploadDICOMInstancesResponse, nil
}

// UploadDICOMInstanceToStudy stores one DICOM instance with STOW-RS at
// /dicom-web/studies/{studyInstanceUID}: Orthanc refuses it, without storing
// it, unless it belongs to that study. Returns the ID of the stored instance.
func (o *OrthancAPI) UploadDICOMInstanceToStudy(ctx context.Context, studyInstanceUID string, dicomInstance []byte) (types.UploadDICOMInstancesResponse, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreatePart(map[string][]string{"Content-Type": {"application/dicom"}})
	if err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}
	if _, err := part.Write(dicomInstance); err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}
	if err := writer.Close(); err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/dicom-web/studies/%s", o.BaseURL, studyInstanceUID), &body)
	if err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}
	req.Header.Set("Content-Type", fmt.Sprintf(`multipart/related; type="application/dicom"; boundary=%s`, writer.Boundary()))
	req.Header.Set("Accept", "application/dicom+json")

	resp, err := client.Do(req)
	if err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}
	defer resp.Body.Close()

	var stowResponse struct {
		ReferencedSOPSequence struct {
			Value []struct {
				ReferencedSOPInstanceUID struct {
					Value []string `json:"Value"`
				} `json:"00081155"`
			} `json:"Value"`
		} `json:"00081199"`
	}
	if resp.StatusCode != http.StatusOK {
		response, _ := io.ReadAll(resp.Body)
		log.Println("Error:", string(response))
		return types.UploadDICOMInstancesResponse{}, errors.New(apiError.OrthancError)
	}
	if err := json.NewDecoder(resp.Body).Decode(&stowResponse); err != nil {
		log.Println("Error:", err)
		return types.UploadDICOMInstancesResponse{}, err
	}
	stored := stowResponse.ReferencedSOPSequence.Value
	if len(stored) != 1 || len(stored[0].ReferencedSOPInstanceUID.Value) != 1 {
		return types.UploadDICOMInstancesResponse{}, errors.New(apiError.OrthancError)
	}

	var instanceIDs []string
	err = o.findLocalResources(map[string]interface{}{
		"Level": "Instance",
		"Query": map[string]string{
			"StudyInstanceUID": studyInstanceUID,
			"SOPInstanceUID":   stored[0].ReferencedSOPInstanceUID.Value[0],
		},
	}, &instanceIDs)
	if err != nil {
		return types.UploadDICOMInstancesResponse{}, err
	}
	if len(instanceIDs) != 1 {
		return types.UploadDICOMInstancesResponse{}, errors.New(apiError.OrthancError)
	}

	return types.UploadDICOMInstancesResponse{ID: instanceIDs[0], Status: types.UploadDICOMStatusSuccess}, nil
}

func (o *OrthancAPI) findLocalResources(request, response interface{}) error {
	return o.findLocalResourcesContext(context.Background(), request, response)
}

func (o *OrthancAPI) findLocalResourcesContext(ctx context.Context, request, response interface{}) error {
	buf := new(bytes.Buffer)
	err := json.NewEncoder(buf).Encode(request)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/tools/find", o.BaseURL), buf)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	if err := json.NewDecoder(resp.Body).Decode(response); err != nil {
		log.Println("Error:", err)
		return err
	}

	return nil
}

func (o *OrthancAPI) findQueryAnswers(queryID string, response interface{}) error {
	return o.findQueryAnswersContext(context.Background(), queryID, response)
}

func (o *OrthancAPI) findQueryAnswersContext(ctx context.Context, queryID string, response interface{}) error {
	endpoint, err := o.resourceURL("/queries/%s/answers?expand=true&simplify=true", queryID)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	if err := json.NewDecoder(resp.Body).Decode(response); err != nil {
		log.Println("Error:", err)
		return errors.New(apiError.OrthancError)
	}

	return nil
}

func (o *OrthancAPI) queryModalities(modalityID string, request interface{}, response *types.QueryModalityResponse) error {
	return o.queryModalitiesContext(context.Background(), modalityID, request, response)
}

func (o *OrthancAPI) queryModalitiesContext(ctx context.Context, modalityID string, request interface{}, response *types.QueryModalityResponse) error {
	endpoint, err := o.resourceURL("/modalities/%s/query", modalityID)
	if err != nil {
		return err
	}

	buf := new(bytes.Buffer)
	err = json.NewEncoder(buf).Encode(request)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, buf)
	if err != nil {
		return err
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		errorMessage := string(response)

		log.Println("Error:", errorMessage)
		return errors.New(apiError.OrthancError)
	}

	if err := json.NewDecoder(resp.Body).Decode(response); err != nil {
		log.Println("Error:", err)
		return errors.New(apiError.OrthancError)
	}

	return nil
}

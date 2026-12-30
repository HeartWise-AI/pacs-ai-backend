package service

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/infrastructure/service/types"
	reportEntity "api-pacs/module/reporttemplate/domain/entity"
)

// StudyReportElements resolves report elements of one study (study-service
// POST /studies/{uid}/report-elements/resolve), read from these models only.
type StudyReportElements interface {
	Resolve(ctx context.Context, tenantID, studyInstanceUID string, ids []string, models any) (json.RawMessage, error)
}

const (
	// worklistHeadlineConcurrency is how many studies of one request are read
	// at a time; worklistHeadlineSlots how many of all the requests together,
	// so that open study lists leave study-service free for the status, the
	// results and the runs.
	worklistHeadlineConcurrency = 4
	worklistHeadlineSlots       = 8
	// worklistHeadlineTimeout bounds the reading of one request. The studies
	// that are not read by then are named in NotRead; the list asks again.
	worklistHeadlineTimeout = 8 * time.Second
	maximumDICOMUIDLength   = 64
)

var (
	worklistHeadlineSlot = make(chan struct{}, worklistHeadlineSlots)
	worklistStudyUID     = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
)

// leftOutOfHeadlines tells whether the study list says nothing of a model: the
// two models the site no longer uses. A model that RETIRED_MODELS hides is
// already left out by studyLatestModelResults.
func leftOutOfHeadlines(modelName string) bool {
	switch strings.ToLower(strings.TrimSpace(modelName)) {
	case "cardiosyntax", "deepcoro_clip_generic":
		return true
	}
	return false
}

// GetWorklistHeadlines returns the main result of each study. Which studies,
// runs and results the user sees is decided by studyLatestModelResults and
// data.Allowed, as for the latest results of one study; the words are those of
// the report elements, read from these very runs (reportEntity.HeadlineOf).
func (service *InferenceQueryService) GetWorklistHeadlines(ctx context.Context, data types.GetWorklistHeadlines) (types.WorklistHeadlines, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studies, valid := normalizeStudyInstanceUIDs(data.StudyInstanceUIDs)
	if tenantID == "" || !valid || len(studies) == 0 || len(data.StudyInstanceUIDs) > types.MaximumWorklistHeadlineStudies {
		return types.WorklistHeadlines{}, errors.New(apiError.InvalidPayload)
	}
	for _, study := range studies {
		if len(study) > maximumDICOMUIDLength || !worklistStudyUID.MatchString(study) {
			return types.WorklistHeadlines{}, errors.New(apiError.InvalidPayload)
		}
	}
	if service.ReportElements == nil || service.StudyResultsProvider == nil {
		return types.WorklistHeadlines{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}

	ctx, cancel := context.WithTimeout(ctx, worklistHeadlineTimeout)
	defer cancel()
	// Read once for the page, and from the last known model info: no container
	// is asked. Not read when no study has a result.
	directory := sync.OnceValue(func() viewerModelDirectory {
		return service.newRequestModelDirectory(tenantID).recorded(ctx)
	})

	response := types.WorklistHeadlines{Studies: map[string]types.WorklistHeadline{}}
	var mutex sync.Mutex
	failed := 0
	group := errgroup.Group{}
	group.SetLimit(worklistHeadlineConcurrency)
	for _, study := range studies {
		group.Go(func() error {
			select {
			case worklistHeadlineSlot <- struct{}{}:
				defer func() { <-worklistHeadlineSlot }()
			case <-ctx.Done():
			}
			var headline *types.WorklistHeadline
			err := ctx.Err()
			if err == nil {
				headline, err = service.worklistHeadline(ctx, tenantID, study, data.Allowed, directory)
			}
			mutex.Lock()
			defer mutex.Unlock()
			if err != nil {
				failed++
			} else if headline != nil {
				response.Studies[study] = *headline
			}
			return nil
		})
	}
	_ = group.Wait()
	if failed > 0 {
		log.Printf("[Worklist headlines] studies left out tenant_id=%s asked=%d left_out=%d", tenantID, len(studies), failed)
	}
	// When something was not read, every study without an entry is named, whatever
	// the reason: which of them the user may not see, or have no result, must not
	// be told apart from those that were not read.
	response.NotRead = []string{}
	if failed > 0 {
		for _, study := range studies {
			if _, read := response.Studies[study]; !read {
				response.NotRead = append(response.NotRead, study)
			}
		}
	}
	return response, nil
}

// worklistHeadline reads one study; nil when it has no result the user may see.
func (service *InferenceQueryService) worklistHeadline(ctx context.Context, tenantID, study string, allowed func(types.StudyLatestModelResults) types.StudyLatestModelResults, directory func() viewerModelDirectory) (*types.WorklistHeadline, error) {
	latest, err := service.studyLatestModelResults(ctx, types.GetStudyLatestModelResults{TenantID: tenantID, StudyInstanceUID: study},
		func(string) viewerModelDirectory { return directory() })
	if err != nil {
		return nil, err
	}
	if len(latest.Results) == 0 {
		return nil, service.askAsForAnyStudy(ctx, tenantID, study)
	}
	if allowed != nil {
		latest = allowed(latest)
	}
	shown := map[string]types.StudyLatestModelResult{} // by study-service job
	models := []string{}
	headline := types.WorklistHeadline{Level: reportEntity.LevelNone, Lines: []types.WorklistHeadlineLine{}}
	for _, result := range latest.Results {
		if leftOutOfHeadlines(result.ModelName) {
			continue
		}
		models = append(models, currentModelName(result.ModelName))
		if result.ExamCoverage.IsProvisional() {
			headline.Provisional = true
			continue
		}
		shown[result.StudyServiceJobID] = result
	}
	if len(models) == 0 {
		return nil, nil
	}
	elements := reportEntity.HeadlineElements(models)
	if len(elements) == 0 || len(shown) == 0 {
		return &headline, nil
	}

	raw, err := service.ReportElements.Resolve(ctx, tenantID, study, elements, models)
	if err != nil {
		return nil, err
	}
	var resolved struct {
		StudyInstanceUID string              `json:"studyInstanceUID"`
		Elements         []reportEntity.Fact `json:"elements"`
	}
	if err := json.Unmarshal(raw, &resolved); err != nil || resolved.StudyInstanceUID != study {
		// The values of another study must never stand on this line.
		return nil, errors.New(apiError.ReportElementsUnavailable)
	}
	// Only the values of the runs shown: study-service chooses its run by the
	// same rule, but a run may have ended between the two answers, and api-pacs
	// may know that the one it chose is provisional.
	complete := !headline.Provisional
	facts := make([]reportEntity.Fact, 0, len(resolved.Elements))
	for _, fact := range resolved.Elements {
		if fact.Reason != nil && fact.Reason.Code == "provisional_result" {
			headline.Provisional = true
		}
		if fact.Source != nil {
			if _, found := shown[fact.Source.JobID]; !found {
				complete = false
				continue
			}
		}
		facts = append(facts, fact)
	}

	sides := reportEntity.CoronarySides{}
	if job := coronaryJob(facts); job != "" && reportEntity.CoronarySidesDecide(facts) {
		if sides, err = service.coronarySides(ctx, tenantID, study, job); err != nil {
			return nil, err
		}
	}
	read := reportEntity.HeadlineOf(models, facts, sides, complete)
	headline.Level, headline.ModelName = read.Level, read.ModelName
	if read.Text != nil {
		text := types.HeadlineText(*read.Text)
		headline.Headline = &text
	}
	for _, line := range read.Lines {
		result := shown[line.Source.JobID]
		headline.Lines = append(headline.Lines, types.WorklistHeadlineLine{
			Topic: types.HeadlineText(line.Topic), Text: types.HeadlineText(line.Text), Level: line.Level,
			ModelName: result.ModelName, ModelVersion: trimmedPointerValue(result.ModelVersion),
			RunID: trimmedPointerValue(result.RunID), ExecutionID: trimmedPointerValue(result.ExecutionID),
		})
	}
	return &headline, nil
}

// askAsForAnyStudy asks study-service for a study the user may not see, and
// drops the answer: studyLatestModelResults did not ask for it. Such a study
// then fails, and takes time, as one that does not exist.
func (service *InferenceQueryService) askAsForAnyStudy(ctx context.Context, tenantID, study string) error {
	visible, err := service.studyVisible(ctx, tenantID, study)
	if err != nil || visible {
		return err
	}
	_, _, err = service.StudyResultsProvider.GetLatestStudyResults(ctx, tenantID, study, "", "", "")
	return err
}

// coronaryJob is the job the coronary vessels were read from.
func coronaryJob(facts []reportEntity.Fact) string {
	for _, fact := range facts {
		if fact.Source != nil && fact.Source.ModelName == reportEntity.CoronaryModel {
			return fact.Source.JobID
		}
	}
	return ""
}

// coronarySides reads from the stored result which side of the coronary tree
// was imaged: the report elements do not say when that was not checked. Asked
// only for an angiogram without a lesion, whose headline depends on it. A job
// that is not there or not this study's leaves it unknown.
func (service *InferenceQueryService) coronarySides(ctx context.Context, tenantID, study, jobID string) (reportEntity.CoronarySides, error) {
	if service.ProcessingResultProviderInterface == nil {
		return reportEntity.CoronarySides{}, nil
	}
	job, found, err := service.ProcessingResultProviderInterface.GetJobResultByID(ctx, tenantID, jobID)
	if err != nil {
		return reportEntity.CoronarySides{}, err
	}
	if !found || strings.TrimSpace(job.JobID) != jobID || strings.TrimSpace(job.StudyInstanceUID) != study || trimmedPointerValue(job.TenantID) != tenantID {
		return reportEntity.CoronarySides{}, nil
	}
	return reportEntity.CoronarySidesOf(job.ResultJSON), nil
}

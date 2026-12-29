package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

// A model may run on an exam that is not complete yet when its facts say so
// (input_requirements.partial_exam). Without the fact a model waits for the
// whole exam, as every model does with the gate alone.
//
// The fact:
//
//	input_requirements.partial_exam = {
//	  minimum_series: 4,                 // run once this many series are wholly stored
//	  eligible_views: ["Left Coronary"], // only these views count (the view classifier's
//	                                     //   class names, as written); absent: any series
//	  timeout_seconds: 300,              // after this long without a new complete series,
//	  minimum_series_after_timeout: 1    //   run on what is there if it is at least this
//	}
//
// The two timeout keys come together, the minimum after the timeout is
// below the minimum, and no other key is known. A block that breaks one of
// these is not followed at all (readPartialExamRule): the model waits for
// the whole exam, and the log says so once.
//
// What api-pacs counts: the series of the model's input modality that are
// wholly stored (stored at least the announced images, or every image of
// the PACS's own list) and that no move works on. A partly stored series
// never counts, and is never sent. Which of them show a view the model
// takes is known only once the view classifier has read them, in
// study-service: api-pacs sends the complete series with the views and the
// minimum, and study-service does not start the model when too few of the
// series show such a view. That answer is a deferral, not a failure.
//
// The runs of one model on one exam, per automatic retrieval:
//   - one early run, when the minimum is met;
//   - one timeout run, only if no early run was made, and only once
//     nothing of the exam is arriving any more (no move, the store at rest);
//   - the run on the complete exam, always: it alone reads every series,
//     counted or not, and plans the procedure phases. It is made whatever
//     the runs before it were, also on the very series the last one had
//     (the classification is kept by study-service, so that costs the
//     model's pass only).
//
// Each of the first two is sent only with more complete series than the
// attempt before it, and none after one that could not be sent. They are
// diagnostic runs. What they were is kept in ingestion_partial_exam_runs
// (migration 000035); a result of theirs is marked as based on a partial
// exam until a result of the model on the whole exam exists.
//
// Switch: PARTIAL_EXAM_ENABLED (off by default), with the gate on.

// partialExamRule is the fact of one model.
type partialExamRule struct {
	MinimumSeries       int
	EligibleViews       []string
	Timeout             time.Duration
	MinimumAfterTimeout int
}

// parsePartialExamRule reads the rule from a model's facts; nil when the
// facts give none, or give one that cannot be followed: the model then
// waits for the whole exam.
func parsePartialExamRule(facts map[string]interface{}) *partialExamRule {
	rule, _ := readPartialExamRule(facts)
	return rule
}

// What study-service accepts: a rule beyond these would be refused there.
const (
	partialExamMaxMinimum = 1000
	partialExamMaxViews   = 16
)

// partialExamMaxDeferrals: how many runs on a partial exam study-service
// may leave unstarted (too few eligible views) before the model waits for
// the whole exam.
const partialExamMaxDeferrals = 3

// The keys of input_requirements.partial_exam.
var partialExamKeys = map[string]bool{
	"minimum_series": true, "eligible_views": true, "timeout_seconds": true, "minimum_series_after_timeout": true,
}

// readPartialExamRule is parsePartialExamRule with what is wrong in a block
// that cannot be followed. Such a block is never read as a looser rule: an
// unknown key, a view filter that cannot be read, a timeout without its
// minimum (or the reverse), a minimum after the timeout that is not below
// the minimum each give no rule at all, so the model waits for the whole
// exam, as the validator of the facts would have refused them.
func readPartialExamRule(facts map[string]interface{}) (*partialExamRule, string) {
	requirements, _ := facts["input_requirements"].(map[string]interface{})
	block, present := requirements["partial_exam"]
	if !present || block == nil {
		return nil, ""
	}
	partial, isObject := block.(map[string]interface{})
	if !isObject {
		return nil, "partial_exam is not an object"
	}
	for key := range partial {
		if !partialExamKeys[key] {
			return nil, "partial_exam has a key that is not known"
		}
	}
	minimum, ok := factInteger(partial["minimum_series"])
	if !ok || minimum < 1 || minimum > partialExamMaxMinimum {
		return nil, "minimum_series is not a whole number from 1 to 1000"
	}
	rule := &partialExamRule{MinimumSeries: minimum}
	if value, given := partial["eligible_views"]; given {
		views, isList := value.([]interface{})
		if !isList || len(views) == 0 || len(views) > partialExamMaxViews {
			return nil, "eligible_views is not a list of view names"
		}
		seen := map[string]bool{}
		for _, view := range views {
			name, isText := view.(string)
			if !isText || name == "" || name != strings.TrimSpace(name) || len(name) > 64 || seen[name] {
				return nil, "eligible_views is not a list of view names"
			}
			seen[name] = true
			rule.EligibleViews = append(rule.EligibleViews, name)
		}
	}
	_, hasTimeout := partial["timeout_seconds"]
	_, hasAfter := partial["minimum_series_after_timeout"]
	if hasTimeout != hasAfter {
		return nil, "timeout_seconds and minimum_series_after_timeout come together"
	}
	if hasTimeout {
		seconds, isNumber := factInteger(partial["timeout_seconds"])
		if !isNumber || seconds < 1 {
			return nil, "timeout_seconds is not a whole number of at least 1"
		}
		after, isNumber := factInteger(partial["minimum_series_after_timeout"])
		if !isNumber || after < 1 || after >= minimum {
			return nil, "minimum_series_after_timeout is not a whole number from 1 to below minimum_series"
		}
		rule.Timeout, rule.MinimumAfterTimeout = time.Duration(seconds)*time.Second, after
	}
	return rule, ""
}

// factInteger reads a whole number of a facts document.
func factInteger(value interface{}) (int, bool) {
	switch number := value.(type) {
	case float64:
		if number != float64(int(number)) || number > 1e6 {
			return 0, false
		}
		return int(number), true
	case int:
		return number, true
	case int64:
		return int(number), true
	}
	return 0, false
}

type cachedPartialExamRule struct {
	rule *partialExamRule
	at   time.Time
}

var (
	partialExamRules sync.Map // container and model version to cachedPartialExamRule
	// The model versions whose block was reported as one that cannot be followed.
	partialExamRuleProblems sync.Map
	// A rule is read again after this long; a failed read sooner.
	partialExamRuleLifetime        = 10 * time.Minute
	partialExamRuleFailureLifetime = time.Minute
)

// partialExamRuleOf returns the rule of a job's model, nil without one. The
// facts are the model container's own (the facts the models list shows),
// read through the same provider call and kept for a while.
func (service *InferenceCommandService) partialExamRuleOf(ctx context.Context, job entity.InferenceIngestionJob) *partialExamRule {
	if !partialExamEnabled() || service.PartialExamRuns == nil {
		return nil
	}
	// The container the model runs in now: the one the job was created
	// with may be gone after an upgrade or a move to another GPU. This is
	// the check a dispatch makes; a registration it cannot follow (another
	// version, none) has no rule here, and its dispatch would be refused.
	current, resolveErr := service.resolveCurrentIngestionModel(ctx, job)
	if resolveErr != nil {
		log.Printf("[Partial exam] the model's current container cannot be found; the model waits for the whole exam model=%s err=%v", job.ModelName, resolveErr)
		return nil
	}
	job = current
	key := strings.TrimSpace(job.ContainerID) + "\x00" + strings.TrimSpace(job.ModelVersion)
	if cached, ok := partialExamRules.Load(key); ok {
		entry := cached.(cachedPartialExamRule)
		if time.Since(entry.at) < partialExamRuleLifetime {
			return entry.rule
		}
	}
	facts, err := service.modelFacts(ctx, job)
	if err != nil && ctx.Err() != nil {
		return nil // the caller left: nothing is known, and nothing is kept
	}
	if err != nil {
		log.Printf("[Partial exam] model facts cannot be read; the model waits for the whole exam model=%s err=%v", job.ModelName, err)
		partialExamRules.Store(key, cachedPartialExamRule{at: time.Now().Add(partialExamRuleFailureLifetime - partialExamRuleLifetime)})
		return nil
	}
	rule, problem := readPartialExamRule(facts)
	if problem != "" {
		// Said once for a model version: the facts do not change while it runs.
		if _, said := partialExamRuleProblems.LoadOrStore(key, problem); !said {
			log.Printf("[Partial exam] the model's partial_exam facts cannot be followed; it waits for the whole exam model=%s version=%s: %s",
				job.ModelName, job.ModelVersion, problem)
		}
	}
	partialExamRules.Store(key, cachedPartialExamRule{rule: rule, at: time.Now()})
	return rule
}

func (service *InferenceCommandService) modelFacts(ctx context.Context, job entity.InferenceIngestionJob) (map[string]interface{}, error) {
	if service.ModelFacts != nil {
		return service.ModelFacts(ctx, job)
	}
	if service.DockerSDKInterface == nil || service.DockerInferenceAPIInterface == nil || strings.TrimSpace(job.ContainerID) == "" {
		return nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := service.DockerSDKInterface.GetContainerInfo(readCtx, strings.TrimSpace(job.ContainerID))
	if err != nil {
		return nil, err
	}
	facts, err := service.DockerInferenceAPIInterface.GetModelFacts(readCtx, strings.TrimPrefix(info.Name, "/"))
	if err != nil {
		return nil, err
	}
	return facts.Data.En, nil
}

// modelSeries is what a model can take of an exam: the wholly stored series
// of its input modality, and how many the PACS announced.
type modelSeries struct {
	Complete  []string
	Announced int
	// Moving: a move works on a series of the modality.
	Moving bool
}

func modelSeriesOf(facts orthancAPITypes.StudyStoredFacts, job entity.InferenceIngestionJob) modelSeries {
	var series modelSeries
	for _, stored := range facts.SeriesFacts {
		if len(job.Modalities) > 0 && !slices.ContainsFunc(job.Modalities, func(modality string) bool {
			return strings.EqualFold(strings.TrimSpace(modality), strings.TrimSpace(stored.Modality))
		}) {
			continue
		}
		series.Announced++
		series.Moving = series.Moving || stored.Moving
		if stored.Complete && !stored.Moving {
			series.Complete = append(series.Complete, stored.SeriesInstanceUID)
		}
	}
	slices.Sort(series.Complete)
	return series
}

// PartialExamRunStore keeps the runs started on a partial exam (migration
// 000035). Nil on the service: no model runs on a partial exam.
type PartialExamRunStore interface {
	RecordPartialExamRun(ctx context.Context, run repositoryTypes.PartialExamRun) error
	SetPartialExamRunState(ctx context.Context, tenantID, processingRunID, candidateID, modelName, state string) error
	ListPartialExamRuns(ctx context.Context, tenantID, candidateID, modelName string) ([]repositoryTypes.PartialExamRun, error)
	NotePartialExamProgress(ctx context.Context, tenantID, candidateID, modelName string, completeSeries int) (time.Duration, error)
}

// partialExamEnabled: the rule has its own switch, off by default, and
// needs the gate. Off: every model waits for the whole exam, and nothing
// here reads or writes anything.
func partialExamEnabled() bool {
	enabled, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("PARTIAL_EXAM_ENABLED")))
	return enabled && examCompleteGateEnabled()
}

// partialExamState is what the runs of a model on an exam were so far.
type partialExamState struct {
	// Early, Timeout: the run of that kind was sent, or is being sent.
	Early, Timeout bool
	// TimeoutSeries: the complete series of the timeout run.
	TimeoutSeries int
	// DeferredEarly, DeferredTimeout: the complete series of the last
	// attempt of each kind that study-service did not start.
	DeferredEarly, DeferredTimeout int
	// Failed: a run on the partial exam could not be sent. No other is
	// tried: the model waits for the whole exam.
	Failed bool
	// Unchanged: for how long the number of complete series has not changed.
	Unchanged time.Duration
	// Quiet: nothing of the exam is arriving (no move sent or waiting, the
	// store at rest). The timeout is for an exam that stopped arriving.
	Quiet bool
	// Closing: the exam is not waited for any longer (its retrieval failed,
	// or it waited the longest time allowed). What the timeout would have
	// sent is sent now.
	Closing bool
}

// decidePartialRun says whether a run on the exam as it is may be sent, and
// of which kind. complete of announced series of the model's modality are
// wholly stored.
func decidePartialRun(rule partialExamRule, complete, announced int, state partialExamState) (origin string, minimum int, ok bool) {
	if complete >= announced {
		// Nothing the model can take is missing: the exam is about to be
		// complete, and the run on the complete exam follows.
		return "", 0, false
	}
	if state.Failed || state.Early {
		return "", 0, false
	}
	if complete >= rule.MinimumSeries && complete > max(state.DeferredEarly, state.TimeoutSeries) {
		return repositoryTypes.PartialExamOriginEarly, rule.MinimumSeries, true
	}
	if rule.Timeout > 0 && !state.Timeout && (state.Closing || (state.Quiet && state.Unchanged >= rule.Timeout)) &&
		complete >= rule.MinimumAfterTimeout && complete > state.DeferredTimeout {
		return repositoryTypes.PartialExamOriginTimeout, rule.MinimumAfterTimeout, true
	}
	return "", 0, false
}

// partialExamStateOf reads the state from the stored records. A run that
// study-service did not start for want of views is recorded as deferred
// here, the first time it is seen. A record that was claimed and never sent
// (the process stopped) counts for nothing: the run is tried again.
func (service *InferenceCommandService) partialExamStateOf(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) (partialExamState, []repositoryTypes.PartialExamRun, error) {
	var state partialExamState
	runs, err := service.PartialExamRuns.ListPartialExamRuns(ctx, candidate.TenantID, candidate.ID, job.ModelName)
	if err != nil && err.Error() != apiError.MissingRecord {
		return state, nil, err
	}
	deferred := 0
	for index, run := range runs {
		if run.Origin == repositoryTypes.PartialExamOriginViewer || run.Abandoned {
			continue
		}
		if run.State == repositoryTypes.PartialExamStateSent && run.ExecutionStatus == string(entity.InferenceIngestionProcessingJobStatusSkipped) &&
			run.SkipReasonCode == string(entity.InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet) {
			if err = service.PartialExamRuns.SetPartialExamRunState(ctx, candidate.TenantID, run.ProcessingRunID, candidate.ID, job.ModelName,
				repositoryTypes.PartialExamStateDeferred); err != nil {
				return state, nil, err
			}
			run.State = repositoryTypes.PartialExamStateDeferred
			runs[index].State = run.State
		}
		switch run.State {
		case repositoryTypes.PartialExamStateFailed:
			state.Failed = true
		case repositoryTypes.PartialExamStateDeferred:
			// Each attempt is a run the work list shows: after a few that
			// study-service did not start, the model waits for the whole exam.
			if deferred++; deferred >= partialExamMaxDeferrals {
				state.Failed = true
			}
			if run.Origin == repositoryTypes.PartialExamOriginEarly {
				state.DeferredEarly = max(state.DeferredEarly, run.CompleteSeries)
			} else {
				state.DeferredTimeout = max(state.DeferredTimeout, run.CompleteSeries)
			}
		default: // claimed (being sent) or sent
			if run.Origin == repositoryTypes.PartialExamOriginEarly {
				state.Early = true
			} else {
				state.Timeout, state.TimeoutSeries = true, max(state.TimeoutSeries, run.CompleteSeries, 1)
			}
		}
	}
	return state, runs, nil
}

// startPartialRun sends a model on the complete series of an exam that is
// not complete yet, when its facts allow it and the rule above is met. The
// candidate stays queued: the run on the complete exam always follows.
// Nothing here fails the candidate; an error is looked at again on the next
// pass.
//
// closing: the candidate is about to be closed as failed (its retrieval
// failed, or it waited the longest time allowed): no run on the complete
// exam will follow, so a model with a timeout rule runs now on what is there.
func (service *InferenceCommandService) startPartialRun(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, closing bool) (bool, error) {
	rule := service.partialExamRuleOf(ctx, job)
	if rule == nil || service.hasActiveManualProcessingRun(ctx, candidate) {
		return false, nil
	}
	decision, facts, err := service.examCompleteness(ctx, candidateExamQuery(job, candidate.StudyInstanceUID))
	if err != nil || decision.Complete {
		return false, err
	}
	// An exam that is being uploaded or deleted, or that cannot be compared
	// with its PACS now, is not read: nothing is sent and the time without
	// a new series is not touched.
	if decision.Reason == examUploadUnderWay || decision.Reason == examCannotVerify || len(facts.SeriesFacts) == 0 {
		return false, nil
	}
	series := modelSeriesOf(facts, job)
	unchanged, err := service.PartialExamRuns.NotePartialExamProgress(ctx, candidate.TenantID, candidate.ID, job.ModelName, len(series.Complete))
	if err != nil {
		return false, err
	}
	state, _, err := service.partialExamStateOf(ctx, job, candidate)
	if err != nil {
		return false, err
	}
	state.Unchanged, state.Quiet = unchanged, facts.Stable && !facts.MovesActive && !series.Moving
	state.Closing = closing
	origin, minimum, ok := decidePartialRun(*rule, len(series.Complete), series.Announced, state)
	if !ok {
		return false, nil
	}
	if busy, busyErr := service.viewerRunsModel(ctx, candidate, job.ModelName); busyErr != nil || busy {
		return false, busyErr
	}
	plan, err := service.CreateAutomaticStudyProcessingRun(ctx, types.CreateStudyProcessingRun{
		TenantID: candidate.TenantID, StudyInstanceUID: candidate.StudyInstanceUID, OnlyCandidateID: candidate.ID,
	})
	if errors.Is(err, errAutomaticProcessingSuppressedByCancellation) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	execution, pending := pendingExecutionOf(plan, candidate, job)
	if !pending {
		// Another run of the exam is active and has no place for this one.
		return false, nil
	}
	claim := repositoryTypes.ClaimExecutionForDispatch{
		TenantID: candidate.TenantID, StudyInstanceUID: candidate.StudyInstanceUID,
		ProcessingRunID: plan.Run.ID, CandidateID: candidate.ID, ModelName: job.ModelName,
	}
	key := studyServiceDispatchKey(candidate.TenantID, plan.Run.ID, candidate.ID, job.ModelName)
	liveStudyServiceDispatches.begin(key)
	handedOver := false
	defer func() {
		if !handedOver {
			liveStudyServiceDispatches.end(key)
		}
	}()
	if err = service.claimExecutionForDispatch(ctx, claim); err != nil {
		if code := err.Error(); code == apiError.RunAlreadyActive || code == apiError.DuplicateRecord || code == apiError.DispatchUnderWay {
			return false, nil // the viewer runs the model, or another pass is sending this run
		}
		return false, err
	}
	record := repositoryTypes.PartialExamRun{
		TenantID: candidate.TenantID, StudyInstanceUID: candidate.StudyInstanceUID, ProcessingRunID: plan.Run.ID,
		CandidateID: candidate.ID, ModelName: job.ModelName, Origin: origin, State: repositoryTypes.PartialExamStateClaimed,
		CompleteSeries: len(series.Complete), AnnouncedSeries: series.Announced, MinimumSeries: minimum,
	}
	if err = service.PartialExamRuns.RecordPartialExamRun(ctx, record); err != nil {
		service.finishDispatchClaim(key, false)
		return false, err
	}
	log.Printf("[Partial exam] %s run on an exam that is not complete candidate_id=%s study=%s model=%s complete_series=%d announced_series=%d minimum=%d processing_run_id=%s",
		origin, candidate.ID, logredact.UID(candidate.StudyInstanceUID), job.ModelName, len(series.Complete), series.Announced, minimum, plan.Run.ID)
	selection := dispatchSelection{PartialExam: &types.PartialExamDispatch{
		SeriesInstanceUIDs: series.Complete, MinimumEligibleViews: minimum, EligibleViews: rule.EligibleViews,
	}}
	handedOver = true
	go func() {
		defer liveStudyServiceDispatches.end(key)
		sent, dispatchErr := service.runStudyServiceDispatch(job, candidate, plan.Run.ID, execution.ID, execution.ID, types.DispatchStudyIntentManualReprocess, selection)
		service.finishDispatchClaim(key, sent)
		// Sent: the record stands. Not sent with an error: kept as failed,
		// so that the same run is not tried at every pass. Not sent because
		// the execution was no longer waiting (cancelled): no record.
		next := repositoryTypes.PartialExamStateSent
		switch {
		case sent:
		case dispatchErr != nil:
			next = repositoryTypes.PartialExamStateFailed
		default:
			next = ""
		}
		stateCtx, cancel := context.WithTimeout(context.Background(), dispatchClaimTimeout)
		defer cancel()
		if stateErr := service.PartialExamRuns.SetPartialExamRunState(stateCtx, candidate.TenantID, plan.Run.ID, candidate.ID, job.ModelName, next); stateErr != nil {
			log.Printf("[Partial exam] cannot record what became of the run processing_run_id=%s state=%q err=%v", plan.Run.ID, next, stateErr)
		}
	}()
	return true, nil
}

// executionOf finds the execution of a candidate's model in a plan.
func executionOf(plan types.CreateStudyProcessingRunResult, candidate entity.InferenceIngestionCandidate, job entity.InferenceIngestionJob) (entity.InferenceIngestionProcessingJob, bool) {
	for _, execution := range plan.Executions {
		if strings.TrimSpace(execution.CandidateID) == strings.TrimSpace(candidate.ID) &&
			strings.TrimSpace(execution.ModelName) == strings.TrimSpace(job.ModelName) {
			return execution, true
		}
	}
	return entity.InferenceIngestionProcessingJob{}, false
}

// pendingExecutionOf is executionOf for an execution that was not sent.
func pendingExecutionOf(plan types.CreateStudyProcessingRunResult, candidate entity.InferenceIngestionCandidate, job entity.InferenceIngestionJob) (entity.InferenceIngestionProcessingJob, bool) {
	execution, planned := executionOf(plan, candidate, job)
	return execution, planned && execution.Status == entity.InferenceIngestionProcessingJobStatusPending && !execution.HasStudyServiceJob()
}

// partialRunHoldsTheExam tells, for a candidate whose exam is now complete,
// whether its run on the complete exam must wait: a run on the partial exam
// is still in the active run of the exam, which has one place for the
// model. The run on the complete exam is always made, whatever the partial
// runs were (sent, failed, deferred, cancelled, on the same series or not):
// it alone reads every series, counted or not, and plans the procedure
// phases.
//
// A run on the partial exam that was claimed and never sent (the process
// stopped) holds nothing: its record is removed, and the execution it left
// waiting is sent as the run on the complete exam.
func (service *InferenceCommandService) partialRunHoldsTheExam(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) (bool, error) {
	if !partialExamEnabled() || service.PartialExamRuns == nil {
		return false, nil
	}
	runs, err := service.PartialExamRuns.ListPartialExamRuns(ctx, candidate.TenantID, candidate.ID, job.ModelName)
	if err != nil && err.Error() != apiError.MissingRecord {
		return false, err
	}
	if len(runs) == 0 {
		return false, nil
	}
	active, err := service.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(ctx, candidate.TenantID, candidate.StudyInstanceUID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return false, nil
		}
		return false, err
	}
	for _, run := range runs {
		if run.ProcessingRunID != active.ID {
			continue
		}
		pending := run.ExecutionStatus == string(entity.InferenceIngestionProcessingJobStatusPending)
		if pending && (run.Abandoned || run.State == repositoryTypes.PartialExamStateFailed) {
			return false, service.PartialExamRuns.SetPartialExamRunState(ctx, candidate.TenantID, run.ProcessingRunID, candidate.ID, job.ModelName, "")
		}
		return true, nil
	}
	return false, nil
}

// partialResultNote is added to the error of a candidate that is closed
// because its exam never became complete, when a run on the partial exam
// gave a result: the work list then shows a result next to a failed
// retrieval, and this says how the two go together.
func (service *InferenceCommandService) partialResultNote(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) string {
	if !partialExamEnabled() || service.PartialExamRuns == nil {
		return ""
	}
	runs, err := service.PartialExamRuns.ListPartialExamRuns(ctx, candidate.TenantID, candidate.ID, job.ModelName)
	if err != nil {
		return ""
	}
	note := ""
	for _, run := range runs {
		if run.State != repositoryTypes.PartialExamStateSent && (run.State != repositoryTypes.PartialExamStateClaimed || run.Abandoned) {
			continue
		}
		switch entity.InferenceIngestionProcessingJobStatus(run.ExecutionStatus) {
		case entity.InferenceIngestionProcessingJobStatusFailed, entity.InferenceIngestionProcessingJobStatusSkipped,
			entity.InferenceIngestionProcessingJobStatusCancelled:
			continue
		}
		note = fmt.Sprintf(" %s ran on the part of the exam that is stored (%d of %d series): its result is based on a partial exam.",
			job.ModelName, run.CompleteSeries, run.AnnouncedSeries)
	}
	return note
}

// viewerPartialExam decides a viewer run without picked series on an exam
// that was found not complete. nowComplete: the exam became complete since
// (the last image landed between the two looks): the run goes on as a run
// on the whole exam. Otherwise nil and no error: the model has no rule, or
// the exam is not one a partial run reads (an upload under way, an exam
// that cannot be compared with its PACS): the run is refused as for any
// model. With a rule: the series to send, or a refusal that says how many
// wholly stored series the model needs and how many there are. job names
// the one modality the run is for. The timeout does not apply to a run a
// user asks.
func (service *InferenceCommandService) viewerPartialExam(ctx context.Context, tenantID, studyInstanceUID string, job entity.InferenceIngestionJob) (partial *types.PartialExamDispatch, counts modelSeries, nowComplete bool, err error) {
	rule := service.partialExamRuleOf(ctx, job)
	if rule == nil {
		return nil, counts, false, nil
	}
	query, err := service.requestedExamQuery(tenantID, studyInstanceUID)
	if err != nil {
		return nil, counts, false, err
	}
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		return nil, counts, false, err
	}
	if decision.Complete {
		return nil, counts, true, nil
	}
	if decision.Reason == examUploadUnderWay || decision.Reason == examCannotVerify || len(facts.SeriesFacts) == 0 {
		return nil, counts, false, nil
	}
	counts = modelSeriesOf(facts, job)
	if len(counts.Complete) < rule.MinimumSeries {
		log.Printf("[Partial exam] viewer run refused: %d wholly stored series of the %d the model needs study=%s model=%s",
			len(counts.Complete), rule.MinimumSeries, logredact.UID(studyInstanceUID), job.ModelName)
		return nil, counts, false, &types.NotEnoughSeriesStoredError{Needed: rule.MinimumSeries, Stored: len(counts.Complete)}
	}
	return &types.PartialExamDispatch{
		SeriesInstanceUIDs: counts.Complete, MinimumEligibleViews: rule.MinimumSeries, EligibleViews: rule.EligibleViews,
	}, counts, false, nil
}

// deferredPartialRun tells whether a transition is that of an automatic run
// on a partial exam that study-service did not start for want of views.
func (service *InferenceCommandService) deferredPartialRun(ctx context.Context, transition repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult) bool {
	execution := transition.Execution
	if !partialExamEnabled() || service.PartialExamRuns == nil || !types.IsAutomaticWorklistTrigger(transition.Run.RunTrigger) ||
		execution.Status != entity.InferenceIngestionProcessingJobStatusSkipped || execution.SkipReasonCode == nil ||
		*execution.SkipReasonCode != entity.InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet {
		return false
	}
	runs, err := service.PartialExamRuns.ListPartialExamRuns(ctx, transition.Run.TenantID, strings.TrimSpace(execution.CandidateID), execution.ModelName)
	if err != nil {
		return false
	}
	for _, run := range runs {
		if run.ProcessingRunID == transition.Run.ID {
			return true
		}
	}
	return false
}

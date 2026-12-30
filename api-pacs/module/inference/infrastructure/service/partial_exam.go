package service

import (
	"context"
	"encoding/json"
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
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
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
// attempt before it, and none after one that could not be sent. Each is a
// run of its own with the one model (entity.NewPartialExamRunID): it is
// never part of the exam's study-wide run, which never waits for it.
//
// What a run was sent of its exam is written on its execution before it is
// sent, and never changed (entity.ExamCoverage, migration 000035). A result
// is final only if its execution says "whole"; an execution created while
// the switch is on is born provisional and says "whole" only once it was
// sent on the whole exam. No reader decides it from another record, and the
// state of the runs above is read from the executions themselves.
//
// Switches, both off by default: PARTIAL_EXAM_ENABLED, with the gate on, and
// PARTIAL_EXAM_AUTOMATIC_RUNS for the runs nobody asked for (the first two of
// the list above). With the first alone, only a person's run is made on a
// part of an exam: by the model's rule when it has one, and for an angiogram
// that is growing also of a model whose facts were read and have no rule
// (growing_exam.go).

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
	block := partialExamFact(facts)
	if block == nil {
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

// cachedPartialExamRule is the rule of a model as its facts gave it. good:
// the facts were read (a model without a rule has a nil one). unreadable:
// they have a partial_exam block that cannot be followed.
type cachedPartialExamRule struct {
	rule       *partialExamRule
	at         time.Time
	good       bool
	unreadable bool
}

// partialExamRuleState is what is known of a model's rule.
type partialExamRuleState int

const (
	// partialExamRuleUnknown: the model could not be asked, or its block
	// cannot be read. It is never taken for a model without a rule.
	partialExamRuleUnknown partialExamRuleState = iota
	// partialExamRuleNone: its facts were read, and have no partial_exam.
	partialExamRuleNone
	// partialExamRuleKnown: it has a rule that can be followed.
	partialExamRuleKnown
)

func partialExamRuleStateOf(rule *partialExamRule, unreadable bool) partialExamRuleState {
	switch {
	case rule != nil:
		return partialExamRuleKnown
	case unreadable:
		return partialExamRuleUnknown
	}
	return partialExamRuleNone
}

var (
	partialExamRules sync.Map // container and model version to cachedPartialExamRule
	// partialExamRuleProblems: the facts that cannot be followed, said once.
	partialExamRuleProblems sync.Map
	// The facts are read again after partialExamRuleLifetime; facts that
	// could not be read are asked again after partialExamRuleFailureLifetime.
	partialExamRuleLifetime        = 10 * time.Minute
	partialExamRuleFailureLifetime = time.Minute
)

func partialExamRuleKey(containerID, modelVersion string) string {
	return strings.TrimSpace(containerID) + "\x00" + strings.TrimSpace(modelVersion)
}

// partialExamFact is input_requirements.partial_exam of a model's facts, nil
// when they have none. Requirements that are not an object are returned as
// they are: they say something that cannot be read, not that there is no rule.
func partialExamFact(facts map[string]interface{}) interface{} {
	if requirements, isObject := facts["input_requirements"].(map[string]interface{}); isObject {
		return requirements["partial_exam"]
	}
	return facts["input_requirements"]
}

// partialExamBlock is the partial_exam block of a model's facts as JSON
// ("null" for a model without one): what is kept of the facts.
func partialExamBlock(facts map[string]interface{}) []byte {
	encoded, err := json.Marshal(partialExamFact(facts))
	if err != nil {
		return []byte(`"not readable"`) // not "null", which says that there is no rule
	}
	return encoded
}

// partialExamRuleOf returns the rule of the job's model, nil when it has
// none, when the switch is off, or when its facts were never read.
//
// The facts are those of the model's container. A container that sleeps
// between exams answers nothing: the rule read last from that container and
// version is then used, from memory or, after a restart, from the record
// kept of it (migration 000035). Facts of a container and version do not
// change: a new image is a new version.
func (service *InferenceCommandService) partialExamRuleOf(ctx context.Context, job entity.InferenceIngestionJob) *partialExamRule {
	if !partialExamEnabled() || service.PartialExamRuns == nil {
		return nil
	}
	current, resolveErr := service.resolveCurrentIngestionModel(ctx, job)
	if resolveErr != nil {
		log.Printf("[Partial exam] the model's current container cannot be found; the model waits for the whole exam model=%s err=%v", job.ModelName, resolveErr)
		return nil
	}
	job = current
	key := partialExamRuleKey(job.ContainerID, job.ModelVersion)
	var known cachedPartialExamRule
	if cached, ok := partialExamRules.Load(key); ok {
		known = cached.(cachedPartialExamRule)
		if time.Since(known.at) < partialExamRuleLifetime {
			return known.rule
		}
	}
	facts, err := service.modelFacts(ctx, job)
	if err != nil && ctx.Err() != nil {
		return nil // the caller left: nothing is known, and nothing is kept
	}
	if err != nil {
		// Asked again in a moment; until then the rule read last stands.
		retryAt := time.Now().Add(partialExamRuleFailureLifetime - partialExamRuleLifetime)
		if known.good {
			partialExamRules.Store(key, cachedPartialExamRule{rule: known.rule, unreadable: known.unreadable, good: true, at: retryAt})
			return known.rule
		}
		if rule, unreadable, kept := service.keptPartialExamRule(ctx, job); kept {
			partialExamRules.Store(key, cachedPartialExamRule{rule: rule, unreadable: unreadable, good: true, at: retryAt})
			return rule
		}
		log.Printf("[Partial exam] model facts cannot be read and none were kept; the model waits for the whole exam model=%s err=%v", job.ModelName, err)
		partialExamRules.Store(key, cachedPartialExamRule{at: retryAt})
		return nil
	}
	rule, problem := readPartialExamRule(facts)
	if problem != "" {
		if _, said := partialExamRuleProblems.LoadOrStore(key, problem); !said {
			log.Printf("[Partial exam] the model's partial_exam facts cannot be followed; it waits for the whole exam model=%s version=%s: %s",
				job.ModelName, job.ModelVersion, problem)
		}
	}
	partialExamRules.Store(key, cachedPartialExamRule{rule: rule, unreadable: problem != "", good: facts != nil, at: time.Now()})
	if facts != nil && strings.TrimSpace(job.ContainerID) != "" {
		if saveErr := service.PartialExamRuns.SavePartialExamRule(ctx, strings.TrimSpace(job.ContainerID), strings.TrimSpace(job.ModelVersion), partialExamBlock(facts)); saveErr != nil {
			log.Printf("[Partial exam] cannot keep the model's rule for when its container sleeps model=%s err=%v", job.ModelName, saveErr)
		}
	}
	return rule
}

// keptPartialExamRule reads the rule kept of the job's container, when it
// is of the job's version.
func (service *InferenceCommandService) keptPartialExamRule(ctx context.Context, job entity.InferenceIngestionJob) (rule *partialExamRule, unreadable, kept bool) {
	containerID := strings.TrimSpace(job.ContainerID)
	if containerID == "" {
		return nil, false, false
	}
	version, block, found, err := service.PartialExamRuns.LoadPartialExamRule(ctx, containerID)
	if err != nil || !found || strings.TrimSpace(version) != strings.TrimSpace(job.ModelVersion) {
		return nil, false, false
	}
	return ruleOfPartialExamBlock(block)
}

// ruleOfPartialExamBlock reads a kept block; kept is false when it is not
// JSON, unreadable true when it is no rule that can be followed.
func ruleOfPartialExamBlock(block []byte) (rule *partialExamRule, unreadable, kept bool) {
	var value interface{}
	if err := json.Unmarshal(block, &value); err != nil {
		return nil, true, false
	}
	rule, problem := readPartialExamRule(map[string]interface{}{
		"input_requirements": map[string]interface{}{"partial_exam": value},
	})
	return rule, problem != "", true
}

// seedPartialExamRule reads and keeps the rule of a model whose container
// was just found ready (a dispatch): a container that sleeps between exams
// is awake only then, and its rule must be known the next time an exam is
// arriving while it sleeps. Read at most once per container and version
// while the rule read last is fresh.
func (service *InferenceCommandService) seedPartialExamRule(ctx context.Context, job entity.InferenceIngestionJob) {
	if !partialExamEnabled() || service.PartialExamRuns == nil {
		return
	}
	// The container answers now: what is only known as "could not be read" is
	// asked again, whatever the time since.
	key := partialExamRuleKey(job.ContainerID, job.ModelVersion)
	if cached, ok := partialExamRules.Load(key); ok && !cached.(cachedPartialExamRule).good {
		partialExamRules.Delete(key)
	}
	service.partialExamRuleOf(ctx, job)
}

// modelPartialExamRule tells, without waking the model's container, what is
// known of the model's rule: from the rules read in this process, from the
// one kept of the container, or, when neither knows the container (a new
// deployment, a model no automatic job uses), from the container itself if
// it is running. One that is stopped is never started for this: a model that
// cannot be asked is not known to have a rule, nor to have none.
func (service *InferenceCommandService) modelPartialExamRule(ctx context.Context, containerID, modelVersion string) partialExamRuleState {
	containerID = strings.TrimSpace(containerID)
	if !partialExamEnabled() || service.PartialExamRuns == nil || containerID == "" {
		return partialExamRuleUnknown
	}
	known, state := false, partialExamRuleNone
	partialExamRules.Range(func(key, value interface{}) bool {
		if cached := value.(cachedPartialExamRule); cached.good && strings.HasPrefix(key.(string), containerID+"\x00") {
			of := partialExamRuleStateOf(cached.rule, cached.unreadable)
			// Of what was read under two versions, a rule stands first, then
			// a block that cannot be read.
			if !known || of == partialExamRuleKnown || (of == partialExamRuleUnknown && state == partialExamRuleNone) {
				state = of
			}
			known = true
		}
		return true
	})
	if known {
		return state
	}
	_, block, found, err := service.PartialExamRuns.LoadPartialExamRule(ctx, containerID)
	if err == nil && found {
		rule, unreadable, _ := ruleOfPartialExamBlock(block)
		return partialExamRuleStateOf(rule, unreadable)
	}
	if err != nil || !service.containerIsRunning(ctx, containerID) {
		return partialExamRuleUnknown
	}
	job := entity.InferenceIngestionJob{ContainerID: containerID, ModelVersion: strings.TrimSpace(modelVersion)}
	facts, err := service.modelFacts(ctx, job)
	if err != nil || facts == nil {
		return partialExamRuleUnknown
	}
	rule, problem := readPartialExamRule(facts)
	partialExamRules.Store(partialExamRuleKey(containerID, job.ModelVersion), cachedPartialExamRule{rule: rule, unreadable: problem != "", good: true, at: time.Now()})
	if job.ModelVersion != "" {
		if saveErr := service.PartialExamRuns.SavePartialExamRule(ctx, containerID, job.ModelVersion, partialExamBlock(facts)); saveErr != nil {
			log.Printf("[Partial exam] cannot keep the model's rule for when its container sleeps container=%s err=%v", containerID, saveErr)
		}
	}
	return partialExamRuleStateOf(rule, problem != "")
}

// deployedModelVersion is the version of the model's current deployment,
// "" when it is not known without asking its container.
func deployedModelVersion(model entity.InferenceModel) string {
	if deployment := currentIngestionDeployment(model); deployment != nil {
		return strings.TrimSpace(deployment.ModelVersion)
	}
	return ""
}

// containerIsRunning reports whether the container runs now. It starts
// nothing; one whose state cannot be read is not taken to run.
func (service *InferenceCommandService) containerIsRunning(ctx context.Context, containerID string) bool {
	if service.ContainerRunning != nil {
		return service.ContainerRunning(ctx, containerID)
	}
	if service.DockerSDKInterface == nil {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	info, err := service.DockerSDKInterface.GetContainerInfo(readCtx, containerID)
	return err == nil && info.Lifecycle == dockerTypes.LifecycleRunning
}

// modelFacts reads the facts of the job's model from its container.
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
	if facts.Data.En == nil && facts.InputRequirements == nil {
		return nil, nil // not a facts document: nothing is known of the model
	}
	// The requirements are beside the texts, not in them.
	return map[string]interface{}{"input_requirements": facts.InputRequirements}, nil
}

// modelSeries is what a model can take of an exam: the wholly stored series
// of its input modality, and how many the PACS announced.
type modelSeries struct {
	Complete  []string
	Announced int
	// Moving: a move works on a series of the modality.
	Moving bool
}

// modelSeriesOf counts the series of the modalities given. A series that is
// not wholly stored and whose modality the PACS did not say (some leave it
// out of their answers) is counted as announced, and as moving when a move
// works on it: it may be one of the model's, and an exam is never said to
// be nearer to complete than it is. Such a series is never read: a wholly
// stored series has the modality of its stored images.
func modelSeriesOf(facts orthancAPITypes.StudyStoredFacts, modalities []string) modelSeries {
	var series modelSeries
	for _, stored := range facts.SeriesFacts {
		modality := strings.TrimSpace(stored.Modality)
		whollyStored := stored.Complete && !stored.Moving
		unsaid := modality == "" && !whollyStored
		if len(modalities) > 0 && !unsaid && !slices.ContainsFunc(modalities, func(wanted string) bool {
			return strings.EqualFold(strings.TrimSpace(wanted), modality)
		}) {
			continue
		}
		series.Announced++
		series.Moving = series.Moving || stored.Moving
		if whollyStored {
			series.Complete = append(series.Complete, stored.SeriesInstanceUID)
		}
	}
	slices.Sort(series.Complete)
	return series
}

// partialRunModalities is the one DICOM modality an automatic run of the
// job on the candidate's exam is for: the job's, or for a job of several
// the first of the exam's that the job takes (as the dispatch resolves it).
// False: there is no one modality to count, and no run on a partial exam.
func partialRunModalities(job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) ([]string, bool) {
	wanted := normalizeDispatchModalities([]string(job.Modalities))
	if len(wanted) <= 1 {
		return wanted, true
	}
	for _, modality := range parseCandidateModalities(candidate.ModalitiesInStudy) {
		if slices.Contains(wanted, modality) {
			return []string{modality}, true
		}
	}
	return nil, false
}

// PartialExamRunStore is what the runs on a partial exam keep in the
// database (migration 000035). Nil on the service: no model runs on a
// partial exam, and no execution is given a coverage.
type PartialExamRunStore interface {
	TakeExecutionExamCoverage(ctx context.Context, tenantID, processingRunID, candidateID, modelName string, proposed entity.ExamCoverage, fillEmpty bool) (*entity.ExamCoverage, error)
	ListPartialExamExecutions(ctx context.Context, tenantID, candidateID, modelName string) ([]repositoryTypes.PartialExamExecution, error)
	WholeExamExecutionExists(ctx context.Context, tenantID, studyInstanceUID, modelName string) (bool, error)
	PartialExamJobIDs(ctx context.Context, tenantID, studyInstanceUID, modelName string) ([]string, error)
	PartialRunStanding(ctx context.Context, tenantID, studyInstanceUID, processingRunID string) (whole, partialResult bool, err error)
	NotePartialExamProgress(ctx context.Context, tenantID, candidateID, modelName string, completeSeries int) (time.Duration, error)
	SavePartialExamRule(ctx context.Context, containerID, modelVersion string, block []byte) error
	LoadPartialExamRule(ctx context.Context, containerID string) (modelVersion string, block []byte, found bool, err error)
}

// partialExamEnabled: the rule has its own switch, off by default, and
// needs the gate. Off: every model waits for the whole exam and no
// execution is given a coverage. What was stored while it was on is still
// read: a stored provisional result stays one whatever the switch says.
func partialExamEnabled() bool {
	enabled, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("PARTIAL_EXAM_ENABLED")))
	return enabled && examCompleteGateEnabled()
}

// partialExamAutomaticRunsEnabled reads the switch of the automatic runs on
// a part of an exam (early, after the timeout, at the closing), read anew on
// every call. Off by default, and it needs PARTIAL_EXAM_ENABLED: without it
// the only runs on a part of an exam are those a person asks for, and what
// they gave is marked provisional all the same. The run on the complete exam
// does not depend on it.
func partialExamAutomaticRunsEnabled() bool {
	enabled, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("PARTIAL_EXAM_AUTOMATIC_RUNS")))
	return enabled && partialExamEnabled()
}

// examCoverageAtBirth is what an execution api-pacs will send is created
// with: the unknown coverage while runs on a partial exam are enabled (it
// takes its own when it is sent), none otherwise.
func examCoverageAtBirth() *entity.ExamCoverage {
	if !partialExamEnabled() {
		return nil
	}
	return entity.UnknownExamCoverage()
}

func examCoverageWire(coverage *entity.ExamCoverage) *entity.ExamCoverageWire {
	if coverage == nil {
		return nil
	}
	wire := coverage.Wire()
	return &wire
}

var (
	errExamCoverageMismatch    = errors.New("the execution was planned on another part of the exam than it is being sent on")
	errExamCoverageCorrelation = errors.New("study-service answered with a job that is not the one of this run")
)

// examCoverageForDispatch gives the execution that is about to be sent its
// coverage and returns it: the one it already has, or, for an execution on
// the whole exam, the one decided here. Nil: the execution has none and is
// given none (runs on a partial exam are off, and it was not created while
// they were on). With a coverage, nothing is sent without it.
//
// The switch decides only whether an execution without coverage is given
// one. An execution that has one (it was created while the switch was on)
// is sent by the same rule whatever the switch says now: it takes "whole"
// when it is sent on the complete exam, so it does not stay provisional
// for the switch having been turned off, and is never taken for final
// without having been sent on the whole exam.
//
// partialJobIDs are, for a run on the whole exam, the study-service jobs of
// the model's runs on a part of this exam: the job that answers may be none
// of them.
func (service *InferenceCommandService) examCoverageForDispatch(
	ctx context.Context, candidate entity.InferenceIngestionCandidate, job entity.InferenceIngestionJob, processingRunID string, selection dispatchSelection,
) (coverage *entity.ExamCoverage, partialJobIDs []string, err error) {
	processingRunID = strings.TrimSpace(processingRunID)
	if service.PartialExamRuns == nil || processingRunID == "" {
		if selection.PartialExam != nil {
			return nil, nil, errExamCoverageMismatch
		}
		return nil, nil, nil
	}
	proposed := entity.ExamCoverage{Kind: entity.ExamCoverageWhole, Reason: entity.ExamCoverageReasonCompleteExam}
	if picked := len(selection.SeriesInstanceUIDs); picked > 0 {
		proposed.Reason, proposed.SeriesRead = entity.ExamCoverageReasonPickedSeries, &picked
	}
	if !examCompleteGateEnabled() {
		// Without the gate nothing here knows that the exam is complete:
		// an execution born with the unknown coverage keeps it.
		proposed = *entity.UnknownExamCoverage()
	}
	// On: an execution made before the rule was turned on has no coverage
	// and takes the one it is sent with. Off: only a stored coverage is
	// completed, and nothing is written on an execution that has none.
	enabled := partialExamEnabled()
	stored, err := service.PartialExamRuns.TakeExecutionExamCoverage(
		ctx, strings.TrimSpace(candidate.TenantID), processingRunID, strings.TrimSpace(candidate.ID), strings.TrimSpace(job.ModelName), proposed, enabled)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot record what the run is sent of its exam: %w", err)
	}
	if stored == nil {
		if enabled || selection.PartialExam != nil {
			return nil, nil, errExamCoverageMismatch // on: never, it was given one above
		}
		return nil, nil, nil
	}
	if stored.IsUnknown() && !enabled && selection.PartialExam == nil {
		// The gate is off too: the run is sent as every run is without the
		// rule, and its record stays provisional.
		return nil, nil, nil
	}
	// A run on a part of the exam is sent with the series it was planned
	// on, or with those the user picked while the exam was still arriving
	// (pickedSeriesCoverage), and no other run is.
	onAPart := selection.PartialExam != nil ||
		(len(selection.SeriesInstanceUIDs) > 0 && stored.Reason == entity.ExamCoverageReasonPickedSeries && stored.Kind == entity.ExamCoveragePartial)
	if (stored.Kind == entity.ExamCoveragePartial) != onAPart || stored.IsUnknown() {
		return nil, nil, errExamCoverageMismatch
	}
	if stored.Kind == entity.ExamCoverageWhole {
		partialJobIDs, err = service.PartialExamRuns.PartialExamJobIDs(ctx, strings.TrimSpace(candidate.TenantID), strings.TrimSpace(candidate.StudyInstanceUID), strings.TrimSpace(job.ModelName))
		if err != nil {
			return nil, nil, fmt.Errorf("cannot read the runs on a part of the exam: %w", err)
		}
	}
	return stored, partialJobIDs, nil
}

// validateExamCoverageResponse checks that the job study-service answered
// with is the one of this run: of the kind that was sent, and, for a run on
// the whole exam, not the job of a run on a part of it. Nothing was sent
// about the exam: nothing is checked.
func validateExamCoverageResponse(request types.DispatchStudyRequest, response types.DispatchStudyResponse, partialJobIDs []string) error {
	if request.ExamCoverage == nil {
		return nil
	}
	if response.ExamCoverage == nil || response.ExamCoverage.Kind != request.ExamCoverage.Kind {
		return errExamCoverageCorrelation
	}
	if request.ExamCoverage.Kind == entity.ExamCoverageWhole && slices.Contains(partialJobIDs, strings.TrimSpace(response.JobID)) {
		return errExamCoverageCorrelation
	}
	return nil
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
	// Failed: a run on the partial exam failed or could not be sent. No
	// other is tried: the model waits for the whole exam.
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
func decidePartialRun(rule partialExamRule, complete, announced int, state partialExamState) (reason string, minimum int, ok bool) {
	if complete >= announced {
		// Nothing the model can take is missing: the exam is about to be
		// complete, and the run on the complete exam follows.
		return "", 0, false
	}
	if state.Failed || state.Early {
		return "", 0, false
	}
	// An exam that is being given up is read with the minimum of the
	// timeout: no fuller exam will follow, so the higher minimum of the
	// early run would only defer the last attempt.
	if state.Closing && rule.Timeout > 0 && !state.Timeout &&
		complete >= rule.MinimumAfterTimeout && complete > state.DeferredTimeout {
		return entity.ExamCoverageReasonClosing, rule.MinimumAfterTimeout, true
	}
	if complete >= rule.MinimumSeries && complete > max(state.DeferredEarly, state.TimeoutSeries) {
		return entity.ExamCoverageReasonEarly, rule.MinimumSeries, true
	}
	if rule.Timeout > 0 && !state.Timeout && (state.Closing || (state.Quiet && state.Unchanged >= rule.Timeout)) &&
		complete >= rule.MinimumAfterTimeout && complete > state.DeferredTimeout {
		if state.Closing {
			return entity.ExamCoverageReasonClosing, rule.MinimumAfterTimeout, true
		}
		return entity.ExamCoverageReasonTimeout, rule.MinimumAfterTimeout, true
	}
	return "", 0, false
}

// partialExecutionDeferred: study-service did not start the model, for want
// of views among the series it was sent.
func partialExecutionDeferred(execution repositoryTypes.PartialExamExecution) bool {
	return execution.Status == string(entity.InferenceIngestionProcessingJobStatusSkipped) &&
		execution.SkipReasonCode == string(entity.InferenceIngestionProcessingJobSkipReasonPrerequisiteNotMet)
}

// partialExamStateOf reads the state from the executions of the model's
// runs on a part of the exam: there is no record beside them. One that was
// never sent and was closed (the process that planned it stopped) counts
// for nothing: the run is planned again.
func (service *InferenceCommandService) partialExamStateOf(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) (partialExamState, error) {
	var state partialExamState
	executions, err := service.PartialExamRuns.ListPartialExamExecutions(ctx, candidate.TenantID, candidate.ID, job.ModelName)
	if err != nil && err.Error() != apiError.MissingRecord {
		return state, err
	}
	deferred := 0
	for _, execution := range executions {
		coverage := execution.ExamCoverage
		if coverage == nil || coverage.Kind != entity.ExamCoveragePartial || coverage.IsUnknown() {
			continue
		}
		read := 0
		if coverage.SeriesRead != nil {
			read = *coverage.SeriesRead
		}
		early := coverage.Reason == entity.ExamCoverageReasonEarly
		switch entity.InferenceIngestionProcessingJobStatus(execution.Status) {
		case entity.InferenceIngestionProcessingJobStatusSkipped, entity.InferenceIngestionProcessingJobStatusCancelled:
			switch {
			case partialExecutionDeferred(execution):
				// Each attempt is a run the history shows: after a few that
				// study-service did not start, the model waits for the whole exam.
				if deferred++; deferred >= partialExamMaxDeferrals {
					state.Failed = true
				}
				if early {
					state.DeferredEarly = max(state.DeferredEarly, read)
				} else {
					state.DeferredTimeout = max(state.DeferredTimeout, read)
				}
			case execution.Sent:
				state.Failed = true
			}
		case entity.InferenceIngestionProcessingJobStatusFailed:
			state.Failed = true
		default: // waiting, running or completed
			if early {
				state.Early = true
			} else {
				state.Timeout, state.TimeoutSeries = true, max(state.TimeoutSeries, read, 1)
			}
		}
	}
	return state, nil
}

// partialRunNeverSentAfter: a run on a partial exam that is still waiting to
// be sent after this long never was (longer than a dispatch claim lives,
// repository.DispatchClaimLifetime): the reconciliation closes it.
const partialRunNeverSentAfter = 15 * time.Minute

// partialExamRunOrigin is the origin of a run on a partial exam in the AI
// usage log and wherever the origin of a run is shown.
const partialExamRunOrigin = "partial-exam"

// startPartialRun sends a model on the complete series of an exam that is
// not complete yet, when its facts allow it and the rule above is met. The
// run is one of its own (entity.NewPartialExamRunID), with the one model: it
// takes no place in the exam's study-wide run, which never waits for it and
// is always made, on the complete exam, as a new job. The candidate stays
// queued. Nothing here fails the candidate; an error is looked at again on
// the next pass.
//
// closing: the candidate is about to be closed as failed (its retrieval
// failed, or it waited the longest time allowed): no run on the complete
// exam will follow, so a model with a timeout rule runs now on what is there.
func (service *InferenceCommandService) startPartialRun(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, closing bool) (bool, error) {
	if !partialExamAutomaticRunsEnabled() || modelIsRetired(job.ModelName) {
		return false, nil
	}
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
	modalities, oneModality := partialRunModalities(job, candidate)
	if !oneModality {
		return false, nil
	}
	series := modelSeriesOf(facts, modalities)
	unchanged, err := service.PartialExamRuns.NotePartialExamProgress(ctx, candidate.TenantID, candidate.ID, job.ModelName, len(series.Complete))
	if err != nil {
		return false, err
	}
	state, err := service.partialExamStateOf(ctx, job, candidate)
	if err != nil {
		return false, err
	}
	state.Unchanged, state.Quiet = unchanged, facts.Stable && !facts.MovesActive && !series.Moving
	state.Closing = closing
	reason, minimum, ok := decidePartialRun(*rule, len(series.Complete), series.Announced, state)
	if !ok {
		return false, nil
	}
	if busy, busyErr := service.viewerRunsModel(ctx, candidate, job.ModelName); busyErr != nil || busy {
		return false, busyErr
	}
	// A result of the model on the whole exam, or a run that will give one,
	// is there: a run on a part of the exam adds nothing.
	if whole, wholeErr := service.PartialExamRuns.WholeExamExecutionExists(ctx, candidate.TenantID, candidate.StudyInstanceUID, job.ModelName); wholeErr != nil || whole {
		return false, wholeErr
	}
	// A user cancellation is respected, as by the study-wide run.
	latest, latestErr := service.InferenceProcessingRunRepositoryInterface.SelectLatestStudyWideProcessingRun(ctx, candidate.TenantID, candidate.StudyInstanceUID)
	if latestErr == nil && latest.IsUserCancelled() {
		return false, nil
	}
	if latestErr != nil && latestErr.Error() != apiError.MissingRecord {
		return false, latestErr
	}
	plannedModality := canonicalStudyServiceModality(job.DICOMModality)
	if strings.EqualFold(strings.TrimSpace(job.DICOMModality), "PACS_QUERY") {
		if plannedModality, err = resolveDispatchModality(job, candidate); err != nil {
			return false, nil
		}
	}
	runID, err := entity.NewPartialExamRunID()
	if err != nil {
		return false, err
	}
	read, announced := len(series.Complete), series.Announced
	// Written with the execution, in the transaction that creates it: a run
	// on a part of the exam never exists without saying so.
	coverage := entity.ExamCoverage{Kind: entity.ExamCoveragePartial, SeriesRead: &read, SeriesAnnounced: &announced, Reason: reason}
	plan, err := service.InferenceProcessingRunRepositoryInterface.CreateProcessingRunPlan(ctx, repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		Run: repositoryTypes.CreateInferenceIngestionProcessingRun{
			ID: runID, TenantID: candidate.TenantID, StudyInstanceUID: candidate.StudyInstanceUID,
			RunTrigger: entity.InferenceIngestionProcessingRunTriggerAuto,
			Phase:      entity.InferenceIngestionProcessingRunPhaseQueued,
			RunOrigin:  partialExamRunOrigin,
		},
		Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
			ID: generateID(), CandidateID: candidate.ID, ModelName: strings.TrimSpace(job.ModelName),
			ModelVersion: nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:     nonEmptyStringPointer(plannedModality),
			ExamCoverage: &coverage,
		}},
	})
	if err != nil {
		if code := err.Error(); code == apiError.DuplicateRecord || code == apiError.RunAlreadyActive {
			return false, nil // the model is running on the exam
		}
		return false, err
	}
	if !plan.Created || len(plan.Executions) != 1 || plan.Run.ID != runID {
		return false, errors.New(apiError.DatabaseError)
	}
	execution := plan.Executions[0]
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
		// Nothing will send it (the viewer runs the model, or the claim
		// could not be taken): it is closed now, so it neither holds the
		// model for a viewer run nor reads as a run that was started.
		liveStudyServiceDispatches.end(key)
		handedOver = true
		service.closeUnsentPartialRun(ctx, plan.Run, execution)
		if code := err.Error(); code == apiError.RunAlreadyActive || code == apiError.DuplicateRecord || code == apiError.DispatchUnderWay {
			return false, nil
		}
		return false, err
	}
	log.Printf("[Partial exam] %s run on an exam that is not complete candidate_id=%s study=%s model=%s complete_series=%d announced_series=%d minimum=%d processing_run_id=%s",
		reason, candidate.ID, logredact.UID(candidate.StudyInstanceUID), job.ModelName, read, announced, minimum, plan.Run.ID)
	selection := dispatchSelection{PartialExam: &types.PartialExamDispatch{
		SeriesInstanceUIDs: series.Complete, MinimumEligibleViews: minimum, EligibleViews: rule.EligibleViews,
	}}
	handedOver = true
	go func() {
		defer liveStudyServiceDispatches.end(key)
		// Sent as the run of its own execution: study-service answers with
		// that job or with none. What became of the run is on its
		// execution: nothing else is kept of it.
		sent, _ := service.runStudyServiceDispatch(job, candidate, plan.Run.ID, execution.ID, execution.ID, types.DispatchStudyIntentManualReprocess, selection)
		service.finishDispatchClaim(key, sent)
	}()
	return true, nil
}

// closeUnsentPartialRun closes the execution of a run on a partial exam
// that was planned and will not be sent. It counts for nothing afterwards
// (partialExamStateOf): the next pass plans a new one.
func (service *InferenceCommandService) closeUnsentPartialRun(ctx context.Context, run entity.InferenceIngestionProcessingRun, execution entity.InferenceIngestionProcessingJob) {
	closed, err := service.closeUnrecoverableOrphanedExecution(ctx, run, execution, time.Now(), orphanedExecutionRecoveryResult{
		ShouldClose: true,
		SkipReason:  entity.InferenceIngestionProcessingJobSkipReasonExpiredNeverRan,
		Reason:      "the run on a partial exam could not be sent",
	})
	if err != nil || !closed {
		// Left to the reconciliation (partialRunNeverSentAfter).
		log.Printf("[Partial exam] a run that could not be sent was not closed processing_run_id=%s closed=%t err=%v", run.ID, closed, err)
	}
}

// partialResultNote is added to the error of a candidate that is closed
// because its exam never became complete, when the model ran, or is
// running, on the part of the exam that is stored: the work list then shows
// a result next to a failed retrieval, and this says how the two go
// together. It says that a result exists only of a run that gave one.
func (service *InferenceCommandService) partialResultNote(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) string {
	if !partialExamEnabled() || service.PartialExamRuns == nil {
		return ""
	}
	executions, err := service.PartialExamRuns.ListPartialExamExecutions(ctx, candidate.TenantID, candidate.ID, job.ModelName)
	if err != nil {
		return ""
	}
	completed, started := "", ""
	for _, execution := range executions {
		coverage := execution.ExamCoverage
		if coverage == nil || coverage.Kind != entity.ExamCoveragePartial || coverage.SeriesRead == nil || coverage.SeriesAnnounced == nil {
			continue
		}
		switch entity.InferenceIngestionProcessingJobStatus(execution.Status) {
		case entity.InferenceIngestionProcessingJobStatusCompleted:
			completed = fmt.Sprintf(" %s ran on the part of the exam that is stored (%d of %d series): its result is provisional.",
				job.ModelName, *coverage.SeriesRead, *coverage.SeriesAnnounced)
		case entity.InferenceIngestionProcessingJobStatusPending, entity.InferenceIngestionProcessingJobStatusQueued,
			entity.InferenceIngestionProcessingJobStatusRunning:
			started = fmt.Sprintf(" A run of %s on the part of the exam that is stored (%d of %d series) was started: its result, if it gives one, is provisional.",
				job.ModelName, *coverage.SeriesRead, *coverage.SeriesAnnounced)
		}
	}
	// Both are said when both are so: a result exists, and another run was started.
	return completed + started
}

// viewerPartialExam decides a viewer run without picked series on an exam
// that was found not complete. nowComplete: the exam became complete since
// (the last image landed between the two looks), or every series of the
// run's modality is wholly stored and what is missing is of another one:
// the run goes on as a run on the whole exam. Otherwise nil and no error:
// the model has no rule, or the exam is not one a partial run reads (an
// upload under way, an exam that cannot be compared with its PACS): the run
// is refused as for any model. With a rule: the series to send, or a
// refusal that says how many wholly stored series the model needs and how
// many there are. job names the one modality the run is for. The timeout
// does not apply to a run a user asks.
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
	counts = modelSeriesOf(facts, []string(job.Modalities))
	if len(counts.Complete) > 0 && len(counts.Complete) >= counts.Announced && !counts.Moving {
		return nil, counts, true, nil
	}
	if len(counts.Complete) < rule.MinimumSeries {
		log.Printf("[Partial exam] viewer run refused: %d wholly stored series of the %d the model needs study=%s model=%s",
			len(counts.Complete), rule.MinimumSeries, logredact.UID(studyInstanceUID), job.ModelName)
		return nil, counts, false, &types.NotEnoughSeriesStoredError{Needed: rule.MinimumSeries, Stored: len(counts.Complete)}
	}
	return &types.PartialExamDispatch{
		SeriesInstanceUIDs: counts.Complete, MinimumEligibleViews: rule.MinimumSeries, EligibleViews: rule.EligibleViews,
	}, counts, false, nil
}

// onAPartOfTheExam reports whether the execution is one on a part of its
// exam, by the rule the work list is read with (provisionalExecutionSQL):
// the run of one model on a partial exam, the automatic one or one asked
// from the viewer. An execution that still waits to be sent with the
// coverage it was born with is not known to be one, nor is one that ended
// without having been sent.
func onAPartOfTheExam(run entity.InferenceIngestionProcessingRun, execution entity.InferenceIngestionProcessingJob) bool {
	if run.IsPartialExam() {
		return true
	}
	coverage := execution.ExamCoverage
	return coverage.IsProvisional() && !(coverage.IsUnknown() && neverSent(execution.Status, execution.StudyServiceJobID))
}

// sentExamCoverage is the coverage to say of a stored execution
// (entity.RecordedExamCoverage): nothing for one on the whole exam that waits
// or ended without having been sent, whose coverage was never known.
func sentExamCoverage(runID string, execution entity.InferenceIngestionProcessingJob) *entity.ExamCoverage {
	coverage := entity.RecordedExamCoverage(runID, execution.ExamCoverage)
	if !entity.IsPartialExamRunID(runID) && coverage.IsUnknown() && neverSent(execution.Status, execution.StudyServiceJobID) {
		return nil
	}
	return coverage
}

// neverSent reports whether an execution with the coverage it was born with
// was not sent: it waits, or it ended without a job (provisionalExecutionSQL).
func neverSent(status entity.InferenceIngestionProcessingJobStatus, studyServiceJobID *string) bool {
	switch status {
	case entity.InferenceIngestionProcessingJobStatusPending:
		return true
	case entity.InferenceIngestionProcessingJobStatusFailed, entity.InferenceIngestionProcessingJobStatusCancelled,
		entity.InferenceIngestionProcessingJobStatusSkipped:
		return trimmedPointerValue(studyServiceJobID) == ""
	}
	return false
}

// worklistExamCoverage is what the live work list event says of the result
// its row then shows, as the work list read does: the coverage of an
// execution that has completed. An execution that has no result yet says
// nothing of one.
func worklistExamCoverage(run entity.InferenceIngestionProcessingRun, execution entity.InferenceIngestionProcessingJob) *entity.ExamCoverage {
	if execution.Status == entity.InferenceIngestionProcessingJobStatusCompleted {
		return entity.RecordedExamCoverage(run.ID, execution.ExamCoverage)
	}
	return nil
}

// partialRunIsAnnounced tells what the work list hears of a transition of
// a run on a part of an exam (onAPartOfTheExam), by the rule the work list
// is read with. publish: the event goes out. It does not when the exam has
// a run that is not on a part of it, study-wide or asked from the viewer:
// the row of the exam is that run's, and a result on the whole exam, or the
// run that will give it, is never replaced by one on a part of it. Nor does
// a run that study-service did not start replace an earlier result on a
// part of the exam. notify: people are told (bell, toast): not of a run
// that study-service did not start.
func (service *InferenceCommandService) partialRunIsAnnounced(ctx context.Context, transition repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult) (publish, notify bool) {
	execution := transition.Execution
	// A run that was not started (study-service deferred it, or it was
	// never sent) gave nothing to tell of.
	deferred := execution.Status == entity.InferenceIngestionProcessingJobStatusSkipped
	if service.PartialExamRuns == nil {
		_, err := service.InferenceProcessingRunRepositoryInterface.SelectLatestStudyWideProcessingRun(ctx, transition.Run.TenantID, transition.Run.StudyInstanceUID)
		if err == nil || err.Error() != apiError.MissingRecord {
			return false, false // the exam has its study-wide run, or that cannot be known
		}
		return true, !deferred
	}
	whole, partialResult, err := service.PartialExamRuns.PartialRunStanding(ctx, transition.Run.TenantID, transition.Run.StudyInstanceUID, transition.Run.ID)
	if err != nil || whole {
		return false, false // the exam has a run on the whole of it, or that cannot be known
	}
	if deferred {
		return !partialResult, false
	}
	return true, true
}

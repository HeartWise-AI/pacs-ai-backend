package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/containerready"
	"api-pacs/module/inference/infrastructure/service/types"
)

const (
	defaultReportRenderTimeout      = 60 * time.Second
	defaultReportMaxBytes           = int64(32 << 20)
	viewerModelInfoProbeTimeout     = 3 * time.Second
	reportContainerReadyTimeout     = 30 * time.Second
	reportContainerReadyPoll        = 500 * time.Millisecond
	maximumViewerStudyUIDLength     = 255
	maximumViewerResultRuns         = 20
	reportContentTypeHTML           = "text/html"
	studyServiceStatusCompleted     = "completed"
	viewerRenderTimeoutEnvironment  = "VIEWER_REPORT_RENDER_TIMEOUT_SECONDS"
	viewerRenderMaxBytesEnvironment = "VIEWER_REPORT_MAX_BYTES"
)

// ViewerReportLimitsFromEnvironment reads the render timeout and response cap.
func ViewerReportLimitsFromEnvironment() (time.Duration, int64) {
	timeout := defaultReportRenderTimeout
	if seconds, err := strconv.Atoi(strings.TrimSpace(os.Getenv(viewerRenderTimeoutEnvironment))); err == nil && seconds > 0 {
		timeout = time.Duration(seconds) * time.Second
	}
	maxBytes := defaultReportMaxBytes
	if value, err := strconv.ParseInt(strings.TrimSpace(os.Getenv(viewerRenderMaxBytesEnvironment)), 10, 64); err == nil && value > 0 {
		maxBytes = value
	}
	return timeout, maxBytes
}

// viewerModelEntry is one tenant registration plus model-info when its
// container is already running. Listing never starts containers.
type viewerModelEntry struct {
	model entity.InferenceModel
	info  *dockerInferenceTypes.ModelInfo
	// running is true when Docker reports the container running, whether or
	// not it answered the model-info probe in time.
	running bool
}

func (entry viewerModelEntry) version() string {
	if entry.info != nil && strings.TrimSpace(entry.info.Version) != "" {
		return strings.TrimSpace(entry.info.Version)
	}
	if deployment := currentIngestionDeployment(entry.model); deployment != nil {
		return strings.TrimSpace(deployment.ModelVersion)
	}
	return ""
}

// modelName is the model the registration holds, as far as it is known.
func (entry viewerModelEntry) modelName() string {
	if entry.info != nil && strings.TrimSpace(entry.info.ModelName) != "" {
		return strings.TrimSpace(entry.info.ModelName)
	}
	if deployment := currentIngestionDeployment(entry.model); deployment != nil {
		return strings.TrimSpace(deployment.ModelName)
	}
	return ""
}

func (entry viewerModelEntry) artifactModelID() string {
	if entry.info != nil && strings.TrimSpace(entry.info.ModelID) != "" {
		return strings.TrimSpace(entry.info.ModelID)
	}
	if deployment := currentIngestionDeployment(entry.model); deployment != nil {
		return strings.TrimSpace(deployment.ArtifactModelID)
	}
	return ""
}

// viewerModelDirectory resolves study-service model names to registrations.
type viewerModelDirectory struct {
	entries []viewerModelEntry
	jobs    []entity.InferenceIngestionJob
}

// listViewerModelDirectory reads the tenant's registrations and ingestion jobs.
// With an error the directory holds what could be read.
func (service *InferenceQueryService) listViewerModelDirectory(ctx context.Context, tenantID string) (viewerModelDirectory, error) {
	directory := viewerModelDirectory{}
	if service.InferenceQueryRepositoryInterface == nil {
		return directory, errors.New(apiError.DatabaseError)
	}
	models, modelsErr := service.InferenceQueryRepositoryInterface.SelectInferenceModels(ctx, tenantID)
	if modelsErr != nil && modelsErr.Error() == apiError.MissingRecord {
		modelsErr = nil
	}
	if modelsErr != nil {
		log.Printf("[Viewer results] cannot list model registrations tenant_id=%s err=%v", tenantID, modelsErr)
	}
	jobs, jobsErr := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(&tenantID)
	if jobsErr != nil && jobsErr.Error() == apiError.MissingRecord {
		jobsErr = nil
	}
	if jobsErr != nil {
		log.Printf("[Viewer results] cannot list ingestion jobs tenant_id=%s err=%v", tenantID, jobsErr)
	}
	for _, job := range jobs {
		if job.TenantID == tenantID {
			directory.jobs = append(directory.jobs, job)
		}
	}
	for _, model := range models {
		if model.TenantID == tenantID && strings.TrimSpace(model.ContainerID) != "" {
			directory.entries = append(directory.entries, viewerModelEntry{model: model})
		}
	}
	sort.SliceStable(directory.entries, func(left, right int) bool {
		return directory.entries[left].model.ID < directory.entries[right].model.ID
	})
	return directory, errors.Join(modelsErr, jobsErr)
}

// loadViewerModelDirectory also asks the running containers for their model
// info. What cannot be read is left out.
func (service *InferenceQueryService) loadViewerModelDirectory(ctx context.Context, tenantID string) viewerModelDirectory {
	return service.loadModelDirectory(ctx, tenantID, true)
}

// loadModelDirectory lists the tenant's registrations and ingestion jobs; with
// probe it also asks the running containers for their model info.
func (service *InferenceQueryService) loadModelDirectory(ctx context.Context, tenantID string, probe bool) viewerModelDirectory {
	directory, _ := service.listViewerModelDirectory(ctx, tenantID)
	entries := directory.entries
	if probe && service.DockerSDKInterface != nil && service.DockerInferenceAPIInterface != nil {
		group, groupCtx := errgroup.WithContext(ctx)
		group.SetLimit(inferenceModelInspectionConcurrency)
		for index := range entries {
			index := index
			group.Go(func() error {
				containerID := strings.TrimSpace(entries[index].model.ContainerID)
				info, err := service.DockerSDKInterface.GetContainerInfo(groupCtx, containerID)
				if err != nil || info.Lifecycle != dockerTypes.LifecycleRunning {
					return nil
				}
				entries[index].running = true
				name := strings.TrimPrefix(strings.TrimSpace(info.Name), "/")
				if name == "" {
					return nil
				}
				probeCtx, cancel := context.WithTimeout(groupCtx, viewerModelInfoProbeTimeout)
				defer cancel()
				response, err := service.DockerInferenceAPIInterface.GetModelInfo(probeCtx, name)
				if err == nil && response.Success {
					modelInfo := response.Data
					entries[index].info = &modelInfo
				}
				return nil
			})
		}
		_ = group.Wait()
	}
	service.identifyFromLastModelInfo(ctx, entries)
	return directory
}

// identifyFromLastModelInfo completes the entries without live model info.
func (service *InferenceQueryService) identifyFromLastModelInfo(ctx context.Context, entries []viewerModelEntry) {
	// A stopped or busy container has no live model info: keep its last good
	// identity (as /model/proxy/available does) so name matching and
	// custom-role model access still know which model it is.
	// A running container that did not answer in time (loading weights,
	// predicting, or restarting its API after the idle timeout) also keeps its
	// last good capabilities: the report endpoint waits for the container to
	// be ready, so the viewer can still ask for the HTML report instead of
	// falling back to the stored JSON. A stopped container gets none, since
	// listing never starts containers.
	for index := range entries {
		if entries[index].info != nil {
			continue
		}
		if cached, ok := service.lastModelInfo(ctx, strings.TrimSpace(entries[index].model.ContainerID)); ok && strings.TrimSpace(cached.ModelID) != "" {
			info := &dockerInferenceTypes.ModelInfo{
				ModelID: cached.ModelID, ModelName: cached.ModelName, Version: cached.Version,
				SupportedDicomModalities: append([]string(nil), cached.SupportedDicomModalities...),
			}
			if entries[index].running && cached.Capabilities != nil {
				capabilities := *cached.Capabilities
				info.Capabilities = &capabilities
			}
			entries[index].info = info
		}
	}
}

// match resolves a study-service model name (and version) to a registration:
// running model-info name first, then ingestion jobs for that model, then the
// registration display name. A version match wins within one tier. A name
// that matches nothing is compared again with former names read as current.
func (directory viewerModelDirectory) match(modelName, modelVersion string) *viewerModelEntry {
	if entry := directory.matchName(modelName, modelVersion, strings.EqualFold); entry != nil {
		return entry
	}
	return directory.matchName(modelName, modelVersion, sameModelName)
}

func (directory viewerModelDirectory) matchName(modelName, modelVersion string, same func(string, string) bool) *viewerModelEntry {
	modelName = strings.TrimSpace(modelName)
	modelVersion = strings.TrimSpace(modelVersion)
	if modelName == "" {
		return nil
	}

	// The registration of a retired model may hold its replacement by now: a
	// stored result of the retired model is not given the replacement's identity.
	retired := modelIsRetired(modelName)
	holdsAnother := func(entry viewerModelEntry) bool {
		known := entry.modelName()
		return retired && known != "" && !same(known, modelName)
	}
	jobRefs := map[string]struct{}{}
	for _, job := range directory.jobs {
		if same(strings.TrimSpace(job.ModelName), modelName) {
			for _, ref := range []string{job.ModelID, job.ContainerID} {
				if ref = strings.TrimSpace(ref); ref != "" {
					jobRefs[ref] = struct{}{}
				}
			}
		}
	}
	tiers := []func(viewerModelEntry) bool{
		func(entry viewerModelEntry) bool {
			return entry.info != nil && same(strings.TrimSpace(entry.info.ModelName), modelName)
		},
		func(entry viewerModelEntry) bool {
			for _, ref := range []string{entry.model.ID, entry.model.ContainerID, entry.artifactModelID()} {
				if _, ok := jobRefs[strings.TrimSpace(ref)]; ok && strings.TrimSpace(ref) != "" {
					return true
				}
			}
			return false
		},
		func(entry viewerModelEntry) bool {
			return same(strings.TrimSpace(entry.model.Name), modelName)
		},
	}
	for _, tier := range tiers {
		var first *viewerModelEntry
		for index := range directory.entries {
			entry := &directory.entries[index]
			if !tier(*entry) || holdsAnother(*entry) {
				continue
			}
			if modelVersion != "" && entry.version() == modelVersion {
				return entry
			}
			if first == nil {
				first = entry
			}
		}
		if first != nil {
			return first
		}
	}
	return nil
}

// GetStudyLatestModelResults proxies study-service latest results and joins
// tenant registrations, processing runs, and report capability.
func (service *InferenceQueryService) GetStudyLatestModelResults(ctx context.Context, data types.GetStudyLatestModelResults) (types.StudyLatestModelResults, error) {
	return service.studyLatestModelResults(ctx, data, func(tenantID string) viewerModelDirectory {
		return service.loadViewerModelDirectory(ctx, tenantID)
	})
}

// studyLatestModelResults is GetStudyLatestModelResults with the model
// directory of the caller: a request for many studies loads it once.
func (service *InferenceQueryService) studyLatestModelResults(ctx context.Context, data types.GetStudyLatestModelResults, loadDirectory func(tenantID string) viewerModelDirectory) (types.StudyLatestModelResults, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	if tenantID == "" || studyInstanceUID == "" || len(studyInstanceUID) > maximumViewerStudyUIDLength {
		return types.StudyLatestModelResults{}, errors.New(apiError.InvalidPayload)
	}
	response := types.StudyLatestModelResults{StudyInstanceUID: studyInstanceUID, Results: []types.StudyLatestModelResult{}}
	if service.StudyResultsProvider == nil {
		return types.StudyLatestModelResults{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if visible, err := service.studyVisible(ctx, tenantID, studyInstanceUID); err != nil {
		return types.StudyLatestModelResults{}, err
	} else if !visible {
		return response, nil
	}

	label := strings.TrimSpace(data.Label)
	if label != "" {
		if _, err := NormalizeRunLabel(label); err != nil {
			return types.StudyLatestModelResults{}, errors.New(apiError.InvalidPayload)
		}
		response.Label = &label
	}
	// Only ?phases=all asks study-service for every phase; any other request
	// is sent, and answered, as before procedure phases.
	allPhases := strings.TrimSpace(data.Phases) == types.AllRunPhases
	phase := ""
	if allPhases {
		phase = types.AllRunPhases
	}
	latest, found, err := service.StudyResultsProvider.GetLatestStudyResults(ctx, tenantID, studyInstanceUID, data.Modality, label, phase)
	if err != nil {
		log.Printf("[Viewer results] study-service latest-results failed tenant_id=%s err=%v", tenantID, err)
		return types.StudyLatestModelResults{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	notShown := latest.NotShown
	if label != "" {
		// The answer is then about the labelled runs, not about the exam.
		notShown = nil
	}
	if !found || len(latest.Results) == 0 && len(notShown) == 0 {
		return response, nil
	}
	directory := loadDirectory(tenantID)
	response.NotShown = notShownModels(notShown, directory, allPhases)
	if len(latest.Results) == 0 {
		return response, nil
	}

	// A result is not shown as final because its record could not be read.
	records, err := service.examCoverageRecords(ctx, tenantID, studyInstanceUID)
	if err != nil {
		log.Printf("[Viewer results] exam coverage records failed tenant_id=%s err=%v", tenantID, err)
		return types.StudyLatestModelResults{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}

	runs := map[string]*entity.InferenceIngestionProcessingRun{}
	runExecutions := map[string][]entity.InferenceIngestionProcessingJob{}

	// stored is the run and the execution api-pacs keeps for one study-service
	// run. Runs and executions are loaded once per run ID.
	stored := func(result types.StudyServiceLatestResult) (*entity.InferenceIngestionProcessingRun, *entity.InferenceIngestionProcessingJob) {
		runID := trimmedPointerValue(result.ProcessingRunID)
		if runID == "" && trimmedPointerValue(result.RetryOfJobID) != "" {
			runID = entity.SkipRetryRunID(tenantID, strings.TrimSpace(result.JobID))
		}
		if runID == "" {
			return nil, nil
		}
		run, cached := runs[runID]
		if !cached {
			if loaded, runErr := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(ctx, tenantID, runID); runErr == nil &&
				strings.TrimSpace(loaded.StudyInstanceUID) == studyInstanceUID {
				run = &loaded
			}
			runs[runID] = run
		}
		if run == nil {
			return nil, nil
		}
		executions, listed := runExecutions[runID]
		if !listed {
			executions, _ = service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, runID)
			runExecutions[runID] = executions
		}
		return run, matchLatestResultExecution(directory, executions, result)
	}
	// phaseOf is the phase a run is shown with. The phase stored on its
	// execution when it was dispatched, when it is not the diagnostic one,
	// is kept whatever study-service says (one that does not know phases,
	// or a later reclassification): the report, the vote and the write to
	// the study already decide on it. The plan is consistent with a stored
	// phase only when it names that phase. A person's label wins over all of
	// them: it is how a wrong phase is corrected.
	phaseOf := func(result types.StudyServiceLatestResult) (string, bool) {
		if phase := result.LabelledPhase(); phase != "" {
			return phase, true
		}
		if _, execution := stored(result); otherProcedurePhase(execution) != "" {
			phase := otherProcedurePhase(execution)
			return phase, types.PhasePlanPhase(result.PhasePlan) == phase
		}
		return runPhaseOf(result)
	}

	// join adds the registration, processing run and report capability to one
	// study-service run. withPhase also says its phase.
	join := func(result types.StudyServiceLatestResult, withPhase bool) types.StudyLatestModelResult {
		item := types.StudyLatestModelResult{
			ModelName:         strings.TrimSpace(result.ModelName),
			ModelVersion:      trimmedPointer(result.ModelVersion),
			Modality:          result.Modality,
			StudyServiceJobID: strings.TrimSpace(result.JobID),
			CompletedAt:       trimmedPointer(result.CompletedAt),
			SelectedViews:     normalizeSelectedViews(result.SelectedViews),

			DispatchSeriesInstanceUIDs: passThroughDispatchSeries(result.DispatchSeriesInstanceUIDs),
			InputVideoCount:            nonNegativeIntPointer(result.InputVideoCount),
			EligibleVideoCount:         nonNegativeIntPointer(result.EligibleVideoCount),
			Labels:                     nonNilLabels(result.Labels),
			SelectedBy:                 result.SelectedBy,
			Choice:                     result.Choice,
			LabelConflict:              result.LabelConflict,
		}
		phase, consistent := phaseOf(result)
		if withPhase {
			item.RunPhase = phase
			item.StoredRunPhase, item.PhaseSource = strings.TrimSpace(result.StoredRunPhase), strings.TrimSpace(result.PhaseSource)
			// The plan of a run a label moved is of the phase it left.
			if planned := types.PhasePlanPhase(result.PhasePlan); consistent && (planned == "" || planned == phase) {
				item.PhasePlan = passThroughPhasePlan(result.PhasePlan)
			}
		}
		if entry := directory.match(item.ModelName, trimmedPointerValue(result.ModelVersion)); entry != nil {
			item.ModelID = nonEmptyStringPointer(entry.model.ID)
			item.ContainerID = nonEmptyStringPointer(entry.model.ContainerID)
			item.ArtifactModelID = nonEmptyStringPointer(entry.artifactModelID())
			item.ReportAvailable = entry.info != nil && entry.info.SupportsReportRendering() &&
				sameModelName(entry.info.ModelName, item.ModelName)
		}

		// What the run was sent of its exam: api-pacs's record is the rule
		// (by the job, the execution and the run the result names, and by
		// the execution matched here), and what study-service says of the
		// job is heard too.
		run, execution := stored(result)
		recorded := records.with(records.of(result.JobID, trimmedPointerValue(result.ProcessingExecutionID), trimmedPointerValue(result.ProcessingRunID)), execution)
		item.ExamCoverage = entity.ShownExamCoverage(recorded, result.SaidExamCoverage())
		if run != nil {
			item.RunID = &run.ID
			trigger := run.RunTrigger
			item.Trigger = &trigger
			switch {
			case phase != types.DefaultRunPhase && execution == nil:
				// A run of another phase without an execution here is
				// addressed by its job alone, not by a run that is not its
				// own.
				item.RunID, item.Trigger = nil, nil
			case phase != types.DefaultRunPhase:
				// The execution report is the diagnostic one's alone: a run
				// of another phase keeps its run (who started it, and how)
				// and is read through its job, like one without execution.
			case execution != nil:
				// (Also one dispatched for another phase that a person
				// labelled diagnostic: its report and its vote are those of
				// a diagnostic run, see resultRunPhase.)
				id := execution.ID
				item.ExecutionID = &id
			}
		}
		return item
	}

	for _, result := range latest.Results {
		status := strings.TrimSpace(result.Status)
		if strings.TrimSpace(result.JobID) == "" || strings.TrimSpace(result.ModelName) == "" ||
			entity.ModelIsHidden(result.ModelName) ||
			(status != "" && !strings.EqualFold(status, studyServiceStatusCompleted)) {
			continue
		}
		// Results are a list, one entry per study-service result: with every
		// phase, the two results of a model stay two entries. Without, a
		// result of another phase is never shown as the model's result, nor
		// one whose phase and plan disagree.
		phase, consistent := phaseOf(result)
		// Without ?phases=all study-service answers a result of another phase
		// only to the label that names this phase (?label=POST-PCI, in any of
		// its spellings): it is shown, with its phase, whether a person's
		// label or its dispatch gave it that one. The plan of a run a label
		// moved still names the phase it was dispatched for (planned, or
		// declared with the picked series): it says nothing against the label.
		saidPhase, saidConsistent := runPhaseOf(result)
		withPhase := allPhases ||
			label != "" && phase != types.DefaultRunPhase && saidPhase == phase && (saidConsistent || result.LabelledPhase() != "")
		if !withPhase && (phase != types.DefaultRunPhase || !consistent) {
			continue
		}
		// What study-service says of the result is what it says of the runs
		// it lists without a phase.
		said := saidPhase
		result.RunPhase = phase
		// The result to show among the model's completed runs of the phase
		// (resultToShow): never one made on a part of the exam when one
		// made on the whole of it is listed.
		reportedModel, reportedModality := result.ModelName, result.Modality
		result = shownAmongListedRuns(result, func(listed types.StudyServiceLatestResult) *entity.ExamCoverage {
			listed.ModelName, listed.Modality = reportedModel, reportedModality
			return join(listed, withPhase).ExamCoverage
		}, func(listed types.StudyServiceLatestResult) bool {
			listed.ModelName, listed.Modality = reportedModel, reportedModality
			if strings.TrimSpace(listed.RunPhase) == "" && types.PhasePlanPhase(listed.PhasePlan) == "" {
				listed.RunPhase = said
			}
			listedPhase, listedConsistent := phaseOf(listed)
			return listedPhase == phase && (withPhase || listedConsistent)
		})
		item := join(result, withPhase)
		// The runs of a result are those of its phase: one of another phase
		// is left out before the list is cut, so it takes no run's place.
		samePhase := make([]types.StudyServiceLatestResult, 0, len(result.Runs))
		for _, listed := range result.Runs {
			if strings.TrimSpace(listed.RunPhase) == "" && types.PhasePlanPhase(listed.PhasePlan) == "" {
				listed.RunPhase = said
			}
			// A listed run is a completed run of the same model and modality.
			listed.ModelName, listed.Modality = result.ModelName, result.Modality
			if listedPhase, listedConsistent := phaseOf(listed); listedPhase == phase && (withPhase || listedConsistent) {
				samePhase = append(samePhase, listed)
			}
		}
		for _, listed := range boundedListedRuns(samePhase, item.StudyServiceJobID, maximumViewerResultRuns) {
			// A listed run is a completed run of the same model, modality and
			// phase.
			listed.ModelName, listed.Modality, listed.Status = result.ModelName, result.Modality, result.Status
			run := join(listed, withPhase)
			best := strings.TrimSpace(listed.JobID) == item.StudyServiceJobID
			run.BestRun = &best
			// What selected the result is said of the run shown as the result.
			run.SelectedBy, run.Choice = nil, nil
			if best {
				run.SelectedBy, run.Choice = item.SelectedBy, item.Choice
			}
			item.Runs = append(item.Runs, run)
		}
		response.Results = append(response.Results, item)
		// The phase api-pacs stored may not be the one study-service says: a
		// model never has a result and a reason for the same phase.
		response.NotShown = slices.DeleteFunc(response.NotShown, func(other types.StudyNotShownModel) bool {
			return other.RunPhase == phase && strings.EqualFold(other.Modality, item.Modality) && sameModelName(other.ModelName, item.ModelName)
		})
	}
	return response, nil
}

// notShownModels joins the models without a result to show with their
// registration. Hidden models and, without allPhases, the other phases are
// left out, as their results are.
func notShownModels(said []types.StudyServiceNotShown, directory viewerModelDirectory, allPhases bool) []types.StudyNotShownModel {
	var models []types.StudyNotShownModel
	for _, entry := range said {
		entry.ModelName = strings.TrimSpace(entry.ModelName)
		entry.RunPhase = strings.TrimSpace(entry.RunPhase)
		if entry.RunPhase == "" {
			entry.RunPhase = types.DefaultRunPhase
		}
		if entry.ModelName == "" || entity.ModelIsHidden(entry.ModelName) || (!allPhases && entry.RunPhase != types.DefaultRunPhase) {
			continue
		}
		model := types.StudyNotShownModel{StudyServiceNotShown: entry}
		if registered := directory.match(entry.ModelName, ""); registered != nil {
			model.ModelID = nonEmptyStringPointer(registered.model.ID)
			model.ContainerID = nonEmptyStringPointer(registered.model.ContainerID)
			model.ArtifactModelID = nonEmptyStringPointer(registered.artifactModelID())
		}
		models = append(models, model)
	}
	return models
}

// boundedListedRuns keeps the listed runs that have a job ID, in order, cut to
// limit. The reported (best) run is never cut: when it lies beyond the limit
// it takes the last place.
func boundedListedRuns(listed []types.StudyServiceLatestResult, bestJobID string, limit int) []types.StudyServiceLatestResult {
	kept := make([]types.StudyServiceLatestResult, 0, len(listed))
	bestKept := false
	for _, run := range listed {
		jobID := strings.TrimSpace(run.JobID)
		if jobID == "" {
			continue
		}
		isBest := jobID == bestJobID
		switch {
		case len(kept) < limit:
			kept = append(kept, run)
		case isBest && !bestKept && limit > 0:
			kept[limit-1] = run
		default:
			continue
		}
		bestKept = bestKept || isBest
	}
	return kept
}

// runPhaseOf is the procedure phase of a study-service run and whether its
// plan agrees (types.RunPhaseOf).
func runPhaseOf(result types.StudyServiceLatestResult) (phase string, consistent bool) {
	return types.RunPhaseOf(result.RunPhase, result.PhasePlan)
}

// passThroughPhasePlan forwards study-service's phase plan: a JSON object
// as-is, and nothing (the field is omitted) when it is absent, null or not an
// object.
func passThroughPhasePlan(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil
	}
	return append(json.RawMessage(nil), trimmed...)
}

// nonNilLabels keeps the run's labels, as an empty list when it has none.
func nonNilLabels(labels []string) []string {
	kept := make([]string, 0, len(labels))
	for _, label := range labels {
		if label = strings.TrimSpace(label); label != "" {
			kept = append(kept, label)
		}
	}
	return kept
}

// nonNegativeIntPointer copies a recorded count; a missing or negative one is nil.
func nonNegativeIntPointer(value *int) *int {
	if value == nil || *value < 0 {
		return nil
	}
	count := *value
	return &count
}

// matchLatestResultExecution returns the local execution that produced the
// study-service job; nil means callers must use the legacy job report route.
func matchLatestResultExecution(directory viewerModelDirectory, executions []entity.InferenceIngestionProcessingJob, result types.StudyServiceLatestResult) *entity.InferenceIngestionProcessingJob {
	jobID := strings.TrimSpace(result.JobID)
	executionID := trimmedPointerValue(result.ProcessingExecutionID)
	for index := range executions {
		execution := &executions[index]
		if execution.Status != entity.InferenceIngestionProcessingJobStatusCompleted ||
			trimmedPointerValue(execution.StudyServiceJobID) != jobID ||
			(strings.TrimSpace(execution.ModelName) != strings.TrimSpace(result.ModelName) &&
				!sameRenamedModel(execution.ModelName, execution.ModelVersion, result.ModelName, result.ModelVersion,
					func() viewerModelDirectory { return directory })) {
			continue
		}
		if executionID != "" && strings.TrimSpace(execution.ID) != executionID {
			continue
		}
		return execution
	}
	return nil
}

// normalizeSelectedViews keeps a JSON array as-is and maps anything else
// (absent, null, malformed) to null: "selection not recorded".
func normalizeSelectedViews(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' || !json.Valid(trimmed) {
		return nil
	}
	return append(json.RawMessage(nil), trimmed...)
}

// passThroughDispatchSeries forwards study-service's dispatched series list:
// a JSON array of strings or null as-is, and nothing (the field is omitted)
// when it is absent or not such a value.
func passThroughDispatchSeries(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	var uids []string
	if err := json.Unmarshal(trimmed, &uids); err != nil {
		return nil
	}
	return append(json.RawMessage(nil), trimmed...)
}

// GetProcessingRunExecutionReport re-renders the stored result of one
// tenant-owned completed execution through its model container.
func (service *InferenceQueryService) GetProcessingRunExecutionReport(ctx context.Context, data types.GetProcessingRunExecutionReport) (types.ModelReport, error) {
	directory := service.newRequestModelDirectory(strings.TrimSpace(data.TenantID))
	result, currentName, err := service.processingRunExecutionResult(ctx, directory, types.GetProcessingRunExecutionResult{
		TenantID: data.TenantID, RunID: data.RunID, ExecutionID: data.ExecutionID, AllowModel: data.AllowModel,
	})
	if err != nil {
		return types.ModelReport{}, err
	}
	// This route is the diagnostic report's and carries no phase: the report
	// of another phase is read by its job (GetStudyJobReport), with its phase.
	if result.RunPhase != "" {
		return types.ModelReport{}, errors.New(apiError.ReportNotAvailable)
	}
	return service.renderStoredResultIn(ctx, directory, currentName, trimmedPointerValue(result.ModelVersion), result.Result, data.Language)
}

// GetStudyJobReport re-renders a legacy completed study-service job that has
// no run/execution IDs, after checking tenant and study ownership.
func (service *InferenceQueryService) GetStudyJobReport(ctx context.Context, data types.GetStudyJobReport) (types.ModelReport, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	jobID := strings.TrimSpace(data.StudyServiceJobID)
	if tenantID == "" || studyInstanceUID == "" || jobID == "" || len(studyInstanceUID) > maximumViewerStudyUIDLength {
		return types.ModelReport{}, errors.New(apiError.InvalidPayload)
	}
	if service.ProcessingResultProviderInterface == nil {
		return types.ModelReport{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if err := service.requireStudyVisible(ctx, tenantID, studyInstanceUID); err != nil {
		return types.ModelReport{}, err
	}
	job, found, err := service.ProcessingResultProviderInterface.GetJobResultByID(ctx, tenantID, jobID)
	if err != nil {
		return types.ModelReport{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if !found || strings.TrimSpace(job.JobID) != jobID ||
		strings.TrimSpace(job.StudyInstanceUID) != studyInstanceUID ||
		trimmedPointerValue(job.TenantID) != tenantID || entity.ModelIsHidden(job.ModelName) {
		return types.ModelReport{}, errors.New(apiError.MissingRecord)
	}
	directory := service.newRequestModelDirectory(tenantID)
	if err := directory.authorize(ctx, job.ModelName, trimmedPointerValue(job.ModelVersion), data.AllowModel); err != nil {
		return types.ModelReport{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(job.Status), studyServiceStatusCompleted) {
		return types.ModelReport{}, errors.New(apiError.InferenceExecutionResultNotAvailable)
	}
	if !validExecutionResultJSON(job.ResultJSON) {
		return types.ModelReport{}, errors.New(apiError.InferenceExecutionResultInvalid)
	}
	return service.renderStoredResultIn(ctx, directory, job.ModelName, trimmedPointerValue(job.ModelVersion), job.ResultJSON, data.Language)
}

// GetStudyJobResult returns the stored result JSON of one completed
// study-service job after the same tenant, study and model-access checks as
// GetStudyJobReport. It serves results that have no run/execution IDs (legacy
// automatic jobs and study-service measurement results).
func (service *InferenceQueryService) GetStudyJobResult(ctx context.Context, data types.GetStudyJobResult) (types.StudyJobResult, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	jobID := strings.TrimSpace(data.StudyServiceJobID)
	if tenantID == "" || studyInstanceUID == "" || jobID == "" || len(studyInstanceUID) > maximumViewerStudyUIDLength {
		return types.StudyJobResult{}, errors.New(apiError.InvalidPayload)
	}
	if service.ProcessingResultProviderInterface == nil {
		return types.StudyJobResult{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if err := service.requireStudyVisible(ctx, tenantID, studyInstanceUID); err != nil {
		return types.StudyJobResult{}, err
	}
	job, found, err := service.ProcessingResultProviderInterface.GetJobResultByID(ctx, tenantID, jobID)
	if err != nil {
		return types.StudyJobResult{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if !found || strings.TrimSpace(job.JobID) != jobID ||
		strings.TrimSpace(job.StudyInstanceUID) != studyInstanceUID ||
		trimmedPointerValue(job.TenantID) != tenantID || entity.ModelIsHidden(job.ModelName) {
		return types.StudyJobResult{}, errors.New(apiError.MissingRecord)
	}
	if err := service.authorizeResultModel(ctx, tenantID, job.ModelName, trimmedPointerValue(job.ModelVersion), data.AllowModel); err != nil {
		return types.StudyJobResult{}, err
	}
	if !strings.EqualFold(strings.TrimSpace(job.Status), studyServiceStatusCompleted) {
		return types.StudyJobResult{}, errors.New(apiError.InferenceExecutionResultNotAvailable)
	}
	if !validExecutionResultJSON(job.ResultJSON) {
		return types.StudyJobResult{}, errors.New(apiError.InferenceExecutionResultInvalid)
	}
	// Final or provisional by api-pacs's own record of the execution first:
	// a job study-service says nothing of is not final for that. A record
	// that cannot be read answers nothing.
	records, err := service.examCoverageRecords(ctx, tenantID, studyInstanceUID)
	if err != nil {
		return types.StudyJobResult{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	recorded := records.of(jobID, trimmedPointerValue(job.ProcessingExecutionID), trimmedPointerValue(job.ProcessingRunID))
	return types.StudyJobResult{
		StudyServiceJobID: jobID,
		StudyInstanceUID:  studyInstanceUID,
		ModelName:         strings.TrimSpace(job.ModelName),
		ModelVersion:      trimmedPointer(job.ModelVersion),
		Status:            studyServiceStatusCompleted,
		CompletedAt:       job.CompletedAt,
		Result:            append(json.RawMessage(nil), job.ResultJSON...),
		Diagnostic:        job.Diagnostic(),
		ExamCoverage:      entity.ShownExamCoverage(recorded, job.ExamCoverage),
	}, nil
}

func (service *InferenceQueryService) renderStoredResult(ctx context.Context, tenantID, modelName, modelVersion string, result json.RawMessage) (types.ModelReport, error) {
	return service.renderStoredResultIn(ctx, service.newRequestModelDirectory(tenantID), modelName, modelVersion, result, "")
}

// renderStoredResultIn is renderStoredResult with the directory of the request
// and the language the reader asked for ("" is the model's default report).
func (service *InferenceQueryService) renderStoredResultIn(ctx context.Context, directory *requestModelDirectory, modelName, modelVersion string, result json.RawMessage, language string) (types.ModelReport, error) {
	if service.ModelReportRenderer == nil || service.DockerSDKInterface == nil || service.DockerInferenceAPIInterface == nil {
		return types.ModelReport{}, errors.New(apiError.ReportNotAvailable)
	}
	tenantID := directory.tenantID
	entry := directory.live(ctx).match(modelName, modelVersion)
	// A container known to serve another model name would refuse the report:
	// do not start it.
	if entry == nil || (entry.info != nil && strings.TrimSpace(entry.info.ModelName) != "" && !sameModelName(entry.info.ModelName, modelName)) {
		return types.ModelReport{}, errors.New(apiError.ReportNotAvailable)
	}
	// A retired model still renders its stored results while its container
	// runs, and is never started for it: the stored values are shown.
	if !entry.running && modelIsRetired(modelName) {
		return types.ModelReport{}, errors.New(apiError.ReportNotAvailable)
	}
	endUse, ok := service.beginModelUse(strings.TrimSpace(entry.model.ContainerID))
	defer endUse()
	if !ok {
		return types.ModelReport{}, errors.New(apiError.InferenceModelUnavailable)
	}
	// Same addressing as managed predict: the tenant's current registration,
	// started if needed and reached by its Docker container name.
	containerName, info, err := containerready.Ensure(
		ctx, service.DockerSDKInterface, service.DockerInferenceAPIInterface,
		strings.TrimSpace(entry.model.ContainerID), reportContainerReadyTimeout, reportContainerReadyPoll,
	)
	if err != nil {
		log.Printf("[Viewer results] report container not ready tenant_id=%s model_id=%s err=%v", tenantID, entry.model.ID, err)
		return types.ModelReport{}, errors.New(apiError.InferenceModelUnavailable)
	}
	if !sameModelName(info.ModelName, modelName) || !info.SupportsReportRendering() {
		return types.ModelReport{}, errors.New(apiError.ReportNotAvailable)
	}

	timeout := service.ReportRenderTimeout
	if timeout <= 0 {
		timeout = defaultReportRenderTimeout
	}
	maxBytes := service.ReportMaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultReportMaxBytes
	}
	renderCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Only the stored result is sent. The caller's token never reaches the model.
	rendered, err := service.ModelReportRenderer.RenderReport(renderCtx, containerName, dockerInferenceTypes.RenderReportRequest{
		Result: result, Language: language,
	}, maxBytes)
	if err != nil {
		switch {
		case errors.Is(err, dockerInferenceTypes.ErrRenderReportUnsupported):
			return types.ModelReport{}, errors.New(apiError.ReportNotAvailable)
		case errors.Is(err, dockerInferenceTypes.ErrRenderReportRejected):
			return types.ModelReport{}, errors.New(apiError.ReportRenderRejected)
		}
		log.Printf("[Viewer results] report render failed tenant_id=%s model_id=%s err=%v", tenantID, entry.model.ID, err)
		return types.ModelReport{}, errors.New(apiError.ReportRenderFailed)
	}
	htmlBase64 := strings.TrimSpace(rendered.Data.HTMLBase64)
	if htmlBase64 == "" {
		return types.ModelReport{}, errors.New(apiError.ReportRenderFailed)
	}
	if _, err := base64.StdEncoding.DecodeString(htmlBase64); err != nil {
		return types.ModelReport{}, errors.New(apiError.ReportRenderFailed)
	}
	return types.ModelReport{
		HTMLBase64: htmlBase64, ContentType: reportContentTypeHTML, ModelVersion: strings.TrimSpace(rendered.Data.ModelVersion),
	}, nil
}

package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	orthancProvider "api-pacs/infrastructures/providers/api/orthanc"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	dicomUtils "api-pacs/internal/dicom"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	"api-pacs/internal/medlog"
	elasticsearchApplication "api-pacs/module/elasticsearch/application"
	elasticsearchTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	inferenceApplication "api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/containerready"
	"api-pacs/module/inference/infrastructure/modelmanager"
	"api-pacs/module/inference/infrastructure/modelupgrade"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
	orthancApplication "api-pacs/module/orthanc/application"
	orthancRepository "api-pacs/module/orthanc/domain/repository"
	orthancServiceTypes "api-pacs/module/orthanc/infrastructure/service/types"
	tenantApplication "api-pacs/module/tenant/application"
	userApplication "api-pacs/module/user/application"
)

// InferenceCommandService handles the Inference command service logic
type InferenceCommandService struct {
	// Shared process-wide predictor. A nil value preserves the legacy direct path.
	ModelManager              ManagedPredictor
	ModelDeploymentOperations ModelDeploymentOperationManager
	repository.InferenceCommandRepositoryInterface
	repository.InferenceQueryRepositoryInterface
	repository.InferenceModelVersionRepositoryInterface
	repository.InferenceProcessingRunRepositoryInterface
	tenantApplication.TenantQueryServiceInterface
	userApplication.UserQueryServiceInterface
	orthancApplication.OrthancCommandServiceInterface
	orthancApplication.OrthancQueryServiceInterface
	elasticsearchApplication.ElasticsearchCommandServiceInterface
	dockerTypes.DockerSDKInterface
	orthancAPITypes.OrthancAPIInterface
	dockerInferenceTypes.DockerInferenceAPIInterface
	inferenceApplication.ProcessingDispatcherInterface
	inferenceApplication.InferenceQuotaManagerInterface
	inferenceApplication.WorklistNotificationPublisherInterface
	// WorklistNotificationAudienceRepository resolves who an automatic run
	// notifies. Nil leaves automatic-run audiences unresolved (admins only).
	WorklistNotificationAudienceRepository repository.WorklistNotificationAudienceRepositoryInterface
	WebAppViewerGrants                     WebAppViewerGrantStore
	// TenantStudies lists the studies each tenant may read from the shared
	// Orthanc. Nil leaves no local study reachable by a tenant's request.
	TenantStudies orthancRepository.OrthancTenantStudyRepositoryInterface
	// RunPhaseRule refuses a run on hand-picked series that declares no
	// procedure phase for a model that has phases. Nil: no such rule.
	RunPhaseRule interface {
		RequireRunPhase(ctx context.Context, tenantID, studyInstanceUID, modelName, modality string, seriesInstanceUIDs []string) error
	}
	// ResultVisibility answers whether the signed-in user may read a study's
	// results: what the user cannot read, the user cannot cancel, reprocess or
	// vote on. Nil disables the check.
	ResultVisibility                        StudyResultVisibility
	StudyServiceDispatchSemaphore           chan struct{}
	ProcessingReconciliationMetricsRecorder ProcessingReconciliationMetricsRecorder
	// AutoRunExpireAfter expires, in each reconciliation cycle, the waiting
	// executions of automatic runs older than this; zero disables it.
	AutoRunExpireAfter     time.Duration
	RequireProcessingRunID bool
	// ModelFacts reads the facts of a job's model; nil reads them from the
	// model container (partial_exam.go).
	ModelFacts func(ctx context.Context, job entity.InferenceIngestionJob) (map[string]interface{}, error)
	// ContainerRunning reports whether a container runs now, starting
	// nothing; nil asks Docker (containerIsRunning).
	ContainerRunning func(ctx context.Context, containerID string) bool
	// PartialExamRuns keeps the runs started on a partial exam; nil: none
	// is ever started (partial_exam.go).
	PartialExamRuns PartialExamRunStore
	// AllowedImageNamespace limits the images AddInferenceModel may run: a
	// comma-separated list of registry namespaces (MODEL_ALLOWED_IMAGE_NAMESPACES).
	// Empty means modelupgrade.DefaultAllowedImageNamespace.
	AllowedImageNamespace string
	// PredictDownloadLimits bound the DICOM a prediction downloads; a zero
	// limit applies the minimal one.
	PredictDownloadLimits                   PredictDownloadLimits
	inferenceContainerReadinessTimeout      time.Duration
	inferenceContainerReadinessPollInterval time.Duration
	// skipRetryDeadLetters is what the reconciler has done with the dead letters
	// of retried jobs.
	skipRetryDeadLetters deadLetterMemory
	// MedLog records direct /predict executions and internal gateway calls in
	// the AI usage log. Jobs are logged by the database trigger of migration
	// 000019. Nil skips it.
	MedLog MedLogRecorder
	// UpstreamResults resolves additionalMetadata.upstreamRuns of a model that
	// declares upstreamInputs (docs/upstream-model-inputs.md). Nil skips it.
	UpstreamResults UpstreamResultResolver
	// ModelAccess maps recorded model names to the modelIds custom roles list.
	// Without it a user restricted to some models cannot cancel a run.
	ModelAccess RecordedModelAccess
	// ModelPower counts the predictions on a container, so auto-sleep does not
	// stop it meanwhile, and is told when an administrator starts, restarts,
	// stops or removes a container, which ends its wake session. Nil skips it.
	ModelPower interface {
		Begin(containerID string) (end func(), ok bool)
		Hold(ctx context.Context, containerID string) (end func(), ok bool)
		TakeOver(ctx context.Context, containerID string) (done func(), err error)
	}
}

// MedLogRecorder logs model executions in the AI usage log.
type MedLogRecorder interface {
	StartExecution(ctx context.Context, tenantID, runPrefix, parentEventID string, source medlog.Source, started time.Time) (medlog.Execution, error)
	FinishExecution(ctx context.Context, execution medlog.Execution, source medlog.Source, finished time.Time) error
	StudyServiceRun(ctx context.Context, tenantID, jobID string) (runID, startEventID string, err error)
	RequestedBy(ctx context.Context, tenantID, runID, userID string) (bool, error)
}

// RecordedModelAccess applies custom-role model access to the models an
// execution names (InferenceQueryService).
type RecordedModelAccess interface {
	RecordedModelAccess(ctx context.Context, tenantID string, allow func(modelID string) bool) (func(modelName, modelVersion string) error, error)
}

// medLogWriteTimeout bounds one synchronous MedLog write on a prediction path.
const medLogWriteTimeout = 5 * time.Second

// executionLog logs one model execution the service runs without a job: its
// inference-start before the model is called, its human-output after. A
// failed write is reported in the service log and never fails the prediction.
type executionLog struct {
	recorder  MedLogRecorder
	tenantID  string
	runPrefix string
	parent    string
	source    medlog.Source
	execution medlog.Execution
}

// start logs the inference-start. Called once the call is admitted (quota
// reserved, deployment pinned), right before the model call.
func (l *executionLog) start(ctx context.Context) {
	if l == nil || l.recorder == nil {
		return
	}
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), medLogWriteTimeout)
	defer cancel()
	execution, err := l.recorder.StartExecution(logCtx, l.tenantID, l.runPrefix, l.parent, l.source, time.Now())
	if err != nil {
		log.Printf("[medlog] cannot log the start of a %s execution on %s: %v", l.source.Source, l.source.ContainerName, err)
		return
	}
	l.execution = execution
}

// finish logs the human-output of a started execution: completed, or failed
// when predictErr is set. An execution that never started logs nothing.
func (l *executionLog) finish(ctx context.Context, predictErr error) {
	if l == nil || l.recorder == nil || l.execution.RunID == "" {
		return
	}
	source := l.source
	source.Status = "completed"
	if predictErr != nil {
		source.Status = "failed"
	}
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), medLogWriteTimeout)
	defer cancel()
	if err := l.recorder.FinishExecution(logCtx, l.execution, source, time.Now()); err != nil {
		log.Printf("[medlog] cannot log the output of %s: %v", l.execution.RunID, err)
	}
}

// setLocal adds a local x- field to the execution's events.
func (l *executionLog) setLocal(key, value string) {
	if l.source.Local == nil {
		l.source.Local = map[string]any{}
	}
	l.source.Local[key] = value
}

// runID is the execution's run_id in the log, empty when it was not logged.
func (l *executionLog) runID() string {
	if l == nil {
		return ""
	}
	return l.execution.RunID
}

// directPredictionLog prepares the log of a direct /predict execution.
func (service *InferenceCommandService) directPredictionLog(tenantID, containerName string, userID *string, data types.PredictInferenceModel) *executionLog {
	if service.MedLog == nil {
		return nil
	}
	source := medlog.Source{
		Source:             medlog.SourceDirectPredict,
		ModelName:          containerName,
		ContainerName:      containerName,
		StudyInstanceUID:   data.StudyInstanceUID,
		SeriesInstanceUIDs: data.SeriesInstanceUIDs,
	}
	if userID != nil {
		source.UserID = *userID
	}
	return &executionLog{recorder: service.MedLog, tenantID: tenantID, runPrefix: medlog.RunPrefixDirectPredict, source: source}
}

// ManagedPredictor is the admission boundary shared by user and internal inference.
type ManagedPredictor interface {
	Predict(context.Context, string, dockerInferenceTypes.PredictRequest) (dockerInferenceTypes.PredictResponse, error)
}

type ModelDeploymentOperationManager interface {
	Start(context.Context, modelupgrade.StartDeploymentOperation) (entity.InferenceModelDeploymentOperation, error)
	Get(context.Context, string, string, string) (entity.InferenceModelDeploymentOperation, error)
}

var inferenceIngestionRetrievalTimeout = 3 * time.Minute
var inferenceIngestionRetrievalPollInterval = 2 * time.Second

const studyServiceDispatchAttemptTimeout = 2 * time.Second
const processingRunAggregateUpdateAttempts = 3
const defaultInferenceContainerReadinessTimeout = 30 * time.Second
const defaultInferenceContainerReadinessPollInterval = 500 * time.Millisecond

const (
	defaultRecentWindowMinutes   uint = 240
	defaultStabilityMinutes      uint = 10
	defaultMissingPollsThreshold uint = 3
)

// studyServiceDispatchRetrySchedule is the wait before each dispatch attempt.
// It has to outlast a restart of study-service (about 30 s when it is
// redeployed): with the former 10 s every run dispatched during a restart
// ended FAILED with DISPATCH_FAILED and was never tried again.
var studyServiceDispatchRetrySchedule = []time.Duration{
	0,
	2 * time.Second,
	8 * time.Second,
	20 * time.Second,
	30 * time.Second,
}

var errManualDispatchCorrelation = errors.New(
	"study-service manual dispatch response correlation is missing or mismatched",
)

var errManualDispatchExecutionOwnership = errors.New(
	"manual dispatch execution does not match the committed processing run execution",
)

type candidateRetrievalOutcome string

const (
	candidateRetrievalOutcomeLocal   candidateRetrievalOutcome = "local"
	candidateRetrievalOutcomeSuccess candidateRetrievalOutcome = "success"
	candidateRetrievalOutcomeFailure candidateRetrievalOutcome = "failure"
	candidateRetrievalOutcomeTimeout candidateRetrievalOutcome = "timeout"
	// The exam is not complete yet and no retrieval would complete it: the
	// candidate stays queued and is looked at again on the next pass.
	candidateRetrievalOutcomeWaiting candidateRetrievalOutcome = "waiting"
)

type candidateRetrievalResult struct {
	Outcome                   candidateRetrievalOutcome
	OrthancJobIDs             []string
	LastRetrievalState        *string
	LastRetrievalError        *string
	LastRetrievalErrorDetails *string
}

type normalizedIngestionJobConfig struct {
	StabilityMinutes      uint
	RecentWindowMinutes   uint
	MissingPollsThreshold uint
	StudyTimeStart        *string
	StudyTimeEnd          *string
}

// BuildStudyServiceDispatchRequest resolves the study-service ingest payload for one job/candidate pair.
func (service *InferenceCommandService) BuildStudyServiceDispatchRequest(ctx context.Context, data types.BuildStudyServiceDispatchRequestInput) (types.DispatchStudyRequest, error) {
	return service.ProcessingDispatcherInterface.BuildDispatchStudyRequest(ctx, data)
}

// DispatchStudy sends a POST /ingest/study request to study-service.
func (service *InferenceCommandService) DispatchStudy(ctx context.Context, data types.DispatchStudyRequest) (types.DispatchStudyResponse, error) {
	return service.ProcessingDispatcherInterface.DispatchStudy(ctx, data)
}

// CreateAutomaticStudyProcessingRun freezes a study plan or reuses its active automatic run.
func (service *InferenceCommandService) CreateAutomaticStudyProcessingRun(ctx context.Context, data types.CreateStudyProcessingRun) (types.CreateStudyProcessingRunResult, error) {
	return service.createStudyProcessingRun(ctx, data, entity.InferenceIngestionProcessingRunTriggerAuto)
}

// CreateManualStudyProcessingRun freezes a new manual plan when no run is active.
// The user must be able to read the study's results.
func (service *InferenceCommandService) CreateManualStudyProcessingRun(ctx context.Context, data types.CreateStudyProcessingRun) (types.CreateStudyProcessingRunResult, error) {
	tenantID, studyInstanceUID := strings.TrimSpace(data.TenantID), strings.TrimSpace(data.StudyInstanceUID)
	if tenantID == "" || studyInstanceUID == "" {
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}
	if err := requireStudyResultsVisible(ctx, service.ResultVisibility, tenantID, studyInstanceUID); err != nil {
		return types.CreateStudyProcessingRunResult{}, err
	}
	return service.createStudyProcessingRun(ctx, data, entity.InferenceIngestionProcessingRunTriggerManualReprocess)
}

type processingRunDispatchTarget struct {
	job       entity.InferenceIngestionJob
	candidate entity.InferenceIngestionCandidate
	requestID string
}

// RecalculateStudyProcessingRun calculates and persists one authoritative run aggregate.
func (service *InferenceCommandService) RecalculateStudyProcessingRun(ctx context.Context, data types.RecalculateStudyProcessingRun) (types.RecalculateStudyProcessingRunResult, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	processingRunID := strings.TrimSpace(data.ProcessingRunID)
	if tenantID == "" || processingRunID == "" {
		return types.RecalculateStudyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}

	for attempt := 0; attempt < processingRunAggregateUpdateAttempts; attempt++ {
		run, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(ctx, tenantID, processingRunID)
		if err != nil {
			return types.RecalculateStudyProcessingRunResult{}, err
		}
		hadStructuredAttention := len(run.AttentionReasons) > 0
		run.AttentionReasons = removeProcessingRunAttentionReasons(run.AttentionReasons, data.AttentionReasonCodesToRemove)
		if hadStructuredAttention && len(run.AttentionReasons) == 0 {
			run.AttentionRequired = false
		}
		run.AttentionReasons = append(run.AttentionReasons, data.AttentionReasonsToAdd...)
		executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, processingRunID)
		if err != nil {
			return types.RecalculateStudyProcessingRunResult{}, err
		}

		aggregate := entity.AggregateInferenceIngestionProcessingRun(entity.InferenceIngestionProcessingRunAggregationInput{
			Run: run, Executions: executions, WholeRunCancelled: data.WholeRunCancelled,
		})
		updated, err := service.InferenceProcessingRunRepositoryInterface.UpdateProcessingRunAggregate(ctx, repositoryTypes.UpdateInferenceIngestionProcessingRunAggregate{
			ID:                run.ID,
			TenantID:          tenantID,
			ExpectedVersion:   run.Version,
			Phase:             aggregate.Phase,
			Outcome:           aggregate.Outcome,
			AttentionRequired: aggregate.AttentionRequired,
			AttentionReasons:  aggregate.AttentionReasons,
			StartedAt:         aggregate.StartedAt,
			CompletedAt:       aggregate.CompletedAt,
		})
		if err == nil {
			service.finalizeProcessingRunQuota(updated)
			return types.RecalculateStudyProcessingRunResult{Run: updated, Counts: aggregate.Counts}, nil
		}
		if err.Error() != apiError.DuplicateRecord {
			return types.RecalculateStudyProcessingRunResult{}, err
		}
	}

	return types.RecalculateStudyProcessingRunResult{}, errors.New(apiError.DuplicateRecord)
}

func (service *InferenceCommandService) createStudyProcessingRun(ctx context.Context, data types.CreateStudyProcessingRun, trigger entity.InferenceIngestionProcessingRunTrigger) (types.CreateStudyProcessingRunResult, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	if tenantID == "" || studyInstanceUID == "" {
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
	}

	activeRun, activeErr := service.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(ctx, tenantID, studyInstanceUID)
	if activeErr == nil {
		if trigger != entity.InferenceIngestionProcessingRunTriggerAuto {
			return types.CreateStudyProcessingRunResult{}, errors.New(apiError.DuplicateRecord)
		}
		executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, activeRun.ID)
		if err != nil {
			return types.CreateStudyProcessingRunResult{}, err
		}
		return types.CreateStudyProcessingRunResult{Run: activeRun, Executions: executions, Created: false}, nil
	}
	if activeErr.Error() != apiError.MissingRecord {
		return types.CreateStudyProcessingRunResult{}, activeErr
	}

	if trigger == entity.InferenceIngestionProcessingRunTriggerAuto {
		// A user cancellation is respected: the study's remaining candidates
		// still become stable and retrieved, but they must not start a new
		// automatic run that would re-create the cancelled executions.
		latestRun, latestErr := service.InferenceProcessingRunRepositoryInterface.SelectLatestStudyWideProcessingRun(ctx, tenantID, studyInstanceUID)
		if latestErr == nil && latestRun.IsUserCancelled() {
			return types.CreateStudyProcessingRunResult{}, errAutomaticProcessingSuppressedByCancellation
		}
		if latestErr != nil && latestErr.Error() != apiError.MissingRecord {
			return types.CreateStudyProcessingRunResult{}, latestErr
		}
	}

	candidates, err := service.InferenceQueryRepositoryInterface.ListInferenceIngestionCandidates(repositoryTypes.ListInferenceIngestionCandidates{
		TenantID:         tenantID,
		StudyInstanceUID: &studyInstanceUID,
	})
	if trigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		if err != nil && err.Error() == apiError.MissingRecord || err == nil && len(candidates) == 0 {
			candidates, err = service.bootstrapManualStudyCandidates(ctx, tenantID, studyInstanceUID)
		} else if err == nil {
			candidates, err = service.reconcileExistingManualStudyCandidates(ctx, tenantID, studyInstanceUID, candidates)
		}
	}
	if err != nil {
		return types.CreateStudyProcessingRunResult{}, err
	}

	expected := make([]repositoryTypes.CreateInferenceIngestionProcessingExecution, 0, len(candidates))
	dispatchTargets := make([]processingRunDispatchTarget, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	var retired *ModelRetiredError
	for _, candidate := range candidates {
		if candidate.Status == entity.InferenceIngestionCandidateStatusDisappeared {
			continue
		}
		if candidate.TenantID != tenantID || strings.TrimSpace(candidate.StudyInstanceUID) != studyInstanceUID {
			return types.CreateStudyProcessingRunResult{}, errors.New(apiError.DatabaseError)
		}

		job, jobErr := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(candidate.IngestionJobID)
		if jobErr != nil {
			return types.CreateStudyProcessingRunResult{}, jobErr
		}
		if job.TenantID != tenantID {
			return types.CreateStudyProcessingRunResult{}, errors.New(apiError.DatabaseError)
		}
		if trigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess &&
			job.Status != entity.InferenceIngestionJobStatusRunning {
			continue
		}

		if strings.TrimSpace(job.DICOMModality) == viewerIngestionJobSource {
			// A model run once from the viewer is not part of the site's
			// study-wide plan. Including it left automatic runs waiting forever
			// on a model that no ingestion job dispatches.
			continue
		}

		modelName := strings.TrimSpace(job.ModelName)
		if modelName == "" {
			return types.CreateStudyProcessingRunResult{}, errors.New(apiError.DatabaseError)
		}
		if refusal := RetiredModel(modelName); refusal != nil {
			retired = refusal // the run is made of the exam's other models
			continue
		}
		key := candidate.ID + "\x00" + modelName
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}

		executionID := generateID()
		plannedModality := canonicalStudyServiceModality(job.DICOMModality)
		if strings.EqualFold(strings.TrimSpace(job.DICOMModality), "PACS_QUERY") {
			plannedModality, jobErr = resolveDispatchModality(job, candidate)
			if jobErr != nil {
				return types.CreateStudyProcessingRunResult{}, jobErr
			}
		}
		expected = append(expected, repositoryTypes.CreateInferenceIngestionProcessingExecution{
			ID:           executionID,
			CandidateID:  candidate.ID,
			ModelName:    modelName,
			ModelVersion: nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:     nonEmptyStringPointer(plannedModality),
			// Nil while runs on a partial exam are off.
			ExamCoverage: examCoverageAtBirth(),
		})
		dispatchTargets = append(dispatchTargets, processingRunDispatchTarget{
			job: job, candidate: candidate, requestID: executionID,
		})
	}
	if len(expected) == 0 {
		if retired != nil {
			return types.CreateStudyProcessingRunResult{}, retired
		}
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.MissingRecord)
	}

	// The models start now only on a complete exam (exam_completeness_gate.go).
	// Any other exam is queued for the retrieval worker, which retrieves what
	// is missing, or looks again later, and starts them once it is complete.
	// The exam is compared with the modality of every ingestion job it runs
	// under. The local store or the database failing is an error, as before.
	manualStudyIsLocal := false
	var manualDecision examDecision
	if trigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		query := examQuery{tenantID: tenantID, studyInstanceUID: studyInstanceUID, uploadStandsAlone: true}
		for _, target := range dispatchTargets {
			if source := examSource(target.job); source != "" && !slices.Contains(query.sources, source) {
				query.sources = append(query.sources, source)
			}
		}
		orthancProvider.DropWaitingFollowUps(studyInstanceUID) // follow_up_moves.go
		// An upload whose last request just ended is waited for, a few
		// seconds, instead of queued for the worker's next pass.
		decision, _, gateErr := service.settledExamCompleteness(ctx, query)
		if gateErr != nil {
			return types.CreateStudyProcessingRunResult{}, fmt.Errorf("cannot verify local study before manual reprocess: %w", gateErr)
		}
		manualStudyIsLocal = decision.Complete
		manualDecision = decision
		if !decision.Complete && decision.Reason != examNotStored {
			log.Printf("[Manual reprocess] exam not complete; queued for retrieval study=%s reason=%s",
				logredact.UID(studyInstanceUID), decision.Reason)
		}
	}

	slices.SortFunc(expected, func(left, right repositoryTypes.CreateInferenceIngestionProcessingExecution) int {
		leftKey := left.ModelName + "\x00" + left.CandidateID
		rightKey := right.ModelName + "\x00" + right.CandidateID
		return strings.Compare(leftKey, rightKey)
	})
	runID := generateID()
	var quotaReservation *types.InferenceQuotaReservation
	var requestedByUserID *string
	if trigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		if data.UserID == nil || strings.TrimSpace(*data.UserID) == "" {
			return types.CreateStudyProcessingRunResult{}, errors.New(apiError.InvalidPayload)
		}
		if service.InferenceQuotaManagerInterface == nil {
			ObserveInferenceQuotaEvent("unavailable")
			return types.CreateStudyProcessingRunResult{}, errors.New(apiError.InferenceQuotaUnavailable)
		}
		userID := strings.TrimSpace(*data.UserID)
		requestedByUserID = &userID
		// Manual reprocess is queued work: study-service's per-model queues
		// bound capacity, so it is not held to the interactive concurrency cap.
		quotaReservation = &types.InferenceQuotaReservation{
			TenantID: tenantID, UserID: userID, ReservationID: runID, Units: 1,
			Kind: types.InferenceQuotaReservationQueued,
		}
		if _, err := service.InferenceQuotaManagerInterface.Reserve(ctx, *quotaReservation); err != nil {
			return types.CreateStudyProcessingRunResult{}, err
		}
	}

	result, err := service.InferenceProcessingRunRepositoryInterface.CreateProcessingRunPlan(ctx, repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		Run: repositoryTypes.CreateInferenceIngestionProcessingRun{
			ID:                runID,
			TenantID:          tenantID,
			StudyInstanceUID:  studyInstanceUID,
			RunTrigger:        trigger,
			Phase:             entity.InferenceIngestionProcessingRunPhaseQueued,
			RequestedByUserID: requestedByUserID,
			RunOrigin:         data.RunOrigin,
		},
		Executions:   expected,
		FirstRunOnly: data.FirstRunOnly,
	})
	if err != nil {
		service.finishInferenceQuotaReservation(quotaReservation, true)
		return types.CreateStudyProcessingRunResult{}, err
	}
	if trigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		for _, target := range dispatchTargets {
			if manualStudyIsLocal {
				if target.candidate.Status != entity.InferenceIngestionCandidateStatusRetrieved {
					if stateErr := service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(
						repositoryTypes.UpdateCandidateRetrievalState{
							ID: target.candidate.ID, LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeLocal)),
							// Kept on the record when the exam was accepted
							// without PACS image counts to verify it.
							LastRetrievalErrorDetails: examRetrievalDetails(manualDecision, nil),
						},
					); stateErr != nil {
						log.Printf("[Manual reprocess] cannot reconcile local candidate state candidate_id=%s processing_run_id=%s err=%v",
							target.candidate.ID, result.Run.ID, stateErr)
					}
				}
				service.scheduleStudyServiceDispatchWithRequestID(
					target.job,
					target.candidate,
					result.Run.ID,
					target.requestID,
					target.requestID,
					types.DispatchStudyIntentManualReprocess,
				)
				continue
			}

			if queueErr := service.InferenceCommandRepositoryInterface.MarkCandidateRetrievalQueued(target.candidate.ID); queueErr != nil {
				retrievalErr := fmt.Errorf("PACS retrieval could not be queued: %w", queueErr)
				log.Printf("[Manual reprocess] cannot queue missing local candidate candidate_id=%s processing_run_id=%s err=%v",
					target.candidate.ID, result.Run.ID, queueErr)
				service.recordManualRetrievalFailure(ctx, target.job, target.candidate, retrievalErr)
				continue
			}
			log.Printf("[Manual reprocess] queued missing local study for PACS retrieval candidate_id=%s processing_run_id=%s study_instance_uid=%s",
				target.candidate.ID, result.Run.ID, target.candidate.StudyInstanceUID)
		}
	}

	return types.CreateStudyProcessingRunResult{
		Run: result.Run, Executions: result.Executions, Created: result.Created,
	}, nil
}

func (service *InferenceCommandService) finalizeProcessingRunQuota(run entity.InferenceIngestionProcessingRun) {
	if run.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal || run.RequestedByUserID == nil {
		return
	}
	userID := strings.TrimSpace(*run.RequestedByUserID)
	if userID == "" {
		return
	}
	// A run that never started computing is refunded when its dispatch or
	// retrieval failed, or when the user cancelled it.
	refund := run.StartedAt == nil && (run.IsUserCancelled() || hasProcessingRunAttentionReason(
		run.AttentionReasons, entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	) || hasProcessingRunAttentionReason(
		run.AttentionReasons, entity.InferenceIngestionProcessingRunAttentionRetrievalFailed,
	))
	// Processing runs are only reserved as queued work (manual reprocess and
	// viewer runs). Release/Refund locate the reservation by ID in either
	// active set, so Kind here is informational.
	service.finishInferenceQuotaReservation(&types.InferenceQuotaReservation{
		TenantID: run.TenantID, UserID: userID, ReservationID: run.ID, Units: 1,
		Kind: types.InferenceQuotaReservationQueued,
	}, refund)
}

func hasProcessingRunAttentionReason(reasons entity.InferenceIngestionProcessingRunAttentionReasons, code string) bool {
	for _, reason := range reasons {
		if reason.Code == code {
			return true
		}
	}
	return false
}

// HandleStudyServiceProcessingCallback persists a study-service processing callback.
func (service *InferenceCommandService) HandleStudyServiceProcessingCallback(ctx context.Context, data types.HandleStudyServiceProcessingCallback) (types.HandleStudyServiceProcessingCallbackResult, error) {
	candidate, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionCandidateByID(data.CandidateID)
	if err != nil {
		return types.HandleStudyServiceProcessingCallbackResult{}, err
	}

	if strings.TrimSpace(candidate.ID) != strings.TrimSpace(data.CandidateID) ||
		callbackValueMismatch(data.PayloadCandidateID, candidate.ID) ||
		callbackValueMismatch(data.TenantID, candidate.TenantID) ||
		callbackValueMismatch(data.IngestionJobID, candidate.IngestionJobID) ||
		strings.TrimSpace(candidate.StudyInstanceUID) != strings.TrimSpace(data.StudyInstanceUID) {
		return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
	}

	status, ok := entity.ParseInferenceIngestionProcessingJobStatus(data.Status)
	if !ok {
		return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
	}

	modelName := strings.TrimSpace(data.ModelName)
	modelVersion := nonEmptyStringPointer(strings.TrimSpace(data.ModelVersion))
	modality := nonEmptyStringPointer(strings.TrimSpace(data.Modality))
	studyServiceJobID := nonEmptyStringPointer(strings.TrimSpace(data.StudyServiceJobID))
	errorMessage := trimmedPointer(data.ErrorMessage)
	eventID := strings.TrimSpace(data.EventID)
	hasEventID := eventID != ""
	hasEventSequence := data.Sequence != nil
	if hasEventID != hasEventSequence || (hasEventSequence && *data.Sequence <= 0) {
		return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
	}
	orderedEvent := hasEventID && hasEventSequence
	lastEventID := nonEmptyStringPointer(eventID)

	callbackPhase := strings.TrimSpace(data.RunPhase)
	if callbackPhase != "" && !types.ValidRunPhaseToken(callbackPhase) {
		return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
	}
	processingRunID := strings.TrimSpace(data.ProcessingRunID)
	// A job of another procedure phase that has no run here is not the
	// model's execution for the exam: its callback neither creates a run or
	// an execution nor moves the diagnostic one.
	if processingRunID == "" && callbackPhase != "" && callbackPhase != entity.DiagnosticProcedurePhase {
		return types.HandleStudyServiceProcessingCallbackResult{Outcome: "ignored"}, nil
	}
	if processingRunID == "" && strings.TrimSpace(data.RetryOfJobID) != "" {
		if processingRunID, err = service.openSkipRetryRun(ctx, candidate, status, data); err != nil {
			return types.HandleStudyServiceProcessingCallbackResult{}, err
		}
		if processingRunID == "" {
			return types.HandleStudyServiceProcessingCallbackResult{Outcome: "ignored"}, nil
		}
	}
	if service.RequireProcessingRunID && processingRunID == "" {
		return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
	}
	manualProcessingRun := false
	var existing entity.InferenceIngestionProcessingJob
	if processingRunID != "" {
		run, runErr := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(
			ctx, candidate.TenantID, processingRunID,
		)
		if runErr != nil {
			if runErr.Error() == apiError.MissingRecord {
				return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
			}
			return types.HandleStudyServiceProcessingCallbackResult{}, runErr
		}
		if strings.TrimSpace(run.ID) != processingRunID ||
			strings.TrimSpace(run.TenantID) != strings.TrimSpace(candidate.TenantID) ||
			strings.TrimSpace(run.StudyInstanceUID) != strings.TrimSpace(candidate.StudyInstanceUID) {
			return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
		}
		manualProcessingRun = run.RunTrigger.IsUserRequested()

		existing, err = service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
			ctx, candidate.TenantID, processingRunID, candidate.ID, modelName,
		)
		// A model renamed in study-service (EchoAlign) calls back with its new
		// name: find the execution by the study-service job that ran it and
		// keep the name the execution was created with.
		if err != nil && err.Error() == apiError.MissingRecord && studyServiceJobID != nil {
			if finder, ok := service.InferenceProcessingRunRepositoryInterface.(executionByStudyServiceJobFinder); ok {
				byJob, findErr := finder.SelectProcessingRunExecutionByStudyServiceJob(
					ctx, candidate.TenantID, processingRunID, candidate.ID, *studyServiceJobID,
				)
				if findErr == nil {
					log.Printf("[Ingestion callback] execution matched by study-service job: callback model name differs from %q", byJob.ModelName)
					existing, err, modelName = byJob, nil, strings.TrimSpace(byJob.ModelName)
				}
			}
		}
	} else {
		existing, err = service.InferenceQueryRepositoryInterface.SelectInferenceIngestionProcessingJobByCandidateModel(candidate.ID, modelName)
	}
	if err == nil && callbackPhase != "" && callbackPhase != repositoryTypes.ExecutionProcedurePhase(existing.ProcedurePhase) {
		// The phase stored when the run was dispatched is the one kept: every
		// reader already decided on it. No identifier in the log.
		log.Printf("[Ingestion callback] the procedure phase of the callback differs from the one stored at dispatch: the stored one is kept")
	}
	if err != nil {
		if processingRunID != "" {
			if err.Error() == apiError.MissingRecord {
				return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
			}
			return types.HandleStudyServiceProcessingCallbackResult{}, err
		}
		if err.Error() != apiError.MissingRecord {
			return types.HandleStudyServiceProcessingCallbackResult{}, err
		}

		err = service.InferenceCommandRepositoryInterface.InsertInferenceIngestionProcessingJob(repositoryTypes.AddInferenceIngestionProcessingJob{
			ID:                generateID(),
			CandidateID:       candidate.ID,
			TenantID:          candidate.TenantID,
			ModelName:         modelName,
			ModelVersion:      modelVersion,
			Modality:          modality,
			Status:            status,
			StudyServiceJobID: studyServiceJobID,
			ErrorMessage:      errorMessage,
			LastEventID:       lastEventID,
			LastEventSequence: data.Sequence,
			StartedAt:         data.StartedAt,
			CompletedAt:       data.CompletedAt,
		})
		if err != nil {
			return types.HandleStudyServiceProcessingCallbackResult{}, err
		}

		return types.HandleStudyServiceProcessingCallbackResult{Outcome: "applied"}, nil
	}

	if manualProcessingRun {
		incomingExecutionID := strings.TrimSpace(data.ProcessingExecutionID)
		expectedExecutionID := strings.TrimSpace(existing.ID)
		// Pre-contract manual jobs have no downstream execution ID. Preserve their
		// callback path only after Go has bound the expected downstream job, but fail
		// closed whenever the new correlation is supplied.
		if incomingExecutionID != "" && (expectedExecutionID == "" || incomingExecutionID != expectedExecutionID) {
			return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
		}
		if incomingExecutionID == "" && trimmedPointerValue(existing.StudyServiceJobID) == "" {
			return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
		}
	}

	if processingRunID != "" && !processingCallbackMatchesExecution(
		existing,
		candidate,
		processingRunID,
		modelName,
		strings.TrimSpace(data.ModelVersion),
		strings.TrimSpace(data.Modality),
		strings.TrimSpace(data.StudyServiceJobID),
	) {
		return types.HandleStudyServiceProcessingCallbackResult{}, errors.New(apiError.InvalidPayload)
	}

	if orderedEvent {
		if existing.LastEventID != nil && strings.TrimSpace(*existing.LastEventID) == eventID {
			return types.HandleStudyServiceProcessingCallbackResult{Outcome: "replayed"}, nil
		}
		if existing.LastEventSequence != nil && *data.Sequence <= *existing.LastEventSequence {
			return types.HandleStudyServiceProcessingCallbackResult{Outcome: "ignored"}, nil
		}
	}

	if !existing.Status.CanTransitionTo(status) {
		log.Printf("[Ingestion callback] ignoring out-of-order callback candidate_id=%s model_name=%s request_id=%s current_status=%s incoming_status=%s",
			candidate.ID,
			modelName,
			strings.TrimSpace(data.RequestID),
			existing.Status,
			status,
		)
		return types.HandleStudyServiceProcessingCallbackResult{Outcome: "ignored"}, nil
	}

	// A callback without a run ID (legacy) goes through the same transition, on
	// whatever run the execution it found belongs to.
	executionRunID := processingRunID
	if executionRunID == "" {
		executionRunID = trimmedPointerValue(existing.ProcessingRunID)
	}
	transition, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
		ctx,
		repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID:          candidate.TenantID,
			ProcessingRunID:   executionRunID,
			ExecutionID:       existing.ID,
			CandidateID:       candidate.ID,
			ModelName:         modelName,
			Status:            status,
			ModelVersion:      modelVersion,
			Modality:          modality,
			StudyServiceJobID: studyServiceJobID,
			ErrorMessage:      errorMessage,
			SkipReason:        data.SkipReason,
			EventID:           lastEventID,
			EventSequence:     data.Sequence,
			StartedAt:         data.StartedAt,
			CompletedAt:       data.CompletedAt,
		},
	)
	if err != nil {
		return types.HandleStudyServiceProcessingCallbackResult{}, err
	}
	if transition.Changed && executionRunID != "" {
		service.publishCommittedWorklistNotification(ctx, transition)
	}
	return types.HandleStudyServiceProcessingCallbackResult{Outcome: transition.Outcome}, nil
}

func (service *InferenceCommandService) publishCommittedWorklistNotification(
	ctx context.Context,
	transition repositoryTypes.ApplyInferenceIngestionProcessingTransitionResult,
) {
	ObserveProcessingRunTransition(transition.Run, transition.Execution, transition.Outcome)
	service.finalizeProcessingRunQuota(transition.Run)
	processingOutcome := "none"
	if transition.Run.Outcome != nil {
		processingOutcome = string(*transition.Run.Outcome)
	}
	log.Printf(
		"[Processing run transition] run_id=%s version=%d phase=%s outcome=%s attention_required=%t execution_status=%s transition=%s",
		transition.Run.ID,
		transition.Run.Version,
		transition.Run.Phase,
		processingOutcome,
		transition.Run.AttentionRequired,
		transition.Execution.Status,
		transition.Outcome,
	)
	if service.WorklistNotificationPublisherInterface == nil {
		return
	}
	// The worklist shows the diagnostic status of a study, and its live events
	// carry no phase: the run of another procedure phase is not announced
	// there (it would replace the study's status until the next reload).
	if !transition.Execution.Diagnostic() {
		return
	}
	attentionReasons := transition.Run.AttentionReasons
	if attentionReasons == nil {
		attentionReasons = entity.InferenceIngestionProcessingRunAttentionReasons{}
	}
	notification := types.WorklistNotification{
		Type:              types.WorklistNotificationTypeStudyStatusUpdated,
		TenantID:          transition.Run.TenantID,
		StudyInstanceUID:  transition.Run.StudyInstanceUID,
		RunID:             transition.Run.ID,
		RunNumber:         transition.Run.RunNumber,
		Trigger:           transition.Run.RunTrigger,
		Phase:             transition.Run.Phase,
		Outcome:           transition.Run.Outcome,
		OutcomeRank:       entity.ProcessingRunOutcomeRank(transition.Run.Phase, transition.Run.Outcome),
		AttentionRequired: transition.Run.AttentionRequired,
		AttentionReasons:  attentionReasons,
		ExpectedModels:    transition.Counts.Expected,
		PendingModels:     transition.Counts.Pending,
		QueuedModels:      transition.Counts.Queued,
		RunningModels:     transition.Counts.Running,
		CompletedModels:   transition.Counts.Completed,
		FailedModels:      transition.Counts.Failed,
		SkippedModels:     transition.Counts.Skipped,
		CancelledModels:   transition.Counts.Cancelled,
		ActiveModels:      transition.Counts.Active,
		Version:           transition.Run.Version,
		StartedAt:         transition.Run.StartedAt,
		CompletedAt:       transition.Run.CompletedAt,
		UpdatedAt:         transition.Run.UpdatedAt,
		ExecutionID:       transition.Execution.ID,
		ModelName:         transition.Execution.ModelName,
		Status:            transition.Execution.Status,
		Audience:          service.resolveWorklistNotificationAudience(ctx, transition.Run),
	}
	// What the work list row then shows is said with it: a result that is
	// not one on the whole exam is provisional (partial_exam.go).
	notification.ExamCoverage = worklistExamCoverage(transition.Run, transition.Execution)
	if onAPartOfTheExam(transition.Run, transition.Execution) {
		publish, notify := service.partialRunIsAnnounced(ctx, transition)
		if !publish {
			return
		}
		if !notify {
			// The model was not started on the partial exam, and will be on
			// a fuller one: the status goes out, nobody is notified.
			notification.Audience = types.WorklistNotificationAudience{Resolved: true}
		}
	}
	if err := service.PublishWorklistNotification(ctx, notification); err != nil {
		log.Printf(
			"[Ingestion callback] worklist notification publish failed run_id=%s version=%d err=%v",
			transition.Run.ID,
			transition.Run.Version,
			err,
		)
	}
}

func callbackValueMismatch(incoming, expected string) bool {
	incoming = strings.TrimSpace(incoming)
	return incoming != "" && incoming != strings.TrimSpace(expected)
}

func callbackPointerMismatch(incoming string, expected *string) bool {
	if expected == nil || strings.TrimSpace(*expected) == "" {
		return false
	}
	return strings.TrimSpace(incoming) != strings.TrimSpace(*expected)
}

// executionByStudyServiceJobFinder finds a run's execution by its
// study-service job.
type executionByStudyServiceJobFinder interface {
	SelectProcessingRunExecutionByStudyServiceJob(ctx context.Context, tenantID, processingRunID, candidateID, studyServiceJobID string) (entity.InferenceIngestionProcessingJob, error)
}

func processingCallbackMatchesExecution(
	execution entity.InferenceIngestionProcessingJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	modelName string,
	modelVersion string,
	modality string,
	studyServiceJobID string,
) bool {
	if execution.ProcessingRunID == nil || strings.TrimSpace(*execution.ProcessingRunID) != processingRunID {
		return false
	}
	if strings.TrimSpace(execution.CandidateID) != strings.TrimSpace(candidate.ID) ||
		strings.TrimSpace(execution.TenantID) != strings.TrimSpace(candidate.TenantID) ||
		strings.TrimSpace(execution.ModelName) != modelName {
		return false
	}
	return !callbackPointerMismatch(modelVersion, execution.ModelVersion) &&
		!callbackModalityMismatch(modality, execution.Modality) &&
		!callbackPointerMismatch(studyServiceJobID, execution.StudyServiceJobID)
}

// normalizeRegistrationImage accepts an image from any of the comma-separated
// namespaces (default modelupgrade.DefaultAllowedImageNamespace), pinned by a
// semantic-version tag or a sha256 digest, and returns the normalized
// reference that is pulled, run and stored.
func normalizeRegistrationImage(dockerImage, namespaces string) (string, error) {
	var lastErr error
	for _, namespace := range strings.Split(namespaces, ",") {
		namespace = strings.TrimSpace(namespace)
		if namespace == "" {
			continue
		}
		image, err := modelupgrade.NormalizeAllowedImageReference(dockerImage, "", namespace)
		if err == nil {
			return image, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		return modelupgrade.NormalizeAllowedImageReference(dockerImage, "", modelupgrade.DefaultAllowedImageNamespace)
	}
	return "", lastErr
}

var registrationContainerName = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9_-]{0,61}[A-Za-z0-9])?$`)

// inet_aton reads a lone decimal or hexadecimal number as an IPv4 address.
var numericAddressName = regexp.MustCompile(`^(?:[0-9]+|0[xX][0-9A-Fa-f]*)$`)

// validRegistrationContainerName accepts one DNS label that no resolver reads
// as an IP address, since the name becomes the model's container hostname.
func validRegistrationContainerName(name string) bool {
	return registrationContainerName.MatchString(name) && !numericAddressName.MatchString(name)
}

// AddInferenceModel adds an inference model
func (service *InferenceCommandService) AddInferenceModel(ctx context.Context, data types.AddInferenceModel) error {
	if !validRegistrationContainerName(data.Name) {
		return errors.New(apiError.InvalidPayload)
	}
	image, err := normalizeRegistrationImage(data.DockerImage, service.AllowedImageNamespace)
	if err != nil {
		return errors.New(apiError.InvalidPayload)
	}

	// pull docker image
	err = service.DockerSDKInterface.PullImage(ctx, image)
	if err != nil {
		return errors.New(apiError.DockerError)
	}

	// create container
	containerID, err := service.DockerSDKInterface.CreateContainer(ctx, dockerTypes.CreateContainer{
		Name:  data.Name,
		Image: image,
	})
	if err != nil {
		return errors.New(apiError.DockerError)
	}

	// start the new container (not a manual lifecycle control, so it does
	// not wait for running deployments)
	err = service.DockerSDKInterface.StartContainer(ctx, containerID)
	if err != nil {
		return errors.New(apiError.DockerError)
	}

	// TODO: check and compare output mode if supported

	// generate ID
	ID := generateID()

	err = service.InferenceCommandRepositoryInterface.InsertInferenceModel(ctx, repositoryTypes.AddInferenceModel{
		ID:                  ID,
		TenantID:            data.TenantID,
		ContainerID:         containerID,
		Name:                data.Name,
		DockerImage:         image,
		Envs:                []string{},
		DisallowedDICOMTags: []string{}, // initialize empty list
		OutputMode:          data.OutputMode,
	})
	if err != nil {
		return err
	}

	return nil
}

// PublishInferenceModelVersion adds a digest-pinned artifact to the global
// catalog. The repository makes retries idempotent and rejects mutations.
func (service *InferenceCommandService) PublishInferenceModelVersion(
	ctx context.Context,
	version entity.InferenceModelVersion,
) (entity.InferenceModelVersion, error) {
	if service.InferenceModelVersionRepositoryInterface == nil {
		return entity.InferenceModelVersion{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	version.Normalize()
	if err := version.Validate(); err != nil || version.Status == entity.InferenceModelVersionRevoked {
		return entity.InferenceModelVersion{}, errors.New(apiError.InvalidPayload)
	}
	return service.InferenceModelVersionRepositoryInterface.PublishInferenceModelVersion(ctx, version)
}

// DeployInferenceModelVersion creates a durable asynchronous operation for one
// administrator-selected catalog artifact. Selecting an older version follows
// the same path and is therefore the manual rollback operation.
func (service *InferenceCommandService) DeployInferenceModelVersion(
	ctx context.Context,
	data types.DeployInferenceModelVersion,
) (types.DeployInferenceModelVersionResult, error) {
	if service.ModelDeploymentOperations == nil || service.InferenceModelVersionRepositoryInterface == nil ||
		service.InferenceQueryRepositoryInterface == nil {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.VersionID = strings.TrimSpace(data.VersionID)
	data.ActorUserID = strings.TrimSpace(data.ActorUserID)
	if data.TenantID == "" || data.ModelID == "" || data.VersionID == "" || data.ActorUserID == "" {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.InvalidPayload)
	}
	registered, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, data.ModelID)
	if err != nil {
		return types.DeployInferenceModelVersionResult{}, err
	}
	if registered.TenantID != data.TenantID {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.MissingRecord)
	}
	if data.ExpectedContainerID != "" && registered.ContainerID != data.ExpectedContainerID {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.InferenceUpgradeConflict)
	}
	version, err := service.InferenceModelVersionRepositoryInterface.SelectInferenceModelVersion(ctx, data.VersionID)
	if err != nil {
		return types.DeployInferenceModelVersionResult{}, err
	}
	version.Normalize()
	// A move does not deploy the catalog version, so a version that was
	// withdrawn since must not keep the model from being moved.
	if err = version.Validate(); err != nil || version.ID != data.VersionID ||
		(version.Status != entity.InferenceModelVersionAvailable && !data.KeepRunningImage) {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.InvalidPayload)
	}
	source := entity.InferenceModelDeployment{}
	if registered.Deployment != nil {
		source = *registered.Deployment
	}
	if strings.TrimSpace(source.ContainerID) == "" {
		source.ContainerID = strings.TrimSpace(registered.ContainerID)
	}
	if strings.TrimSpace(source.ImageReference) == "" {
		source.ImageReference = strings.TrimSpace(registered.DockerImage)
	}
	operation, err := service.ModelDeploymentOperations.Start(ctx, modelupgrade.StartDeploymentOperation{
		TenantID: data.TenantID, ModelID: data.ModelID, ActorUserID: data.ActorUserID,
		Source: source, Target: version, TargetGPUUUID: data.TargetGPUUUID,
		KeepRunningImage: data.KeepRunningImage, Automatic: data.Automatic,
	})
	if err != nil {
		return types.DeployInferenceModelVersionResult{}, err
	}
	return types.DeployInferenceModelVersionResult{Operation: operation}, nil
}

func (service *InferenceCommandService) GetInferenceModelDeploymentOperation(
	ctx context.Context,
	data types.GetInferenceModelDeploymentOperation,
) (entity.InferenceModelDeploymentOperation, error) {
	if service.ModelDeploymentOperations == nil {
		return entity.InferenceModelDeploymentOperation{}, errors.New(apiError.InferenceUpgradeUnavailable)
	}
	return service.ModelDeploymentOperations.Get(ctx, data.TenantID, data.ModelID, data.DeploymentID)
}

// AddOnboardingModelQuestionnaireAnswers adds an onboarding model questionnaire answers
func (service *InferenceCommandService) AddOnboardingModelQuestionnaireAnswers(ctx context.Context, data types.AddOnboardingModelQuestionnaireAnswer) error {
	// add onboarding model questionnaire answer
	for _, answer := range data.OnboardingModelQuestionnaireAnswers {
		err := service.InferenceCommandRepositoryInterface.InsertOnboardingModelQuestionnaireAnswer(ctx, repositoryTypes.AddOnboardingModelQuestionnaireAnswer{
			ID:                     generateID(),
			TenantID:               data.TenantID,
			UserID:                 data.UserID,
			ModelID:                data.ModelID,
			QuestionnaireID:        answer.QuestionnaireID,
			QuestionnaireQuestion:  answer.QuestionnaireQuestion,
			QuestionnaireAnswerIDs: answer.QuestionnaireAnswerIDs,
			QuestionnaireAnswers:   answer.QuestionnaireAnswers,
		})
		if err != nil {
			return err
		}
	}

	return nil
}

// CreateInferenceIngestionJob creates a new inference ingestion job
func (service *InferenceCommandService) CreateInferenceIngestionJob(ctx context.Context, data types.CreateInferenceIngestionJob) error {
	jobConfig, err := normalizeIngestionJobConfig(data.StabilityMinutes, data.RecentWindowMinutes, data.MissingPollsThreshold, data.StudyTimeStart, data.StudyTimeEnd)
	if err != nil {
		return err
	}
	registration, err := service.selectIngestionRegistration(ctx, entity.InferenceIngestionJob{
		TenantID: data.TenantID, ModelID: data.ModelID, ContainerID: data.ContainerID, ModelVersion: data.ModelVersion,
	})
	if err != nil {
		return err
	}
	if strings.TrimSpace(registration.ID) == "" {
		return errors.New(apiError.MissingRecord)
	}

	err = service.InferenceCommandRepositoryInterface.InsertInferenceIngestionJob(repositoryTypes.CreateInferenceIngestionJob{
		ID:                     generateID(),
		TenantID:               data.TenantID,
		DICOMModality:          data.DICOMModality,
		ContainerID:            registration.ContainerID,
		ModelID:                registration.ID,
		ModelName:              data.ModelName,
		ModelVersion:           data.ModelVersion,
		Modalities:             data.Modalities,
		RecentWindowMinutes:    jobConfig.RecentWindowMinutes,
		StabilityMinutes:       jobConfig.StabilityMinutes,
		MissingPollsThreshold:  jobConfig.MissingPollsThreshold,
		StudyTimeStart:         jobConfig.StudyTimeStart,
		StudyTimeEnd:           jobConfig.StudyTimeEnd,
		ScheduleStartTimestamp: time.Unix(int64(data.ScheduleStartTimestamp), 0),
		ScheduleEndTimestamp:   time.Unix(int64(data.ScheduleEndTimestamp), 0),
		Status:                 entity.InferenceIngestionJobStatusRunning, // default: RUNNING
		CreatedByUserID:        optionalTrimmedString(data.CreatedByUserID),
		NotificationsEnabled:   data.NotificationsEnabled == nil || *data.NotificationsEnabled,
	})
	if err != nil {
		return err
	}

	return nil
}

// ExecuteInferenceIngestionRunner execute inference ingestion runner
func (service *InferenceCommandService) ExecuteInferenceIngestionRunner(ctx context.Context) error {
	/// step 1: get all inference ingestion jobs
	jobs, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(nil) // all tenant
	if err != nil && err.Error() != apiError.MissingRecord {
		return err
	}

	log.Printf("[Ingestion Service] found %d inference ingestion jobs", len(jobs))
	for _, job := range jobs {
		log.Printf("[Ingestion Service] job_id=%s tenant_id=%s dicom_modality=%s container_id=%s model_id=%s model_name=%s model_version=%s modalities=%v stability_minutes=%d recent_window_minutes=%d missing_polls_threshold=%d study_time_start=%s study_time_end=%s schedule_start_timestamp=%s schedule_end_timestamp=%s status=%s last_executed_at=%s created_at=%s updated_at=%s",
			job.ID,
			job.TenantID,
			job.DICOMModality,
			job.ContainerID,
			job.ModelID,
			job.ModelName,
			job.ModelVersion,
			[]string(job.Modalities),
			job.StabilityMinutes,
			job.RecentWindowMinutes,
			job.MissingPollsThreshold,
			nullableStringLogValue(job.StudyTimeStart),
			nullableStringLogValue(job.StudyTimeEnd),
			formatOptionalEasternTime(job.ScheduleStartTimestamp),
			formatOptionalEasternTime(job.ScheduleEndTimestamp),
			job.Status,
			nullableTimeLogValue(job.LastExecutedAt),
			formatEasternTime(job.CreatedAt),
			formatEasternTime(job.UpdatedAt),
		)
	}

	/// step 2: process each ingestion job sequentially
	runnerNow := time.Now()
	cFindCache := map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse{}
	lateImages := newLateImageExams()
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if err := service.executeInferenceIngestionJob(ctx, job, runnerNow, cFindCache, lateImages); err != nil {
			return err
		}
	}
	service.fetchLateImages(ctx, lateImages, runnerNow)

	return nil
}

func (service *InferenceCommandService) executeInferenceIngestionJob(ctx context.Context, job entity.InferenceIngestionJob, jobNow time.Time, cFindCache map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse, lateImages *lateImageExams) error {
	if modelIsRetired(job.ModelName) {
		log.Printf("[Ingestion service] skipping job_id=%s reason=model_retired", job.ID)
		return nil // skip: no PACS query, no candidate, no retrieval
	}
	recentWindowMinutes := resolvedRecentWindowMinutes(job.RecentWindowMinutes)
	stabilityMinutes := resolvedStabilityMinutes(job.StabilityMinutes)
	missingPollsThreshold := int(resolvedMissingPollsThreshold(job.MissingPollsThreshold))
	log.Printf("[Ingestion service] evaluating job_id=%s now=%s resolved_stability_minutes=%d resolved_recent_window_minutes=%d resolved_missing_polls_threshold=%d",
		job.ID,
		formatEasternTime(jobNow),
		stabilityMinutes,
		recentWindowMinutes,
		missingPollsThreshold,
	)
	queryWindows, err := buildIngestionQueryWindows(jobNow, recentWindowMinutes, job.StudyTimeStart, job.StudyTimeEnd)
	log.Printf("[Ingestion service] built query windows job_id=%s query_windows=%v", job.ID, queryWindows)
	if err != nil {
		log.Printf("[Ingestion service] invalid job query window config job_id=%s err=%v", job.ID, err)
		return nil // skip
	}

	// if not running, skip
	if job.Status != entity.InferenceIngestionJobStatusRunning {
		log.Printf("[Ingestion service] skipping job_id=%s reason=job_not_running status=%s", job.ID, job.Status)
		return nil // skip
	}

	// if schedule start is set and not reached yet, skip
	if !isDisabledScheduleTimestamp(job.ScheduleStartTimestamp) && jobNow.Before(job.ScheduleStartTimestamp) {
		log.Printf("[Ingestion service] skipping job_id=%s reason=schedule_start_not_reached schedule_start_timestamp=%s now=%s",
			job.ID,
			formatEasternTime(job.ScheduleStartTimestamp),
			formatEasternTime(jobNow),
		)
		return nil // skip
	}

	// if schedule end is set and already passed, skip
	if !isDisabledScheduleTimestamp(job.ScheduleEndTimestamp) && jobNow.After(job.ScheduleEndTimestamp) {
		log.Printf("[Ingestion service] skipping job_id=%s reason=schedule_end_passed schedule_end_timestamp=%s now=%s",
			job.ID,
			formatEasternTime(job.ScheduleEndTimestamp),
			formatEasternTime(jobNow),
		)
		return nil // skip
	}

	existingCandidates, err := service.InferenceQueryRepositoryInterface.ListCandidatesByJob(job.ID)
	if err != nil && err.Error() != apiError.MissingRecord {
		log.Println("[Ingestion service] cannot list ingestion candidates:", err)
		return nil // skip
	}
	log.Printf("[Ingestion service] loaded existing candidates job_id=%s count=%d", job.ID, len(existingCandidates))

	existingCandidateMap := map[string]entity.InferenceIngestionCandidate{}
	for _, candidate := range existingCandidates {
		existingCandidateMap[candidate.StudyInstanceUID] = candidate
	}

	/// step 3: get studies by dicom modality (with filter) - Can have two query windows for midnight boundary
	studies, err := service.findIngestionStudiesWithCache(ctx, job, queryWindows, recentWindowMinutes, stabilityMinutes, missingPollsThreshold, cFindCache)
	if err != nil {
		log.Println("[Ingestion service] cannot pull studies:", err)
		return nil // skip
	}
	log.Printf("[Ingestion service] c-find unique studies job_id=%s count=%d", job.ID, len(studies))

	windowStart := jobNow.Add(-time.Duration(recentWindowMinutes) * time.Minute)
	filteredStudies, skippedStudies := filterStudiesByRecentWindow(studies, windowStart, jobNow)
	if skippedStudies > 0 {
		log.Printf("[Ingestion service] excluded studies outside recent window job_id=%s skipped=%d window_start=%s window_end=%s",
			job.ID,
			skippedStudies,
			formatEasternTime(windowStart),
			formatEasternTime(jobNow),
		)
	}
	studies = filteredStudies
	log.Printf("[Ingestion service] studies after local recent-window filter job_id=%s count=%d", job.ID, len(studies))

	seenStudyUIDs := map[string]struct{}{}
	for _, study := range studies {
		select {
		case <-ctx.Done():
			return nil // skip
		default:
		}

		seenStudyUIDs[study.StudyInstanceUID] = struct{}{}

		studyDate := nullableString(study.StudyDate)
		studyTime := nullableString(study.StudyTime)
		modalitiesInStudy := nullableString(study.ModalitiesInStudy)
		patientID := nullableString(study.PatientID)
		accessionNumber := nullableString(study.AccessionNumber)

		seriesCount, parseSeriesErr := parseNullableInt(study.NumberOfStudyRelatedSeries)
		if parseSeriesErr != nil {
			log.Printf("[Ingestion service] cannot parse series count for study %s: %v", study.StudyInstanceUID, parseSeriesErr)
		}

		instanceCount, parseInstanceErr := parseNullableInt(study.NumberOfStudyRelatedInstances)
		if parseInstanceErr != nil {
			log.Printf("[Ingestion service] cannot parse instance count for study %s: %v", study.StudyInstanceUID, parseInstanceErr)
		}

		priorCandidate, hasPriorCandidate := existingCandidateMap[study.StudyInstanceUID]
		// log.Printf("[Ingestion service] processing study job_id=%s study_instance_uid=%s study_date=%s study_time=%s modalities_in_study=%s series_count=%s instance_count=%s has_prior_candidate=%t prior_status=%s",
		// 	job.ID,
		// 	study.StudyInstanceUID,
		// 	nullableStringLogValue(studyDate),
		// 	nullableStringLogValue(studyTime),
		// 	nullableStringLogValue(modalitiesInStudy),
		// 	nullableIntLogValue(seriesCount),
		// 	nullableIntLogValue(instanceCount),
		// 	hasPriorCandidate,
		// 	candidateStatusLogValue(priorCandidate.Status, hasPriorCandidate),
		// )

		err = service.InferenceCommandRepositoryInterface.UpsertIngestionCandidate(repositoryTypes.UpsertIngestionCandidate{
			ID:                generateID(),
			TenantID:          job.TenantID,
			IngestionJobID:    job.ID,
			StudyInstanceUID:  study.StudyInstanceUID,
			StudyDate:         studyDate,
			StudyTime:         studyTime,
			ModalitiesInStudy: modalitiesInStudy,
			PatientID:         patientID,
			AccessionNumber:   accessionNumber,
			SeriesCount:       seriesCount,
			InstanceCount:     instanceCount,
		})
		if err != nil {
			log.Println("[Ingestion service] cannot upsert ingestion candidate:", err)
			continue
		}

		if hasPriorCandidate &&
			candidateCountsChanged(priorCandidate.SeriesCount, seriesCount, priorCandidate.InstanceCount, instanceCount) &&
			(shouldMarkCandidateGrowing(priorCandidate.Status) || emptyExamGotImages(priorCandidate, seriesCount, instanceCount)) {
			log.Printf("[Ingestion service] candidate growing job_id=%s candidate_id=%s study_instance_uid=%s previous_series_count=%s new_series_count=%s previous_instance_count=%s new_instance_count=%s previous_status=%s",
				job.ID,
				priorCandidate.ID,
				study.StudyInstanceUID,
				nullableIntLogValue(priorCandidate.SeriesCount),
				nullableIntLogValue(seriesCount),
				nullableIntLogValue(priorCandidate.InstanceCount),
				nullableIntLogValue(instanceCount),
				priorCandidate.Status,
			)
			err = service.InferenceCommandRepositoryInterface.UpdateCandidateStatus(priorCandidate.ID, entity.InferenceIngestionCandidateStatusGrowing)
			if err != nil {
				log.Println("[Ingestion service] cannot update ingestion candidate status to growing:", err)
			}
		}
	}

	// Find candidates that are missing from the current poll
	for _, candidate := range existingCandidates {
		if _, seen := seenStudyUIDs[candidate.StudyInstanceUID]; seen {
			continue
		}

		if !shouldTrackCandidateMissing(candidate.Status) {
			continue
		}

		err = service.InferenceCommandRepositoryInterface.IncrementCandidateMissingPolls(candidate.ID)
		if err != nil {
			log.Println("[Ingestion service] cannot increment ingestion candidate missing polls:", err)
			continue
		}
		log.Printf("[Ingestion service] candidate missing from current poll job_id=%s candidate_id=%s study_instance_uid=%s new_missing_polls=%d threshold=%d current_status=%s",
			job.ID,
			candidate.ID,
			candidate.StudyInstanceUID,
			candidate.MissingPolls+1,
			missingPollsThreshold,
			candidate.Status,
		)

		if candidate.MissingPolls+1 >= missingPollsThreshold {
			log.Printf("[Ingestion service] candidate disappeared job_id=%s candidate_id=%s study_instance_uid=%s missing_polls=%d threshold=%d",
				job.ID,
				candidate.ID,
				candidate.StudyInstanceUID,
				candidate.MissingPolls+1,
				missingPollsThreshold,
			)
			err = service.InferenceCommandRepositoryInterface.MarkCandidateDisappeared(candidate.ID)
			if err != nil {
				log.Println("[Ingestion service] cannot mark ingestion candidate disappeared:", err)
			}
		}
	}

	// Find candidates that are stable
	refreshedCandidates, err := service.InferenceQueryRepositoryInterface.ListCandidatesByJob(job.ID)
	if err != nil && err.Error() != apiError.MissingRecord {
		log.Println("[Ingestion service] cannot refresh ingestion candidates:", err)
		return nil // skip
	}

	stableBefore := jobNow.Add(-time.Duration(stabilityMinutes) * time.Minute)
	for _, candidate := range refreshedCandidates {
		if !shouldMarkCandidateStable(candidate.Status) {
			continue
		}

		if candidate.MissingPolls > 0 {
			continue
		}

		if candidate.LastChangedAt.After(stableBefore) {
			continue
		}

		log.Printf("[Ingestion service] candidate stable job_id=%s candidate_id=%s study_instance_uid=%s last_changed_at=%s stable_before=%s series_count=%s instance_count=%s previous_status=%s",
			job.ID,
			candidate.ID,
			candidate.StudyInstanceUID,
			formatEasternTime(candidate.LastChangedAt),
			formatEasternTime(stableBefore),
			nullableIntLogValue(candidate.SeriesCount),
			nullableIntLogValue(candidate.InstanceCount),
			candidate.Status,
		)
		err = service.InferenceCommandRepositoryInterface.UpdateCandidateStatus(candidate.ID, entity.InferenceIngestionCandidateStatusStable)
		if err != nil {
			log.Println("[Ingestion service] cannot update ingestion candidate status to stable:", err)
		}
	}

	readyCandidates, err := service.InferenceQueryRepositoryInterface.ListCandidatesReadyForRetrieval(job.ID, stableBefore)
	if err != nil && err.Error() != apiError.MissingRecord {
		log.Println("[Ingestion service] cannot list stable candidates ready for retrieval:", err)
		return nil // skip
	}
	log.Printf("[Ingestion service] ready candidates for retrieval job_id=%s count=%d stable_before=%s",
		job.ID,
		len(readyCandidates),
		formatEasternTime(stableBefore),
	)

	for _, candidate := range readyCandidates {
		service.finishOrQueueStableCandidate(ctx, job, candidate)
	}
	lateImages.add(job, refreshedCandidates, seenStudyUIDs, stableBefore)

	/// step 4: update job last execution time
	_ = service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobLastExecutedAt(job.ID)
	log.Printf("[Ingestion service] finished job_id=%s seen_studies=%d refreshed_candidates=%d ready_candidates=%d",
		job.ID,
		len(seenStudyUIDs),
		len(refreshedCandidates),
		len(readyCandidates),
	)

	return nil
}

// ExecuteInferenceIngestionRetrievalWorker retrieves studies that were queued by the ingestion runner.
func (service *InferenceCommandService) ExecuteInferenceIngestionRetrievalWorker(ctx context.Context) error {
	if err := service.requireManagedIngestionReady(); err != nil {
		return err
	}
	candidates, err := service.InferenceQueryRepositoryInterface.ListCandidatesQueuedForRetrieval()
	if err != nil {
		return err
	}

	log.Printf("[Ingestion retrieval worker] queued candidates count=%d", len(candidates))
	if examCompleteGateEnabled() {
		// A candidate that was left waiting is looked at again only after
		// its time: the workers take the oldest candidates that are ready.
		candidates = candidatesReadyForRetrieval(candidates, time.Now())
		if len(candidates) == 0 {
			return nil
		}
	}

	// The candidates of one exam are handled one after the other, in queue
	// order, by one worker: two of them never decide or retrieve at the same
	// time. Up to retrievalWorkers() exams are handled at once. Their moves
	// still pass through the background move slots of the Orthanc provider,
	// so the PACS sees no more transfers than before.
	workerCount := retrievalWorkers()
	var studies []string
	byStudy := map[string][]entity.InferenceIngestionCandidate{}
	for index, candidate := range candidates {
		key := candidate.TenantID + "\x00" + candidate.StudyInstanceUID
		if workerCount == 1 {
			// One worker: the queue order, candidate by candidate, as before.
			key = strconv.Itoa(index)
		}
		if _, seen := byStudy[key]; !seen {
			studies = append(studies, key)
		}
		byStudy[key] = append(byStudy[key], candidate)
	}

	handleExam := func(key string) {
		for _, candidate := range byStudy[key] {
			if ctx.Err() != nil {
				return
			}
			service.retrieveQueuedCandidateOfRunningJob(ctx, candidate)
		}
	}
	if workerCount == 1 {
		// As before the gate: in this goroutine, one candidate at a time.
		for _, key := range studies {
			if err := ctx.Err(); err != nil {
				return err
			}
			handleExam(key)
		}
		return nil
	}

	// Several workers. A pass does not wait for an exam that takes long (a
	// transfer of many images): it returns after retrievalPassMaxWait and
	// leaves that exam to its worker, which keeps its place among the
	// workers and its exam locked. The next pass handles the other exams
	// with the workers that are free.
	passEnds := time.Now().Add(retrievalPassMaxWait)
	done := make(chan struct{}, len(studies))
	started := 0
	var cancelled error
	for _, key := range studies {
		if cancelled = ctx.Err(); cancelled != nil {
			break
		}
		group := byStudy[key]
		lock := group[0].TenantID + "\x00" + group[0].StudyInstanceUID
		if !retrievalStudyLocks.tryLock(lock) {
			continue // a worker of an earlier pass still handles the exam
		}
		if !retrievalWorkerPool.acquire(ctx, workerCount, passEnds) {
			retrievalStudyLocks.unlock(lock)
			cancelled = ctx.Err()
			break
		}
		started++
		go func(key, lock string) {
			defer func() { done <- struct{}{} }()
			defer retrievalWorkerPool.release()
			defer retrievalStudyLocks.unlock(lock)
			// A panic here would end the process: no caller can recover it.
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Printf("[Ingestion retrieval worker] panic while handling an exam: %v", recovered)
				}
			}()
			handleExam(key)
		}(key, lock)
	}
	wait := time.NewTimer(time.Until(passEnds))
	defer wait.Stop()
	for finished := 0; finished < started; finished++ {
		select {
		case <-done:
		case <-wait.C:
			log.Printf("[Ingestion retrieval worker] pass ends; exams still handled by their workers count=%d", started-finished)
			return cancelled
		}
	}

	return cancelled
}

// retrievalLookAgainAfter is how long a candidate that was left waiting is
// not looked at again. Shorter than the interval between two passes: the
// next pass takes it, a pass asked for sooner does not.
var retrievalLookAgainAfter = 20 * time.Second

// retrievalNotBefore holds, by candidate, the time before which a candidate
// left waiting is not looked at again. It is kept while the candidate is
// queued, and orders the passes. In this process only: after a restart the
// queue is in the order of its ages.
var retrievalNotBefore sync.Map

// candidatesReadyForRetrieval gives the candidates a pass looks at, in its
// order: first those that were never left waiting (the new exams), oldest
// first; then those that were, the one left longest ago first. So an exam
// that waits for its moves is never looked at before one that was not
// looked at since, and the pass, which may end before the queue does,
// reaches every candidate in turn. A candidate whose time to be looked at
// again has not come is not in the pass.
func candidatesReadyForRetrieval(candidates []entity.InferenceIngestionCandidate, now time.Time) []entity.InferenceIngestionCandidate {
	queued := map[string]struct{}{}
	ready := make([]entity.InferenceIngestionCandidate, 0, len(candidates))
	notBefore := map[string]time.Time{}
	for _, candidate := range candidates {
		queued[candidate.ID] = struct{}{}
		if at, waits := retrievalNotBefore.Load(candidate.ID); waits {
			if now.Before(at.(time.Time)) {
				continue
			}
			notBefore[candidate.ID] = at.(time.Time)
		}
		ready = append(ready, candidate)
	}
	// Stable: the order of the queue (its ages) among equals.
	sort.SliceStable(ready, func(i, j int) bool {
		return notBefore[ready[i].ID].Before(notBefore[ready[j].ID])
	})
	// Candidates that left the queue hold nothing.
	retrievalNotBefore.Range(func(id, _ any) bool {
		if _, still := queued[id.(string)]; !still {
			retrievalNotBefore.Delete(id)
		}
		return true
	})
	return ready
}

// retrievalPassMaxWait is how long a pass of the retrieval worker waits for
// its exams. Shorter than the shortest interval between two passes (a
// minute), so a long transfer never makes a pass miss the next one.
var retrievalPassMaxWait = 30 * time.Second

// retrievalWorkerPool counts the exams being handled, over all passes.
var retrievalWorkerPool = &workerPool{freed: make(chan struct{}, 1)}

type workerPool struct {
	mu    sync.Mutex
	busy  int
	freed chan struct{}
}

// acquire takes a place among at most limit workers. It waits for one until
// the given time, and reports false when none came free or ctx ended.
func (pool *workerPool) acquire(ctx context.Context, limit int, until time.Time) bool {
	for {
		// Past the time, nothing is started, a free place or not.
		if !time.Now().Before(until) {
			return false
		}
		pool.mu.Lock()
		if pool.busy < limit {
			pool.busy++
			pool.mu.Unlock()
			return true
		}
		pool.mu.Unlock()
		wait := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			wait.Stop()
			return false
		case <-wait.C:
			return false
		case <-pool.freed:
			wait.Stop()
		}
	}
}

func (pool *workerPool) release() {
	pool.mu.Lock()
	pool.busy--
	pool.mu.Unlock()
	select {
	case pool.freed <- struct{}{}:
	default:
	}
}

// configuredRetrievalWorkers is the one place the setting of the retrieval
// workers is read (INGESTION_RETRIEVAL_WORKERS): the number asked for, or 0
// when none is set. A setting kept elsewhere replaces this function only.
func configuredRetrievalWorkers() int {
	if configured, err := strconv.Atoi(strings.TrimSpace(os.Getenv("INGESTION_RETRIEVAL_WORKERS"))); err == nil && configured >= 1 {
		return configured
	}
	return 0
}

// retrievalWorkers is how many exams the retrieval worker handles at once
// (configuredRetrievalWorkers, 1 to 8, default 2), never more than the
// background move slots. With the exam completeness gate off it is one, as
// before the gate.
func retrievalWorkers() int {
	if !examCompleteGateEnabled() {
		return 1
	}
	workers := defaultRetrievalWorkers
	if configured := configuredRetrievalWorkers(); configured >= 1 {
		workers = min(configured, maxRetrievalWorkers)
	}
	// Never more exams at once than there are background move slots: an
	// exam's moves would only wait behind another's.
	return max(1, min(workers, orthancProvider.BackgroundMoveSlots()))
}

const (
	defaultRetrievalWorkers = 2
	maxRetrievalWorkers     = 8
)

// keyedLocks holds one lock per key, taken without waiting.
type keyedLocks struct {
	mu   sync.Mutex
	held map[string]struct{}
}

var retrievalStudyLocks = &keyedLocks{held: map[string]struct{}{}}

func (locks *keyedLocks) tryLock(key string) bool {
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if _, held := locks.held[key]; held {
		return false
	}
	locks.held[key] = struct{}{}
	return true
}

func (locks *keyedLocks) unlock(key string) {
	locks.mu.Lock()
	delete(locks.held, key)
	locks.mu.Unlock()
}

func (service *InferenceCommandService) retrieveQueuedCandidateOfRunningJob(ctx context.Context, candidate entity.InferenceIngestionCandidate) {
	job, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(candidate.IngestionJobID)
	if err != nil {
		log.Printf("[Ingestion retrieval worker] cannot load ingestion job candidate_id=%s ingestion_job_id=%s err=%v",
			candidate.ID,
			candidate.IngestionJobID,
			err,
		)
		return
	}

	if modelIsRetired(job.ModelName) {
		if err := service.settleRetiredCandidate(ctx, job, candidate); err != nil {
			log.Printf("[Ingestion retrieval worker] cannot settle the candidate of a retired model candidate_id=%s err=%v", candidate.ID, err)
		}
		return
	}

	if job.Status != entity.InferenceIngestionJobStatusRunning {
		if !service.hasActiveManualProcessingRun(ctx, candidate) {
			log.Printf("[Ingestion retrieval worker] skipping queued candidate because ingestion job is not running candidate_id=%s ingestion_job_id=%s study_instance_uid=%s status=%s",
				candidate.ID,
				candidate.IngestionJobID,
				candidate.StudyInstanceUID,
				job.Status,
			)
			return
		}
	}

	err = service.retrieveQueuedIngestionCandidate(ctx, job, candidate)
	if err != nil {
		log.Printf("[Ingestion retrieval worker] cannot process queued candidate candidate_id=%s study_instance_uid=%s err=%v",
			candidate.ID,
			candidate.StudyInstanceUID,
			err,
		)
	}
}

// candidateWaitsForItsExam reports whether the retrieval worker will still
// start, or fail, the pending execution of the candidate: it does for a
// queued candidate of a running ingestion job, or of a run a user asked
// for (retrieveQueuedCandidateOfRunningJob). A candidate of a job that was
// stopped is handled by nobody (first review of the gate alone,
// major 3): its execution is then stale or missing, as before the gate, and
// the run is flagged and closed like any run nobody sends.
func (service *InferenceCommandService) candidateWaitsForItsExam(ctx context.Context, run entity.InferenceIngestionProcessingRun, candidate entity.InferenceIngestionCandidate) bool {
	if candidate.Status != entity.InferenceIngestionCandidateStatusRetrievalQueued {
		return false
	}
	if run.RunTrigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		return true
	}
	job, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(candidate.IngestionJobID)
	if err != nil {
		log.Printf("[Ingestion reconciliation worker] cannot load the ingestion job of a waiting candidate candidate_id=%s err=%v", candidate.ID, err)
		return false
	}
	// A job paused for a deployment runs again when the deployment ends.
	return job.Status == entity.InferenceIngestionJobStatusRunning ||
		job.Status == entity.InferenceIngestionJobStatusPausedForDeploy
}

// awaitedByAStoppedJob reports whether the pending execution of an automatic
// run belongs to a candidate still queued for retrieval under an ingestion
// job that was stopped, for as long as an execution may stay stuck
// (StuckCloseAfter). Nobody will send it: it is closed as skipped (model
// disabled), so the run ends instead of staying open until automatic runs
// expire. Flagged from the first minutes, it is closed only after that
// time: a job stopped and started again in between keeps its exams.
func (service *InferenceCommandService) awaitedByAStoppedJob(
	run entity.InferenceIngestionProcessingRun,
	candidate entity.InferenceIngestionCandidate,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	config processingReconciliationConfig,
) bool {
	if !examCompleteGateEnabled() ||
		run.RunTrigger != entity.InferenceIngestionProcessingRunTriggerAuto ||
		candidate.Status != entity.InferenceIngestionCandidateStatusRetrievalQueued ||
		execution.Status != entity.InferenceIngestionProcessingJobStatusPending || execution.HasStudyServiceJob() ||
		!stuckExecutionDue(run, execution, now, config.StuckCloseAfter) {
		return false
	}
	job, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(candidate.IngestionJobID)
	return err == nil && job.Status == entity.InferenceIngestionJobStatusStopped
}

// Leave scheduled work untouched while startup inventory is unaccounted for.
// The next worker tick can resume it after successful reconciliation, without
// converting an infrastructure outage into permanent clinical job failures.
func (service *InferenceCommandService) requireManagedIngestionReady() error {
	if manager, ok := service.ModelManager.(interface {
		Snapshot() modelmanager.Snapshot
	}); ok && !manager.Snapshot().Ready {
		return modelmanager.ErrNotReconciled
	}
	return nil
}

const processingReconciliationBatchLimit = 100

// ExecuteInferenceIngestionReconciliationWorker reconciles active processing runs against study-service job truth.
func (service *InferenceCommandService) ExecuteInferenceIngestionReconciliationWorker(ctx context.Context) error {
	metrics := ProcessingReconciliationCycleMetrics{}
	defer func() {
		if service.ProcessingReconciliationMetricsRecorder != nil {
			service.ProcessingReconciliationMetricsRecorder.RecordProcessingReconciliationCycle(metrics)
		}
	}()

	now := time.Now()
	// Expire the old automatic runs that will never finish before
	// reconciling, so they are not re-dispatched or flagged again.
	metrics.Expired = service.expireNeverRanAutomaticRuns(ctx, now).Expired
	if err := ctx.Err(); err != nil {
		return err
	}
	config := configuredProcessingReconciliation()
	activeStaleBefore := now.Add(-config.earliestStaleAfter())

	runs, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunsForReconciliation(
		ctx,
		repositoryTypes.ListInferenceIngestionProcessingRunsForReconciliation{
			ActiveStaleBefore: activeStaleBefore,
			Limit:             processingReconciliationBatchLimit,
		},
	)
	if err != nil {
		return err
	}

	log.Printf("[Ingestion reconciliation worker] candidate runs count=%d active_stale_before=%s batch_limit=%d",
		len(runs),
		formatEasternTime(activeStaleBefore),
		processingReconciliationBatchLimit,
	)

	for _, run := range runs {
		metrics.Checked++
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		attempted, repaired, reconcileErr := service.reconcileProcessingRun(ctx, run, now, config, &metrics)
		if !attempted {
			continue
		}
		if reconcileErr != nil && ctx.Err() != nil {
			return ctx.Err()
		}

		trackedRun, trackingErr := service.InferenceProcessingRunRepositoryInterface.RecordProcessingRunReconciliationAttempt(
			ctx,
			repositoryTypes.RecordInferenceIngestionProcessingRunReconciliationAttempt{
				ID: run.ID, TenantID: run.TenantID, Succeeded: reconcileErr == nil, AttemptedAt: now,
			},
		)
		if trackingErr != nil {
			metrics.Failed++
			log.Printf("[Ingestion reconciliation worker] cannot record reconciliation attempt processing_run_id=%s tenant_id=%s err=%v",
				run.ID, run.TenantID, trackingErr,
			)
			continue
		}

		if reconcileErr != nil {
			metrics.Failed++
			log.Printf("[Ingestion reconciliation worker] cannot reconcile processing_run_id=%s tenant_id=%s study_instance_uid=%s err=%v",
				run.ID, run.TenantID, run.StudyInstanceUID, reconcileErr,
			)
			if uint(trackedRun.ReconciliationFailureCount) >= config.FailureThreshold {
				if attentionErr := service.addProcessingRunReconciliationFailedAttention(ctx, run); attentionErr != nil {
					log.Printf("[Ingestion reconciliation worker] cannot mark repeated reconciliation failure processing_run_id=%s tenant_id=%s err=%v",
						run.ID, run.TenantID, attentionErr,
					)
				}
			}
			continue
		}
		if repaired {
			metrics.Repaired++
		}
		if trackedRun.AttentionRequired {
			metrics.Unresolved++
		}
	}

	service.adoptUnreportedSkipRetries(ctx)
	return ctx.Err()
}

func (service *InferenceCommandService) reconcileProcessingRun(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	now time.Time,
	config processingReconciliationConfig,
	metrics *ProcessingReconciliationCycleMetrics,
) (bool, bool, error) {
	executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, run.TenantID, run.ID)
	if err != nil {
		return true, false, err
	}

	evaluation := evaluateProcessingRunReconciliation(run, executions, now, config)
	if !evaluation.Eligible {
		return false, false, nil
	}

	targets := reconciliationExecutionTargets(evaluation, executions)
	unresolvedTargets := make(map[string]entity.InferenceIngestionProcessingJob, len(targets))
	fallbackTargetsByCandidate := map[string][]entity.InferenceIngestionProcessingJob{}
	appendFallbackTarget := func(target entity.InferenceIngestionProcessingJob) {
		candidateID := strings.TrimSpace(target.CandidateID)
		if candidateID == "" {
			return
		}
		fallbackTargetsByCandidate[candidateID] = append(fallbackTargetsByCandidate[candidateID], target)
	}

	repaired := false
	findings := processingReconciliationAttentionFindings{}
	for _, target := range targets {
		jobID := strings.TrimSpace(trimmedPointerValue(target.StudyServiceJobID))
		if jobID == "" {
			unresolvedTargets[reconciliationExecutionKey(target.CandidateID, target.ModelName)] = target
			continue
		}

		job, found, lookupErr := service.ProcessingDispatcherInterface.GetJobByID(ctx, run.TenantID, jobID)
		if lookupErr != nil {
			return true, repaired, lookupErr
		}
		if !found {
			unresolvedTargets[reconciliationExecutionKey(target.CandidateID, target.ModelName)] = target
			continue
		}
		applied, applyErr := service.applyReconciledStudyServiceJob(ctx, run, target, job)
		var conflictErr *processingReconciliationStateConflictError
		if errors.As(applyErr, &conflictErr) {
			applied, applyErr = service.resolveReconciliationConflict(ctx, run, conflictErr, now, config, &findings, metrics)
		}
		if applyErr != nil {
			return true, repaired, applyErr
		}
		if applied {
			repaired = true
			service.adoptSkipRetriesAfter(ctx, run.TenantID, target.CandidateID, job)
		}
	}

	if len(unresolvedTargets) > 0 {
		jobs, lookupErr := service.ProcessingDispatcherInterface.GetJobsByProcessingRun(ctx, run.TenantID, run.ID)
		if lookupErr != nil {
			return true, repaired, lookupErr
		}
		for _, job := range jobs {
			key := reconciliationExecutionKey(trimmedPointerValue(job.CandidateID), job.ModelName)
			target, expected := unresolvedTargets[key]
			if !expected {
				continue
			}
			applied, applyErr := service.applyReconciledStudyServiceJob(ctx, run, target, job)
			var conflictErr *processingReconciliationStateConflictError
			if errors.As(applyErr, &conflictErr) {
				applied, applyErr = service.resolveReconciliationConflict(ctx, run, conflictErr, now, config, &findings, metrics)
			}
			if applyErr != nil {
				return true, repaired, applyErr
			}
			if applied {
				repaired = true
				service.adoptSkipRetriesAfter(ctx, run.TenantID, target.CandidateID, job)
			}
			delete(unresolvedTargets, key)
		}
	}

	for _, target := range unresolvedTargets {
		appendFallbackTarget(target)
	}

	for candidateID, candidateTargets := range fallbackTargetsByCandidate {
		candidate, candidateErr := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionCandidateByID(candidateID)
		if candidateErr != nil {
			return true, repaired, candidateErr
		}
		if strings.TrimSpace(candidate.TenantID) != strings.TrimSpace(run.TenantID) {
			return true, repaired, fmt.Errorf("reconciliation candidate tenant mismatch for run %s", run.ID)
		}

		matched, candidateRepaired, reconcileErr := service.reconcileProcessingRunCandidate(
			ctx, run, candidate, candidateTargets, now, config, &findings, metrics,
		)
		if reconcileErr != nil {
			return true, repaired, reconcileErr
		}
		repaired = repaired || candidateRepaired
		for _, target := range candidateTargets {
			if _, found := matched[reconciliationExecutionKey(target.CandidateID, target.ModelName)]; found {
				continue
			}
			if strings.TrimSpace(trimmedPointerValue(target.StudyServiceJobID)) == "" {
				if modelIsRetired(target.ModelName) {
					closed, closeErr := service.closeRetiredExecution(ctx, run, target, now)
					if closeErr != nil {
						return true, repaired, closeErr
					}
					repaired = repaired || closed
					continue
				}
				if examCompleteGateEnabled() && !run.IsPartialExam() && service.candidateWaitsForItsExam(ctx, run, candidate) {
					// Its exam is being retrieved, or waited for until it is
					// complete. The retrieval worker ends that wait itself,
					// with a start or a failure (examGateMaxWait): the
					// execution is not stale, not missing and not closed here.
					findings.WaitingForExam = append(findings.WaitingForExam, reconciliationExecutionKey(target.CandidateID, target.ModelName))
					continue
				}
				// Study-service has no job for this execution. If its dispatch
				// was lost (a gateway restart), start it again instead of
				// leaving the study waiting for an operator.
				recovery := service.redispatchOrphanedExecution(run, candidate, target, now, config)
				if !recovery.Started && !recovery.ShouldClose && service.awaitedByAStoppedJob(run, candidate, target, now, config) {
					recovery = orphanedExecutionRecoveryResult{
						ShouldClose: true,
						SkipReason:  entity.InferenceIngestionProcessingJobSkipReasonModelDisabled,
						Reason:      "the ingestion job of the model was stopped before its exam was complete",
					}
				}
				if recovery.Started {
					metrics.Redispatched++
					continue
				}
				if recovery.ShouldClose {
					closed, closeErr := service.closeUnrecoverableOrphanedExecution(ctx, run, target, now, recovery)
					if closeErr != nil {
						return true, repaired, closeErr
					}
					if closed {
						metrics.ClosedStuck++
						processingExecutionStuckCloses.Add(fmt.Sprintf("reason=%s,from=%s", strings.ToLower(string(recovery.SkipReason)), target.Status), 1)
					}
					repaired = repaired || closed
					continue
				}
				if neverSentCloseDue(run, candidate, target, now, config) {
					closed, closeErr := service.closeStuckExecution(ctx, run, target, now, stuckExecutionNeverSent, metrics)
					if closeErr != nil {
						return true, repaired, closeErr
					}
					if closed {
						findings.DispatchFailed = true
						repaired = true
						continue
					}
				}
				if target.Status == entity.InferenceIngestionProcessingJobStatusPending {
					log.Printf("[Ingestion reconciliation worker] pending execution not re-dispatched processing_run_id=%s execution_id=%s candidate_id=%s reason=%q",
						run.ID, target.ID, candidate.ID, recovery.Reason)
				}
				if examCompleteGateEnabled() &&
					liveStudyServiceDispatches.isLive(studyServiceDispatchKey(candidate.TenantID, run.ID, target.CandidateID, target.ModelName)) {
					// The execution is being claimed and sent: not missing.
					continue
				}
				findings.ExpectedJobMissing = true
			} else {
				if missingJobCloseDue(run, target, now, config) {
					closed, closeErr := service.closeStuckExecution(ctx, run, target, now, stuckExecutionJobMissing, metrics)
					if closeErr != nil {
						return true, repaired, closeErr
					}
					if closed {
						repaired = true
						continue
					}
				}
				findings.StudyServiceJobMissing = true
				findings.MissingStudyServiceJobIDs = append(
					findings.MissingStudyServiceJobIDs, strings.TrimSpace(trimmedPointerValue(target.StudyServiceJobID)),
				)
			}
		}
	}

	deadLetters, deadLetterErr := service.ProcessingDispatcherInterface.GetCallbackDeadLetters(ctx, run.TenantID)
	if deadLetterErr != nil {
		return true, repaired, deadLetterErr
	}
	findings.CallbackDeadLettered = processingRunHasCallbackDeadLetter(run, targets, deadLetters)

	if err = service.syncProcessingRunReconciliationAttention(ctx, run, now, findings); err != nil && findings.Unresolved != nil {
		return true, repaired, fmt.Errorf("%w; cannot record it: %v", findings.Unresolved, err)
	}
	if err == nil {
		err = findings.Unresolved
	}
	return true, repaired, err
}

func reconciliationExecutionKey(candidateID, modelName string) string {
	return strings.TrimSpace(candidateID) + "\x1f" + strings.TrimSpace(modelName)
}

func reconciliationExecutionTargets(
	evaluation processingRunReconciliationEvaluation,
	executions []entity.InferenceIngestionProcessingJob,
) []entity.InferenceIngestionProcessingJob {
	if len(evaluation.StaleExecutions) > 0 {
		targets := make([]entity.InferenceIngestionProcessingJob, 0, len(evaluation.StaleExecutions))
		for _, target := range evaluation.StaleExecutions {
			targets = append(targets, target.Execution)
		}
		return targets
	}

	if !evaluation.Eligible {
		return nil
	}
	targets := make([]entity.InferenceIngestionProcessingJob, 0, len(executions))
	for _, execution := range executions {
		if !execution.Status.IsTerminal() {
			targets = append(targets, execution)
		}
	}
	return targets
}

func (service *InferenceCommandService) reconcileProcessingRunCandidate(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	candidate entity.InferenceIngestionCandidate,
	targets []entity.InferenceIngestionProcessingJob,
	now time.Time,
	config processingReconciliationConfig,
	findings *processingReconciliationAttentionFindings,
	metrics *ProcessingReconciliationCycleMetrics,
) (map[string]struct{}, bool, error) {
	jobs, err := service.ProcessingDispatcherInterface.GetJobsByCandidate(ctx, candidate.TenantID, candidate.ID)
	if err != nil {
		return nil, false, err
	}
	targetByKey := make(map[string]entity.InferenceIngestionProcessingJob, len(targets))
	for _, target := range targets {
		targetByKey[reconciliationExecutionKey(target.CandidateID, target.ModelName)] = target
	}
	matched := map[string]struct{}{}

	if len(jobs) == 0 {
		log.Printf("[Ingestion reconciliation worker] no study-service jobs returned candidate_id=%s tenant_id=%s study_instance_uid=%s",
			candidate.ID,
			candidate.TenantID,
			candidate.StudyInstanceUID,
		)
		return matched, false, nil
	}

	repaired := false
	for _, job := range jobs {
		if job.CandidateID != nil && strings.TrimSpace(*job.CandidateID) != "" && strings.TrimSpace(*job.CandidateID) != strings.TrimSpace(candidate.ID) {
			continue
		}
		if strings.TrimSpace(trimmedPointerValue(job.ProcessingRunID)) != strings.TrimSpace(run.ID) {
			continue
		}
		key := reconciliationExecutionKey(candidate.ID, job.ModelName)
		target, expected := targetByKey[key]
		if !expected {
			continue
		}
		matched[key] = struct{}{}

		applied, err := service.applyReconciledStudyServiceJob(ctx, run, target, job)
		var conflictErr *processingReconciliationStateConflictError
		if errors.As(err, &conflictErr) {
			applied, err = service.resolveReconciliationConflict(ctx, run, conflictErr, now, config, findings, metrics)
		}
		if err != nil {
			return matched, repaired, err
		}
		if applied {
			repaired = true
		}
	}
	_ = service.adoptSkipRetries(ctx, candidate.TenantID, candidate.ID, jobs)

	return matched, repaired, nil
}

type processingReconciliationAttentionFindings struct {
	// StateConflict is a study-service job that could not be applied to its
	// execution; Unresolved is the first one whose execution is still open.
	StateConflict      error
	Unresolved         error
	DispatchFailed     bool
	ExpectedJobMissing bool
	// WaitingForExam are the executions (reconciliationExecutionKey) whose
	// candidate is queued for retrieval: they wait for a complete exam.
	WaitingForExam         []string
	StudyServiceJobMissing bool
	// MissingStudyServiceJobIDs are the jobs study-service no longer knows;
	// only their executions may be cancelled as lost.
	MissingStudyServiceJobIDs []string
	CallbackDeadLettered      bool
}

func (service *InferenceCommandService) closeUnrecoverableOrphanedExecution(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	now time.Time,
	recovery orphanedExecutionRecoveryResult,
) (bool, error) {
	release, claimed := claimUndispatchedExecution(run, execution)
	if !claimed {
		return false, nil
	}
	defer release()
	message := strings.TrimSpace(recovery.Reason)
	skipReason := entity.InferenceIngestionProcessingJobSkipReason{
		Code:    recovery.SkipReason,
		Message: nonEmptyStringPointer(message),
	}
	completedAt := now.UTC()
	transition, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
		ctx,
		repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID:                       run.TenantID,
			ProcessingRunID:                run.ID,
			ExecutionID:                    execution.ID,
			CandidateID:                    execution.CandidateID,
			ModelName:                      execution.ModelName,
			Status:                         entity.InferenceIngestionProcessingJobStatusSkipped,
			SkipReason:                     &skipReason,
			CompletedAt:                    &completedAt,
			OnlyIfCancellableBeforeCompute: true,
		},
	)
	if err != nil {
		return false, err
	}
	if !transition.Changed {
		return false, nil
	}
	if modelIsRetired(execution.ModelName) {
		service.refundQuotaWhenNothingWasDispatched(ctx, transition.Run)
	}
	service.publishCommittedWorklistNotification(ctx, transition)
	log.Printf("[Ingestion reconciliation worker] closed unrecoverable orphaned execution processing_run_id=%s execution_id=%s candidate_id=%s model_name=%s skip_reason=%s reason=%q",
		run.ID, execution.ID, execution.CandidateID, execution.ModelName, recovery.SkipReason, message)
	return true, nil
}

// processingReconciliationStateConflictError is a study-service job that
// cannot be applied to its execution.
type processingReconciliationStateConflictError struct {
	cause     error
	execution entity.InferenceIngestionProcessingJob
	// rejected: the job names the right run, but its content was refused as a
	// callback payload.
	rejected bool
}

// applyReconciledStudyServiceJob applies the state study-service reports for
// an execution's job and reports whether it changed the execution.
func (service *InferenceCommandService) applyReconciledStudyServiceJob(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	job types.StudyServiceJob,
) (bool, error) {
	if err := validateReconciledStudyServiceJob(run, execution, job); err != nil {
		return false, &processingReconciliationStateConflictError{cause: err, execution: execution}
	}
	result, err := service.handleReconciledStudyServiceJob(ctx, run, execution, job)
	if err != nil {
		if err.Error() == apiError.InvalidPayload {
			return false, &processingReconciliationStateConflictError{cause: err, execution: execution, rejected: true}
		}
		return false, err
	}
	return result.Outcome == repositoryTypes.ProcessingTransitionOutcomeApplied, nil
}

func (err *processingReconciliationStateConflictError) Error() string {
	return err.cause.Error()
}

func (err *processingReconciliationStateConflictError) Unwrap() error {
	return err.cause
}

func processingRunHasCallbackDeadLetter(
	run entity.InferenceIngestionProcessingRun,
	targets []entity.InferenceIngestionProcessingJob,
	deadLetters []types.StudyServiceCallbackDeadLetter,
) bool {
	jobIDs := make(map[string]struct{}, len(targets))
	targetKeys := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if jobID := strings.TrimSpace(trimmedPointerValue(target.StudyServiceJobID)); jobID != "" {
			jobIDs[jobID] = struct{}{}
		}
		targetKeys[reconciliationExecutionKey(target.CandidateID, target.ModelName)] = struct{}{}
	}

	for _, deadLetter := range deadLetters {
		payloadRunID := strings.TrimSpace(deadLetter.Payload.ProcessingRunID)
		if payloadRunID != "" {
			if payloadRunID == strings.TrimSpace(run.ID) {
				return true
			}
			continue
		}
		if _, found := jobIDs[strings.TrimSpace(deadLetter.JobID)]; found {
			return true
		}
		candidateID := strings.TrimSpace(deadLetter.Payload.CandidateID)
		if candidateID == "" {
			candidateID = strings.TrimSpace(trimmedPointerValue(deadLetter.CandidateID))
		}
		if _, found := targetKeys[reconciliationExecutionKey(candidateID, deadLetter.Payload.ModelName)]; found {
			return true
		}
	}
	return false
}

func validateReconciledStudyServiceJob(
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	job types.StudyServiceJob,
) error {
	if isReusedAutomaticStudyServiceJob(run, execution, job) {
		return nil
	}
	if strings.TrimSpace(trimmedPointerValue(job.ProcessingRunID)) != strings.TrimSpace(run.ID) {
		return fmt.Errorf("reconciliation job %s processing-run mismatch", strings.TrimSpace(job.JobID))
	}
	processingExecutionID := strings.TrimSpace(trimmedPointerValue(job.ProcessingExecutionID))
	if run.RunTrigger.IsUserRequested() {
		if processingExecutionID != "" && processingExecutionID != strings.TrimSpace(execution.ID) {
			return fmt.Errorf("reconciliation job %s processing-execution mismatch", strings.TrimSpace(job.JobID))
		}
		if processingExecutionID == "" &&
			(strings.TrimSpace(trimmedPointerValue(execution.StudyServiceJobID)) == "" ||
				strings.TrimSpace(job.JobID) != strings.TrimSpace(trimmedPointerValue(execution.StudyServiceJobID))) {
			return fmt.Errorf("reconciliation job %s lacks execution correlation for an unbound manual job", strings.TrimSpace(job.JobID))
		}
	}
	if candidateID := strings.TrimSpace(trimmedPointerValue(job.CandidateID)); candidateID != "" && candidateID != strings.TrimSpace(execution.CandidateID) {
		return fmt.Errorf("reconciliation job %s candidate mismatch", strings.TrimSpace(job.JobID))
	}
	// A model renamed in study-service keeps the job the execution is bound to.
	if strings.TrimSpace(job.ModelName) != strings.TrimSpace(execution.ModelName) &&
		(!execution.HasStudyServiceJob() || strings.TrimSpace(job.JobID) != strings.TrimSpace(*execution.StudyServiceJobID)) {
		return fmt.Errorf("reconciliation job %s model mismatch", strings.TrimSpace(job.JobID))
	}
	if tenantID := strings.TrimSpace(trimmedPointerValue(job.TenantID)); tenantID != "" && tenantID != strings.TrimSpace(run.TenantID) {
		return fmt.Errorf("reconciliation job %s tenant mismatch", strings.TrimSpace(job.JobID))
	}
	return nil
}

func isReusedAutomaticStudyServiceJob(
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	job types.StudyServiceJob,
) bool {
	if run.RunTrigger != entity.InferenceIngestionProcessingRunTriggerAuto ||
		strings.TrimSpace(trimmedPointerValue(execution.StudyServiceJobID)) == "" ||
		strings.TrimSpace(trimmedPointerValue(execution.StudyServiceJobID)) != strings.TrimSpace(job.JobID) ||
		strings.TrimSpace(job.StudyInstanceUID) != strings.TrimSpace(run.StudyInstanceUID) {
		return false
	}
	jobTenantID := strings.TrimSpace(trimmedPointerValue(job.TenantID))
	return jobTenantID == "" || jobTenantID == strings.TrimSpace(run.TenantID)
}

// studyServiceJobStatusRetryWait is a study-service job state that its
// callbacks report as running but its job listing may show as it is.
const studyServiceJobStatusRetryWait = "retry_wait"

func (service *InferenceCommandService) handleReconciledStudyServiceJob(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	execution entity.InferenceIngestionProcessingJob,
	job types.StudyServiceJob,
) (types.HandleStudyServiceProcessingCallbackResult, error) {
	processingRunID := trimmedPointerValue(job.ProcessingRunID)
	processingExecutionID := trimmedPointerValue(job.ProcessingExecutionID)
	if isReusedAutomaticStudyServiceJob(run, execution, job) {
		processingRunID = run.ID
		processingExecutionID = execution.ID
	}
	callback := reconciledStudyServiceCallback(strings.TrimSpace(execution.CandidateID), job)
	callback.ProcessingRunID = processingRunID
	callback.ProcessingExecutionID = processingExecutionID
	result, err := service.HandleStudyServiceProcessingCallback(ctx, callback)
	if err != nil {
		return types.HandleStudyServiceProcessingCallbackResult{}, err
	}

	log.Printf("[Ingestion reconciliation worker] reconciled processing_run_id=%s candidate_id=%s tenant_id=%s study_service_job_id=%s model_name=%s outcome=%s status=%s",
		run.ID,
		execution.CandidateID,
		run.TenantID,
		job.JobID,
		job.ModelName,
		result.Outcome,
		job.Status,
	)
	return result, nil
}

// reconciledStudyServiceCallback is the callback study-service would send for
// the listed state of a job, without the run of the job.
func reconciledStudyServiceCallback(candidateID string, job types.StudyServiceJob) types.HandleStudyServiceProcessingCallback {
	status := strings.TrimSpace(job.Status)
	if status == studyServiceJobStatusRetryWait {
		// Between two attempts: to the gateway the model is still running.
		status = string(entity.InferenceIngestionProcessingJobStatusRunning)
	}
	return types.HandleStudyServiceProcessingCallback{
		CandidateID:       candidateID,
		TenantID:          trimmedPointerValue(job.TenantID),
		RequestID:         fmt.Sprintf("reconcile:%s:%s", candidateID, strings.TrimSpace(job.JobID)),
		RetryOfJobID:      trimmedPointerValue(job.RetryOfJobID),
		JobCreatedAt:      job.CreatedAt,
		StudyInstanceUID:  strings.TrimSpace(job.StudyInstanceUID),
		ModelName:         strings.TrimSpace(job.ModelName),
		ModelVersion:      trimmedPointerValue(job.ModelVersion),
		Modality:          strings.TrimSpace(job.Modality),
		Status:            status,
		ErrorMessage:      job.ErrorMessage,
		StudyServiceJobID: strings.TrimSpace(job.JobID),
		StartedAt:         job.StartedAt,
		CompletedAt:       job.CompletedAt,
		RunPhase:          strings.TrimSpace(job.RunPhase),
	}
}

var reconciliationManagedAttentionReasonCodes = []string{
	entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	entity.InferenceIngestionProcessingRunAttentionExpectedJobMissing,
	entity.InferenceIngestionProcessingRunAttentionPendingStale,
	entity.InferenceIngestionProcessingRunAttentionQueueStale,
	entity.InferenceIngestionProcessingRunAttentionProcessingStale,
	entity.InferenceIngestionProcessingRunAttentionCallbackDeadLettered,
	entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing,
	entity.InferenceIngestionProcessingRunAttentionStateConflict,
	entity.InferenceIngestionProcessingRunAttentionReconciliationFailed,
}

func (service *InferenceCommandService) syncProcessingRunReconciliationAttention(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	now time.Time,
	findings processingReconciliationAttentionFindings,
) error {
	currentRun, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRun(ctx, run.TenantID, run.ID)
	if err != nil {
		return err
	}
	currentExecutions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, run.TenantID, run.ID)
	if err != nil {
		return err
	}

	evaluation := evaluateProcessingRunReconciliation(
		currentRun,
		currentExecutions,
		now,
		configuredProcessingReconciliation(),
	)
	reasons := entity.InferenceIngestionProcessingRunAttentionReasons{}
	if findings.StateConflict != nil {
		reasons = append(reasons, entity.InferenceIngestionProcessingRunAttentionReason{
			Code:    entity.InferenceIngestionProcessingRunAttentionStateConflict,
			Message: stringPointer(findings.StateConflict.Error()),
		})
	}
	for _, target := range evaluation.StaleExecutions {
		if target.ReasonCode == entity.InferenceIngestionProcessingRunAttentionPendingStale &&
			slices.Contains(findings.WaitingForExam, reconciliationExecutionKey(target.Execution.CandidateID, target.Execution.ModelName)) {
			continue
		}
		reasons = appendReconciliationReason(reasons, target.ReasonCode)
	}
	if len(currentExecutions) == 0 && currentRun.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal {
		reasons = appendReconciliationReason(reasons, entity.InferenceIngestionProcessingRunAttentionEmptyModelPlan)
	}
	if findings.DispatchFailed {
		reasons = appendReconciliationReason(reasons, entity.InferenceIngestionProcessingRunAttentionDispatchFailed)
	}
	if findings.ExpectedJobMissing {
		reasons = appendReconciliationReason(reasons, entity.InferenceIngestionProcessingRunAttentionExpectedJobMissing)
	}
	if findings.StudyServiceJobMissing {
		missing := slices.Clone(findings.MissingStudyServiceJobIDs)
		slices.Sort(missing)
		reasons = append(reasons, entity.InferenceIngestionProcessingRunAttentionReason{
			Code:               entity.InferenceIngestionProcessingRunAttentionStudyServiceJobMissing,
			StudyServiceJobIDs: slices.Compact(missing),
		})
	}
	if findings.CallbackDeadLettered && currentRun.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal {
		reasons = appendReconciliationReason(reasons, entity.InferenceIngestionProcessingRunAttentionCallbackDeadLettered)
	}

	_, err = service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID:                     run.TenantID,
		ProcessingRunID:              run.ID,
		AttentionReasonsToAdd:        reasons,
		AttentionReasonCodesToRemove: reconciliationManagedAttentionReasonCodes,
	})
	return err
}

func removeProcessingRunAttentionReasons(
	reasons entity.InferenceIngestionProcessingRunAttentionReasons,
	codes []string,
) entity.InferenceIngestionProcessingRunAttentionReasons {
	remove := make(map[string]struct{}, len(codes))
	for _, code := range codes {
		remove[code] = struct{}{}
	}
	filtered := make(entity.InferenceIngestionProcessingRunAttentionReasons, 0, len(reasons))
	for _, reason := range reasons {
		if _, shouldRemove := remove[reason.Code]; !shouldRemove {
			filtered = append(filtered, reason)
		}
	}
	return filtered
}

func (service *InferenceCommandService) addProcessingRunReconciliationFailedAttention(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
) error {
	_, err := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID:        run.TenantID,
		ProcessingRunID: run.ID,
		AttentionReasonsToAdd: entity.InferenceIngestionProcessingRunAttentionReasons{{
			Code: entity.InferenceIngestionProcessingRunAttentionReconciliationFailed,
		}},
	})
	return err
}

func (service *InferenceCommandService) findIngestionStudiesWithCache(
	ctx context.Context,
	job entity.InferenceIngestionJob,
	queryWindows []ingestionQueryWindow,
	recentWindowMinutes uint,
	stabilityMinutes uint,
	missingPollsThreshold int,
	cFindCache map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse,
) ([]orthancAPITypes.QueryModalityStudyAnswersResponse, error) {
	studies := make([]orthancAPITypes.QueryModalityStudyAnswersResponse, 0)
	seenStudyWindowUIDs := map[string]struct{}{}
	modalitiesInStudy := ingestionModalitiesFilter([]string(job.Modalities))

	for index, queryWindow := range queryWindows {
		cacheKey := ingestionCFindCacheKey(job.TenantID, job.DICOMModality, modalitiesInStudy, queryWindow)
		queryStudies, ok := cFindCache[cacheKey]
		if ok {
			log.Printf("[Ingestion service] c-find cache hit job_id=%s query_index=%d query_total=%d modality_id=%s modalities_in_study=%s study_date=%s study_time=%s count=%d",
				job.ID,
				index+1,
				len(queryWindows),
				job.DICOMModality,
				modalitiesInStudy,
				queryWindow.StudyDate,
				queryWindow.StudyTime,
				len(queryStudies),
			)
		} else {
			log.Printf("[Ingestion service] querying studies job_id=%s query_index=%d query_total=%d modality_id=%s modalities_in_study=%s study_date=%s study_time=%s recent_window_minutes=%d stability_minutes=%d missing_polls_threshold=%d",
				job.ID,
				index+1,
				len(queryWindows),
				job.DICOMModality,
				modalitiesInStudy,
				queryWindow.StudyDate,
				queryWindow.StudyTime,
				recentWindowMinutes,
				stabilityMinutes,
				missingPollsThreshold,
			)
			var err error
			queryStudies, _, err = service.OrthancQueryServiceInterface.FindModalityStudies(ctx, orthancServiceTypes.FindModalityStudies{
				TenantID:                      job.TenantID,
				ModalityID:                    job.DICOMModality,
				AccessionNumber:               "",
				InstitutionName:               "",
				ModalitiesInStudy:             modalitiesInStudy,
				NumberOfStudyRelatedSeries:    "",
				NumberOfStudyRelatedInstances: "",
				PatientBirthDate:              "",
				PatientID:                     "",
				PatientName:                   "",
				PatientSex:                    "",
				ReferringPhysicianName:        "",
				RequestingPhysician:           "",
				StudyDate:                     queryWindow.StudyDate,
				StudyDescription:              "",
				StudyID:                       "",
				StudyInstanceUID:              "",
				StudyTime:                     queryWindow.StudyTime,
				UserID:                        nil,
			})
			if err != nil {
				return nil, err
			}
			cFindCache[cacheKey] = queryStudies
			log.Printf("[Ingestion service] c-find returned studies job_id=%s query_index=%d count=%d",
				job.ID,
				index+1,
				len(queryStudies),
			)
		}

		for _, study := range queryStudies {
			if _, seen := seenStudyWindowUIDs[study.StudyInstanceUID]; seen {
				continue
			}
			seenStudyWindowUIDs[study.StudyInstanceUID] = struct{}{}
			studies = append(studies, study)
		}
	}

	return studies, nil
}

type ingestionQueryWindow struct {
	StudyDate string
	StudyTime string
}

func (service *InferenceCommandService) retrieveQueuedIngestionCandidate(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) error {
	log.Printf("[Ingestion retrieval worker] retrieving candidate job_id=%s candidate_id=%s study_instance_uid=%s",
		job.ID,
		candidate.ID,
		candidate.StudyInstanceUID,
	)

	retrievalResult, err := service.retrieveStableCandidate(ctx, job, candidate)
	if err != nil {
		log.Println("[Ingestion retrieval worker] cannot retrieve queued ingestion candidate:", err)
		service.lastPartialRun(ctx, job, candidate)
		markErr := service.InferenceCommandRepositoryInterface.MarkCandidateFailedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
			ID:                 candidate.ID,
			LastRetrievalState: stringPointer("error"),
			LastRetrievalError: stringPointer(err.Error() + service.partialResultNote(ctx, job, candidate)),
		})
		if markErr != nil {
			log.Println("[Ingestion retrieval worker] cannot persist retrieval error for ingestion candidate:", markErr)
			return markErr
		}
		service.recordManualRetrievalFailure(ctx, job, candidate, fmt.Errorf("PACS retrieval failed: %w", err))
		return nil
	}

	if retrievalResult.Outcome == candidateRetrievalOutcomeWaiting {
		queuedFor := time.Since(candidate.UpdatedAt)
		if candidate.RetrievalQueuedAt != nil {
			queuedFor = time.Since(*candidate.RetrievalQueuedAt)
		}
		if queuedFor < examGateMaxWait() {
			log.Printf("[Ingestion retrieval worker] exam not complete yet; candidate stays queued candidate_id=%s study=%s reason=%s queued_for=%s",
				candidate.ID, logredact.UID(candidate.StudyInstanceUID), trimmedPointerValue(retrievalResult.LastRetrievalError), queuedFor.Round(time.Second))
			// A model whose facts allow it runs on the series that are
			// complete; the candidate keeps waiting for the complete exam.
			if _, partialErr := service.startPartialRun(ctx, job, candidate, false); partialErr != nil {
				log.Printf("[Partial exam] cannot decide a run on the exam as it is candidate_id=%s err=%v", candidate.ID, partialErr)
			}
			// What it waits for is kept on the candidate, where the lists of
			// candidates show it. It is not an error: the error stays empty.
			retrievalNotBefore.Store(candidate.ID, time.Now().Add(retrievalLookAgainAfter))
			waitingFor := candidateRetrievalStateWaiting + trimmedPointerValue(retrievalResult.LastRetrievalError)
			if stateErr := service.InferenceCommandRepositoryInterface.UpdateCandidateRetrievalState(repositoryTypes.UpdateCandidateRetrievalState{
				ID: candidate.ID, LastRetrievalState: &waitingFor,
			}); stateErr != nil {
				log.Printf("[Ingestion retrieval worker] cannot record what the candidate waits for candidate_id=%s err=%v", candidate.ID, stateErr)
			}
			return nil
		}
		// Waited long enough: the candidate fails, which the work list shows.
		retrievalResult.Outcome = candidateRetrievalOutcomeFailure
		retrievalResult.LastRetrievalState = stringPointer(string(candidateRetrievalOutcomeFailure))
		service.lastPartialRun(ctx, job, candidate)
		_, lastFacts, _ := service.examCompleteness(ctx, candidateExamQuery(job, candidate.StudyInstanceUID))
		retrievalResult.LastRetrievalError = stringPointer(
			examIncompleteDescription(trimmedPointerValue(retrievalResult.LastRetrievalError), lastFacts) +
				service.partialResultNote(ctx, job, candidate))
	} else if retrievalResult.Outcome == candidateRetrievalOutcomeFailure || retrievalResult.Outcome == candidateRetrievalOutcomeTimeout {
		// The move failed or ran out of time: the exam will not be complete.
		service.lastPartialRun(ctx, job, candidate)
		// The error is left as it is when there is nothing to add.
		if note := service.partialResultNote(ctx, job, candidate); note != "" {
			retrievalResult.LastRetrievalError = stringPointer(trimmedPointerValue(retrievalResult.LastRetrievalError) + note)
		}
	}

	return service.persistCandidateRetrievalResult(ctx, job, candidate, retrievalResult)
}

// lastPartialRun is startPartialRun for a candidate that is about to be
// closed as failed: nothing more of its exam is waited for.
func (service *InferenceCommandService) lastPartialRun(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) {
	if _, err := service.startPartialRun(ctx, job, candidate, true); err != nil {
		log.Printf("[Partial exam] cannot decide a last run on the exam as it is candidate_id=%s err=%v", candidate.ID, err)
	}
}

// finishOrQueueStableCandidate decides for a candidate that stopped changing
// on the PACS. Only a complete exam skips the retrieval
// (exam_completeness_gate.go). Any other is queued: the worker retrieves
// what is missing, or looks again on a later pass.
func (service *InferenceCommandService) finishOrQueueStableCandidate(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) {
	query := candidateExamQuery(job, candidate.StudyInstanceUID)
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		log.Println("[Ingestion service] cannot determine if stable ingestion candidate is already local:", err)
		return
	}

	if decision.Complete {
		err = service.persistCandidateRetrievalResult(ctx, job, candidate, localRetrievalResult(decision, nil, nil))
		if err != nil {
			log.Println("[Ingestion service] cannot persist already-local ingestion candidate retrieval result:", err)
		}
		return
	}
	if candidateExamIsEmpty(decision, facts, query, candidate) {
		if err = service.persistCandidateRetrievalResult(ctx, job, candidate, emptyExamRetrievalResult()); err != nil {
			log.Println("[Ingestion service] cannot close the candidate of an empty exam:", err)
		}
		return
	}

	err = service.InferenceCommandRepositoryInterface.MarkCandidateRetrievalQueued(candidate.ID)
	if err != nil {
		log.Println("[Ingestion service] cannot mark ingestion candidate retrieval queued:", err)
		return
	}
	log.Printf("[Ingestion service] queued candidate retrieval job_id=%s candidate_id=%s study_instance_uid=%s",
		job.ID,
		candidate.ID,
		candidate.StudyInstanceUID,
	)
}

// localRetrievalResult is the result for a candidate whose exam the gate
// found complete in the local store. A decision that PACS image counts could
// not confirm is kept in the retrieval details, with the jobs of the
// retrieval when there was one.
func localRetrievalResult(decision examDecision, orthancJobIDs []string, jobs []orthancAPITypes.GetJobResponse) candidateRetrievalResult {
	return candidateRetrievalResult{
		Outcome:                   candidateRetrievalOutcomeLocal,
		OrthancJobIDs:             orthancJobIDs,
		LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeLocal)),
		LastRetrievalErrorDetails: examRetrievalDetails(decision, jobs),
	}
}

// emptyExamRetrievalResult closes the candidate of an exam its PACS announces
// with no image at all: failed, with the state "empty_exam". Nothing is
// retrieved, retried or run for it.
func emptyExamRetrievalResult() candidateRetrievalResult {
	return candidateRetrievalResult{
		Outcome:            candidateRetrievalOutcomeFailure,
		LastRetrievalState: stringPointer(string(examEmpty)),
		LastRetrievalError: stringPointer("Empty exam: the PACS announces no image for it"),
	}
}

// waitingRetrievalResult leaves a candidate queued: its exam is not complete
// and a retrieval would not complete it now. The worker goes on to the next
// candidate and looks at this one again on a later pass.
func waitingRetrievalResult(reason examIncompleteReason, orthancJobIDs []string) candidateRetrievalResult {
	return candidateRetrievalResult{
		Outcome:            candidateRetrievalOutcomeWaiting,
		OrthancJobIDs:      orthancJobIDs,
		LastRetrievalError: stringPointer(string(reason)),
	}
}

func (service *InferenceCommandService) persistCandidateRetrievalResult(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, retrievalResult candidateRetrievalResult) error {
	retrievalState := stringPointer(string(retrievalResult.Outcome))
	switch retrievalResult.Outcome {
	case candidateRetrievalOutcomeLocal, candidateRetrievalOutcomeSuccess:
		if examCompleteGateEnabled() {
			return service.startCompleteCandidate(ctx, job, candidate, retrievalResult)
		}
		err := service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
			ID:                        candidate.ID,
			OrthancJobIDs:             retrievalResult.OrthancJobIDs,
			LastRetrievalState:        coalesceStringPointer(retrievalResult.LastRetrievalState, retrievalState),
			LastRetrievalError:        retrievalResult.LastRetrievalError,
			LastRetrievalErrorDetails: retrievalResult.LastRetrievalErrorDetails,
		})
		if err != nil {
			log.Println("[Ingestion retrieval worker] cannot mark ingestion candidate retrieved:", err)
			return err
		}

		plan, err := service.CreateAutomaticStudyProcessingRun(ctx, types.CreateStudyProcessingRun{
			TenantID:         candidate.TenantID,
			StudyInstanceUID: candidate.StudyInstanceUID,
		})
		if errors.Is(err, errAutomaticProcessingSuppressedByCancellation) {
			log.Printf("[Ingestion retrieval worker] automatic processing skipped candidate_id=%s reason=latest_run_cancelled_by_user",
				candidate.ID)
			return nil
		}
		if err != nil {
			log.Printf("[Ingestion retrieval worker] cannot create automatic processing plan candidate_id=%s study_instance_uid=%s err=%v",
				candidate.ID, candidate.StudyInstanceUID, err)
			return err
		}
		log.Printf("[Ingestion retrieval worker] processing plan ready candidate_id=%s processing_run_id=%s created=%t expected_executions=%d",
			candidate.ID, plan.Run.ID, plan.Created, len(plan.Executions))

		if err := service.scheduleCandidateForProcessingPlan(job, candidate, plan); err != nil {
			return err
		}
		return nil
	case candidateRetrievalOutcomeFailure:
		err := service.InferenceCommandRepositoryInterface.MarkCandidateFailedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
			ID:                        candidate.ID,
			OrthancJobIDs:             retrievalResult.OrthancJobIDs,
			LastRetrievalState:        coalesceStringPointer(retrievalResult.LastRetrievalState, retrievalState),
			LastRetrievalError:        coalesceStringPointer(retrievalResult.LastRetrievalError, stringPointer("Orthanc retrieval failed")),
			LastRetrievalErrorDetails: retrievalResult.LastRetrievalErrorDetails,
		})
		if err != nil {
			log.Println("[Ingestion retrieval worker] cannot mark ingestion candidate failed:", err)
			return err
		}
		service.recordManualRetrievalFailure(ctx, job, candidate, candidateRetrievalError(retrievalResult))
		return nil
	case candidateRetrievalOutcomeTimeout:
		err := service.InferenceCommandRepositoryInterface.MarkCandidateFailedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
			ID:                        candidate.ID,
			OrthancJobIDs:             retrievalResult.OrthancJobIDs,
			LastRetrievalState:        coalesceStringPointer(retrievalResult.LastRetrievalState, retrievalState),
			LastRetrievalError:        coalesceStringPointer(retrievalResult.LastRetrievalError, stringPointer("Orthanc retrieval timed out")),
			LastRetrievalErrorDetails: retrievalResult.LastRetrievalErrorDetails,
		})
		if err != nil {
			log.Println("[Ingestion retrieval worker] cannot persist retrieval timeout for ingestion candidate:", err)
			return err
		}
		service.recordManualRetrievalFailure(ctx, job, candidate, candidateRetrievalError(retrievalResult))
		return nil
	}

	return nil
}

// startCompleteCandidate starts the model of a candidate whose exam the gate
// found complete. The order leaves nothing stranded and sends no model twice
// at once:
//
//  1. the run and its executions exist (created, or the active run reused);
//  2. the execution is claimed under the study's lock
//     (ClaimExecutionForDispatch): refused while the viewer runs the model;
//  3. only then is the candidate marked retrieved, and its execution sent.
//
// Refused, or stopped before step 3, the candidate keeps its state: it is
// still queued (or stable) and is looked at again on a later pass, with its
// queue time, its moves and its retrieval details as they were. That holds
// for a process that stops between steps 2 and 3: the claim it leaves is
// "under way", not "sent", so the candidate is not marked retrieved; the
// next process takes the claim over (it was taken before that process
// started) and sends the execution, of a run a user asked for as of an
// automatic one. Stopped after step 3, the execution of an automatic run is
// sent by the recovery of executions that were never sent.
func (service *InferenceCommandService) startCompleteCandidate(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, retrievalResult candidateRetrievalResult) error {
	retrieved := repositoryTypes.UpdateCandidateRetrievalState{
		ID:                        candidate.ID,
		OrthancJobIDs:             retrievalResult.OrthancJobIDs,
		LastRetrievalState:        coalesceStringPointer(retrievalResult.LastRetrievalState, stringPointer(string(retrievalResult.Outcome))),
		LastRetrievalError:        retrievalResult.LastRetrievalError,
		LastRetrievalErrorDetails: retrievalResult.LastRetrievalErrorDetails,
	}
	// While the viewer runs the model on the exam the automatic run waits,
	// and no run is created for it: the work list keeps showing the run
	// that computes. The candidate is left as it is and looked at again.
	if busy, busyErr := service.viewerRunsModel(ctx, candidate, job.ModelName); busyErr != nil {
		return busyErr
	} else if busy {
		log.Printf("[Ingestion retrieval worker] the viewer runs the model on the exam; the automatic run waits candidate_id=%s study=%s",
			candidate.ID, logredact.UID(candidate.StudyInstanceUID))
		return nil
	}
	plan, err := service.CreateAutomaticStudyProcessingRun(ctx, types.CreateStudyProcessingRun{
		TenantID:         candidate.TenantID,
		StudyInstanceUID: candidate.StudyInstanceUID,
	})
	if errors.Is(err, errAutomaticProcessingSuppressedByCancellation) {
		// Nothing will run: the candidate is retrieved all the same.
		log.Printf("[Ingestion retrieval worker] automatic processing skipped candidate_id=%s reason=latest_run_cancelled_by_user",
			candidate.ID)
		return service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(retrieved)
	}
	if err != nil {
		log.Printf("[Ingestion retrieval worker] cannot create automatic processing plan candidate_id=%s study_instance_uid=%s err=%v",
			candidate.ID, candidate.StudyInstanceUID, err)
		return err
	}

	claim := repositoryTypes.ClaimExecutionForDispatch{
		TenantID: candidate.TenantID, StudyInstanceUID: candidate.StudyInstanceUID,
		ProcessingRunID: plan.Run.ID, CandidateID: candidate.ID, ModelName: job.ModelName,
	}
	// From here the dispatch counts as under way: the reconciliation does
	// not call the execution missing between the claim and the sending.
	key := studyServiceDispatchKey(candidate.TenantID, plan.Run.ID, candidate.ID, job.ModelName)
	liveStudyServiceDispatches.begin(key)
	defer liveStudyServiceDispatches.end(key)
	err = service.claimExecutionForDispatch(ctx, claim)
	switch {
	case err == nil:
	case err.Error() == apiError.RunAlreadyActive:
		log.Printf("[Ingestion retrieval worker] the viewer runs the model on the exam; the automatic execution waits candidate_id=%s study=%s processing_run_id=%s",
			candidate.ID, logredact.UID(candidate.StudyInstanceUID), plan.Run.ID)
		return nil
	case err.Error() == apiError.DispatchUnderWay:
		// Claimed and not sent yet: another path is sending it, or the
		// process that claimed it stopped before sending. The candidate
		// keeps its state and is looked at again: it is marked retrieved
		// once the execution was sent, and sent from here once the claim
		// of a stopped process is taken over. Marking it retrieved now
		// would leave an execution nobody sends (first review of the gate
		// alone, major 2).
		log.Printf("[Ingestion retrieval worker] execution claimed and not sent yet; the candidate waits candidate_id=%s processing_run_id=%s", candidate.ID, plan.Run.ID)
		return nil
	case err.Error() == apiError.DuplicateRecord:
		// The execution was sent: the candidate is retrieved, and nothing
		// is sent twice.
		log.Printf("[Ingestion retrieval worker] execution already sent; nothing sent candidate_id=%s processing_run_id=%s", candidate.ID, plan.Run.ID)
		return service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(retrieved)
	default:
		return err
	}
	// The claim is finished by the dispatch it is handed to, or here.
	handedOver := false
	defer func() {
		if !handedOver {
			service.finishDispatchClaim(key, false)
		}
	}()

	if err = service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(retrieved); err != nil {
		log.Println("[Ingestion retrieval worker] cannot mark ingestion candidate retrieved:", err)
		return err
	}
	log.Printf("[Ingestion retrieval worker] processing plan ready candidate_id=%s processing_run_id=%s created=%t expected_executions=%d",
		candidate.ID, plan.Run.ID, plan.Created, len(plan.Executions))
	if err = service.scheduleCandidateForProcessingPlan(job, candidate, plan); err != nil {
		return err
	}
	handedOver = true
	return nil
}

// dispatchClaimTimeout bounds the claim of an execution and its end.
const dispatchClaimTimeout = 10 * time.Second

// claimedDispatches holds the claims this process took and has not
// finished, by dispatch key: the dispatch that ends finishes its claim.
var claimedDispatches sync.Map

// viewerRunsModel reports whether a viewer run of the model is active on
// the candidate's exam.
func (service *InferenceCommandService) viewerRunsModel(ctx context.Context, candidate entity.InferenceIngestionCandidate, modelName string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, dispatchClaimTimeout)
	defer cancel()
	return service.InferenceProcessingRunRepositoryInterface.ViewerRunActiveForModel(ctx, candidate.TenantID, candidate.StudyInstanceUID, modelName)
}

// claimExecutionForDispatch claims an execution that is about to be sent
// (ClaimExecutionForDispatch). The dispatch that is then started ends the
// claim (finishDispatchClaim); when none is started, the caller does.
func (service *InferenceCommandService) claimExecutionForDispatch(ctx context.Context, claim repositoryTypes.ClaimExecutionForDispatch) error {
	claimCtx, cancel := context.WithTimeout(ctx, dispatchClaimTimeout)
	defer cancel()
	// The claim is this caller's alone: only the token ends it, so a process
	// whose claim expired and was taken over ends nothing of its successor.
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	claim.Token = hex.EncodeToString(token)
	if err := service.InferenceProcessingRunRepositoryInterface.ClaimExecutionForDispatch(claimCtx, claim); err != nil {
		return err
	}
	claimedDispatches.Store(studyServiceDispatchKey(claim.TenantID, claim.ProcessingRunID, claim.CandidateID, claim.ModelName), claim)
	return nil
}

// finishDispatchClaim ends the claim of the dispatch key, if this process
// holds one: completed when the execution was sent, removed when it was not.
func (service *InferenceCommandService) finishDispatchClaim(key string, sent bool) {
	held, ok := claimedDispatches.LoadAndDelete(key)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), dispatchClaimTimeout)
	defer cancel()
	if err := service.InferenceProcessingRunRepositoryInterface.FinishExecutionDispatch(ctx, held.(repositoryTypes.ClaimExecutionForDispatch), sent); err != nil {
		// Left to expire (DispatchClaimLifetime), or already taken over.
		log.Printf("[Ingestion dispatch] cannot finish the claim of an execution sent=%t err=%v", sent, err)
	}
}

func (service *InferenceCommandService) scheduleStudyServiceDispatch(job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, processingRunID string) {
	service.scheduleStudyServiceDispatchWithRequestID(job, candidate, processingRunID, candidate.ID, "", "")
}

func (service *InferenceCommandService) scheduleCandidateForProcessingPlan(
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	plan types.CreateStudyProcessingRunResult,
) error {
	if plan.Run.RunTrigger != entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		service.scheduleStudyServiceDispatch(job, candidate, plan.Run.ID)
		return nil
	}

	for _, execution := range plan.Executions {
		if strings.TrimSpace(execution.CandidateID) != strings.TrimSpace(candidate.ID) ||
			strings.TrimSpace(execution.ModelName) != strings.TrimSpace(job.ModelName) {
			continue
		}
		executionID := strings.TrimSpace(execution.ID)
		if executionID == "" {
			break
		}
		service.scheduleStudyServiceDispatchWithRequestID(
			job, candidate, plan.Run.ID, executionID, executionID, types.DispatchStudyIntentManualReprocess,
		)
		return nil
	}

	return errors.New("retrieved manual processing candidate has no committed execution")
}

func (service *InferenceCommandService) hasActiveManualProcessingRun(ctx context.Context, candidate entity.InferenceIngestionCandidate) bool {
	run, err := service.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(
		ctx, strings.TrimSpace(candidate.TenantID), strings.TrimSpace(candidate.StudyInstanceUID),
	)
	return err == nil && run.RunTrigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess
}

func candidateRetrievalError(result candidateRetrievalResult) error {
	message := strings.TrimSpace(trimmedPointerValue(result.LastRetrievalError))
	if message == "" {
		message = "Orthanc did not confirm the study was retrieved from PACS"
	}
	return fmt.Errorf("PACS retrieval %s: %s", result.Outcome, message)
}

func (service *InferenceCommandService) recordManualRetrievalFailure(
	ctx context.Context,
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	retrievalErr error,
) {
	run, err := service.InferenceProcessingRunRepositoryInterface.SelectActiveProcessingRun(
		ctx, strings.TrimSpace(candidate.TenantID), strings.TrimSpace(candidate.StudyInstanceUID),
	)
	if err != nil || run.RunTrigger != entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		return
	}

	service.recordFailedProcessingDispatchWithAttention(
		ctx,
		candidate,
		job,
		types.DispatchStudyRequest{
			ProcessingRunID: &run.ID,
			Modality:        canonicalStudyServiceModality(job.DICOMModality),
		},
		retrievalErr,
		entity.InferenceIngestionProcessingRunAttentionRetrievalFailed,
	)
}

func (service *InferenceCommandService) scheduleStudyServiceDispatchWithRequestID(
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	selection ...dispatchSelection,
) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		requestID = strings.TrimSpace(candidate.ID)
		if requestID == "" {
			requestID = generateID()
		}
	}

	key := studyServiceDispatchKey(candidate.TenantID, processingRunID, candidate.ID, job.ModelName)
	liveStudyServiceDispatches.begin(key)
	service.launchStudyServiceDispatch(
		key, job, candidate, processingRunID, requestID, processingExecutionID, dispatchIntent, selection...,
	)
}

func (service *InferenceCommandService) dispatchRetrievedCandidateToStudyService(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, processingRunID, requestID string) error {
	return service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		ctx, job, candidate, processingRunID, requestID, "", "",
	)
}

// errExecutionNoLongerPending: the execution was not sent because it is no
// longer waiting to be (cancelled, closed). Not a failure, and not a sending:
// the claim of the execution is given back, not completed.
var errExecutionNoLongerPending = errors.New("execution is no longer pending")

func (service *InferenceCommandService) dispatchRetrievedCandidateToStudyServiceWithExecutionID(
	ctx context.Context,
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	selection ...dispatchSelection,
) error {
	_, err := service.sendCandidateToStudyService(ctx, job, candidate, processingRunID, requestID, processingExecutionID, dispatchIntent, selection...)
	return err
}

// sendCandidateToStudyService is the dispatch; sent is false when nothing
// was sent, with an error or because the execution is no longer pending.
func (service *InferenceCommandService) sendCandidateToStudyService(
	ctx context.Context,
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	selection ...dispatchSelection,
) (bool, error) {
	err := service.dispatchCandidateToStudyService(ctx, job, candidate, processingRunID, requestID, processingExecutionID, dispatchIntent, selection...)
	if errors.Is(err, errExecutionNoLongerPending) {
		return false, nil
	}
	return err == nil, err
}

func (service *InferenceCommandService) dispatchCandidateToStudyService(
	ctx context.Context,
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	selection ...dispatchSelection,
) error {
	if service.RequireProcessingRunID && strings.TrimSpace(processingRunID) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	shouldDispatch, committedExecutionID, err := service.shouldDispatchCommittedProcessingExecution(
		ctx, candidate, job, processingRunID, processingExecutionID, dispatchIntent,
	)
	if err != nil {
		ObserveStudyServiceDispatchAttempt("permanent_error", 0)
		if persistErr := service.persistDispatchFailure(candidate.ID, err); persistErr != nil {
			log.Printf("[Ingestion dispatch] cannot persist pre-dispatch correlation failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
				candidate.ID, job.ID, requestID, persistErr,
			)
		}
		service.recordKnownProcessingExecutionDispatchFailure(
			ctx, candidate, job, processingRunID, committedExecutionID, err,
		)
		return err
	}
	if !shouldDispatch {
		return errExecutionNoLongerPending
	}
	if modelIsRetired(job.ModelName) {
		// The last gate of every dispatch, before the container is started:
		// a run planned before the model was retired. Closed here, or by the
		// reconciliation when it cannot be; never a failure.
		service.recordSkippedProcessingDispatch(ctx, candidate, job, types.DispatchStudyRequest{
			ProcessingRunID: nonEmptyStringPointer(strings.TrimSpace(processingRunID)),
			Modality:        canonicalStudyServiceModality(job.DICOMModality),
		}, entity.InferenceIngestionProcessingJobSkipReasonModelDisabled, retiredModelSkipMessage)
		return errExecutionNoLongerPending
	}

	resolvedJob, readinessErr := service.resolveCurrentIngestionModel(ctx, job)
	if readinessErr == nil {
		// Until the dispatch is recorded: auto-sleep must not stop the container
		// between its readiness check and the run.
		var endUse func()
		endUse, readinessErr = service.holdModel(ctx, resolvedJob.ContainerID)
		defer endUse()
	}
	if readinessErr == nil {
		readinessErr = service.ensureResolvedInferenceContainerReady(ctx, resolvedJob)
	}
	if readinessErr == nil {
		// The container is awake: its rule for a partial exam is read and
		// kept for when it sleeps (partial_exam.go).
		service.seedPartialExamRule(ctx, resolvedJob)
	}
	if readinessErr != nil {
		err := readinessErr
		ObserveStudyServiceDispatchAttempt("permanent_error", 0)
		if persistErr := service.persistDispatchFailure(candidate.ID, err); persistErr != nil {
			log.Printf("[Ingestion dispatch] cannot persist model container readiness failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
				candidate.ID, job.ID, requestID, persistErr,
			)
		}
		service.recordKnownProcessingExecutionDispatchFailure(
			ctx, candidate, job, processingRunID, committedExecutionID, err,
		)
		return err
	}

	// What the run is sent is written on its execution before anything is
	// sent (partial_exam.go): without it the run is not sent.
	coverage, partialJobIDs, coverageErr := service.examCoverageForDispatch(ctx, candidate, job, processingRunID, selectionOf(selection))
	if coverageErr != nil {
		ObserveStudyServiceDispatchAttempt("permanent_error", 0)
		if persistErr := service.persistDispatchFailure(candidate.ID, coverageErr); persistErr != nil {
			log.Printf("[Ingestion dispatch] cannot persist exam coverage failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
				candidate.ID, job.ID, requestID, persistErr,
			)
		}
		service.recordKnownProcessingExecutionDispatchFailure(
			ctx, candidate, job, processingRunID, committedExecutionID, coverageErr,
		)
		return coverageErr
	}

	dispatchRequest, err := service.BuildStudyServiceDispatchRequest(ctx, types.BuildStudyServiceDispatchRequestInput{
		IngestionJob:          resolvedJob,
		Candidate:             candidate,
		ProcessingRunID:       nonEmptyStringPointer(strings.TrimSpace(processingRunID)),
		ProcessingExecutionID: nonEmptyStringPointer(strings.TrimSpace(processingExecutionID)),
		DispatchIntent:        dispatchIntent,
		RequestID:             &requestID,
		SeriesInstanceUIDs:    selectionOf(selection).SeriesInstanceUIDs,
		RunPhase:              selectionOf(selection).RunPhase,
		PartialExam:           selectionOf(selection).PartialExam,
		ExamCoverage:          coverage,
	})
	if err != nil {
		ObserveStudyServiceDispatchAttempt("permanent_error", 0)
		if persistErr := service.persistDispatchFailure(candidate.ID, err); persistErr != nil {
			log.Printf("[Ingestion dispatch] cannot persist dispatch failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
				candidate.ID, job.ID, requestID, persistErr,
			)
		}
		service.recordKnownProcessingExecutionDispatchFailure(
			ctx, candidate, job, processingRunID, processingExecutionID, err,
		)
		return err
	}
	// What the request says of the exam is what the execution says, whoever
	// built the request.
	dispatchRequest.ExamCoverage = examCoverageWire(coverage)

	// Each attempt holds the execution from the pending check until its answer
	// is recorded. The wait before the next attempt holds nothing, so a user can
	// cancel the execution while study-service is down; the next check then
	// finds it cancelled and sends nothing.
	release := func() {}
	defer func() { release() }()
	retrySchedule := append([]time.Duration(nil), studyServiceDispatchRetrySchedule...)
	for attemptIndex, delay := range retrySchedule {
		release()
		release = func() {}
		if delay > 0 {
			time.Sleep(delay)
		}
		if strings.TrimSpace(processingRunID) != "" {
			release = studyServiceDispatchHandoffs.acquire(
				studyServiceDispatchKey(candidate.TenantID, processingRunID, candidate.ID, job.ModelName),
			)
			stillPending, _, checkErr := service.shouldDispatchCommittedProcessingExecution(
				ctx, candidate, job, processingRunID, processingExecutionID, dispatchIntent,
			)
			if checkErr != nil {
				log.Printf("[Ingestion dispatch] cannot check the execution before sending it candidate_id=%s ingestion_job_id=%s request_id=%s attempt=%d err=%v",
					candidate.ID, job.ID, requestID, attemptIndex+1, checkErr)
				if attemptIndex < len(retrySchedule)-1 {
					continue
				}
				if persistErr := service.persistDispatchFailure(candidate.ID, checkErr); persistErr != nil {
					log.Printf("[Ingestion dispatch] cannot persist dispatch failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
						candidate.ID, job.ID, requestID, persistErr)
				}
				service.recordFailedProcessingDispatch(ctx, candidate, job, dispatchRequest, checkErr)
				return checkErr
			}
			if !stillPending {
				log.Printf("[Ingestion dispatch] not sent, the execution is no longer pending candidate_id=%s ingestion_job_id=%s request_id=%s attempt=%d",
					candidate.ID, job.ID, requestID, attemptIndex+1)
				return errExecutionNoLongerPending
			}
		}

		attemptCtx, cancel := context.WithTimeout(ctx, studyServiceDispatchAttemptTimeout)
		attemptStartedAt := time.Now()
		dispatchResponse, dispatchErr := service.DispatchStudy(attemptCtx, dispatchRequest)
		attemptDuration := time.Since(attemptStartedAt)
		cancel()

		if dispatchErr == nil {
			correlationErr := validateManualDispatchResponseCorrelation(dispatchRequest, dispatchResponse)
			if correlationErr == nil {
				// The job that answers is the one of this run: of the kind
				// that was sent, and never the job of a run on a part of
				// the exam for the run on the whole of it.
				correlationErr = validateExamCoverageResponse(dispatchRequest, dispatchResponse, partialJobIDs)
			}
			if correlationErr != nil {
				ObserveStudyServiceDispatchAttempt("permanent_error", attemptDuration)
				if persistErr := service.persistDispatchFailure(candidate.ID, correlationErr); persistErr != nil {
					log.Printf("[Ingestion dispatch] cannot persist manual response correlation failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
						candidate.ID, job.ID, requestID, persistErr,
					)
				}
				attentionReasonCode := entity.InferenceIngestionProcessingRunAttentionDispatchFailed
				if dispatchResponse.StatusCode == http.StatusAccepted {
					attentionReasonCode = entity.InferenceIngestionProcessingRunAttentionStateConflict
				}
				service.recordFailedProcessingDispatchWithAttention(
					ctx, candidate, job, dispatchRequest, correlationErr, attentionReasonCode,
				)
				return correlationErr
			}
			if recordErr := service.recordQueuedProcessingDispatch(ctx, candidate, job, dispatchRequest, dispatchResponse); recordErr != nil {
				persistErr := fmt.Errorf("study-service accepted job but Go could not persist dispatch state: %w", recordErr)
				ObserveStudyServiceDispatchAttempt("persistence_error", attemptDuration)
				if candidateErr := service.persistDispatchFailure(candidate.ID, persistErr); candidateErr != nil {
					log.Printf("[Ingestion dispatch] cannot persist accepted-job state failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
						candidate.ID, job.ID, requestID, candidateErr,
					)
				}
				if attentionErr := service.markProcessingRunDispatchAttention(ctx, candidate.TenantID, trimmedPointerValue(dispatchRequest.ProcessingRunID)); attentionErr != nil {
					log.Printf("[Ingestion dispatch] cannot mark accepted-job persistence failure for attention candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
						candidate.ID, job.ID, requestID, attentionErr,
					)
				}
				return persistErr
			}

			if clearErr := service.InferenceCommandRepositoryInterface.UpdateCandidateDispatchState(repositoryTypes.UpdateCandidateDispatchState{
				ID:                candidate.ID,
				LastDispatchError: nil,
			}); clearErr != nil {
				log.Printf("[Ingestion dispatch] cannot clear dispatch error candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
					candidate.ID, job.ID, requestID, clearErr,
				)
			}
			outcome := "success"
			if dispatchResponse.AlreadyPresent {
				outcome = "already_present"
			}
			ObserveStudyServiceDispatchAttempt(outcome, attemptDuration)
			log.Printf("[Ingestion dispatch] dispatched candidate_id=%s ingestion_job_id=%s request_id=%s study_service_job_id=%s already_present=%t attempt=%d",
				candidate.ID,
				job.ID,
				requestID,
				dispatchResponse.JobID,
				dispatchResponse.AlreadyPresent,
				attemptIndex+1,
			)
			return nil
		}

		httpErr := &DispatchStudyHTTPError{}
		if errors.As(dispatchErr, &httpErr) {
			if isModelRetiredDispatchError(*httpErr) {
				// study-service has the model on its own list: skipped here
				// too, never a failure and never retried.
				service.recordSkippedProcessingDispatch(ctx, candidate, job, dispatchRequest,
					entity.InferenceIngestionProcessingJobSkipReasonModelDisabled, retiredModelSkipMessage)
				ObserveStudyServiceDispatchAttempt("skipped_model_retired", attemptDuration)
				log.Printf("[Ingestion dispatch] skipped candidate_id=%s ingestion_job_id=%s request_id=%s reason=model_retired",
					candidate.ID, job.ID, requestID)
				return nil
			}
			if isNoSeriesForModalityDispatchError(*httpErr) &&
				service.recordSkippedProcessingDispatch(ctx, candidate, job, dispatchRequest,
					entity.InferenceIngestionProcessingJobSkipReasonNoUsableDICOM, noSeriesForModalitySkipMessage(dispatchRequest.Modality)) {
				// The study holds no series the model can read (for example
				// only a secondary capture): nothing failed and nothing is
				// left to retry, so the execution is skipped, not failed.
				ObserveStudyServiceDispatchAttempt("skipped_no_series", attemptDuration)
				log.Printf("[Ingestion dispatch] skipped candidate_id=%s ingestion_job_id=%s request_id=%s skip_reason=%s modality=%s",
					candidate.ID, job.ID, requestID, entity.InferenceIngestionProcessingJobSkipReasonNoUsableDICOM, dispatchRequest.Modality)
				return nil
			}
			if !shouldRetryStudyServiceDispatchHTTPError(*httpErr) || attemptIndex == len(retrySchedule)-1 {
				ObserveStudyServiceDispatchAttempt("permanent_error", attemptDuration)
				if persistErr := service.persistDispatchFailure(candidate.ID, dispatchErr); persistErr != nil {
					log.Printf("[Ingestion dispatch] cannot persist dispatch failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
						candidate.ID, job.ID, requestID, persistErr,
					)
				}
				service.recordFailedProcessingDispatch(ctx, candidate, job, dispatchRequest, dispatchErr)
				return dispatchErr
			}

			ObserveStudyServiceDispatchAttempt("transient_error", attemptDuration)
			if httpErr.StatusCode == http.StatusTooManyRequests && httpErr.RetryAfter > 0 && attemptIndex+1 < len(retrySchedule) {
				retrySchedule[attemptIndex+1] = boundedRetryAfter(httpErr.RetryAfter)
			}
			log.Printf("[Ingestion dispatch] retrying transient HTTP error candidate_id=%s ingestion_job_id=%s request_id=%s attempt=%d status=%d err=%v",
				candidate.ID,
				job.ID,
				requestID,
				attemptIndex+1,
				httpErr.StatusCode,
				dispatchErr,
			)
			continue
		}

		ObserveStudyServiceDispatchAttempt("transient_error", attemptDuration)
		if attemptIndex == len(retrySchedule)-1 {
			if persistErr := service.persistDispatchFailure(candidate.ID, dispatchErr); persistErr != nil {
				log.Printf("[Ingestion dispatch] cannot persist dispatch failure candidate_id=%s ingestion_job_id=%s request_id=%s err=%v",
					candidate.ID, job.ID, requestID, persistErr,
				)
			}
			service.recordFailedProcessingDispatch(ctx, candidate, job, dispatchRequest, dispatchErr)
			return dispatchErr
		}

		log.Printf("[Ingestion dispatch] retrying network error candidate_id=%s ingestion_job_id=%s request_id=%s attempt=%d err=%v",
			candidate.ID,
			job.ID,
			requestID,
			attemptIndex+1,
			dispatchErr,
		)
	}

	return nil
}

// resolveCurrentIngestionModel follows the tenant's current registration without
// rewriting the stored ingestion job or any historical processing execution.
func (service *InferenceCommandService) resolveCurrentIngestionModel(ctx context.Context, job entity.InferenceIngestionJob) (entity.InferenceIngestionJob, error) {
	modelID := strings.TrimSpace(job.ModelID)
	if modelID == "" {
		return job, nil // Legacy jobs without a registration reference retain their explicit target.
	}
	if strings.TrimSpace(job.TenantID) == "" || service.InferenceQueryRepositoryInterface == nil {
		return job, errors.New(apiError.MissingRecord)
	}
	model, err := service.selectIngestionRegistration(ctx, job)
	if err != nil {
		return job, err
	}
	if model.TenantID != job.TenantID || strings.TrimSpace(model.ContainerID) == "" {
		return job, errors.New(apiError.MissingRecord)
	}
	currentContainer := strings.TrimSpace(model.ContainerID)

	job.ContainerID = currentContainer
	return job, nil
}

func (service *InferenceCommandService) ensureInferenceContainerReady(ctx context.Context, job entity.InferenceIngestionJob) error {
	resolved, err := service.resolveCurrentIngestionModel(ctx, job)
	if err != nil {
		return err
	}
	return service.ensureResolvedInferenceContainerReady(ctx, resolved)
}

func (service *InferenceCommandService) ensureResolvedInferenceContainerReady(ctx context.Context, job entity.InferenceIngestionJob) error {
	containerID := strings.TrimSpace(job.ContainerID)
	if containerID == "" {
		return fmt.Errorf("inference model %s has no registered container", strings.TrimSpace(job.ModelName))
	}
	if service.DockerSDKInterface == nil {
		return errors.New("inference container lifecycle service is unavailable")
	}
	if service.DockerInferenceAPIInterface == nil {
		return errors.New("inference container readiness service is unavailable")
	}

	timeout := service.inferenceContainerReadinessTimeout
	if timeout <= 0 {
		timeout = defaultInferenceContainerReadinessTimeout
	}
	poll := service.inferenceContainerReadinessPollInterval
	if poll <= 0 {
		poll = defaultInferenceContainerReadinessPollInterval
	}
	_, _, err := containerready.Ensure(ctx, service.DockerSDKInterface, service.DockerInferenceAPIInterface, containerID, timeout, poll)
	return err
}

func validateManualDispatchResponseCorrelation(request types.DispatchStudyRequest, response types.DispatchStudyResponse) error {
	if request.DispatchIntent != types.DispatchStudyIntentManualReprocess {
		return nil
	}

	expectedRunID := trimmedPointerValue(request.ProcessingRunID)
	expectedExecutionID := trimmedPointerValue(request.ProcessingExecutionID)
	if strings.TrimSpace(response.JobID) == "" ||
		expectedRunID == "" ||
		expectedExecutionID == "" ||
		trimmedPointerValue(response.ProcessingRunID) != expectedRunID ||
		trimmedPointerValue(response.ProcessingExecutionID) != expectedExecutionID {
		return errManualDispatchCorrelation
	}

	return nil
}

func (service *InferenceCommandService) recordKnownProcessingExecutionDispatchFailure(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	processingRunID string,
	processingExecutionID string,
	dispatchErr error,
) {
	processingRunID = strings.TrimSpace(processingRunID)
	processingExecutionID = strings.TrimSpace(processingExecutionID)
	if processingRunID == "" || processingExecutionID == "" {
		return
	}
	job.ModelName = strings.TrimSpace(job.ModelName) // as shouldDispatchCommittedProcessingExecution looks it up
	service.failPendingExecution(
		ctx, candidate, job, processingRunID, processingExecutionID, canonicalStudyServiceModality(job.DICOMModality),
		dispatchErr, entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	)
}

// failPendingExecution ends an execution study-service never accepted. An
// execution that is no longer pending (a callback, a cancellation or the
// expiry came first) keeps its state.
func (service *InferenceCommandService) failPendingExecution(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	processingRunID, executionID, modality string,
	dispatchErr error,
	attentionReasonCode string,
) {
	pending := entity.InferenceIngestionProcessingJobStatusPending
	transition, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
		ctx,
		repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID:        candidate.TenantID,
			ProcessingRunID: processingRunID,
			ExecutionID:     executionID,
			CandidateID:     candidate.ID,
			ModelName:       job.ModelName,
			Status:          entity.InferenceIngestionProcessingJobStatusFailed,
			ExpectedStatus:  &pending,
			ModelVersion:    nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:        nonEmptyStringPointer(strings.TrimSpace(modality)),
			ErrorMessage:    stringPointer(dispatchErr.Error()),
			AttentionReasonsToAdd: entity.InferenceIngestionProcessingRunAttentionReasons{{
				Code: attentionReasonCode,
			}},
		},
	)
	if err != nil {
		log.Printf("[Ingestion dispatch] cannot fail execution candidate_id=%s processing_run_id=%s execution_id=%s err=%v",
			candidate.ID, processingRunID, executionID, err)
		return
	}
	if !transition.Changed {
		log.Printf("[Ingestion dispatch] dispatch failure not recorded, execution already moved on candidate_id=%s processing_run_id=%s execution_id=%s status=%s",
			candidate.ID, processingRunID, executionID, transition.Execution.Status)
		return
	}
	if processingRunID != "" {
		service.publishCommittedWorklistNotification(ctx, transition)
	}
}

func (service *InferenceCommandService) shouldDispatchCommittedProcessingExecution(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	processingRunID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
) (bool, string, error) {
	processingRunID = strings.TrimSpace(processingRunID)
	if processingRunID == "" {
		return true, "", nil
	}

	execution, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
		ctx,
		strings.TrimSpace(candidate.TenantID),
		processingRunID,
		strings.TrimSpace(candidate.ID),
		strings.TrimSpace(job.ModelName),
	)
	if err != nil {
		return false, "", fmt.Errorf("cannot dispatch execution outside committed processing run: %w", err)
	}

	committedExecutionID := strings.TrimSpace(execution.ID)
	if dispatchIntent == types.DispatchStudyIntentManualReprocess &&
		strings.TrimSpace(processingExecutionID) != committedExecutionID {
		return false, committedExecutionID, errManualDispatchExecutionOwnership
	}

	return execution.Status == entity.InferenceIngestionProcessingJobStatusPending, committedExecutionID, nil
}

func (service *InferenceCommandService) persistDispatchFailure(candidateID string, dispatchErr error) error {
	return service.InferenceCommandRepositoryInterface.UpdateCandidateDispatchState(repositoryTypes.UpdateCandidateDispatchState{
		ID:                candidateID,
		LastDispatchError: stringPointer(dispatchErr.Error()),
	})
}

func (service *InferenceCommandService) recordQueuedProcessingDispatch(ctx context.Context, candidate entity.InferenceIngestionCandidate, job entity.InferenceIngestionJob, dispatchRequest types.DispatchStudyRequest, dispatchResponse types.DispatchStudyResponse) error {
	studyServiceJobID := strings.TrimSpace(dispatchResponse.JobID)
	if studyServiceJobID == "" {
		return errors.New("study-service accepted dispatch without a job ID")
	}

	if processingRunID := trimmedPointerValue(dispatchRequest.ProcessingRunID); processingRunID != "" {
		existing, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
			ctx, candidate.TenantID, processingRunID, candidate.ID, job.ModelName,
		)
		if err != nil {
			return fmt.Errorf("cannot load correlated queued execution: %w", err)
		}
		if err := service.recordAcceptedDispatch(
			ctx, candidate, job, processingRunID, existing.ID, dispatchRequest.Modality, studyServiceJobID,
		); err != nil {
			return fmt.Errorf("cannot persist correlated queued execution: %w", err)
		}
		return nil
	}

	err := service.InferenceCommandRepositoryInterface.InsertInferenceIngestionProcessingJob(repositoryTypes.AddInferenceIngestionProcessingJob{
		ID:                generateID(),
		CandidateID:       candidate.ID,
		TenantID:          candidate.TenantID,
		ModelName:         job.ModelName,
		ModelVersion:      nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
		Modality:          nonEmptyStringPointer(strings.TrimSpace(dispatchRequest.Modality)),
		Status:            entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: &studyServiceJobID,
	})
	if err == nil {
		return nil
	}

	if err.Error() == apiError.DuplicateRecord {
		existing, queryErr := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionProcessingJobByCandidateModel(candidate.ID, job.ModelName)
		if queryErr != nil {
			return fmt.Errorf("cannot load duplicate queued processing dispatch: %w", queryErr)
		}

		updateErr := service.recordAcceptedDispatch(
			ctx, candidate, job, trimmedPointerValue(existing.ProcessingRunID), existing.ID, dispatchRequest.Modality, studyServiceJobID,
		)
		if updateErr != nil {
			return fmt.Errorf("cannot update duplicate queued processing dispatch: %w", updateErr)
		}
		return nil
	}

	return fmt.Errorf("cannot persist queued processing dispatch: %w", err)
}

// recordAcceptedDispatch queues an execution study-service accepted. The job's
// own callbacks can arrive first: the execution then keeps the later state.
func (service *InferenceCommandService) recordAcceptedDispatch(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	processingRunID, executionID, modality, studyServiceJobID string,
) error {
	transition, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
		ctx,
		repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID:          candidate.TenantID,
			ProcessingRunID:   processingRunID,
			ExecutionID:       executionID,
			CandidateID:       candidate.ID,
			ModelName:         job.ModelName,
			Status:            entity.InferenceIngestionProcessingJobStatusQueued,
			ModelVersion:      nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:          nonEmptyStringPointer(strings.TrimSpace(modality)),
			StudyServiceJobID: &studyServiceJobID,
		},
	)
	if err != nil {
		return err
	}
	if transition.Outcome == repositoryTypes.ProcessingTransitionOutcomeIgnored {
		log.Printf("[Ingestion dispatch] accepted dispatch did not queue the execution, it already moved on candidate_id=%s processing_run_id=%s execution_id=%s study_service_job_id=%s status=%s",
			candidate.ID, processingRunID, executionID, studyServiceJobID, transition.Execution.Status)
	}
	return nil
}

func (service *InferenceCommandService) markProcessingRunDispatchAttention(ctx context.Context, tenantID, processingRunID string) error {
	if strings.TrimSpace(processingRunID) == "" {
		return nil
	}
	_, err := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID: tenantID, ProcessingRunID: processingRunID,
		AttentionReasonsToAdd: entity.InferenceIngestionProcessingRunAttentionReasons{{
			Code: entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
		}},
	})
	return err
}

// studyServiceNoSeriesForModalityDetail is how study-service ingest answers
// (HTTP 400) when the stored study has no series of the requested modality.
const studyServiceNoSeriesForModalityDetail = "no series for modality"

// isNoSeriesForModalityDispatchError reports whether study-service refused the
// dispatch because the study has nothing of the model's modality to process.
func isNoSeriesForModalityDispatchError(err DispatchStudyHTTPError) bool {
	return err.StatusCode == http.StatusBadRequest &&
		strings.Contains(strings.ToLower(err.Body), studyServiceNoSeriesForModalityDetail)
}

func noSeriesForModalitySkipMessage(modality string) string {
	if modality = strings.TrimSpace(modality); modality != "" {
		return fmt.Sprintf("The study has no %s series stored, so there is nothing for the model to analyze", modality)
	}
	return "The study has no series the model can analyze"
}

// recordSkippedProcessingDispatch ends a still-pending execution of a
// processing run as skipped, with code and message. It returns false,
// leaving everything as it was, when the dispatch has no processing run or the
// execution cannot be skipped; the caller then records the failure as before.
func (service *InferenceCommandService) recordSkippedProcessingDispatch(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	dispatchRequest types.DispatchStudyRequest,
	code entity.InferenceIngestionProcessingJobSkipReasonCode,
	message string,
) bool {
	processingRunID := trimmedPointerValue(dispatchRequest.ProcessingRunID)
	if processingRunID == "" || service.InferenceProcessingRunRepositoryInterface == nil {
		return false
	}
	existing, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
		ctx, candidate.TenantID, processingRunID, candidate.ID, job.ModelName,
	)
	if err != nil || existing.Status != entity.InferenceIngestionProcessingJobStatusPending {
		return false
	}
	completedAt := time.Now().UTC()
	transition, err := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
		ctx,
		repositoryTypes.ApplyInferenceIngestionProcessingTransition{
			TenantID:        candidate.TenantID,
			ProcessingRunID: processingRunID,
			ExecutionID:     existing.ID,
			CandidateID:     candidate.ID,
			ModelName:       job.ModelName,
			Status:          entity.InferenceIngestionProcessingJobStatusSkipped,
			ModelVersion:    nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:        nonEmptyStringPointer(strings.TrimSpace(dispatchRequest.Modality)),
			SkipReason: &entity.InferenceIngestionProcessingJobSkipReason{
				Code:    code,
				Message: nonEmptyStringPointer(message),
			},
			CompletedAt:                    &completedAt,
			OnlyIfCancellableBeforeCompute: true,
		},
	)
	if err != nil {
		log.Printf("[Ingestion dispatch] cannot record skipped execution candidate_id=%s processing_run_id=%s model_name=%s err=%v",
			candidate.ID, processingRunID, job.ModelName, err)
		return false
	}
	if !transition.Changed {
		return false
	}
	// Before the usual finalization, which releases the reservation.
	service.refundQuotaWhenNothingWasDispatched(ctx, transition.Run)
	service.publishCommittedWorklistNotification(ctx, transition)
	// The candidate was handled: an earlier dispatch error no longer applies.
	if service.InferenceCommandRepositoryInterface != nil {
		if clearErr := service.InferenceCommandRepositoryInterface.UpdateCandidateDispatchState(repositoryTypes.UpdateCandidateDispatchState{
			ID: candidate.ID, LastDispatchError: nil,
		}); clearErr != nil {
			log.Printf("[Ingestion dispatch] cannot clear dispatch error after skip candidate_id=%s err=%v", candidate.ID, clearErr)
		}
	}
	return true
}

// refundQuotaWhenNothingWasDispatched gives a user's allowance back when the
// run they requested ended with every execution skipped before any reached
// study-service: no inference was accepted, as when the dispatch failed. The
// later release of the same reservation then finds nothing to release.
func (service *InferenceCommandService) refundQuotaWhenNothingWasDispatched(ctx context.Context, run entity.InferenceIngestionProcessingRun) {
	if run.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal || run.StartedAt != nil || run.RequestedByUserID == nil {
		return
	}
	userID := strings.TrimSpace(*run.RequestedByUserID)
	if userID == "" {
		return
	}
	executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, run.TenantID, run.ID)
	if err != nil || len(executions) == 0 {
		return
	}
	for index := range executions {
		if executions[index].Status != entity.InferenceIngestionProcessingJobStatusSkipped || executions[index].HasStudyServiceJob() {
			return
		}
	}
	service.finishInferenceQuotaReservation(&types.InferenceQuotaReservation{
		TenantID: run.TenantID, UserID: userID, ReservationID: run.ID, Units: 1,
		Kind: types.InferenceQuotaReservationQueued,
	}, true)
}

func (service *InferenceCommandService) recordFailedProcessingDispatch(ctx context.Context, candidate entity.InferenceIngestionCandidate, job entity.InferenceIngestionJob, dispatchRequest types.DispatchStudyRequest, dispatchErr error) {
	service.recordFailedProcessingDispatchWithAttention(
		ctx,
		candidate,
		job,
		dispatchRequest,
		dispatchErr,
		entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
	)
}

func (service *InferenceCommandService) recordFailedProcessingDispatchWithAttention(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	dispatchRequest types.DispatchStudyRequest,
	dispatchErr error,
	attentionReasonCode string,
) {
	if processingRunID := trimmedPointerValue(dispatchRequest.ProcessingRunID); processingRunID != "" {
		existing, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
			ctx, candidate.TenantID, processingRunID, candidate.ID, job.ModelName,
		)
		if err != nil {
			log.Printf("[Ingestion dispatch] cannot load correlated failed execution candidate_id=%s processing_run_id=%s model_name=%s err=%v",
				candidate.ID, processingRunID, job.ModelName, err)
			return
		}
		if existing.Status != entity.InferenceIngestionProcessingJobStatusPending {
			return
		}
		service.failPendingExecution(
			ctx, candidate, job, processingRunID, existing.ID, dispatchRequest.Modality, dispatchErr, attentionReasonCode,
		)
		return
	}

	err := service.InferenceCommandRepositoryInterface.InsertInferenceIngestionProcessingJob(repositoryTypes.AddInferenceIngestionProcessingJob{
		ID:           generateID(),
		CandidateID:  candidate.ID,
		TenantID:     candidate.TenantID,
		ModelName:    job.ModelName,
		ModelVersion: nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
		Modality:     nonEmptyStringPointer(strings.TrimSpace(dispatchRequest.Modality)),
		Status:       entity.InferenceIngestionProcessingJobStatusFailed,
		ErrorMessage: stringPointer(dispatchErr.Error()),
	})
	if err == nil {
		return
	}

	if err.Error() == apiError.DuplicateRecord {
		existing, queryErr := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionProcessingJobByCandidateModel(candidate.ID, job.ModelName)
		if queryErr != nil {
			log.Printf("[Ingestion dispatch] cannot load duplicate failed processing dispatch candidate_id=%s ingestion_job_id=%s err=%v",
				candidate.ID,
				job.ID,
				queryErr,
			)
			return
		}

		service.failPendingExecution(
			ctx, candidate, job, trimmedPointerValue(existing.ProcessingRunID), existing.ID, dispatchRequest.Modality, dispatchErr, attentionReasonCode,
		)
		return
	}

	log.Printf("[Ingestion dispatch] cannot persist failed processing dispatch candidate_id=%s ingestion_job_id=%s err=%v",
		candidate.ID,
		job.ID,
		err,
	)
}

func (service *InferenceCommandService) retrieveStableCandidate(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) (candidateRetrievalResult, error) {
	// The gate (exam_completeness_gate.go): only a complete exam is taken as
	// retrieved without a retrieval. Nothing here waits for an exam to become
	// complete: a candidate that needs time is left queued for a later pass.
	gated := examCompleteGateEnabled()
	query := candidateExamQuery(job, candidate.StudyInstanceUID)
	ownJobIDs := []string(candidate.OrthancJobIDs)
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		if !gated {
			return candidateRetrievalResult{}, err
		}
		// The local store or the database does not answer: the candidate is
		// neither dispatched nor failed for that.
		log.Printf("[Ingestion retrieval worker] cannot verify that the exam is complete candidate_id=%s err=%v", candidate.ID, err)
		return waitingRetrievalResult(examCannotVerify, ownJobIDs), nil
	}

	if decision.Complete {
		// The moves of the candidate, if it has any, stay on its record.
		return localRetrievalResult(decision, ownJobIDs, nil), nil
	}

	if candidateExamIsEmpty(decision, facts, query, candidate) {
		return emptyExamRetrievalResult(), nil
	}

	if len(ownJobIDs) > 0 {
		return service.waitForCandidateRetrieval(ctx, job, candidate, ownJobIDs)
	}

	if decision.waits() {
		// A move someone else started, an upload, images that arrived a
		// moment ago, or a PACS that does not answer.
		return waitingRetrievalResult(decision.Reason, nil), nil
	}

	retrieveResponses, err := service.OrthancCommandServiceInterface.RetrieveModalityStudyBySeries(ctx, orthancServiceTypes.RetrieveModalityStudyBySeries{
		TenantID:         job.TenantID,
		ModalityID:       job.DICOMModality,
		StudyInstanceUID: candidate.StudyInstanceUID,
		ModalityType:     "",
		UserID:           nil,
	})
	if err != nil {
		if err.Error() == apiError.DuplicateRecord {
			decision, _, localErr := service.examCompleteness(ctx, query)
			if localErr != nil {
				if !gated {
					return candidateRetrievalResult{}, localErr
				}
				return waitingRetrievalResult(examCannotVerify, nil), nil
			}
			if gated && decision.Reason == examImagesMissing {
				// The mover found nothing to move, which proves nothing: a
				// PACS that lists no image of a series leaves it "not known".
				// The exam is looked at again; it is accepted only if the
				// PACS lists every image of the short series as stored.
				return waitingRetrievalResult(examImagesMissing, nil), nil
			}
			if decision.Complete {
				return localRetrievalResult(decision, nil, nil), nil
			}
			if decision.waits() {
				return waitingRetrievalResult(decision.Reason, nil), nil
			}
		}

		return candidateRetrievalResult{}, err
	}

	jobIDs := extractOrthancJobIDs(retrieveResponses)
	if len(jobIDs) == 0 {
		return candidateRetrievalResult{
			Outcome:            candidateRetrievalOutcomeFailure,
			LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeFailure)),
			LastRetrievalError: stringPointer("Orthanc retrieve did not return any job IDs"),
		}, nil
	}

	err = service.InferenceCommandRepositoryInterface.SaveCandidateOrthancJobIDs(candidate.ID, jobIDs)
	if err != nil {
		return candidateRetrievalResult{}, err
	}

	return service.waitForCandidateRetrieval(ctx, job, candidate, jobIDs)
}

func (service *InferenceCommandService) waitForCandidateRetrieval(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, orthancJobIDs []string) (candidateRetrievalResult, error) {
	transferDeadline := time.Now().Add(inferenceIngestionRetrievalTimeout)
	studyInstanceUID := candidate.StudyInstanceUID

	for {
		jobs, err := service.OrthancQueryServiceInterface.GetJobsInfo(ctx, orthancJobIDs)
		if err != nil {
			return candidateRetrievalResult{}, err
		}

		if hasOrthancFailure(jobs) {
			failure := orthancFailureDescription(jobs)
			if examCompleteGateEnabled() {
				// A series the PACS announces with more images than it sends
				// fails its move: the candidate says so, in counts, with the
				// move's own error (fifth review, major 4).
				decision, facts, gateErr := service.examCompleteness(ctx, candidateExamQuery(job, studyInstanceUID))
				// Said whatever else the exam waits for (other moves of it
				// may still run), and only for a series that is partly
				// stored: a move that stored nothing failed otherwise.
				if gateErr == nil && !decision.Complete && facts.IncompleteAnnounced > 0 && facts.IncompleteStored > 0 {
					failure = stringPointer(examIncompleteDescription(string(examImagesMissing), facts) + " (" + trimmedPointerValue(failure) + ")")
				}
			}
			return candidateRetrievalResult{
				Outcome:                   candidateRetrievalOutcomeFailure,
				OrthancJobIDs:             orthancJobIDs,
				LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeFailure)),
				LastRetrievalError:        failure,
				LastRetrievalErrorDetails: marshalOrthancJobs(failedOrthancJobs(jobs)),
			}, nil
		}

		if hasOrthancSuccess(jobs) {
			// The moves ended well: the exam is taken as retrieved only once
			// the gate finds it complete (exam_completeness_gate.go).
			query := candidateExamQuery(job, studyInstanceUID)
			decision, facts, localErr := service.examCompleteness(ctx, query)
			if localErr != nil {
				if !examCompleteGateEnabled() {
					return candidateRetrievalResult{}, localErr
				}
				return waitingRetrievalResult(examCannotVerify, orthancJobIDs), nil
			}

			if decision.Complete {
				return localRetrievalResult(decision, orthancJobIDs, jobs), nil
			}

			if !examCompleteGateEnabled() {
				return candidateRetrievalResult{
					Outcome:                   candidateRetrievalOutcomeFailure,
					OrthancJobIDs:             orthancJobIDs,
					LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeFailure)),
					LastRetrievalError:        stringPointer("Orthanc C-MOVE completed but the study is still missing locally"),
					LastRetrievalErrorDetails: marshalOrthancJobs(jobs),
				}, nil
			}

			// Not complete yet. The candidate is queued again without its
			// finished moves and looked at on a later pass: it then waits for
			// a copy at rest, or retrieves once more what is still short.
			reason := decision.Reason
			switch reason {
			case examNotStored:
				return candidateRetrievalResult{
					Outcome:                   candidateRetrievalOutcomeFailure,
					OrthancJobIDs:             orthancJobIDs,
					LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeFailure)),
					LastRetrievalError:        stringPointer("Orthanc C-MOVE completed but the study is still missing locally"),
					LastRetrievalErrorDetails: marshalOrthancJobs(jobs),
				}, nil
			case examImagesMissing:
				log.Printf("[Ingestion retrieval worker] moves ended well but fewer images are stored than the PACS announces candidate_id=%s study=%s series_short=%d",
					candidate.ID, logredact.UID(studyInstanceUID), facts.Missing)
			}
			// The finished moves are dropped; the time the candidate has
			// been queued is kept, so its longest wait still ends.
			if queueErr := service.InferenceCommandRepositoryInterface.SaveCandidateOrthancJobIDs(candidate.ID, nil); queueErr != nil {
				return candidateRetrievalResult{}, queueErr
			}
			return waitingRetrievalResult(reason, nil), nil
		}

		if examCompleteGateEnabled() {
			// The worker does not wait here for an exam (first review of the
			// gate alone, major 1): it would keep its place among the
			// workers from every other exam of the queue. A transfer that
			// has run past its time is a timeout, as before; the time is the
			// one Orthanc counts for the job, so it holds over the passes.
			// The moves are looked at once, whether they wait for a slot or
			// transfer (second review, major 2): the supervisor of the moves
			// drives them, not this worker. Left, the candidate stays queued
			// with its moves and is looked at again on a later pass, after
			// the candidates that were not looked at since.
			if transferRanTooLong(jobs) {
				return candidateRetrievalResult{
					Outcome:                   candidateRetrievalOutcomeTimeout,
					OrthancJobIDs:             orthancJobIDs,
					LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeTimeout)),
					LastRetrievalError:        stringPointer("Orthanc retrieval timed out"),
					LastRetrievalErrorDetails: marshalOrthancJobs(jobs),
				}, nil
			}
			return waitingRetrievalResult(examMoveUnderWay, orthancJobIDs), nil
		} else if time.Now().After(transferDeadline) {
			return candidateRetrievalResult{
				Outcome:                   candidateRetrievalOutcomeTimeout,
				OrthancJobIDs:             orthancJobIDs,
				LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeTimeout)),
				LastRetrievalError:        stringPointer("Orthanc retrieval timed out"),
				LastRetrievalErrorDetails: marshalOrthancJobs(jobs),
			}, nil
		}

		select {
		case <-ctx.Done():
			return candidateRetrievalResult{}, ctx.Err()
		case <-time.After(inferenceIngestionRetrievalPollInterval):
		}
	}
}

func (service *InferenceCommandService) isStudyPresentLocally(ctx context.Context, studyInstanceUID string) (bool, error) {
	localResources, err := service.OrthancAPIInterface.FindLocalResources(ctx, orthancAPITypes.QueryLocalResourceRequest{
		Level: "Study",
		Query: orthancAPITypes.QueryLocalResource{
			StudyInstanceUID: studyInstanceUID,
		},
		Expand: true,
	})
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return false, nil
		}

		return false, err
	}

	return len(localResources) > 0, nil
}

// tenantRetrievedStudy reports whether the tenant retrieved the study into
// the shared Orthanc.
func (service *InferenceCommandService) tenantRetrievedStudy(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	if service.TenantStudies == nil {
		return false, nil
	}
	studies, err := service.TenantStudies.SelectTenantStudies(ctx, tenantID, []string{studyInstanceUID})
	if err != nil {
		return false, errors.New(apiError.DatabaseError)
	}
	return len(studies) > 0, nil
}

// GenerateInferenceModelPredictRequest generates a predict request for inference model
func (service *InferenceCommandService) GenerateInferenceModelPredictRequest(ctx context.Context, tenantID, containerID string, data types.PredictInferenceModel) (dockerInferenceTypes.PredictRequest, string, error) {
	payload := service.newPredictPayloadBudget()
	defer payload.close()
	return service.generateInferenceModelPredictRequest(ctx, tenantID, containerID, data, payload)
}

func (service *InferenceCommandService) generateInferenceModelPredictRequest(ctx context.Context, tenantID, containerID string, data types.PredictInferenceModel, payload *predictPayloadBudget) (dockerInferenceTypes.PredictRequest, string, error) {
	if err := validateBoundedPredictInput(data, configuredInferenceInputLimits()); err != nil {
		ObserveInferenceInputRejection("invalid_input")
		log.Printf("[security] event=inference_input_rejected reason=invalid_input tenant_id=%s container_id=%s series_count=%d", tenantID, containerID, len(data.SeriesInstanceUIDs))
		return dockerInferenceTypes.PredictRequest{}, "", err
	}
	// Validation must happen before sorting so an attacker cannot force
	// unbounded CPU or allocation work with a very large UID collection.
	data.SeriesInstanceUIDs = sortedSeriesInstanceUIDs(data.SeriesInstanceUIDs)

	retrieved, err := service.tenantRetrievedStudy(ctx, tenantID, data.StudyInstanceUID)
	if err != nil {
		return dockerInferenceTypes.PredictRequest{}, "", err
	}
	if !retrieved {
		return dockerInferenceTypes.PredictRequest{}, "", errors.New(apiError.StudyNotAvailableLocally)
	}
	// A direct prediction reads the stored images: like every other run, it
	// starts only on a complete exam (exam_completeness_gate.go).
	if examCompleteGateEnabled() {
		if err := service.requireCompleteExam(ctx, tenantID, data.StudyInstanceUID, data.SeriesInstanceUIDs); err != nil {
			return dockerInferenceTypes.PredictRequest{}, "", err
		}
	}

	// get inference model
	inferenceModel, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByContainer(ctx, tenantID, containerID)
	if err != nil {
		return dockerInferenceTypes.PredictRequest{}, "", err
	}

	// get container model info
	containerInfo, err := service.DockerSDKInterface.GetContainerInfo(ctx, containerID)
	if err != nil {
		return dockerInferenceTypes.PredictRequest{}, "", err
	}

	containerName := containerInfo.Name[1:] // remove "/" prefix

	modelInfo, err := service.DockerInferenceAPIInterface.GetModelInfo(ctx, containerName) // remove "/" prefix
	if err != nil {
		return dockerInferenceTypes.PredictRequest{}, "", errors.New(apiError.DockerInferenceError)
	}
	if retired := RetiredModel(modelInfo.Data.ModelName); retired != nil {
		// The name was not known before (refuseRetiredContainer): it is now.
		return dockerInferenceTypes.PredictRequest{}, "", retired
	}
	if err := validateModelSeriesBounds(modelInfo, len(data.SeriesInstanceUIDs)); err != nil {
		reason := "model_bounds"
		if err.Error() == apiError.InferenceModelConfigurationInvalid {
			reason = "invalid_model_configuration"
		}
		ObserveInferenceInputRejection(reason)
		log.Printf("[security] event=inference_input_rejected reason=%s tenant_id=%s container_id=%s series_count=%d", reason, tenantID, containerID, len(data.SeriesInstanceUIDs))
		return dockerInferenceTypes.PredictRequest{}, "", err
	}

	instances, err := service.listPredictInstances(ctx, data.StudyInstanceUID, data.SeriesInstanceUIDs, payload.limits.MaxInstancesPerSeries)
	if err != nil {
		return dockerInferenceTypes.PredictRequest{}, "", service.rejectPredictDownload(tenantID, containerID, err)
	}

	seriesInstanceImages := map[int]map[int]string{}
	seriesInstanceMetadata := map[int]map[int]interface{}{}

	var m sync.Mutex
	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(payload.limits.MaxParallelDownloads)

	// check payload type
	// if supportedDicomTags = ["*"]
	if len(modelInfo.Data.SupportedDicomTags) == 1 && modelInfo.Data.SupportedDicomTags[0] == "*" {
		/// ---------------------- for DICOM images
		for _, instance := range instances {
			// assign by series number if doesnt exist yet
			if _, ok := seriesInstanceImages[instance.seriesNumber]; !ok {
				seriesInstanceImages[instance.seriesNumber] = make(map[int]string)
			}
		}

		for _, instance := range instances {
			if instance.skip {
				continue
			}

			eg.Go(func() (err error) {
				defer recoverPredictWorkerPanic(&err)
				download, err := payload.reserve(egCtx)
				if err != nil {
					return err
				}
				instanceFile, err := service.OrthancAPIInterface.RetrieveDICOMWebInstanceFile(egCtx, data.StudyInstanceUID, instance.seriesInstanceUID, instance.sopInstanceUID, download)
				download.finish(err == nil)
				if err != nil {
					return err
				}

				encoded := base64.StdEncoding.EncodeToString(instanceFile) // convert to base64
				m.Lock()
				defer m.Unlock()
				seriesInstanceImages[instance.seriesNumber][instance.sopInstanceNumber] = encoded
				return nil
			})
		}
	} else {
		/// ---------------------- for DICOM metadata
		// get allowed dicom tags
		var allowedDICOMTags []string

		for _, supportedDICOMTag := range modelInfo.Data.SupportedDicomTags {
			isAllowed := true
			for _, disallowedTag := range inferenceModel.DisallowedDICOMTags {
				if supportedDICOMTag == disallowedTag {
					isAllowed = false
					break
				}
			}

			if isAllowed {
				allowedDICOMTags = append(allowedDICOMTags, supportedDICOMTag)
			}
		}

		for _, instance := range instances {
			// assign by series number if doesnt exist yet
			if _, ok := seriesInstanceMetadata[instance.seriesNumber]; !ok {
				seriesInstanceMetadata[instance.seriesNumber] = make(map[int]interface{})
			}
		}

		for _, instance := range instances {
			if instance.skip {
				continue
			}

			// assign reserved tags, in RTSTRUCT those required for RTSTRUCT
			reservedTags := []string{"7FE00010"}
			if instance.rtstruct {
				reservedTags = []string{"30060020", "30060039", "30060080", "300E0002"}
			}
			instanceDICOMTags := slices.Clone(allowedDICOMTags)
			for _, tag := range reservedTags {
				if !slices.Contains(instanceDICOMTags, tag) {
					instanceDICOMTags = append(instanceDICOMTags, tag)
				}
			}

			eg.Go(func() (err error) {
				defer recoverPredictWorkerPanic(&err)
				// get instance metadata
				download, err := payload.reserve(egCtx)
				if err != nil {
					return err
				}
				instanceMetadata, err := service.OrthancAPIInterface.RetrieveDICOMWebInstanceMetadata(egCtx, data.StudyInstanceUID, instance.seriesInstanceUID, instance.sopInstanceUID, download)
				download.finish(false)
				if err != nil {
					return err
				}

				// prepare allowed instance metadata
				allowedInstanceMetadata := map[string]interface{}{}

				for _, instanceMetadataMap := range instanceMetadata {
					for _, allowedDICOMTag := range instanceDICOMTags {
						if _, ok := instanceMetadataMap[allowedDICOMTag]; ok {
							allowedInstanceMetadata[allowedDICOMTag] = instanceMetadataMap[allowedDICOMTag]
						}
					}

					// iterate all tags and convert BulkDataURI to InlineBinary
					for key := range allowedInstanceMetadata {
						if metadata, ok := allowedInstanceMetadata[key].(map[string]interface{}); ok {
							if bulkDataURI, hasBulkData := metadata["BulkDataURI"].(string); hasBulkData {
								// convert bulk data URI to inline binary
								download, err := payload.reserve(egCtx)
								if err != nil {
									return err
								}
								inlineBinary, err := dicomUtils.ConvertBulkDataURIToInlineBinary(egCtx, bulkDataURI, download)
								download.finish(err == nil)
								if err != nil {
									return err
								}

								metadata["InlineBinary"] = inlineBinary
								delete(metadata, "BulkDataURI")
							}
						}
					}
				}

				m.Lock()
				defer m.Unlock()
				seriesInstanceMetadata[instance.seriesNumber][instance.sopInstanceNumber] = allowedInstanceMetadata
				return nil
			})
		}
	}

	// wait for all goroutines to finish
	if err := eg.Wait(); err != nil {
		return dockerInferenceTypes.PredictRequest{}, "", service.rejectPredictDownload(tenantID, containerID, err)
	}

	actualSeriesCount := nonEmptySeriesCount(seriesInstanceImages)
	if len(seriesInstanceImages) == 0 {
		actualSeriesCount = nonEmptySeriesCount(seriesInstanceMetadata)
	}
	if err := validateModelSeriesBounds(modelInfo, actualSeriesCount); err != nil {
		ObserveInferenceInputRejection("model_bounds")
		log.Printf("[security] event=inference_input_rejected reason=model_bounds stage=retrieved tenant_id=%s container_id=%s series_count=%d", tenantID, containerID, actualSeriesCount)
		return dockerInferenceTypes.PredictRequest{}, "", err
	}

	// create predict request
	predictRequest := dockerInferenceTypes.PredictRequest{
		SeriesInstanceImages:   seriesInstanceImages,
		SeriesInstanceMetadata: seriesInstanceMetadata,
		AdditionalMetadata:     declaredAdditionalMetadata(modelInfo.Data.SupportedAdditionalMetadata, data.SeriesInstanceUIDs, data.AdditionalMetadata),
		OutputMode:             dockerInferenceTypes.OutputMode(inferenceModel.OutputMode),
	}

	// The model reads other models' stored results: api-pacs resolves the runs
	// the user picked. A client-sent upstreamResults never gets here (not declared).
	if modelInfo.Data.UpstreamInputs != nil && service.UpstreamResults != nil {
		if runs := UpstreamRunsFromMetadata(data.AdditionalMetadata); len(runs) > 0 {
			results := service.UpstreamResults.ResolveUpstreamResults(ctx, tenantID, data.StudyInstanceUID, modelInfo.Data.UpstreamInputs, runs, data.AllowModel)
			if role, refused := UpstreamPhaseRefused(results); refused {
				// A run of another procedure phase is not an upstream input:
				// nothing is predicted from it, nor without it. The caller
				// gets 400 INFERENCE_INPUT_INVALID (writeInferenceInputError).
				ObserveInferenceInputRejection("upstream_phase")
				log.Printf("[security] event=inference_input_rejected reason=upstream_phase tenant_id=%s container_id=%s role=%s", tenantID, containerID, role)
				return dockerInferenceTypes.PredictRequest{}, "", errors.New(apiError.InferenceInputInvalid)
			}
			if len(results) > 0 {
				if predictRequest.AdditionalMetadata == nil {
					predictRequest.AdditionalMetadata = map[string]interface{}{}
				}
				predictRequest.AdditionalMetadata[UpstreamResultsMetadataKey] = results
			}
		}
	}

	// override OutputMode to JSON if ForceJSON is true
	if data.ForceJSON != nil && *data.ForceJSON {
		predictRequest.OutputMode = dockerInferenceTypes.OutputModeJSON
	}

	return predictRequest, containerName, nil
}

// ImportInferenceIngestionJobs imports inference ingestion jobs
func (service *InferenceCommandService) ImportInferenceIngestionJobs(ctx context.Context, data []types.CreateInferenceIngestionJob) error {
	for _, job := range data {
		if err := service.CreateInferenceIngestionJob(ctx, job); err != nil {
			return err
		}
	}
	return nil
}

// PredictInferenceModel predicts an inference model
func (service *InferenceCommandService) PredictInferenceModel(ctx context.Context, tenantID, containerID string, userID *string, data types.PredictInferenceModel) (dockerInferenceTypes.PredictResponse, error) {
	// TODO: remove this
	predictionStartTime := time.Now()

	if err := service.refuseRetiredContainer(ctx, tenantID, containerID); err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	endUse, err := service.beginModelUse(containerID)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	defer endUse()
	payload := service.newPredictPayloadBudget()
	defer payload.close()
	predictRequest, containerName, err := service.generateInferenceModelPredictRequest(ctx, tenantID, containerID, data, payload)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}

	predictionResult, err := service.runDirectPrediction(ctx, tenantID, containerID, containerName, userID, data, predictRequest)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	if predictRequest.OutputMode == dockerInferenceTypes.OutputModeWebApp {
		if err := service.grantWebAppViewer(tenantID, containerID, containerName, predictionResult.Data); err != nil {
			return dockerInferenceTypes.PredictResponse{}, err
		}
	}

	// TODO: remove this
	predictionEndTime := time.Since(predictionStartTime)
	log.Printf("[prediction] predict call took %f seconds", predictionEndTime.Seconds())

	// log to elasticsearch
	if userID != nil {
		go func() {
			user, err := service.UserQueryServiceInterface.GetTenantUserByID(ctx, tenantID, *userID)
			if err != nil {
				log.Println(err)
				return
			}

			tenant, err := service.TenantQueryServiceInterface.GetTenantByID(ctx, tenantID)
			if err != nil {
				log.Println(err)
				return
			}

			// Get inference model data for logging
			inferenceModel, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByContainer(ctx, tenantID, containerID)
			if err != nil {
				log.Println(err)
				return
			}

			// get model info
			modelInfo, err := service.DockerInferenceAPIInterface.GetModelInfo(ctx, containerName)
			if err != nil {
				log.Println(err)
				return
			}

			modelID := modelInfo.Data.ModelID
			if len(modelID) == 0 {
				modelID = modelInfo.Data.ModelName
			}

			_, err = service.ElasticsearchCommandServiceInterface.CreatePredictInferenceModelLog(ctx, elasticsearchTypes.CreatePredictInferenceModelLog{
				TenantID:           tenant.ID,
				TenantName:         tenant.Name,
				UserID:             user.ID,
				Email:              user.Email,
				Name:               user.Name,
				ContainerID:        containerID,
				ContainerName:      containerName,
				InferenceModelID:   inferenceModel.ID,
				InferenceModelName: inferenceModel.Name,
				DockerImage:        inferenceModel.DockerImage,
				Model:              fmt.Sprintf("%s-%s", modelID, modelInfo.Data.Version), // {modelID/modelName-version}
				StudyInstanceUID:   data.StudyInstanceUID,
				SeriesInstanceUIDs: data.SeriesInstanceUIDs,
				AdditionalMetadata: data.AdditionalMetadata,
			})
			if err != nil {
				log.Println(err)
				return
			}
		}()
	}

	return predictionResult, nil
}

// runDirectPrediction runs a direct /predict call under the user's quota and
// logs it: the inference-start once the quota admits the call, before the
// model runs, the human-output after. A call the quota rejects never ran and
// is not logged. The result names the logged run (MedLogRunID).
func (service *InferenceCommandService) runDirectPrediction(
	ctx context.Context,
	tenantID, containerID, containerName string,
	userID *string,
	data types.PredictInferenceModel,
	predictRequest dockerInferenceTypes.PredictRequest,
) (dockerInferenceTypes.PredictResponse, error) {
	execution := service.directPredictionLog(tenantID, containerName, userID, data)
	result, err := service.predictInferenceModelWithQuota(ctx, tenantID, containerID, containerName, userID, predictRequest, execution.start)
	execution.finish(ctx, err)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	result.MedLogRunID = execution.runID()
	return result, nil
}

func (service *InferenceCommandService) predictInferenceModelWithQuota(
	ctx context.Context,
	tenantID string,
	containerID string,
	containerName string,
	userID *string,
	predictRequest dockerInferenceTypes.PredictRequest,
	admitted func(context.Context),
) (dockerInferenceTypes.PredictResponse, error) {
	var quotaReservation *types.InferenceQuotaReservation
	if userID != nil {
		trimmedUserID := strings.TrimSpace(*userID)
		if trimmedUserID == "" || service.InferenceQuotaManagerInterface == nil {
			ObserveInferenceQuotaEvent("unavailable")
			return dockerInferenceTypes.PredictResponse{}, errors.New(apiError.InferenceQuotaUnavailable)
		}
		quotaReservation = &types.InferenceQuotaReservation{
			TenantID: tenantID, UserID: trimmedUserID, ReservationID: generateID(), Units: 1,
			Kind: types.InferenceQuotaReservationInteractive,
		}
		if _, err := service.InferenceQuotaManagerInterface.Reserve(ctx, *quotaReservation); err != nil {
			return dockerInferenceTypes.PredictResponse{}, err
		}
	}

	if admitted != nil {
		admitted(ctx)
	}
	predictionResult, err := service.predictPreparedInferenceModel(ctx, containerID, containerName, predictRequest)
	if err != nil {
		service.finishInferenceQuotaReservation(quotaReservation, true)
		return dockerInferenceTypes.PredictResponse{}, err
	}
	service.finishInferenceQuotaReservation(quotaReservation, false)
	return predictionResult, nil
}

// beginModelUse marks a use of a container for auto-sleep. It is refused while
// auto-sleep is stopping that container.
func (service *InferenceCommandService) beginModelUse(containerID string) (end func(), err error) {
	if service.ModelPower == nil {
		return func() {}, nil
	}
	end, ok := service.ModelPower.Begin(containerID)
	if !ok {
		return end, errors.New(apiError.ModelGoingToSleep)
	}
	return end, nil
}

// holdModel marks a use of a container for a run that is already accepted. It
// waits for the end of an auto-sleep stop instead of failing the run.
func (service *InferenceCommandService) holdModel(ctx context.Context, containerID string) (end func(), err error) {
	if service.ModelPower == nil {
		return func() {}, nil
	}
	end, ok := service.ModelPower.Hold(ctx, strings.TrimSpace(containerID))
	if !ok {
		return end, errors.New(apiError.ModelGoingToSleep)
	}
	return end, nil
}

// PredictPreparedInferenceModel authorizes an internal prepared request against
// the tenant's model registry before using the same predictor as user traffic.
func (service *InferenceCommandService) PredictPreparedInferenceModel(
	ctx context.Context,
	tenantID string,
	containerRef string,
	predictRequest dockerInferenceTypes.PredictRequest,
) (dockerInferenceTypes.PredictResponse, error) {
	tenantID = strings.TrimSpace(tenantID)
	containerRef = strings.TrimSpace(containerRef)
	if tenantID == "" || containerRef == "" {
		return dockerInferenceTypes.PredictResponse{}, errors.New(apiError.InvalidPayload)
	}
	execution := service.gatewayCallLog(ctx, tenantID, containerRef)
	if deployment, ok := entity.ExpectedDeployment(ctx); ok {
		pinned, err := service.PinPreparedDeployment(ctx, tenantID, deployment)
		if err != nil {
			if execution != nil && err.Error() == apiError.InferenceUpgradeConflict {
				// The caller asked for a deployment that is no longer active:
				// its job fails here, so the log says so.
				execution.setLocal("x-error_code", "inference-upgrade-conflict")
				execution.start(ctx)
				execution.finish(ctx, err)
			}
			return dockerInferenceTypes.PredictResponse{}, err
		}
		containerRef = pinned
	}

	containerInfo, err := service.resolvePreparedInferenceContainer(ctx, tenantID, containerRef)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	containerID := strings.TrimSpace(containerInfo.ID)
	containerName := strings.TrimPrefix(strings.TrimSpace(containerInfo.Name), "/")
	if containerID == "" || containerName == "" {
		return dockerInferenceTypes.PredictResponse{}, errors.New(apiError.DockerError)
	}
	if err := service.refuseRetiredPreparedRun(ctx, tenantID, containerID); err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	// Counted under the resolved ID: a name or a pinned deployment can mean
	// another container than the reference suggests.
	endUse, err := service.beginModelUse(containerID)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	defer endUse()

	if execution != nil {
		execution.source.ContainerName = containerName
		if execution.source.ModelName == "" {
			execution.source.ModelName = containerName
		}
	}
	execution.start(ctx)
	result, err := service.predictPreparedInferenceModel(ctx, containerID, containerName, predictRequest)
	execution.finish(ctx, err)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	result.MedLogRunID = execution.runID()
	return result, nil
}

// gatewayCallLog prepares the log of a call through the internal inference
// gateway. The call serves a run another service logs (study-service's
// ss:<job>, or the api-pacs execution that dispatched the job): it is logged
// as that run's child, trigger gateway-call, under its own run_id gw-<uuid>,
// so it is never counted as a run of its own. The parent is found when the
// caller names its job (X-PACS-Study-Service-Job) and that job's start is
// already in the log; x-parent_run names the run either way.
func (service *InferenceCommandService) gatewayCallLog(ctx context.Context, tenantID, containerRef string) *executionLog {
	if service.MedLog == nil {
		return nil
	}
	source := medlog.Source{
		Source:        medlog.SourceInferenceGateway,
		RunOrigin:     medlog.OriginGatewayCall,
		Producer:      medlog.ProducerAPIPacs,
		ContainerName: containerRef,
	}
	if deployment, ok := entity.ExpectedDeployment(ctx); ok {
		source.ModelName, source.ModelVersion = deployment.ModelName, deployment.ModelVersion
	}
	execution := &executionLog{recorder: service.MedLog, tenantID: tenantID, runPrefix: medlog.RunPrefixGateway, source: source}
	job, ok := entity.StudyServiceJobFromContext(ctx)
	if !ok {
		return execution
	}
	execution.source.StudyServiceJobID = job
	parentRun := "ss:" + job
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), medLogWriteTimeout)
	defer cancel()
	runID, startID, err := service.MedLog.StudyServiceRun(logCtx, tenantID, job)
	if err != nil {
		log.Printf("[medlog] cannot find the run of a gateway call: %v", err)
	}
	if runID != "" {
		parentRun, execution.parent = runID, startID
	}
	execution.setLocal("x-parent_run", parentRun)
	return execution
}

func (service *InferenceCommandService) predictPreparedInferenceModel(
	ctx context.Context,
	containerID string,
	containerName string,
	predictRequest dockerInferenceTypes.PredictRequest,
) (dockerInferenceTypes.PredictResponse, error) {
	if service.ModelManager != nil {
		return service.ModelManager.Predict(ctx, containerID, predictRequest)
	}
	release, err := directPredictions.begin(containerID)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	defer release()
	return service.DockerInferenceAPIInterface.Predict(ctx, containerName, predictRequest)
}

func (service *InferenceCommandService) finishInferenceQuotaReservation(reservation *types.InferenceQuotaReservation, refund bool) {
	if reservation == nil || service.InferenceQuotaManagerInterface == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var err error
	if refund {
		_, err = service.InferenceQuotaManagerInterface.Refund(ctx, *reservation)
	} else {
		_, err = service.InferenceQuotaManagerInterface.Release(ctx, *reservation)
	}
	if err != nil {
		log.Printf("[security] event=inference_quota_finalize_failed refund=%t", refund)
	}
}

// RemoveInferenceModel deletes an inference model
func (service *InferenceCommandService) RemoveInferenceModel(ctx context.Context, tenantID, ID string) error {
	// get inference model
	inferenceModel, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, ID)
	if err != nil {
		return err
	}
	if tenantID == "" || inferenceModel.TenantID != tenantID {
		return errors.New(apiError.MissingRecord)
	}

	if !preparedCanonicalContainerID.MatchString(inferenceModel.ContainerID) {
		return errors.New(apiError.MissingRecord)
	}
	if err = service.withDrainedContainer(ctx, inferenceModel.ContainerID, func(ctx context.Context, id string) error {
		// A session that cannot be ended now ends when its container is gone.
		done, _ := service.takeOverModel(ctx, id)
		defer done()
		return service.DockerSDKInterface.RemoveContainer(ctx, id)
	}); err != nil {
		return err
	}

	// delete inference model
	err = service.InferenceCommandRepositoryInterface.DeleteInferenceModel(ctx, ID)
	if err != nil {
		return err
	}

	// delete inference ingestion jobs related
	err = service.InferenceCommandRepositoryInterface.DeleteInferenceIngestionJobByContainerID(inferenceModel.TenantID, inferenceModel.ContainerID)
	if err != nil {
		return err
	}

	return nil
}

// RemoveInferenceIngestionJob removes an inference ingestion job
func (service *InferenceCommandService) RemoveInferenceIngestionJob(ctx context.Context, tenantID, ID string) error {
	err := service.InferenceCommandRepositoryInterface.DeleteInferenceIngestionJob(tenantID, ID)
	if err != nil {
		return err
	}

	return nil
}

// RemoveOnboardingModelQuestionnaireAnswer removes an onboarding model questionnaire answer
func (service *InferenceCommandService) RemoveOnboardingModelQuestionnaireAnswer(ctx context.Context, ID string) error {
	err := service.InferenceCommandRepositoryInterface.DeleteOnboardingModelQuestionnaireAnswer(ctx, ID)
	if err != nil {
		return err
	}

	return nil
}

// RemoveModelFeedback withdraws the vote of a user on one report. Withdrawing
// a vote that is not there succeeds: the second click of two asks for nothing
// more. Older duplicates go too, or the next read would show one of them; a
// vote on another registration of the model is not a duplicate.
func (service *InferenceCommandService) RemoveModelFeedback(ctx context.Context, data types.RemoveModelFeedback) error {
	votes, err := service.InferenceQueryRepositoryInterface.SelectModelFeedbacksOfReport(ctx, repositoryTypes.GetModelFeedbackByUserModelID{
		TenantID:    data.TenantID,
		UserID:      data.UserID,
		ModelID:     data.ModelID,
		ExecutionID: data.ExecutionID,
	})
	if err != nil {
		return err
	}
	if len(votes) == 0 {
		return nil
	}

	current := votes[0]
	ids := []string{}
	for _, vote := range votes {
		if vote.InferenceModelID == current.InferenceModelID {
			ids = append(ids, vote.ID)
		}
	}
	withdrawn, err := service.InferenceCommandRepositoryInterface.DeleteModelFeedbacks(ctx, ids)
	if err != nil || !withdrawn {
		return err
	}

	service.recordModelFeedback(ctx, medlog.FeedbackDraft{
		FeedbackID: current.ID, ExecutionID: current.ExecutionID, ProcessingRunID: current.RunID,
		StudyServiceJobID: current.StudyServiceJobID, ModelID: data.ModelID,
		UserID: data.UserID, Rating: "none", Action: "withdrawn",
	}, data.TenantID)
	return nil
}

// RestartInferenceModelContainer restarts an inference model container
func (service *InferenceCommandService) RestartInferenceModelContainer(ctx context.Context, tenantID, containerID string) error {
	containerID, err := tenantModelContainerID(ctx, service.InferenceQueryRepositoryInterface, tenantID, containerID)
	if err != nil {
		return err
	}
	var refused error
	err = service.withDrainedContainer(ctx, containerID, func(ctx context.Context, id string) error {
		refused = service.startByOperator(ctx, id, service.DockerSDKInterface.RestartContainer, true)
		return refused
	})
	if refused != nil {
		return refused
	}
	return err
}

// startByOperator starts or restarts a container for an administrator. The
// model is always on from then: its wake session ends first and nothing wakes,
// adopts or stops the container until the start is done.
//
// When the end of the session cannot be stored, only a new start time protects
// the container from it. A restart, or the start of a stopped container, gives
// one; the start of a running container changes nothing and is refused.
func (service *InferenceCommandService) startByOperator(ctx context.Context, containerID string, start func(context.Context, string) error, restart bool) error {
	done, err := service.takeOverModel(ctx, containerID)
	defer done()
	if err != nil && err.Error() == apiError.ModelGoingToSleep {
		return err
	}
	if err != nil && !restart {
		info, inspectErr := service.DockerSDKInterface.GetContainerInfo(ctx, containerID)
		if inspectErr != nil {
			return errors.New(apiError.DockerError)
		}
		if info.Lifecycle != dockerTypes.LifecycleStopped {
			return err
		}
	}
	if err := start(ctx, containerID); err != nil {
		return errors.New(apiError.DockerError)
	}
	return nil
}

func (service *InferenceCommandService) takeOverModel(ctx context.Context, containerID string) (done func(), err error) {
	if service.ModelPower == nil {
		return func() {}, nil
	}
	return service.ModelPower.TakeOver(ctx, containerID)
}

// activeDeploymentChecker is implemented by the deployment operation manager.
type activeDeploymentChecker interface {
	HasActiveDeployment(ctx context.Context) (bool, error)
}

// refuseLifecycleDuringDeployment keeps manual start, stop and restart out of
// a running deployment's way. An upgrade drains, smoke-tests and swaps
// containers on the shared Docker host; stopping its candidate or restarting
// the old container meanwhile could finalize an upgrade onto a stopped
// container or leave GPU residency the model manager does not know about.
// Fails closed when the deployment state cannot be read.
// RefuseLifecycleDuringDeployment refuses container lifecycle changes while a
// model deployment runs (used by the wake service).
func (service *InferenceCommandService) RefuseLifecycleDuringDeployment(ctx context.Context) error {
	return service.refuseLifecycleDuringDeployment(ctx)
}

func (service *InferenceCommandService) refuseLifecycleDuringDeployment(ctx context.Context) error {
	checker, ok := service.ModelDeploymentOperations.(activeDeploymentChecker)
	if !ok || checker == nil {
		return nil
	}
	active, err := checker.HasActiveDeployment(ctx)
	if err != nil {
		return errors.New(apiError.InferenceUpgradeUnavailable)
	}
	if active {
		return errors.New(apiError.InferenceUpgradeConflict)
	}
	return nil
}

// StartInferenceModelContainer starts an inference model container
func (service *InferenceCommandService) StartInferenceModelContainer(ctx context.Context, tenantID, containerID string) error {
	containerID, err := tenantModelContainerID(ctx, service.InferenceQueryRepositoryInterface, tenantID, containerID)
	if err != nil {
		return err
	}
	if err = service.refuseLifecycleDuringDeployment(ctx); err != nil {
		return err
	}
	return service.startByOperator(ctx, containerID, service.DockerSDKInterface.StartContainer, false)
}

// StartInferenceIngestionJob starts an inference ingestion job
func (service *InferenceCommandService) StartInferenceIngestionJob(ctx context.Context, tenantID, jobID string) error {
	return service.setIngestionJobStatus(ctx, tenantID, jobID, entity.InferenceIngestionJobStatusRunning)
}

// setIngestionJobStatus starts or stops a job of the tenant; a job of another
// tenant reads as missing. A job paused for a deployment
// is refused while a deployment runs, which resumes it at the end. When none
// runs, an interrupted deployment could not resume it and asked for a review:
// the administrator's choice then ends the pause.
func (service *InferenceCommandService) setIngestionJobStatus(ctx context.Context, tenantID, jobID string, status entity.InferenceIngestionJobStatus) error {
	paused := service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobStatus(tenantID, jobID, status)
	if paused == nil || paused.Error() != apiError.InferenceIngestionJobPausedForDeploy {
		return paused
	}
	// Read the job before the deployments: see ReleasePausedInferenceIngestionJob.
	job, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(jobID)
	if err != nil {
		return err
	}
	if job.Status != entity.InferenceIngestionJobStatusPausedForDeploy {
		// The deployment ended in between and gave the job back.
		return service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobStatus(tenantID, jobID, status)
	}
	if service.refuseLifecycleDuringDeployment(ctx) != nil {
		return paused
	}
	log.Printf("[ingestion] event=abandoned_pause_released job_id=%s status=%s", jobID, status)
	return service.InferenceCommandRepositoryInterface.ReleasePausedInferenceIngestionJob(tenantID, jobID, status, job.UpdatedAt)
}

// StopInferenceModelContainer stops an inference model container
func (service *InferenceCommandService) StopInferenceModelContainer(ctx context.Context, tenantID, containerID string) error {
	containerID, err := tenantModelContainerID(ctx, service.InferenceQueryRepositoryInterface, tenantID, containerID)
	if err != nil {
		return err
	}
	var refused error
	err = service.withDrainedContainer(ctx, containerID, func(ctx context.Context, id string) error {
		// Before the stop: a wake that is starting the container would
		// otherwise leave it running after it.
		done, takeOverErr := service.takeOverModel(ctx, id)
		defer done()
		if takeOverErr != nil && takeOverErr.Error() == apiError.ModelGoingToSleep {
			refused = takeOverErr
			return refused
		}
		return service.DockerSDKInterface.StopContainer(ctx, id)
	})
	if refused != nil {
		return refused
	}
	return err
}

// StopInferenceIngestionJob stops an inference ingestion job
func (service *InferenceCommandService) StopInferenceIngestionJob(ctx context.Context, tenantID, jobID string) error {
	return service.setIngestionJobStatus(ctx, tenantID, jobID, entity.InferenceIngestionJobStatusStopped)
}

// UpdateInferenceModel updates an inference model
func (service *InferenceCommandService) UpdateInferenceModel(ctx context.Context, data types.UpdateInferenceModel) error {
	// TODO: check and compare output mode if supported

	err := service.InferenceCommandRepositoryInterface.UpdateInferenceModel(ctx, repositoryTypes.UpdateInferenceModel{
		ID:                  data.ID,
		DisallowedDICOMTags: data.DisallowedDICOMTags,
		OutputMode:          data.OutputMode,
	})
	if err != nil {
		return err
	}

	return nil
}

// UpdateInferenceIngestionJob updates an inference ingestion job
func (service *InferenceCommandService) UpdateInferenceIngestionJob(ctx context.Context, data types.UpdateInferenceIngestionJob) error {
	jobConfig, err := normalizeIngestionJobConfig(data.StabilityMinutes, data.RecentWindowMinutes, data.MissingPollsThreshold, data.StudyTimeStart, data.StudyTimeEnd)
	if err != nil {
		return err
	}

	err = service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJob(repositoryTypes.UpdateInferenceIngestionJob{
		ID:                     data.ID,
		TenantID:               data.TenantID,
		Modalities:             data.Modalities,
		RecentWindowMinutes:    jobConfig.RecentWindowMinutes,
		StabilityMinutes:       jobConfig.StabilityMinutes,
		MissingPollsThreshold:  jobConfig.MissingPollsThreshold,
		StudyTimeStart:         jobConfig.StudyTimeStart,
		StudyTimeEnd:           jobConfig.StudyTimeEnd,
		ScheduleStartTimestamp: time.Unix(int64(data.ScheduleStartTimestamp), 0),
		ScheduleEndTimestamp:   time.Unix(int64(data.ScheduleEndTimestamp), 0),
		NotificationsEnabled:   data.NotificationsEnabled,
	})
	if err != nil {
		return err
	}

	return nil
}

// UpdateModelFeedback updates model feedback
func (service *InferenceCommandService) UpdateModelFeedback(ctx context.Context, data types.UpdateModelFeedback) error {
	if err := service.requireReportReadable(ctx, data); err != nil {
		return err
	}
	modelFeedbackID := data.ID
	preferredID := ""
	if modelFeedbackID != nil {
		preferredID = *modelFeedbackID
	}

	// Votes are kept per report: the key is (tenant, user, model version,
	// execution). An empty execution id is the legacy, report-less vote.
	// The supplied id is preferred so that, should older duplicates exist,
	// the vote the caller owns and named is the one checked and updated.
	existing, err := service.InferenceQueryRepositoryInterface.SelectModelFeedbackByUserModelID(ctx, repositoryTypes.GetModelFeedbackByUserModelID{
		TenantID:    data.TenantID,
		UserID:      data.UserID,
		ModelID:     data.ModelID,
		ExecutionID: data.ExecutionID,
		PreferredID: preferredID,

		InferenceModelID: data.InferenceModelID,
	})
	missing := err != nil && err.Error() == apiError.MissingRecord
	if err != nil && !missing {
		return err
	}
	// Every state, also one written by an older version, accepts the same
	// votes as "no vote"; a withdrawal goes through RemoveModelFeedback.
	if !entity.NoFeedbackType.CanMoveTo(data.FeedbackType) {
		return errors.New(apiError.InvalidPayload)
	}

	if modelFeedbackID != nil {
		if missing {
			return errors.New(apiError.ForbiddenAccess)
		}

		if existing.ID != *modelFeedbackID || existing.InferenceModelID != data.InferenceModelID {
			return errors.New(apiError.ForbiddenAccess)
		}
	} else if !missing && existing.InferenceModelID == data.InferenceModelID {
		// A vote already exists for this report: update it instead of
		// creating a duplicate.
		existingID := existing.ID
		modelFeedbackID = &existingID
	} else {
		// Two first clicks at the same time both come here: the same id makes
		// the second an update of the first.
		documentID := entity.ModelFeedbackDocumentID(data.TenantID, data.UserID, data.InferenceModelID, data.ModelID, data.ExecutionID)
		modelFeedbackID = &documentID
	}

	answers := make([]repositoryTypes.AddModelFeedbackAnswer, len(data.ModelFeedbackAnswers))
	for i, answer := range data.ModelFeedbackAnswers {
		answers[i] = repositoryTypes.AddModelFeedbackAnswer{
			ID:                     entity.ModelFeedbackAnswerDocumentID(*modelFeedbackID, answer.QuestionnaireID, i),
			ModelFeedbackID:        *modelFeedbackID,
			QuestionnaireID:        answer.QuestionnaireID,
			QuestionnaireQuestion:  answer.QuestionnaireQuestion,
			QuestionnaireAnswerIDs: answer.QuestionnaireAnswerIDs,
			QuestionnaireAnswers:   answer.QuestionnaireAnswers,
		}
	}
	created, err := service.InferenceCommandRepositoryInterface.UpsertModelFeedback(ctx, repositoryTypes.UpsertModelFeedback{
		ID:                *modelFeedbackID,
		TenantID:          data.TenantID,
		InferenceModelID:  data.InferenceModelID,
		UserID:            data.UserID,
		ModelID:           data.ModelID,
		FeedbackType:      data.FeedbackType,
		RunID:             data.RunID,
		ExecutionID:       data.ExecutionID,
		StudyServiceJobID: data.StudyServiceJobID,
		Answers:           answers,
	})
	if err != nil {
		return err
	}

	// The log says "set" for a vote record created now and "changed" for one
	// that existed, whatever other votes the user has on the model.
	action := "changed"
	if created {
		action = "set"
	}
	reasons, hasComment := feedbackReasons(data.ModelFeedbackAnswers)
	service.recordModelFeedback(ctx, medlog.FeedbackDraft{
		FeedbackID: *modelFeedbackID, ExecutionID: data.ExecutionID, ProcessingRunID: data.RunID,
		StudyServiceJobID: data.StudyServiceJobID, ModelID: data.ModelID,
		UserID: data.UserID, Rating: feedbackRating(data.FeedbackType), Action: action,
		ReasonCodes: reasons, HasComment: hasComment,
	}, data.TenantID)

	return nil
}

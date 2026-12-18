package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	orthancAPITypes "api-pacs/infrastructures/providers/api/orthanc/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	"api-pacs/internal/deploymentaudit"
	dicomUtils "api-pacs/internal/dicom"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/access/identity"
	elasticsearchApplication "api-pacs/module/elasticsearch/application"
	elasticsearchTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	inferenceApplication "api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/domain/repository"
	"api-pacs/module/inference/infrastructure/containerready"
	"api-pacs/module/inference/infrastructure/modelmanager"
	"api-pacs/module/inference/infrastructure/modelupgrade"
	infraRepository "api-pacs/module/inference/infrastructure/repository"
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
	TenantStudies                           orthancRepository.OrthancTenantStudyRepositoryInterface
	StudyServiceDispatchSemaphore           chan struct{}
	ProcessingReconciliationMetricsRecorder ProcessingReconciliationMetricsRecorder
	// AutoRunExpireAfter expires, in each reconciliation cycle, the waiting
	// executions of automatic runs older than this; zero disables it.
	AutoRunExpireAfter     time.Duration
	RequireProcessingRunID bool
	// AllowedImageNamespace limits the images AddInferenceModel may run: a
	// comma-separated list of registry namespaces (MODEL_ALLOWED_IMAGE_NAMESPACES).
	// Empty means modelupgrade.DefaultAllowedImageNamespace.
	AllowedImageNamespace string
	// PredictDownloadLimits bound the DICOM a prediction downloads; a zero
	// limit applies the minimal one.
	PredictDownloadLimits                   PredictDownloadLimits
	inferenceContainerReadinessTimeout      time.Duration
	inferenceContainerReadinessPollInterval time.Duration
	// MedLog records direct /predict executions and internal gateway calls in
	// the AI usage log. Jobs are logged by the database trigger of migration
	// 000019. Nil skips it.
	MedLog MedLogRecorder
	// ActivationLineage persists and looks up A7.3 activation bindings. Nil
	// leaves ingestion bindings unrecorded and historical lookup unavailable.
	ActivationLineage ActivationLineageStore
	// UpstreamResults resolves additionalMetadata.upstreamRuns of a model that
	// declares upstreamInputs (docs/upstream-model-inputs.md). Nil skips it.
	UpstreamResults UpstreamResultResolver
	// ModelDecommissionPolicy fails closed by default. A3/A5 own authorization
	// and audit wiring; A2 only exposes preview and refuses destructive removal.
	ModelDecommissionPolicy *ModelDecommissionPolicy
	// dispatchPersistGate is an optional test hook invoked after activation
	// binding and before the conditional queued status write.
	dispatchPersistGate func()
}

// MedLogRecorder logs model executions in the AI usage log.
type MedLogRecorder interface {
	StartExecution(ctx context.Context, tenantID, runPrefix, parentEventID string, source medlog.Source, started time.Time) (medlog.Execution, error)
	FinishExecution(ctx context.Context, execution medlog.Execution, source medlog.Source, finished time.Time) error
	StudyServiceRun(ctx context.Context, tenantID, jobID string) (runID, startEventID string, err error)
}

// medLogWriteTimeout bounds one synchronous MedLog write on a prediction path.
const medLogWriteTimeout = 5 * time.Second

// registrationCleanupTimeout bounds deferred cleanup after a failed create-only
// registration so a stalled Docker remove cannot hang the request forever.
const registrationCleanupTimeout = 30 * time.Second

// Labels stamped on a create-only registration container so cleanup can prove
// ownership before removing by name (Docker names are host-global).
const (
	registrationAttemptLabel = "ai.heartwise.pacs.registration.attempt"
	registrationTenantLabel  = "ai.heartwise.pacs.registration.tenant"
	registrationNameLabel    = "ai.heartwise.pacs.registration.name"
)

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
func (service *InferenceCommandService) directPredictionLog(tenantID, containerName string, userID *string, data types.PredictInferenceModel, binding medlog.ActivationBinding) *executionLog {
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
	medlog.BindActivationOntoSource(&source, binding)
	return &executionLog{recorder: service.MedLog, tenantID: tenantID, runPrefix: medlog.RunPrefixDirectPredict, source: source}
}

// ManagedPredictor is the admission boundary shared by user and internal inference.
type ManagedPredictor interface {
	Predict(context.Context, string, dockerInferenceTypes.PredictRequest) (dockerInferenceTypes.PredictResponse, error)
}

type ModelDeploymentOperationManager interface {
	Start(context.Context, modelupgrade.StartDeploymentOperation) (entity.InferenceModelDeploymentOperation, error)
	Get(context.Context, string, string, string) (entity.InferenceModelDeploymentOperation, error)
	RecordDenied(ctx context.Context, tenantID, registrationID, reasonCode string) error
}

const inferenceIngestionRetrievalTimeout = 3 * time.Minute
const inferenceIngestionRetrievalPollInterval = 2 * time.Second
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
func (service *InferenceCommandService) CreateManualStudyProcessingRun(ctx context.Context, data types.CreateStudyProcessingRun) (types.CreateStudyProcessingRunResult, error) {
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
		})
		dispatchTargets = append(dispatchTargets, processingRunDispatchTarget{
			job: job, candidate: candidate, requestID: executionID,
		})
	}
	if len(expected) == 0 {
		return types.CreateStudyProcessingRunResult{}, errors.New(apiError.MissingRecord)
	}

	manualStudyIsLocal := false
	if trigger == entity.InferenceIngestionProcessingRunTriggerManualReprocess {
		manualStudyIsLocal, err = service.isStudyPresentLocally(ctx, studyInstanceUID)
		if err != nil {
			return types.CreateStudyProcessingRunResult{}, fmt.Errorf("cannot verify local study before manual reprocess: %w", err)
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
		Executions: expected,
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

	processingRunID := strings.TrimSpace(data.ProcessingRunID)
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
		// Legacy callbacks must not resolve to a coexisting processing-run row.
		existing, err = service.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(candidate.ID, modelName)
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
	if processingRunID == "" &&
		callbackPointerMismatch(strings.TrimSpace(data.StudyServiceJobID), existing.StudyServiceJobID) {
		log.Printf("[Ingestion callback] ignoring stale legacy callback candidate_id=%s model_name=%s request_id=%s",
			candidate.ID, modelName, strings.TrimSpace(data.RequestID),
		)
		return types.HandleStudyServiceProcessingCallbackResult{Outcome: "ignored"}, nil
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

	if processingRunID != "" {
		transition, transitionErr := service.InferenceProcessingRunRepositoryInterface.ApplyProcessingRunExecutionTransition(
			ctx,
			repositoryTypes.ApplyInferenceIngestionProcessingTransition{
				TenantID:          candidate.TenantID,
				ProcessingRunID:   processingRunID,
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
		if transitionErr != nil {
			return types.HandleStudyServiceProcessingCallbackResult{}, transitionErr
		}
		if transition.Changed {
			service.publishCommittedWorklistNotification(ctx, transition)
		}
		return types.HandleStudyServiceProcessingCallbackResult{Outcome: transition.Outcome}, nil
	}

	if existing.Status == status && !orderedEvent {
		log.Printf("[Ingestion callback] ignoring replayed callback candidate_id=%s model_name=%s request_id=%s status=%s",
			candidate.ID,
			modelName,
			strings.TrimSpace(data.RequestID),
			status,
		)
		if err := service.recalculateProcessingRunForExecution(ctx, candidate, existing); err != nil {
			return types.HandleStudyServiceProcessingCallbackResult{}, err
		}
		return types.HandleStudyServiceProcessingCallbackResult{Outcome: "replayed"}, nil
	}

	err = service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionProcessingJob(repositoryTypes.UpdateInferenceIngestionProcessingJob{
		ID:                existing.ID,
		Status:            status,
		ModelVersion:      modelVersion,
		Modality:          modality,
		StudyServiceJobID: studyServiceJobID,
		ErrorMessage:      errorMessage,
		LastEventID:       lastEventID,
		LastEventSequence: data.Sequence,
		StartedAt:         data.StartedAt,
		CompletedAt:       data.CompletedAt,
	})
	if err != nil {
		if errors.Is(err, infraRepository.ErrProcessingJobUpdateRejected) {
			log.Printf("[Ingestion callback] ignoring correlation-rejected update candidate_id=%s model_name=%s request_id=%s",
				candidate.ID, modelName, strings.TrimSpace(data.RequestID),
			)
			return types.HandleStudyServiceProcessingCallbackResult{Outcome: "ignored"}, nil
		}
		return types.HandleStudyServiceProcessingCallbackResult{}, err
	}
	if err := service.recalculateProcessingRunForExecution(ctx, candidate, existing); err != nil {
		return types.HandleStudyServiceProcessingCallbackResult{}, err
	}

	return types.HandleStudyServiceProcessingCallbackResult{Outcome: "applied"}, nil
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

func (service *InferenceCommandService) recalculateProcessingRunForExecution(ctx context.Context, candidate entity.InferenceIngestionCandidate, execution entity.InferenceIngestionProcessingJob) error {
	if execution.ProcessingRunID == nil || strings.TrimSpace(*execution.ProcessingRunID) == "" {
		return nil
	}

	_, err := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID:        candidate.TenantID,
		ProcessingRunID: *execution.ProcessingRunID,
	})
	return err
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

// AddInferenceModel creates a new registration only. Duplicates and races return
// DuplicateRecord without deleting models, jobs, candidates or processing history.
// Upgrades must use DeployInferenceModelVersion.
func (service *InferenceCommandService) AddInferenceModel(ctx context.Context, data types.AddInferenceModel) error {
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.Name = strings.TrimSpace(data.Name)
	if principal, ok := identity.FromContext(ctx); ok && len(principal.RegistrationIDs) > 0 {
		// Scoped credentials cannot create registrations outside their allowlist;
		// a new ID is never on that list.
		return errors.New(apiError.ForbiddenAccess)
	}
	if err := authorizeModelAction(ctx, identity.ActionRegister, data.TenantID, "", ""); err != nil {
		return err
	}
	if data.TenantID == "" || !validRegistrationContainerName(data.Name) {
		return errors.New(apiError.InvalidPayload)
	}
	image, err := normalizeRegistrationImage(data.DockerImage, service.AllowedImageNamespace)
	if err != nil {
		return errors.New(apiError.InvalidPayload)
	}

	modelID := generateID()
	attemptToken := generateID()
	reserved := false
	containerID := ""
	createReachedDocker := false
	createNameConflict := false
	defer func() {
		if !reserved {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registrationCleanupTimeout)
		defer cancel()
		removeTarget := strings.TrimSpace(containerID)
		if removeTarget == "" && createReachedDocker && !createNameConflict {
			if ownedID, owned := service.registrationContainerOwnedByAttempt(cleanupCtx, data.Name, data.TenantID, attemptToken); owned {
				removeTarget = ownedID
			}
		}
		// Remove the container before releasing the key so a concurrent retry
		// cannot acquire the name while an orphaned container still holds it.
		if removeTarget != "" {
			if removeErr := service.DockerSDKInterface.RemoveContainer(cleanupCtx, removeTarget); removeErr != nil {
				log.Printf("[security] event=registration_cleanup_failed op=remove_container tenant_id=%s name=%s container_id=%s err=%v",
					data.TenantID, data.Name, removeTarget, removeErr)
			}
		}
		if releaseErr := service.InferenceCommandRepositoryInterface.ReleaseInferenceModelRegistration(cleanupCtx, repositoryTypes.ReleaseInferenceModelRegistration{
			ModelID: modelID, TenantID: data.TenantID, Name: data.Name,
		}); releaseErr != nil {
			log.Printf("[security] event=registration_cleanup_failed op=release_reservation tenant_id=%s name=%s model_id=%s err=%v",
				data.TenantID, data.Name, modelID, releaseErr)
		}
	}()
	if err = service.InferenceCommandRepositoryInterface.ReserveInferenceModelRegistration(ctx, repositoryTypes.ReserveInferenceModelRegistration{
		ModelID: modelID, TenantID: data.TenantID, Name: data.Name,
	}); err != nil {
		return err
	}
	reserved = true

	if err = service.DockerSDKInterface.PullImage(ctx, image); err != nil {
		return errors.New(apiError.DockerError)
	}
	containerID, err = service.DockerSDKInterface.CreateContainer(ctx, dockerTypes.CreateContainer{
		Name:  data.Name,
		Image: image,
		Labels: map[string]string{
			registrationAttemptLabel: attemptToken,
			registrationTenantLabel:  data.TenantID,
			registrationNameLabel:    data.Name,
		},
	})
	if err != nil {
		createNameConflict = dockerTypes.IsContainerNameConflict(err)
		createReachedDocker = !dockerTypes.IsCreatePreflight(err)
		return errors.New(apiError.DockerError)
	}
	if err = service.DockerSDKInterface.StartContainer(ctx, containerID); err != nil {
		return errors.New(apiError.DockerError)
	}

	err = service.InferenceCommandRepositoryInterface.InsertInferenceModel(ctx, repositoryTypes.AddInferenceModel{
		ID:                  modelID,
		TenantID:            data.TenantID,
		ContainerID:         containerID,
		Name:                data.Name,
		DockerImage:         image,
		Envs:                []string{},
		DisallowedDICOMTags: []string{},
		OutputMode:          data.OutputMode,
	})
	if err != nil {
		verifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registrationCleanupTimeout)
		committed, checkErr := service.registrationInsertCommitted(verifyCtx, modelID, data.TenantID, data.Name, containerID)
		cancel()
		if checkErr != nil {
			// Indeterminate: do not destroy a possibly-live registration.
			reserved = false
			log.Printf("[security] event=registration_insert_indeterminate tenant_id=%s name=%s model_id=%s container_id=%s insert_err=%v check_err=%v",
				data.TenantID, data.Name, modelID, containerID, err, checkErr)
			return err
		}
		if committed {
			reserved = false
			return nil
		}
		return err
	}
	reserved = false
	return nil
}

// registrationInsertCommitted reports whether InsertInferenceModel persisted
// this create-only attempt despite returning an error to the caller.
func (service *InferenceCommandService) registrationInsertCommitted(
	ctx context.Context,
	modelID, tenantID, name, containerID string,
) (bool, error) {
	if service.InferenceQueryRepositoryInterface == nil {
		return false, errors.New(apiError.MissingConfiguration)
	}
	model, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, modelID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return false, nil
		}
		return false, err
	}
	return model.TenantID == tenantID &&
		strings.EqualFold(strings.TrimSpace(model.Name), strings.TrimSpace(name)) &&
		model.ContainerID == containerID, nil
}

// registrationContainerOwnedByAttempt inspects a container by name and returns
// its ID only when the create-only attempt labels match this registration.
func (service *InferenceCommandService) registrationContainerOwnedByAttempt(
	ctx context.Context,
	name, tenantID, attemptToken string,
) (string, bool) {
	if service.DockerSDKInterface == nil || strings.TrimSpace(attemptToken) == "" {
		return "", false
	}
	info, err := service.DockerSDKInterface.GetContainerInfo(ctx, name)
	if err != nil {
		log.Printf("[security] event=registration_cleanup_skip op=inspect_name tenant_id=%s name=%s err=%v",
			tenantID, name, err)
		return "", false
	}
	labels := info.Labels
	if labels[registrationAttemptLabel] != attemptToken ||
		labels[registrationTenantLabel] != tenantID ||
		!strings.EqualFold(strings.TrimSpace(labels[registrationNameLabel]), strings.TrimSpace(name)) {
		log.Printf("[security] event=registration_cleanup_skip op=foreign_or_unlabeled tenant_id=%s name=%s container_id=%s",
			tenantID, name, info.ID)
		return "", false
	}
	return info.ID, true
}

// PublishInferenceModelVersion adds a digest-pinned artifact to the global
// catalog. The repository makes retries idempotent and rejects mutations.
// When a principal is bound it must hold models.publish; the Firebase
// superuser route remains valid without a principal for CI compatibility.
func (service *InferenceCommandService) PublishInferenceModelVersion(
	ctx context.Context,
	version entity.InferenceModelVersion,
) (entity.InferenceModelVersion, error) {
	if principal, ok := identity.FromContext(ctx); ok {
		if err := identity.Authorize(principal, identity.Request{
			Action:   identity.ActionPublish,
			TenantID: principal.TenantID,
			SiteID:   identity.SiteID(),
		}); err != nil {
			return entity.InferenceModelVersion{}, err
		}
	}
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
	data.TenantID = strings.TrimSpace(data.TenantID)
	data.ModelID = strings.TrimSpace(data.ModelID)
	data.VersionID = strings.TrimSpace(data.VersionID)
	actor, err := rejectForgedActor(ctx, data.ActorUserID)
	if err != nil {
		return types.DeployInferenceModelVersionResult{}, err
	}
	data.ActorUserID = actor
	if data.TenantID == "" || data.ModelID == "" || data.VersionID == "" || data.ActorUserID == "" {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.InvalidPayload)
	}
	if service.ModelDeploymentOperations == nil || service.InferenceModelVersionRepositoryInterface == nil ||
		service.InferenceQueryRepositoryInterface == nil {
		return types.DeployInferenceModelVersionResult{}, errors.New(apiError.InferenceUpgradeUnavailable)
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
	action, err := service.deploymentAction(ctx, data, source, version)
	if err != nil {
		return types.DeployInferenceModelVersionResult{}, err
	}
	if err := authorizeModelAction(ctx, action, data.TenantID, data.ModelID, ""); err != nil {
		_ = service.ModelDeploymentOperations.RecordDenied(ctx, data.TenantID, data.ModelID, deploymentaudit.ReasonCode(err.Error()))
		return types.DeployInferenceModelVersionResult{}, err
	}
	start := modelupgrade.StartDeploymentOperation{
		TenantID: data.TenantID, ModelID: data.ModelID, ActorUserID: data.ActorUserID,
		Source: source, Target: version, TargetGPUUUID: data.TargetGPUUUID,
		KeepRunningImage: data.KeepRunningImage, Automatic: data.Automatic,
		AuthorizedAction: string(action),
	}
	if principal, ok := identity.FromContext(ctx); ok {
		start.ActorKind = principal.Kind
		start.ActorSubject = principal.Subject
		start.ActorScopes = append([]string(nil), principal.Scopes...)
		start.ActorSiteID = principal.SiteID
		start.ActorServiceID = principal.ServiceID
		start.ActorOnBehalfOf = principal.OnBehalfOf
		start.ActorRegistrationIDs = append([]string(nil), principal.RegistrationIDs...)
		if !principal.ExpiresAt.IsZero() {
			start.ActorExpiresAt = principal.ExpiresAt.Unix()
		}
	}
	operation, err := service.ModelDeploymentOperations.Start(ctx, start)
	if err != nil {
		return types.DeployInferenceModelVersionResult{}, err
	}
	return types.DeployInferenceModelVersionResult{Operation: operation}, nil
}

// deploymentAction chooses deploy, rollback, or move for the selected target.
func (service *InferenceCommandService) deploymentAction(
	ctx context.Context,
	data types.DeployInferenceModelVersion,
	source entity.InferenceModelDeployment,
	target entity.InferenceModelVersion,
) (identity.Action, error) {
	if data.KeepRunningImage && strings.TrimSpace(data.TargetGPUUUID) != "" {
		return identity.ActionMove, nil
	}
	activeID := strings.TrimSpace(source.CatalogVersionID)
	if activeID == "" || activeID == target.ID {
		return identity.ActionDeploy, nil
	}
	active, err := service.InferenceModelVersionRepositoryInterface.SelectInferenceModelVersion(ctx, activeID)
	if err != nil {
		// Without the active catalog row, treat the request as a forward deploy.
		return identity.ActionDeploy, nil
	}
	active.Normalize()
	if target.PublishedAt > 0 && active.PublishedAt > 0 && target.PublishedAt < active.PublishedAt {
		return identity.ActionRollback, nil
	}
	if target.PublishedAt == 0 || active.PublishedAt == 0 {
		if cmp := compareSemanticVersions(target.Version, active.Version); cmp < 0 {
			return identity.ActionRollback, nil
		}
	}
	return identity.ActionDeploy, nil
}

// compareSemanticVersions compares Docker-safe major.minor.patch[-prerelease]
// strings. Returns -1 when left is older, 1 when newer, 0 when equal or either
// side is not comparable.
func compareSemanticVersions(left, right string) int {
	leftCore, leftPre, leftOK := splitSemanticVersion(left)
	rightCore, rightPre, rightOK := splitSemanticVersion(right)
	if !leftOK || !rightOK {
		return 0
	}
	for i := 0; i < 3; i++ {
		if leftCore[i] < rightCore[i] {
			return -1
		}
		if leftCore[i] > rightCore[i] {
			return 1
		}
	}
	switch {
	case leftPre == "" && rightPre == "":
		return 0
	case leftPre == "":
		return 1
	case rightPre == "":
		return -1
	case leftPre < rightPre:
		return -1
	case leftPre > rightPre:
		return 1
	default:
		return 0
	}
}

func splitSemanticVersion(value string) ([3]int, string, bool) {
	value = strings.TrimSpace(value)
	core, pre, _ := strings.Cut(value, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return [3]int{}, "", false
	}
	var numbers [3]int
	for i, part := range parts {
		n, err := strconv.Atoi(part)
		if err != nil || n < 0 {
			return [3]int{}, "", false
		}
		numbers[i] = n
	}
	return numbers, pre, true
}

func (service *InferenceCommandService) GetInferenceModelDeploymentOperation(
	ctx context.Context,
	data types.GetInferenceModelDeploymentOperation,
) (entity.InferenceModelDeploymentOperation, error) {
	if err := authorizeModelAction(ctx, identity.ActionRead, data.TenantID, data.ModelID, ""); err != nil {
		return entity.InferenceModelDeploymentOperation{}, err
	}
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
	for _, job := range jobs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		if err := service.executeInferenceIngestionJob(ctx, job, runnerNow, cFindCache); err != nil {
			return err
		}
	}

	return nil
}

func (service *InferenceCommandService) executeInferenceIngestionJob(ctx context.Context, job entity.InferenceIngestionJob, jobNow time.Time, cFindCache map[string][]orthancAPITypes.QueryModalityStudyAnswersResponse) error {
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
			shouldMarkCandidateGrowing(priorCandidate.Status) {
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
		isLocal, err := service.isStudyPresentLocally(ctx, candidate.StudyInstanceUID)
		if err != nil {
			log.Println("[Ingestion service] cannot determine if stable ingestion candidate is already local:", err)
			continue
		}

		if isLocal {
			err = service.persistCandidateRetrievalResult(ctx, job, candidate, candidateRetrievalResult{
				Outcome:            candidateRetrievalOutcomeLocal,
				LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeLocal)),
			})
			if err != nil {
				log.Println("[Ingestion service] cannot persist already-local ingestion candidate retrieval result:", err)
			}
			continue
		}

		err = service.InferenceCommandRepositoryInterface.MarkCandidateRetrievalQueued(candidate.ID)
		if err != nil {
			log.Println("[Ingestion service] cannot mark ingestion candidate retrieval queued:", err)
			continue
		}
		log.Printf("[Ingestion service] queued candidate retrieval job_id=%s candidate_id=%s study_instance_uid=%s",
			job.ID,
			candidate.ID,
			candidate.StudyInstanceUID,
		)
	}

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
	for _, candidate := range candidates {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		job, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobByID(candidate.IngestionJobID)
		if err != nil {
			log.Printf("[Ingestion retrieval worker] cannot load ingestion job candidate_id=%s ingestion_job_id=%s err=%v",
				candidate.ID,
				candidate.IngestionJobID,
				err,
			)
			continue
		}

		if job.Status != entity.InferenceIngestionJobStatusRunning {
			if !service.hasActiveManualProcessingRun(ctx, candidate) {
				log.Printf("[Ingestion retrieval worker] skipping queued candidate because ingestion job is not running candidate_id=%s ingestion_job_id=%s study_instance_uid=%s status=%s",
					candidate.ID,
					candidate.IngestionJobID,
					candidate.StudyInstanceUID,
					job.Status,
				)
				continue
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

	return nil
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

		attempted, repaired, reconcileErr := service.reconcileProcessingRun(ctx, run, now, config, &metrics.Redispatched)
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

	return nil
}

func (service *InferenceCommandService) reconcileProcessingRun(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	now time.Time,
	config processingReconciliationConfig,
	redispatched *int,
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
		if correlationErr := validateReconciledStudyServiceJob(run, target, job); correlationErr != nil {
			return true, repaired, service.markProcessingRunStateConflict(ctx, run, correlationErr)
		}
		callbackResult, callbackErr := service.handleReconciledStudyServiceJob(ctx, run, target, job)
		if callbackErr != nil {
			return true, repaired, callbackErr
		}
		if callbackResult.Outcome == "applied" {
			repaired = true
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
			if correlationErr := validateReconciledStudyServiceJob(run, target, job); correlationErr != nil {
				return true, repaired, service.markProcessingRunStateConflict(ctx, run, correlationErr)
			}
			callbackResult, callbackErr := service.handleReconciledStudyServiceJob(ctx, run, target, job)
			if callbackErr != nil {
				return true, repaired, callbackErr
			}
			if callbackResult.Outcome == "applied" {
				repaired = true
			}
			delete(unresolvedTargets, key)
		}
	}

	for _, target := range unresolvedTargets {
		appendFallbackTarget(target)
	}

	findings := processingReconciliationAttentionFindings{}
	for candidateID, candidateTargets := range fallbackTargetsByCandidate {
		candidate, candidateErr := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionCandidateByID(candidateID)
		if candidateErr != nil {
			return true, repaired, candidateErr
		}
		if strings.TrimSpace(candidate.TenantID) != strings.TrimSpace(run.TenantID) {
			return true, repaired, fmt.Errorf("reconciliation candidate tenant mismatch for run %s", run.ID)
		}

		matched, candidateRepaired, reconcileErr := service.reconcileProcessingRunCandidate(ctx, run, candidate, candidateTargets)
		if reconcileErr != nil {
			var conflictErr *processingReconciliationStateConflictError
			if errors.As(reconcileErr, &conflictErr) {
				return true, repaired, service.markProcessingRunStateConflict(ctx, run, conflictErr.Unwrap())
			}
			return true, repaired, reconcileErr
		}
		repaired = repaired || candidateRepaired
		for _, target := range candidateTargets {
			if _, found := matched[reconciliationExecutionKey(target.CandidateID, target.ModelName)]; found {
				continue
			}
			if strings.TrimSpace(trimmedPointerValue(target.StudyServiceJobID)) == "" {
				// Study-service has no job for this execution. If its dispatch
				// was lost (a gateway restart), start it again instead of
				// leaving the study waiting for an operator.
				recovery := service.redispatchOrphanedExecution(run, candidate, target, now, config)
				if recovery.Started {
					if redispatched != nil {
						*redispatched++
					}
					continue
				}
				if recovery.ShouldClose {
					closed, closeErr := service.closeUnrecoverableOrphanedExecution(ctx, run, target, now, recovery)
					if closeErr != nil {
						return true, repaired, closeErr
					}
					repaired = repaired || closed
					continue
				}
				if target.Status == entity.InferenceIngestionProcessingJobStatusPending {
					log.Printf("[Ingestion reconciliation worker] pending execution not re-dispatched processing_run_id=%s execution_id=%s candidate_id=%s reason=%q",
						run.ID, target.ID, candidate.ID, recovery.Reason)
				}
				findings.ExpectedJobMissing = true
			} else {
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

	return true, repaired, service.syncProcessingRunReconciliationAttention(ctx, run, now, findings)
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
		if correlationErr := validateReconciledStudyServiceJob(run, target, job); correlationErr != nil {
			return matched, repaired, &processingReconciliationStateConflictError{cause: correlationErr}
		}
		matched[key] = struct{}{}

		result, err := service.handleReconciledStudyServiceJob(ctx, run, target, job)
		if err != nil {
			return matched, repaired, err
		}
		if result.Outcome == "applied" {
			repaired = true
		}
	}

	return matched, repaired, nil
}

type processingReconciliationAttentionFindings struct {
	ExpectedJobMissing     bool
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
	service.publishCommittedWorklistNotification(ctx, transition)
	log.Printf("[Ingestion reconciliation worker] closed unrecoverable orphaned execution processing_run_id=%s execution_id=%s candidate_id=%s model_name=%s skip_reason=%s reason=%q",
		run.ID, execution.ID, execution.CandidateID, execution.ModelName, recovery.SkipReason, message)
	return true, nil
}

type processingReconciliationStateConflictError struct {
	cause error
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
	if strings.TrimSpace(job.ModelName) != strings.TrimSpace(execution.ModelName) {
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
		strings.TrimSpace(job.StudyInstanceUID) != strings.TrimSpace(run.StudyInstanceUID) ||
		strings.TrimSpace(job.ModelName) != strings.TrimSpace(execution.ModelName) {
		return false
	}
	jobTenantID := strings.TrimSpace(trimmedPointerValue(job.TenantID))
	return jobTenantID == "" || jobTenantID == strings.TrimSpace(run.TenantID)
}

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
	result, err := service.HandleStudyServiceProcessingCallback(ctx, types.HandleStudyServiceProcessingCallback{
		CandidateID:           strings.TrimSpace(execution.CandidateID),
		RequestID:             fmt.Sprintf("reconcile:%s:%s", strings.TrimSpace(execution.CandidateID), strings.TrimSpace(job.JobID)),
		ProcessingRunID:       processingRunID,
		ProcessingExecutionID: processingExecutionID,
		StudyInstanceUID:      strings.TrimSpace(job.StudyInstanceUID),
		ModelName:             strings.TrimSpace(job.ModelName),
		ModelVersion:          trimmedPointerValue(job.ModelVersion),
		Modality:              strings.TrimSpace(job.Modality),
		Status:                strings.TrimSpace(job.Status),
		ErrorMessage:          job.ErrorMessage,
		StudyServiceJobID:     strings.TrimSpace(job.JobID),
		StartedAt:             job.StartedAt,
		CompletedAt:           job.CompletedAt,
	})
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
	for _, target := range evaluation.StaleExecutions {
		reasons = appendReconciliationReason(reasons, target.ReasonCode)
	}
	if len(currentExecutions) == 0 && currentRun.Phase != entity.InferenceIngestionProcessingRunPhaseTerminal {
		reasons = appendReconciliationReason(reasons, entity.InferenceIngestionProcessingRunAttentionEmptyModelPlan)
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

func (service *InferenceCommandService) markProcessingRunStateConflict(
	ctx context.Context,
	run entity.InferenceIngestionProcessingRun,
	conflictErr error,
) error {
	_, attentionErr := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID:        run.TenantID,
		ProcessingRunID: run.ID,
		AttentionReasonsToAdd: entity.InferenceIngestionProcessingRunAttentionReasons{{
			Code:    entity.InferenceIngestionProcessingRunAttentionStateConflict,
			Message: stringPointer(conflictErr.Error()),
		}},
	})
	if attentionErr != nil {
		return fmt.Errorf("%w; cannot mark state conflict: %v", conflictErr, attentionErr)
	}
	return conflictErr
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
		markErr := service.InferenceCommandRepositoryInterface.MarkCandidateFailedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
			ID:                 candidate.ID,
			LastRetrievalState: stringPointer("error"),
			LastRetrievalError: stringPointer(err.Error()),
		})
		if markErr != nil {
			log.Println("[Ingestion retrieval worker] cannot persist retrieval error for ingestion candidate:", markErr)
			return markErr
		}
		service.recordManualRetrievalFailure(ctx, job, candidate, fmt.Errorf("PACS retrieval failed: %w", err))
		return nil
	}

	return service.persistCandidateRetrievalResult(ctx, job, candidate, retrievalResult)
}

func (service *InferenceCommandService) persistCandidateRetrievalResult(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, retrievalResult candidateRetrievalResult) error {
	retrievalState := stringPointer(string(retrievalResult.Outcome))
	switch retrievalResult.Outcome {
	case candidateRetrievalOutcomeLocal, candidateRetrievalOutcomeSuccess:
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
	seriesInstanceUIDs ...string,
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
		key, job, candidate, processingRunID, requestID, processingExecutionID, dispatchIntent, seriesInstanceUIDs...,
	)
}

func (service *InferenceCommandService) dispatchRetrievedCandidateToStudyService(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, processingRunID, requestID string) error {
	return service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		ctx, job, candidate, processingRunID, requestID, "", "",
	)
}

func (service *InferenceCommandService) dispatchRetrievedCandidateToStudyServiceWithExecutionID(
	ctx context.Context,
	job entity.InferenceIngestionJob,
	candidate entity.InferenceIngestionCandidate,
	processingRunID string,
	requestID string,
	processingExecutionID string,
	dispatchIntent types.DispatchStudyIntent,
	seriesInstanceUIDs ...string,
) error {
	if service.RequireProcessingRunID && strings.TrimSpace(processingRunID) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if strings.TrimSpace(processingRunID) != "" {
		// Hold the execution from the pending check until the accepted job is
		// recorded, so a user cancellation cannot end it in between.
		release := studyServiceDispatchHandoffs.acquire(
			studyServiceDispatchKey(candidate.TenantID, processingRunID, candidate.ID, job.ModelName),
		)
		defer release()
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
		return nil
	}

	resolvedJob, readinessErr := service.resolveCurrentIngestionModel(ctx, job)
	if readinessErr == nil {
		readinessErr = service.ensureResolvedInferenceContainerReady(ctx, resolvedJob)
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

	dispatchRequest, err := service.BuildStudyServiceDispatchRequest(ctx, types.BuildStudyServiceDispatchRequestInput{
		IngestionJob:          resolvedJob,
		Candidate:             candidate,
		ProcessingRunID:       nonEmptyStringPointer(strings.TrimSpace(processingRunID)),
		ProcessingExecutionID: nonEmptyStringPointer(strings.TrimSpace(processingExecutionID)),
		DispatchIntent:        dispatchIntent,
		RequestID:             &requestID,
		SeriesInstanceUIDs:    seriesInstanceUIDs,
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

	retrySchedule := append([]time.Duration(nil), studyServiceDispatchRetrySchedule...)
	for attemptIndex, delay := range retrySchedule {
		if delay > 0 {
			time.Sleep(delay)
		}

		attemptCtx, cancel := context.WithTimeout(ctx, studyServiceDispatchAttemptTimeout)
		attemptStartedAt := time.Now()
		dispatchResponse, dispatchErr := service.DispatchStudy(attemptCtx, dispatchRequest)
		attemptDuration := time.Since(attemptStartedAt)
		cancel()

		if dispatchErr == nil {
			if correlationErr := validateManualDispatchResponseCorrelation(dispatchRequest, dispatchResponse); correlationErr != nil {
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
			if recordErr := service.persistAcceptedDispatchState(ctx, candidate, job, dispatchRequest, dispatchResponse); recordErr != nil {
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
			if isNoSeriesForModalityDispatchError(*httpErr) &&
				service.recordSkippedProcessingDispatch(ctx, candidate, job, dispatchRequest, noSeriesForModalitySkipMessage(dispatchRequest.Modality)) {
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
	if err := service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionProcessingJob(
		repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID: processingExecutionID, Status: entity.InferenceIngestionProcessingJobStatusFailed,
			ModelVersion: nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:     nonEmptyStringPointer(canonicalStudyServiceModality(job.DICOMModality)),
			ErrorMessage: stringPointer(dispatchErr.Error()),
		},
	); err != nil {
		log.Printf("[Ingestion dispatch] cannot fail known pre-dispatch execution candidate_id=%s processing_run_id=%s execution_id=%s err=%v",
			candidate.ID, processingRunID, processingExecutionID, err,
		)
		return
	}
	if _, err := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
		TenantID: candidate.TenantID, ProcessingRunID: processingRunID,
		AttentionReasonsToAdd: entity.InferenceIngestionProcessingRunAttentionReasons{{
			Code: entity.InferenceIngestionProcessingRunAttentionDispatchFailed,
		}},
	}); err != nil {
		log.Printf("[Ingestion dispatch] cannot aggregate known pre-dispatch failure candidate_id=%s processing_run_id=%s execution_id=%s err=%v",
			candidate.ID, processingRunID, processingExecutionID, err,
		)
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
		if service.InferenceQueryRepositoryInterface == nil {
			return true, "", nil
		}
		existing, err := service.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(
			strings.TrimSpace(candidate.ID), strings.TrimSpace(job.ModelName),
		)
		if err != nil {
			if err.Error() == apiError.MissingRecord {
				return true, "", nil
			}
			return false, "", fmt.Errorf("cannot load legacy processing job before dispatch: %w", err)
		}
		if existing.Status == entity.InferenceIngestionProcessingJobStatusFailed {
			// Known FAILED legacy rows cannot accept a new study-service job.
			return false, strings.TrimSpace(existing.ID), nil
		}
		return true, strings.TrimSpace(existing.ID), nil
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

// acceptedDispatchPersistAttempts bounds binding/status recovery after
// study-service has already accepted a job. Retries never redispatch.
const acceptedDispatchPersistAttempts = 3

func (service *InferenceCommandService) persistAcceptedDispatchState(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	dispatchRequest types.DispatchStudyRequest,
	dispatchResponse types.DispatchStudyResponse,
) error {
	var lastErr error
	for attempt := 0; attempt < acceptedDispatchPersistAttempts; attempt++ {
		if err := service.recordQueuedProcessingDispatch(ctx, candidate, job, dispatchRequest, dispatchResponse); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	return lastErr
}

func (service *InferenceCommandService) markQueuedProcessingDispatch(
	jobID string,
	modelVersion *string,
	modality *string,
	studyServiceJobID string,
	fromFailed bool,
) (bool, error) {
	payload := repositoryTypes.MarkQueuedProcessingDispatch{
		ID:                jobID,
		ModelVersion:      modelVersion,
		Modality:          modality,
		StudyServiceJobID: &studyServiceJobID,
	}
	if fromFailed {
		return service.InferenceCommandRepositoryInterface.MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(payload)
	}
	return service.InferenceCommandRepositoryInterface.MarkInferenceIngestionProcessingJobQueuedIfPending(payload)
}

// alreadyPresentModelVersion decides the model_version write for AlreadyPresent
// dispatches. Only an execution already correlated to the exact study-service
// job ID, with a non-empty original model_version, counts as verified version
// evidence. Job correlation is handled separately so reconciliation can still
// recover a reused job when the original version remains unknown.
func alreadyPresentModelVersion(
	existing entity.InferenceIngestionProcessingJob,
	job entity.InferenceIngestionJob,
	studyServiceJobID string,
) (*string, error) {
	correlatedSS := trimmedPointerValue(existing.StudyServiceJobID)
	requestedSS := strings.TrimSpace(studyServiceJobID)
	if requestedSS == "" || correlatedSS == "" || correlatedSS != requestedSS {
		return nil, errAlreadyPresentModelVersionUnknown
	}
	existingVersion := trimmedPointerValue(existing.ModelVersion)
	if existingVersion == "" {
		// Correlated, but original version is still unknown — do not inherit
		// the currently deployed / planned request version.
		return nil, nil
	}
	requestVersion := strings.TrimSpace(job.ModelVersion)
	if requestVersion != "" && requestVersion != existingVersion {
		return nil, errAlreadyPresentModelVersionConflict
	}
	return nil, nil
}

// persistAlreadyPresentJobCorrelationWithoutVersion durably records the reused
// study-service job ID and clears only unverified planned model_version. It
// never fabricates activation lineage and never overwrites a conflicting
// correlation or concurrent callback evidence.
func (service *InferenceCommandService) persistAlreadyPresentJobCorrelationWithoutVersion(
	ctx context.Context,
	existing entity.InferenceIngestionProcessingJob,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	modality *string,
	studyServiceJobID string,
) error {
	studyServiceJobID = strings.TrimSpace(studyServiceJobID)
	if studyServiceJobID == "" {
		return errAlreadyPresentModelVersionUnknown
	}
	priorSSJob := trimmedPointerValue(existing.StudyServiceJobID)
	if priorSSJob != "" {
		if priorSSJob != studyServiceJobID {
			return errAlreadyPresentJobCorrelationConflict
		}
		if existing.Status != entity.InferenceIngestionProcessingJobStatusPending {
			return nil
		}
		updated, markErr := service.markQueuedProcessingDispatch(existing.ID, nil, modality, studyServiceJobID, false)
		if markErr != nil {
			return fmt.Errorf("cannot queue already-present execution with unknown model version: %w", markErr)
		}
		if !updated {
			return service.verifyAlreadyPresentJobCorrelation(ctx, existing, candidate, job, studyServiceJobID)
		}
		return nil
	}
	if existing.Status != entity.InferenceIngestionProcessingJobStatusPending {
		// Unbound non-pending row: only succeed if authoritative state already
		// carries the expected correlation (e.g. concurrent matching callback).
		return service.verifyAlreadyPresentJobCorrelation(ctx, existing, candidate, job, studyServiceJobID)
	}
	if service.dispatchPersistGate != nil {
		service.dispatchPersistGate()
	}
	updated, err := service.InferenceCommandRepositoryInterface.MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(
		repositoryTypes.MarkQueuedProcessingDispatch{
			ID: existing.ID, Modality: modality, StudyServiceJobID: &studyServiceJobID,
		},
	)
	if err != nil {
		return fmt.Errorf("cannot correlate already-present job without version evidence: %w", err)
	}
	if !updated {
		return service.verifyAlreadyPresentJobCorrelation(ctx, existing, candidate, job, studyServiceJobID)
	}
	return nil
}

func (service *InferenceCommandService) reloadAlreadyPresentExecution(
	ctx context.Context,
	existing entity.InferenceIngestionProcessingJob,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
) (entity.InferenceIngestionProcessingJob, error) {
	if processingRunID := trimmedPointerValue(existing.ProcessingRunID); processingRunID != "" {
		return service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
			ctx, candidate.TenantID, processingRunID, candidate.ID, job.ModelName,
		)
	}
	return service.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(
		candidate.ID, job.ModelName,
	)
}

// verifyAlreadyPresentJobCorrelation reloads the scoped execution and accepts
// the race only when the persisted study-service job ID matches the reused job.
func (service *InferenceCommandService) verifyAlreadyPresentJobCorrelation(
	ctx context.Context,
	existing entity.InferenceIngestionProcessingJob,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	studyServiceJobID string,
) error {
	reloaded, err := service.reloadAlreadyPresentExecution(ctx, existing, candidate, job)
	if err != nil {
		return fmt.Errorf("%w: cannot reload execution after already-present correlation race", errAlreadyPresentJobCorrelationConflict)
	}
	persisted := trimmedPointerValue(reloaded.StudyServiceJobID)
	if persisted == "" || persisted != strings.TrimSpace(studyServiceJobID) {
		return errAlreadyPresentJobCorrelationConflict
	}
	return nil
}

var (
	errAlreadyPresentModelVersionUnknown = errors.New(
		"already-present dispatch cannot establish original model version",
	)
	errAlreadyPresentModelVersionConflict = errors.New(
		"already-present dispatch model version conflicts with existing execution",
	)
	errAlreadyPresentJobCorrelationConflict = errors.New(
		"already-present dispatch could not verify study-service job correlation",
	)
	errLegacyFailedOrphanedDispatch = errors.New(
		"study-service accepted a distinct job while legacy execution remains FAILED",
	)
)

func (service *InferenceCommandService) recordQueuedProcessingDispatch(ctx context.Context, candidate entity.InferenceIngestionCandidate, job entity.InferenceIngestionJob, dispatchRequest types.DispatchStudyRequest, dispatchResponse types.DispatchStudyResponse) error {
	studyServiceJobID := strings.TrimSpace(dispatchResponse.JobID)
	if studyServiceJobID == "" {
		return errors.New("study-service accepted dispatch without a job ID")
	}
	// AlreadyPresent means study-service reused an existing job. Never mint
	// activation lineage from this request's Deployment snapshot — that would
	// attribute a prior job to a newer activation without proof.
	alreadyPresent := dispatchResponse.AlreadyPresent

	modality := nonEmptyStringPointer(strings.TrimSpace(dispatchRequest.Modality))

	if processingRunID := trimmedPointerValue(dispatchRequest.ProcessingRunID); processingRunID != "" {
		existing, err := service.InferenceProcessingRunRepositoryInterface.SelectProcessingRunExecution(
			ctx, candidate.TenantID, processingRunID, candidate.ID, job.ModelName,
		)
		if err != nil {
			return fmt.Errorf("cannot load correlated queued execution: %w", err)
		}
		modelVersion := nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion))
		if alreadyPresent {
			preserved, versionErr := alreadyPresentModelVersion(existing, job, studyServiceJobID)
			if errors.Is(versionErr, errAlreadyPresentModelVersionConflict) {
				return versionErr
			}
			if errors.Is(versionErr, errAlreadyPresentModelVersionUnknown) {
				return service.persistAlreadyPresentJobCorrelationWithoutVersion(
					ctx, existing, candidate, job, modality, studyServiceJobID,
				)
			}
			modelVersion = preserved
		} else {
			// Bind the server-selected activation for this (jobID, studyServiceJobID)
			// before/regardless of the queued status transition. Early RUNNING or
			// terminal callbacks may already have advanced the job and sealed a
			// MedLog event with unknown provenance; durable binding lets Lookup
			// reconcile that attempt without rewriting sealed events.
			if err := service.bindQueuedJobActivation(existing.ID, candidate.TenantID, studyServiceJobID, dispatchRequest.Deployment); err != nil {
				return err
			}
		}
		if service.dispatchPersistGate != nil {
			service.dispatchPersistGate()
		}

		if existing.Status == entity.InferenceIngestionProcessingJobStatusFailed {
			// Processing-run retries create new PENDING executions; never reopen
			// a FAILED processing-run row via the general dispatch path.
			return nil
		}

		updated, markErr := service.markQueuedProcessingDispatch(existing.ID, modelVersion, modality, studyServiceJobID, false)
		if markErr != nil {
			return fmt.Errorf("cannot persist correlated queued execution: %w", markErr)
		}
		if !updated {
			// Another writer advanced status (running/terminal). Never regress;
			// only fill empty study_service_job_id correlation.
			if corrErr := service.InferenceCommandRepositoryInterface.CorrelateInferenceIngestionProcessingStudyServiceJob(existing.ID, studyServiceJobID); corrErr != nil {
				return fmt.Errorf("cannot persist study-service job correlation after early callback: %w", corrErr)
			}
		}
		return nil
	}

	if alreadyPresent {
		existing, queryErr := service.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(candidate.ID, job.ModelName)
		if queryErr != nil {
			if queryErr.Error() == apiError.MissingRecord {
				// No local history / original evidence — never insert planned version.
				return errAlreadyPresentModelVersionUnknown
			}
			return fmt.Errorf("cannot load already-present legacy execution: %w", queryErr)
		}
		return service.reconcileAlreadyPresentLegacyDispatch(ctx, existing, candidate, job, modality, studyServiceJobID)
	}

	jobID := generateID()
	err := service.InferenceCommandRepositoryInterface.InsertInferenceIngestionProcessingJob(repositoryTypes.AddInferenceIngestionProcessingJob{
		ID:                jobID,
		CandidateID:       candidate.ID,
		TenantID:          candidate.TenantID,
		ModelName:         job.ModelName,
		ModelVersion:      nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
		Modality:          modality,
		Status:            entity.InferenceIngestionProcessingJobStatusQueued,
		StudyServiceJobID: &studyServiceJobID,
	})
	if err == nil {
		if bindErr := service.bindQueuedJobActivation(jobID, candidate.TenantID, studyServiceJobID, dispatchRequest.Deployment); bindErr != nil {
			return bindErr
		}
		return nil
	}

	if err.Error() == apiError.DuplicateRecord {
		existing, queryErr := service.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(candidate.ID, job.ModelName)
		if queryErr != nil {
			return fmt.Errorf("cannot load duplicate queued processing dispatch: %w", queryErr)
		}

		if existing.Status == entity.InferenceIngestionProcessingJobStatusFailed {
			priorSSJob := trimmedPointerValue(existing.StudyServiceJobID)
			if priorSSJob != "" && priorSSJob == studyServiceJobID {
				// Idempotent observation of the already-known failed attempt.
				return nil
			}
			// Empty prior ID or a distinct accepted job is not idempotent.
			// Leave FAILED unchanged and surface the orphan for reconciliation.
			return errLegacyFailedOrphanedDispatch
		}

		if bindErr := service.bindQueuedJobActivation(existing.ID, candidate.TenantID, studyServiceJobID, dispatchRequest.Deployment); bindErr != nil {
			return bindErr
		}
		if service.dispatchPersistGate != nil {
			service.dispatchPersistGate()
		}

		modelVersion := nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion))
		priorSSJob := trimmedPointerValue(existing.StudyServiceJobID)
		if priorSSJob != "" && existing.Status != entity.InferenceIngestionProcessingJobStatusPending {
			return nil
		}
		updated, markErr := service.markQueuedProcessingDispatch(existing.ID, modelVersion, modality, studyServiceJobID, false)
		if markErr != nil {
			return fmt.Errorf("cannot update duplicate queued processing dispatch: %w", markErr)
		}
		if !updated {
			if corrErr := service.InferenceCommandRepositoryInterface.CorrelateInferenceIngestionProcessingStudyServiceJob(existing.ID, studyServiceJobID); corrErr != nil {
				return fmt.Errorf("cannot persist study-service job correlation after duplicate dispatch race: %w", corrErr)
			}
		}
		return nil
	}

	return fmt.Errorf("cannot persist queued processing dispatch: %w", err)
}

func (service *InferenceCommandService) reconcileAlreadyPresentLegacyDispatch(
	ctx context.Context,
	existing entity.InferenceIngestionProcessingJob,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	modality *string,
	studyServiceJobID string,
) error {
	if existing.Status == entity.InferenceIngestionProcessingJobStatusFailed {
		priorSSJob := trimmedPointerValue(existing.StudyServiceJobID)
		if priorSSJob != "" && priorSSJob == studyServiceJobID {
			return nil
		}
		return errLegacyFailedOrphanedDispatch
	}

	preserved, versionErr := alreadyPresentModelVersion(existing, job, studyServiceJobID)
	if errors.Is(versionErr, errAlreadyPresentModelVersionConflict) {
		return versionErr
	}
	if errors.Is(versionErr, errAlreadyPresentModelVersionUnknown) {
		return service.persistAlreadyPresentJobCorrelationWithoutVersion(
			ctx, existing, candidate, job, modality, studyServiceJobID,
		)
	}
	if service.dispatchPersistGate != nil {
		service.dispatchPersistGate()
	}

	priorSSJob := trimmedPointerValue(existing.StudyServiceJobID)
	if priorSSJob != "" && existing.Status != entity.InferenceIngestionProcessingJobStatusPending {
		return nil
	}
	updated, markErr := service.markQueuedProcessingDispatch(existing.ID, preserved, modality, studyServiceJobID, false)
	if markErr != nil {
		return fmt.Errorf("cannot update already-present legacy processing dispatch: %w", markErr)
	}
	if !updated {
		return service.verifyAlreadyPresentJobCorrelation(ctx, existing, candidate, job, studyServiceJobID)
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
// processing run as skipped (NO_USABLE_DICOM) with message. It returns false,
// leaving everything as it was, when the dispatch has no processing run or the
// execution cannot be skipped; the caller then records the failure as before.
func (service *InferenceCommandService) recordSkippedProcessingDispatch(
	ctx context.Context,
	candidate entity.InferenceIngestionCandidate,
	job entity.InferenceIngestionJob,
	dispatchRequest types.DispatchStudyRequest,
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
				Code:    entity.InferenceIngestionProcessingJobSkipReasonNoUsableDICOM,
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
		transitioned, err := service.InferenceProcessingRunRepositoryInterface.FailPendingProcessingRunExecution(
			ctx,
			repositoryTypes.FailPendingInferenceIngestionProcessingJob{
				ID:              existing.ID,
				ProcessingRunID: processingRunID,
				CandidateID:     candidate.ID,
				TenantID:        candidate.TenantID,
				ModelName:       job.ModelName,
				ModelVersion:    nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
				Modality:        nonEmptyStringPointer(strings.TrimSpace(dispatchRequest.Modality)),
				ErrorMessage:    stringPointer(dispatchErr.Error()),
			},
		)
		if err != nil {
			log.Printf("[Ingestion dispatch] cannot update correlated failed execution candidate_id=%s processing_run_id=%s model_name=%s err=%v",
				candidate.ID, processingRunID, job.ModelName, err)
			return
		}
		if !transitioned {
			return
		}
		if _, err := service.RecalculateStudyProcessingRun(ctx, types.RecalculateStudyProcessingRun{
			TenantID: candidate.TenantID, ProcessingRunID: processingRunID,
			AttentionReasonsToAdd: entity.InferenceIngestionProcessingRunAttentionReasons{{
				Code: attentionReasonCode,
			}},
		}); err != nil {
			log.Printf("[Ingestion dispatch] cannot aggregate correlated failed execution candidate_id=%s processing_run_id=%s model_name=%s err=%v",
				candidate.ID, processingRunID, job.ModelName, err)
		}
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
		existing, queryErr := service.InferenceQueryRepositoryInterface.SelectLegacyInferenceIngestionProcessingJobByCandidateModel(candidate.ID, job.ModelName)
		if queryErr != nil {
			log.Printf("[Ingestion dispatch] cannot load duplicate failed processing dispatch candidate_id=%s ingestion_job_id=%s err=%v",
				candidate.ID,
				job.ID,
				queryErr,
			)
			return
		}

		if existing.Status != entity.InferenceIngestionProcessingJobStatusFailed && existing.StudyServiceJobID != nil {
			return
		}

		updateErr := service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionProcessingJob(repositoryTypes.UpdateInferenceIngestionProcessingJob{
			ID:           existing.ID,
			Status:       entity.InferenceIngestionProcessingJobStatusFailed,
			ModelVersion: nonEmptyStringPointer(strings.TrimSpace(job.ModelVersion)),
			Modality:     nonEmptyStringPointer(strings.TrimSpace(dispatchRequest.Modality)),
			ErrorMessage: stringPointer(dispatchErr.Error()),
		})
		if updateErr != nil {
			log.Printf("[Ingestion dispatch] cannot update duplicate failed processing dispatch candidate_id=%s ingestion_job_id=%s err=%v",
				candidate.ID,
				job.ID,
				updateErr,
			)
		}
		return
	}

	log.Printf("[Ingestion dispatch] cannot persist failed processing dispatch candidate_id=%s ingestion_job_id=%s err=%v",
		candidate.ID,
		job.ID,
		err,
	)
}

func (service *InferenceCommandService) retrieveStableCandidate(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate) (candidateRetrievalResult, error) {
	isLocal, err := service.isStudyPresentLocally(ctx, candidate.StudyInstanceUID)
	if err != nil {
		return candidateRetrievalResult{}, err
	}

	if isLocal {
		return candidateRetrievalResult{
			Outcome:            candidateRetrievalOutcomeLocal,
			LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeLocal)),
		}, nil
	}

	if len(candidate.OrthancJobIDs) > 0 {
		return service.waitForCandidateRetrieval(ctx, candidate.StudyInstanceUID, []string(candidate.OrthancJobIDs))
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
			isLocal, localErr := service.isStudyPresentLocally(ctx, candidate.StudyInstanceUID)
			if localErr != nil {
				return candidateRetrievalResult{}, localErr
			}

			if isLocal {
				return candidateRetrievalResult{
					Outcome:            candidateRetrievalOutcomeLocal,
					LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeLocal)),
				}, nil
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

	return service.waitForCandidateRetrieval(ctx, candidate.StudyInstanceUID, jobIDs)
}

func (service *InferenceCommandService) waitForCandidateRetrieval(ctx context.Context, studyInstanceUID string, orthancJobIDs []string) (candidateRetrievalResult, error) {
	deadline := time.Now().Add(inferenceIngestionRetrievalTimeout)

	for {
		jobs, err := service.OrthancQueryServiceInterface.GetJobsInfo(ctx, orthancJobIDs)
		if err != nil {
			return candidateRetrievalResult{}, err
		}

		if hasOrthancFailure(jobs) {
			return candidateRetrievalResult{
				Outcome:                   candidateRetrievalOutcomeFailure,
				OrthancJobIDs:             orthancJobIDs,
				LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeFailure)),
				LastRetrievalError:        orthancFailureDescription(jobs),
				LastRetrievalErrorDetails: marshalOrthancJobs(failedOrthancJobs(jobs)),
			}, nil
		}

		if hasOrthancSuccess(jobs) {
			isLocalAfterSuccess, localErr := service.isStudyPresentLocally(ctx, studyInstanceUID)
			if localErr != nil {
				return candidateRetrievalResult{}, localErr
			}

			if isLocalAfterSuccess {
				return candidateRetrievalResult{
					Outcome:                   candidateRetrievalOutcomeLocal,
					OrthancJobIDs:             orthancJobIDs,
					LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeLocal)),
					LastRetrievalErrorDetails: marshalOrthancJobs(jobs),
				}, nil
			}

			return candidateRetrievalResult{
				Outcome:                   candidateRetrievalOutcomeFailure,
				OrthancJobIDs:             orthancJobIDs,
				LastRetrievalState:        stringPointer(string(candidateRetrievalOutcomeFailure)),
				LastRetrievalError:        stringPointer("Orthanc C-MOVE completed but the study is still missing locally"),
				LastRetrievalErrorDetails: marshalOrthancJobs(jobs),
			}, nil
		}

		if time.Now().After(deadline) {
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
	binding := service.resolveExecutionActivation(ctx, tenantID, containerID)
	execution := service.directPredictionLog(tenantID, containerName, userID, data, binding)
	result, err := service.predictInferenceModelWithQuota(ctx, tenantID, containerID, containerName, userID, predictRequest, execution.start)
	execution.finish(ctx, err)
	if err != nil {
		return dockerInferenceTypes.PredictResponse{}, err
	}
	result.MedLogRunID = execution.runID()
	return result, nil
}

// resolveExecutionActivation captures the server-side activation identity at
// container selection time from the registration snapshot already loaded for
// the chosen container. It does not re-inspect Docker (pin/activeDeployment
// own runtime verification). Legacy registrations without an activation stamp
// return explicit unknown provenance.
func (service *InferenceCommandService) resolveExecutionActivation(ctx context.Context, tenantID, containerID string) medlog.ActivationBinding {
	unknown := medlog.ActivationBinding{Provenance: medlog.ActivationProvenanceUnknown}
	if strings.TrimSpace(tenantID) == "" || strings.TrimSpace(containerID) == "" ||
		service.InferenceQueryRepositoryInterface == nil {
		return unknown
	}
	model, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByContainer(ctx, tenantID, containerID)
	if err != nil || model.TenantID != tenantID {
		return unknown
	}
	binding := unknown
	binding.RegistrationID = model.ID
	if d := model.Deployment; d != nil {
		return ActivationBindingFromDeployment(entity.ActiveDeployment{
			TenantID: model.TenantID, RegistrationID: model.ID,
			ModelName: d.ModelName, ModelVersion: d.ModelVersion,
			CatalogVersionID: d.CatalogVersionID, ImageDigest: d.ImageDigest,
			ContainerID: d.ContainerID, LocalImageID: d.LocalImageID, State: "READY",
			ActivationID: d.ActivationID, ActivationSeq: d.ActivationSeq,
			OperationID: d.OperationID, Generation: d.Generation,
		})
	}
	return binding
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
	var resolved entity.ActiveDeployment
	var haveResolved bool
	if deployment, ok := entity.ExpectedDeployment(ctx); ok {
		pinned, err := service.ResolvePinnedDeployment(ctx, tenantID, deployment)
		if err != nil {
			if execution != nil && err.Error() == apiError.InferenceUpgradeConflict {
				// The caller asked for a deployment that is no longer active:
				// its job fails here, so the log says so. Do not trust the
				// caller's activation identity as evidence.
				execution.setLocal("x-error_code", "inference-upgrade-conflict")
				medlog.BindActivationOntoSource(&execution.source, medlog.ActivationBinding{
					Provenance: medlog.ActivationProvenanceUnknown,
				})
				execution.start(ctx)
				execution.finish(ctx, err)
			}
			return dockerInferenceTypes.PredictResponse{}, err
		}
		containerRef = pinned.ContainerID
		resolved, haveResolved = pinned, true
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

	if !haveResolved {
		resolvedBinding := service.resolveExecutionActivation(ctx, tenantID, containerID)
		if execution != nil {
			medlog.BindActivationOntoSource(&execution.source, resolvedBinding)
		}
	} else if execution != nil {
		medlog.BindActivationOntoSource(&execution.source, ActivationBindingFromDeployment(resolved))
	}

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

// RemoveInferenceModel rejects legacy delete/re-add removal. Destructive removal
// requires the explicit decommission procedure, which fails closed until
// retention and independently authorized audit controls are available (A3/A5).
func (service *InferenceCommandService) RemoveInferenceModel(ctx context.Context, tenantID, ID string) error {
	tenantID = strings.TrimSpace(tenantID)
	ID = strings.TrimSpace(ID)
	if tenantID == "" || ID == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if err := authorizeModelAction(ctx, identity.ActionDecommission, tenantID, ID, ""); err != nil {
		return err
	}
	inferenceModel, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, ID)
	if err != nil {
		return err
	}
	if inferenceModel.TenantID != tenantID {
		return errors.New(apiError.MissingRecord)
	}
	return errors.New(apiError.InferenceModelDecommissionRequired)
}

// RemoveInferenceIngestionJob removes an inference ingestion job
func (service *InferenceCommandService) RemoveInferenceIngestionJob(ctx context.Context, ID string) error {
	err := service.InferenceCommandRepositoryInterface.DeleteInferenceIngestionJob(ID)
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

// RemoveModelFeedback removes model feedback
func (service *InferenceCommandService) RemoveModelFeedback(ctx context.Context, data types.RemoveModelFeedback) error {
	// get model feedback
	modelFeedback, err := service.InferenceQueryRepositoryInterface.SelectModelFeedbackByUserModelID(ctx, repositoryTypes.GetModelFeedbackByUserModelID{
		TenantID:    data.TenantID,
		UserID:      data.UserID,
		ModelID:     data.ModelID,
		ExecutionID: data.ExecutionID,
	})
	if err != nil {
		return err
	}

	// delete model feedback
	err = service.InferenceCommandRepositoryInterface.DeleteModelFeedback(ctx, modelFeedback.ID)
	if err != nil {
		return err
	}
	service.recordModelFeedback(ctx, medlog.FeedbackDraft{
		FeedbackID: modelFeedback.ID, ExecutionID: modelFeedback.ExecutionID, ProcessingRunID: modelFeedback.RunID,
		StudyServiceJobID: modelFeedback.StudyServiceJobID, ModelID: data.ModelID,
		UserID: data.UserID, Rating: "none", Action: "withdrawn",
	}, data.TenantID)

	// get model feedback answers
	modelFeedbackAnswers, err := service.InferenceQueryRepositoryInterface.SelectModelFeedbackAnswersByFeedbackID(ctx, modelFeedback.ID)
	if err != nil && err.Error() != apiError.MissingRecord {
		return err
	}

	// delete model feedback answers
	for _, modelFeedbackAnswer := range modelFeedbackAnswers {
		err = service.InferenceCommandRepositoryInterface.DeleteModelFeedbackAnswer(ctx, modelFeedbackAnswer.ID)
		if err != nil {
			return err
		}
	}

	return nil
}

// RestartInferenceModelContainer restarts an inference model container
func (service *InferenceCommandService) RestartInferenceModelContainer(ctx context.Context, tenantID, containerID string) error {
	model, err := service.authorizeContainerLifecycle(ctx, tenantID, containerID)
	if err != nil {
		return err
	}
	return service.withDrainedContainer(ctx, model.ContainerID, service.DockerSDKInterface.RestartContainer)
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
	model, err := service.authorizeContainerLifecycle(ctx, tenantID, containerID)
	if err != nil {
		return err
	}
	if err = service.refuseLifecycleDuringDeployment(ctx); err != nil {
		return err
	}
	err = service.DockerSDKInterface.StartContainer(ctx, model.ContainerID)
	if err != nil {
		return errors.New(apiError.DockerError)
	}

	return nil
}

// StartInferenceIngestionJob starts an inference ingestion job
func (service *InferenceCommandService) StartInferenceIngestionJob(ctx context.Context, jobID string) error {
	err := service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobStatus(jobID, entity.InferenceIngestionJobStatusRunning)
	if err != nil {
		return err
	}

	return nil
}

// StopInferenceModelContainer stops an inference model container
func (service *InferenceCommandService) StopInferenceModelContainer(ctx context.Context, tenantID, containerID string) error {
	model, err := service.authorizeContainerLifecycle(ctx, tenantID, containerID)
	if err != nil {
		return err
	}
	return service.withDrainedContainer(ctx, model.ContainerID, service.DockerSDKInterface.StopContainer)
}

// StopInferenceIngestionJob stops an inference ingestion job
func (service *InferenceCommandService) StopInferenceIngestionJob(ctx context.Context, jobID string) error {
	err := service.InferenceCommandRepositoryInterface.UpdateInferenceIngestionJobStatus(jobID, entity.InferenceIngestionJobStatusStopped)
	if err != nil {
		return err
	}

	return nil
}

// UpdateInferenceModel updates an inference model
func (service *InferenceCommandService) UpdateInferenceModel(ctx context.Context, data types.UpdateInferenceModel) error {
	tenantID := ""
	if principal, ok := identity.FromContext(ctx); ok {
		tenantID = principal.TenantID
	}
	if tenantID == "" || strings.TrimSpace(data.ID) == "" {
		return errors.New(apiError.InvalidPayload)
	}
	if service.InferenceQueryRepositoryInterface == nil {
		return errors.New(apiError.UnauthorizedAccess)
	}
	registered, err := service.InferenceQueryRepositoryInterface.SelectInferenceModelByID(ctx, data.ID)
	if err != nil {
		return err
	}
	if registered.TenantID != tenantID {
		return errors.New(apiError.MissingRecord)
	}
	if err := authorizeModelAction(ctx, identity.ActionRegister, tenantID, registered.ID, ""); err != nil {
		return err
	}
	// TODO: check and compare output mode if supported

	err = service.InferenceCommandRepositoryInterface.UpdateInferenceModel(ctx, repositoryTypes.UpdateInferenceModel{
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
	})
	missing := err != nil && err.Error() == apiError.MissingRecord
	if err != nil && !missing {
		return err
	}
	// The log says "set" for a vote record created now and "changed" for one
	// that existed, whatever other votes the user has on the model.
	newVote := false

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
		modelFeedbackIDStr := generateID()
		modelFeedbackID = &modelFeedbackIDStr
		newVote = true
	}

	err = service.InferenceCommandRepositoryInterface.UpsertModelFeedback(ctx, repositoryTypes.UpsertModelFeedback{
		ID:                *modelFeedbackID,
		TenantID:          data.TenantID,
		InferenceModelID:  data.InferenceModelID,
		UserID:            data.UserID,
		ModelID:           data.ModelID,
		FeedbackType:      data.FeedbackType,
		RunID:             data.RunID,
		ExecutionID:       data.ExecutionID,
		StudyServiceJobID: data.StudyServiceJobID,
	})
	if err != nil {
		return err
	}

	// delete exiting feedback answers
	// get model feedback answers
	modelFeedbackAnswers, err := service.InferenceQueryRepositoryInterface.SelectModelFeedbackAnswersByFeedbackID(ctx, *modelFeedbackID)
	if err != nil && err.Error() != apiError.MissingRecord {
		return err
	}

	// delete model feedback answers
	for _, modelFeedbackAnswer := range modelFeedbackAnswers {
		err = service.InferenceCommandRepositoryInterface.DeleteModelFeedbackAnswer(ctx, modelFeedbackAnswer.ID)
		if err != nil {
			return err
		}
	}

	// add model feedback answers
	for _, answer := range data.ModelFeedbackAnswers {
		err = service.InferenceCommandRepositoryInterface.InsertModelFeedbackAnswer(ctx, repositoryTypes.AddModelFeedbackAnswer{
			ID:                     generateID(),
			ModelFeedbackID:        *modelFeedbackID,
			QuestionnaireID:        answer.QuestionnaireID,
			QuestionnaireQuestion:  answer.QuestionnaireQuestion,
			QuestionnaireAnswerIDs: answer.QuestionnaireAnswerIDs,
			QuestionnaireAnswers:   answer.QuestionnaireAnswers,
		})
		if err != nil {
			return err
		}
	}

	action := "changed"
	if newVote {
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

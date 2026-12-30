package service

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	dockerInferenceTypes "api-pacs/infrastructures/providers/api/dockerinference/types"
	dockerTypes "api-pacs/infrastructures/providers/sdk/docker/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/inputlimits"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/containerready"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

// viewerIngestionJobSource marks the stopped ingestion job created to own
// candidates for studies that no scheduled job has ingested. It is never
// polled: the runner only executes RUNNING jobs and its schedule window is empty.
const viewerIngestionJobSource = "VIEWER_REQUEST"

const maximumViewerSeriesInstanceUIDs = 1000

// CreateViewerModelRun creates one VIEWER_REQUEST run with a single execution
// for one tenant model and dispatches it to study-service like a manual
// reprocess. It reserves one quota unit for the requesting user, works for
// studies never ingested by a job, and rejects a second active execution of
// the same model for the same study with RUN_ALREADY_ACTIVE.
func (service *InferenceCommandService) CreateViewerModelRun(ctx context.Context, data types.CreateViewerModelRun) (types.CreateViewerModelRunResult, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	userID := strings.TrimSpace(data.UserID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	modelRef := strings.TrimSpace(data.ModelRef)
	if tenantID == "" || userID == "" || studyInstanceUID == "" || modelRef == "" ||
		len(studyInstanceUID) > maximumViewerStudyUIDLength || len(data.SeriesInstanceUIDs) > maximumViewerSeriesInstanceUIDs {
		return types.CreateViewerModelRunResult{}, errors.New(apiError.InvalidPayload)
	}
	// study-service rejects an invalid or repeated series with 422 after the
	// run exists, so refuse those here while the caller can still be told.
	seriesInstanceUIDs := make([]string, 0, len(data.SeriesInstanceUIDs))
	seenSeries := make(map[string]struct{}, len(data.SeriesInstanceUIDs))
	for _, uid := range data.SeriesInstanceUIDs {
		trimmed := strings.TrimSpace(uid)
		if _, duplicate := seenSeries[trimmed]; duplicate || !inputlimits.ValidDICOMUID(trimmed) {
			return types.CreateViewerModelRunResult{}, errors.New(apiError.InvalidPayload)
		}
		seenSeries[trimmed] = struct{}{}
		seriesInstanceUIDs = append(seriesInstanceUIDs, trimmed)
	}

	// The declared phase goes with hand-picked series only: without them the
	// planner decides. Its value is study-service's to check; here it must be
	// a short identifier.
	runPhase := strings.TrimSpace(data.RunPhase)
	if data.RunPhase != "" && (!types.ValidRunPhaseToken(runPhase) || len(seriesInstanceUIDs) == 0) {
		return types.CreateViewerModelRunResult{}, errors.New(apiError.InvalidPayload)
	}

	model, err := service.resolveViewerModelRegistration(ctx, tenantID, modelRef)
	if err != nil {
		return types.CreateViewerModelRunResult{}, err
	}
	if err := service.refuseRetiredRegistration(ctx, model); err != nil {
		return types.CreateViewerModelRunResult{}, err
	}
	// The run holds the container from here until its execution is stored, which
	// holds it from then on. A model that auto-sleep is stopping, or whose wake
	// failed, takes no new run: the readiness check would start it again without
	// the GPU check of a wake.
	endUse, err := service.beginModelUse(strings.TrimSpace(model.ContainerID))
	if err != nil {
		return types.CreateViewerModelRunResult{}, errors.New(apiError.InferenceModelUnavailable)
	}
	defer endUse()
	// The exam is checked before the model is asked about itself, which
	// may wake its container: a run that is refused wakes nothing.
	retrieved, err := service.tenantRetrievedStudy(ctx, tenantID, studyInstanceUID)
	if err != nil {
		return types.CreateViewerModelRunResult{}, err
	}
	if !retrieved {
		return types.CreateViewerModelRunResult{}, errors.New(apiError.StudyNotAvailableLocally)
	}
	// The run starts only on a complete exam (exam_completeness_gate.go): one
	// that is still arriving, or that cannot be checked against its PACS now,
	// is refused with a code that says which (examRefusal); nothing waits. With
	// hand-picked series, those series must be complete, not the whole exam.
	// A finished upload of the tenant runs as it is.
	examErr := service.requireCompleteExam(ctx, tenantID, studyInstanceUID, seriesInstanceUIDs)
	if examErr != nil && !slices.Contains(types.ExamRefusalCodes, examErr.Error()) {
		return types.CreateViewerModelRunResult{}, fmt.Errorf("cannot verify local study before viewer run: %w", examErr)
	}
	// Refused here, before the model is asked, unless the run may be one on
	// a partial exam (partial_exam.go): the switch is on, no series were
	// picked, the exam is one of a PACS, stored in part (being retrieved,
	// or with images missing), that can be compared with it, and the model
	// is known to have a rule for such an exam. That is known without
	// waking its container: a run that is refused starts nothing.
	// An angiogram that is still growing runs on its stored videos for a
	// model without such a rule (growing_exam.go). While the switch is on
	// that is a model whose facts were read and have none: one that could
	// not be asked, or whose rule cannot be read, is refused.
	partialRule := partialExamRuleUnknown
	if examErr != nil && partialExamEnabled() {
		partialRule = service.modelPartialExamRule(ctx, model.ContainerID, deployedModelVersion(model))
	}
	growing := mayRunOnGrowingExam(examErr, seriesInstanceUIDs, strings.TrimSpace(data.Modality)) &&
		(!partialExamEnabled() || partialRule == partialExamRuleNone)
	if growing { // nothing to read: the model's container is not woken
		if err := service.requireStoredVideos(ctx, tenantID, studyInstanceUID, 1); err != nil {
			return types.CreateViewerModelRunResult{}, growingExamError(err)
		}
	}
	if examErr != nil && !growing && (!partialExamEnabled() || len(seriesInstanceUIDs) > 0 ||
		(examErr.Error() != apiError.StudyStillBeingRetrieved && examErr.Error() != apiError.StudyNotCompleteLocally) ||
		partialRule != partialExamRuleKnown) {
		return types.CreateViewerModelRunResult{}, examErr
	}
	modelInfo, err := service.viewerModelInfo(ctx, model)
	if err != nil {
		return types.CreateViewerModelRunResult{}, err
	}
	modelName := strings.TrimSpace(modelInfo.ModelName)
	if retired := RetiredModel(modelName); retired != nil { // not known before its container answered
		return types.CreateViewerModelRunResult{}, retired
	}
	modelVersion := strings.TrimSpace(modelInfo.Version)
	if deployment := currentIngestionDeployment(model); deployment != nil && strings.TrimSpace(deployment.ModelVersion) != "" {
		modelVersion = strings.TrimSpace(deployment.ModelVersion)
	}
	if modelName == "" || modelVersion == "" {
		return types.CreateViewerModelRunResult{}, errors.New(apiError.InferenceModelUnavailable)
	}
	// A run without picked series of a model whose facts allow a partial
	// exam follows the rule of partial_exam.go instead of being refused: it
	// is sent on the wholly stored series when there are as many as the
	// model needs, and refused with both numbers otherwise.
	var partialExam *types.PartialExamDispatch
	var partialCounts modelSeries
	// The last image landed between the two looks at the exam: complete.
	examNowComplete := false
	if growing {
		modality, modalityErr := viewerJobModality(modelInfo.SupportedDicomModalities, data.Modality)
		if modalityErr != nil {
			return types.CreateViewerModelRunResult{}, modalityErr
		}
		if modality != growingExamModality {
			return types.CreateViewerModelRunResult{}, examErr
		}
		if err := service.requireStoredVideos(ctx, tenantID, studyInstanceUID, modelInfo.DicomUploadMin); err != nil {
			return types.CreateViewerModelRunResult{}, growingExamError(err)
		}
		partial, counts, partialErr := service.growingPartialExam(ctx, tenantID, studyInstanceUID, modelInfo.DicomUploadMin)
		if partialErr != nil {
			return types.CreateViewerModelRunResult{}, growingExamError(partialErr)
		}
		partialExam, partialCounts = partial, counts
	}
	if examErr != nil && !growing {
		// The one modality the run is for: series of another modality
		// the model also takes are neither counted nor sent.
		modality, modalityErr := viewerJobModality(modelInfo.SupportedDicomModalities, data.Modality)
		if modalityErr != nil {
			return types.CreateViewerModelRunResult{}, examErr // no one modality to count: refused as for any model
		}
		partial, counts, nowComplete, partialErr := service.viewerPartialExam(ctx, tenantID, studyInstanceUID, entity.InferenceIngestionJob{
			TenantID: tenantID, ModelID: strings.TrimSpace(model.ID), ContainerID: strings.TrimSpace(model.ContainerID),
			ModelName: modelName, ModelVersion: modelVersion, Modalities: []string{modality},
		})
		if partialErr != nil {
			return types.CreateViewerModelRunResult{}, partialErr
		}
		partialExam, partialCounts, examNowComplete = partial, counts, nowComplete
		if partialExam == nil && !examNowComplete {
			return types.CreateViewerModelRunResult{}, examErr
		}
	}
	// Hand-picked series without a declared phase: refused for a model that
	// has procedure phases, before anything is stored. Only for a study the
	// caller may run on (checked above): study-service is asked about no other.
	if runPhase == "" && len(seriesInstanceUIDs) > 0 && service.RunPhaseRule != nil && RunPhaseRequired() {
		modality, err := viewerJobModality(modelInfo.SupportedDicomModalities, data.Modality)
		if err != nil {
			return types.CreateViewerModelRunResult{}, err
		}
		if err := service.RunPhaseRule.RequireRunPhase(
			ctx, tenantID, studyInstanceUID, modelName, canonicalStudyServiceModality(modality), seriesInstanceUIDs,
		); err != nil {
			return types.CreateViewerModelRunResult{}, err
		}
	}

	coverage := viewerExamCoverage(partialExam, partialCounts)
	if len(seriesInstanceUIDs) > 0 && partialExamEnabled() {
		if coverage, err = service.pickedSeriesCoverage(ctx, tenantID, studyInstanceUID, len(seriesInstanceUIDs), modelInfo.SupportedDicomModalities, data.Modality); err != nil {
			return types.CreateViewerModelRunResult{}, growingExamError(err)
		}
	}

	job, candidate, err := service.ensureViewerCandidate(ctx, tenantID, studyInstanceUID, model, modelInfo, modelName, modelVersion, data.Modality)
	if err != nil {
		return types.CreateViewerModelRunResult{}, err
	}

	if requested := strings.ToUpper(strings.TrimSpace(data.Modality)); requested != "" &&
		len(parseCandidateModalities(candidate.ModalitiesInStudy)) == 0 {
		// A candidate created for the viewer carries no study modalities; the
		// requested one tells a multi-modality job which modality to dispatch.
		candidate.ModalitiesInStudy = &requested
	}
	var executionModality *string
	if modality, modalityErr := resolveDispatchModality(job, candidate); modalityErr == nil {
		executionModality = nonEmptyStringPointer(modality)
	}

	if service.InferenceQuotaManagerInterface == nil {
		ObserveInferenceQuotaEvent("unavailable")
		return types.CreateViewerModelRunResult{}, errors.New(apiError.InferenceQuotaUnavailable)
	}
	runID := generateID()
	executionID := generateID()
	// Viewer runs are queued on study-service's per-model Celery queues, so
	// they count against the allowance and the queued-run safety cap, not the
	// interactive concurrent-execution cap.
	quotaReservation := &types.InferenceQuotaReservation{
		TenantID: tenantID, UserID: userID, ReservationID: runID, Units: 1,
		Kind: types.InferenceQuotaReservationQueued,
	}
	if _, err := service.InferenceQuotaManagerInterface.Reserve(ctx, *quotaReservation); err != nil {
		return types.CreateViewerModelRunResult{}, err
	}

	plan, err := service.InferenceProcessingRunRepositoryInterface.CreateProcessingRunPlan(ctx, repositoryTypes.CreateInferenceIngestionProcessingRunPlan{
		Run: repositoryTypes.CreateInferenceIngestionProcessingRun{
			ID:                runID,
			TenantID:          tenantID,
			StudyInstanceUID:  studyInstanceUID,
			RunTrigger:        entity.InferenceIngestionProcessingRunTriggerViewerRequest,
			Phase:             entity.InferenceIngestionProcessingRunPhaseQueued,
			RequestedByUserID: &userID,
			RunOrigin:         strings.TrimSpace(data.Origin),
		},
		Executions: []repositoryTypes.CreateInferenceIngestionProcessingExecution{{
			ID:           executionID,
			CandidateID:  candidate.ID,
			ModelName:    job.ModelName,
			ModelVersion: nonEmptyStringPointer(job.ModelVersion),
			Modality:     executionModality,
			// Kept here from the start, whatever the callbacks say later: no
			// reader may take this run for a diagnostic one.
			ProcedurePhase: runPhase,
			// What the run is sent of its exam is stored with the execution,
			// in the transaction that creates it (partial_exam.go): a run on
			// a part of the exam never exists without saying so.
			ExamCoverage: coverage,
		}},
	})
	if err != nil {
		service.finishInferenceQuotaReservation(quotaReservation, true)
		if err.Error() == apiError.DuplicateRecord {
			return types.CreateViewerModelRunResult{}, errors.New(apiError.RunAlreadyActive)
		}
		return types.CreateViewerModelRunResult{}, err
	}
	if len(plan.Executions) != 1 {
		service.finishInferenceQuotaReservation(quotaReservation, true)
		return types.CreateViewerModelRunResult{}, errors.New(apiError.DatabaseError)
	}

	execution := plan.Executions[0]
	log.Printf("[Viewer run] created processing_run_id=%s execution_id=%s candidate_id=%s model_name=%s selected_series=%d declared_phase=%q",
		plan.Run.ID, execution.ID, candidate.ID, job.ModelName, len(seriesInstanceUIDs), runPhase)
	service.scheduleStudyServiceDispatchWithRequestID(
		job, candidate, plan.Run.ID, execution.ID, execution.ID, types.DispatchStudyIntentManualReprocess,
		dispatchSelection{SeriesInstanceUIDs: seriesInstanceUIDs, RunPhase: runPhase, PartialExam: partialExam},
	)

	return types.CreateViewerModelRunResult{
		Run: plan.Run, Execution: execution, ModelID: model.ID, ModelName: job.ModelName, ModelVersion: job.ModelVersion,
	}, nil
}

// resolveViewerModelRegistration accepts the Firestore registration ID and,
// for viewers that only know /model/proxy/available, the container ID or the
// model-info modelId. Only the tenant's current registrations are considered.
func (service *InferenceCommandService) resolveViewerModelRegistration(ctx context.Context, tenantID, ref string) (entity.InferenceModel, error) {
	models, err := service.InferenceQueryRepositoryInterface.SelectInferenceModels(ctx, tenantID)
	if err != nil {
		if err.Error() == apiError.MissingRecord {
			return entity.InferenceModel{}, err
		}
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}
	var byContainer, byArtifact []entity.InferenceModel
	for _, model := range models {
		if model.TenantID != tenantID || strings.TrimSpace(model.ContainerID) == "" {
			continue
		}
		if model.ID == ref {
			return model, nil
		}
		if model.ContainerID == ref {
			byContainer = append(byContainer, model)
		}
		if deployment := currentIngestionDeployment(model); deployment != nil && strings.TrimSpace(deployment.ArtifactModelID) == ref {
			byArtifact = append(byArtifact, model)
		}
	}
	for _, matches := range [][]entity.InferenceModel{byContainer, byArtifact} {
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			return entity.InferenceModel{}, errors.New(apiError.InvalidPayload)
		}
	}
	return service.resolveViewerModelByLiveModelID(ctx, tenantID, ref, models)
}

// resolveViewerModelByLiveModelID matches the model-info modelId that
// /model/proxy/available lists for registrations made without a deployment
// snapshot (AddInferenceModel), which record no artifact model ID. Only
// running containers are asked: the available-models list shows no other.
func (service *InferenceCommandService) resolveViewerModelByLiveModelID(
	ctx context.Context,
	tenantID, ref string,
	models []entity.InferenceModel,
) (entity.InferenceModel, error) {
	if service.DockerSDKInterface == nil || service.DockerInferenceAPIInterface == nil {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}
	var matches []entity.InferenceModel
	for _, model := range models {
		if model.TenantID != tenantID || strings.TrimSpace(model.ContainerID) == "" {
			continue
		}
		if deployment := currentIngestionDeployment(model); deployment != nil && strings.TrimSpace(deployment.ArtifactModelID) != "" {
			continue // already compared by its recorded artifact model ID
		}
		info, err := service.DockerSDKInterface.GetContainerInfo(ctx, model.ContainerID)
		if err != nil || info.Lifecycle != dockerTypes.LifecycleRunning {
			continue
		}
		name := strings.TrimPrefix(strings.TrimSpace(info.Name), "/")
		if name == "" {
			continue
		}
		response, err := service.DockerInferenceAPIInterface.GetModelInfo(ctx, name)
		if err != nil || !response.Success || strings.TrimSpace(response.Data.ModelID) != ref {
			continue
		}
		matches = append(matches, model)
	}
	switch len(matches) {
	case 0:
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	case 1:
		return matches[0], nil
	default:
		return entity.InferenceModel{}, errors.New(apiError.InvalidPayload)
	}
}

func (service *InferenceCommandService) viewerModelInfo(ctx context.Context, model entity.InferenceModel) (dockerInferenceTypes.ModelInfo, error) {
	if service.DockerSDKInterface == nil || service.DockerInferenceAPIInterface == nil {
		return dockerInferenceTypes.ModelInfo{}, errors.New(apiError.InferenceModelUnavailable)
	}
	timeout := service.inferenceContainerReadinessTimeout
	if timeout <= 0 {
		timeout = defaultInferenceContainerReadinessTimeout
	}
	poll := service.inferenceContainerReadinessPollInterval
	if poll <= 0 {
		poll = defaultInferenceContainerReadinessPollInterval
	}
	_, info, err := containerready.Ensure(ctx, service.DockerSDKInterface, service.DockerInferenceAPIInterface, model.ContainerID, timeout, poll)
	if err != nil {
		log.Printf("[Viewer run] model container not ready model_id=%s err=%v", model.ID, err)
		return dockerInferenceTypes.ModelInfo{}, errors.New(apiError.InferenceModelUnavailable)
	}
	return info, nil
}

// ensureViewerCandidate reuses the study's candidate under an ingestion job
// for this model and version, or creates one (and, when the tenant has no
// job to create it under, a stopped viewer-owned job). The candidate is
// marked RETRIEVED/local, which the ingestion runner neither polls nor
// retrieves again; with the exam completeness gate that is only ever the
// run's own candidate (see ownCandidateOnly).
func (service *InferenceCommandService) ensureViewerCandidate(
	ctx context.Context,
	tenantID, studyInstanceUID string,
	model entity.InferenceModel,
	modelInfo dockerInferenceTypes.ModelInfo,
	modelName, modelVersion, requestedModality string,
) (entity.InferenceIngestionJob, entity.InferenceIngestionCandidate, error) {
	jobs, err := service.InferenceQueryRepositoryInterface.SelectInferenceIngestionJobs(&tenantID)
	if err != nil && err.Error() != apiError.MissingRecord {
		return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
	}
	// With the exam completeness gate, a run asked from the viewer never
	// touches a candidate of an automatic PACS job that is not retrieved yet,
	// and never creates one under such a job: the automatic pipeline keeps
	// deciding for its own candidates. The run reuses a candidate that is
	// already retrieved, or takes one of its own under a viewer-owned job.
	ownCandidateOnly := examCompleteGateEnabled()
	matching := map[string]entity.InferenceIngestionJob{}
	var preferred *entity.InferenceIngestionJob
	for index := range jobs {
		job := jobs[index]
		if job.TenantID != tenantID || strings.TrimSpace(job.ModelName) != modelName || strings.TrimSpace(job.ModelVersion) != modelVersion {
			continue
		}
		if !viewerJobAcceptsModality(job, requestedModality) {
			// A job for another modality of a multi-modality model would
			// dispatch that modality: the candidate it gives has no study
			// modalities, so dispatch falls back to the job's own.
			continue
		}
		matching[job.ID] = job
		if ownCandidateOnly && examSource(job) != "" {
			continue
		}
		if preferred == nil || (preferred.Status != entity.InferenceIngestionJobStatusRunning && job.Status == entity.InferenceIngestionJobStatusRunning) {
			preferred = &jobs[index]
		}
	}

	candidates, err := service.InferenceQueryRepositoryInterface.ListInferenceIngestionCandidates(repositoryTypes.ListInferenceIngestionCandidates{
		TenantID: tenantID, StudyInstanceUID: &studyInstanceUID,
	})
	if err != nil && err.Error() != apiError.MissingRecord {
		return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
	}
	var reuse *entity.InferenceIngestionCandidate
	for index := range candidates {
		candidate := &candidates[index]
		if candidate.TenantID != tenantID || strings.TrimSpace(candidate.StudyInstanceUID) != studyInstanceUID {
			continue
		}
		job, ok := matching[candidate.IngestionJobID]
		if !ok {
			continue
		}
		if ownCandidateOnly && examSource(job) != "" && candidate.Status != entity.InferenceIngestionCandidateStatusRetrieved {
			continue
		}
		if reuse == nil || (reuse.Status == entity.InferenceIngestionCandidateStatusDisappeared &&
			candidate.Status != entity.InferenceIngestionCandidateStatusDisappeared) {
			reuse = candidate
		}
	}
	if reuse != nil {
		if reuse.Status != entity.InferenceIngestionCandidateStatusRetrieved {
			if err := service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
				ID: reuse.ID, LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeLocal)),
			}); err != nil {
				return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
			}
			reuse.Status = entity.InferenceIngestionCandidateStatusRetrieved
		}
		return matching[reuse.IngestionJobID], *reuse, nil
	}

	var job entity.InferenceIngestionJob
	if preferred != nil {
		job = *preferred
	} else {
		job, err = service.createViewerIngestionJob(tenantID, model, modelInfo, modelName, modelVersion, requestedModality)
		if err != nil {
			return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
		}
	}

	candidateID := generateID()
	if err := service.InferenceCommandRepositoryInterface.UpsertIngestionCandidate(repositoryTypes.UpsertIngestionCandidate{
		ID: candidateID, TenantID: tenantID, IngestionJobID: job.ID, StudyInstanceUID: studyInstanceUID,
	}); err != nil {
		return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
	}
	jobID := job.ID
	created, err := service.InferenceQueryRepositoryInterface.ListInferenceIngestionCandidates(repositoryTypes.ListInferenceIngestionCandidates{
		TenantID: tenantID, IngestionJobID: &jobID, StudyInstanceUID: &studyInstanceUID,
	})
	if err != nil {
		return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
	}
	if len(created) != 1 {
		return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, errors.New(apiError.DatabaseError)
	}
	candidate := created[0]
	if err := service.InferenceCommandRepositoryInterface.MarkCandidateRetrievedWithContext(repositoryTypes.UpdateCandidateRetrievalState{
		ID: candidate.ID, LastRetrievalState: stringPointer(string(candidateRetrievalOutcomeLocal)),
	}); err != nil {
		return entity.InferenceIngestionJob{}, entity.InferenceIngestionCandidate{}, err
	}
	candidate.Status = entity.InferenceIngestionCandidateStatusRetrieved
	return job, candidate, nil
}

func (service *InferenceCommandService) createViewerIngestionJob(
	tenantID string,
	model entity.InferenceModel,
	modelInfo dockerInferenceTypes.ModelInfo,
	modelName, modelVersion, requestedModality string,
) (entity.InferenceIngestionJob, error) {
	modality, err := viewerJobModality(modelInfo.SupportedDicomModalities, requestedModality)
	if err != nil {
		return entity.InferenceIngestionJob{}, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	job := entity.InferenceIngestionJob{
		ID:                     generateID(),
		TenantID:               tenantID,
		DICOMModality:          viewerIngestionJobSource,
		ContainerID:            model.ContainerID,
		ModelID:                model.ID,
		ModelName:              modelName,
		ModelVersion:           modelVersion,
		Modalities:             []string{modality},
		StabilityMinutes:       defaultStabilityMinutes,
		RecentWindowMinutes:    defaultRecentWindowMinutes,
		MissingPollsThreshold:  defaultMissingPollsThreshold,
		ScheduleStartTimestamp: now,
		ScheduleEndTimestamp:   now,
		Status:                 entity.InferenceIngestionJobStatusStopped,
		NotificationsEnabled:   true,
	}
	if err := service.InferenceCommandRepositoryInterface.InsertInferenceIngestionJob(repositoryTypes.CreateInferenceIngestionJob{
		ID:                     job.ID,
		TenantID:               job.TenantID,
		DICOMModality:          job.DICOMModality,
		ContainerID:            job.ContainerID,
		ModelID:                job.ModelID,
		ModelName:              job.ModelName,
		ModelVersion:           job.ModelVersion,
		Modalities:             job.Modalities,
		StabilityMinutes:       job.StabilityMinutes,
		RecentWindowMinutes:    job.RecentWindowMinutes,
		MissingPollsThreshold:  job.MissingPollsThreshold,
		ScheduleStartTimestamp: job.ScheduleStartTimestamp,
		ScheduleEndTimestamp:   job.ScheduleEndTimestamp,
		Status:                 job.Status,
		NotificationsEnabled:   true,
	}); err != nil {
		return entity.InferenceIngestionJob{}, err
	}
	log.Printf("[Viewer run] created stopped viewer ingestion job job_id=%s model_name=%s model_version=%s", job.ID, modelName, modelVersion)
	return job, nil
}

// viewerJobAcceptsModality reports whether a job can serve a viewer request
// for this modality. No requested modality (a single-modality model) and a
// job without configured modalities keep the earlier behavior.
func viewerJobAcceptsModality(job entity.InferenceIngestionJob, requestedModality string) bool {
	requested := strings.ToUpper(strings.TrimSpace(requestedModality))
	if requested == "" {
		return true
	}
	modalities := normalizeDispatchModalities([]string(job.Modalities))
	return len(modalities) == 0 || slices.Contains(modalities, requested)
}

// viewerJobModality picks the DICOM modality the dispatch will use. A model
// with one supported modality needs no hint; otherwise the request must name one.
func viewerJobModality(supported []string, requested string) (string, error) {
	normalized := normalizeDispatchModalities(supported)
	requested = strings.ToUpper(strings.TrimSpace(requested))
	if requested != "" {
		for _, modality := range normalized {
			if modality == requested {
				return modality, nil
			}
		}
		return "", errors.New(apiError.InvalidPayload)
	}
	if len(normalized) == 1 {
		return normalized[0], nil
	}
	return "", errors.New(apiError.InvalidPayload)
}

// viewerExamCoverage is what the execution of a viewer run is created with:
// the part of the exam it is sent, for a run on a partial exam; otherwise
// what any execution is born with (examCoverageAtBirth), which the dispatch
// replaces with the whole exam or the picked series.
func viewerExamCoverage(partial *types.PartialExamDispatch, counts modelSeries) *entity.ExamCoverage {
	if partial == nil {
		return examCoverageAtBirth()
	}
	read, announced := len(partial.SeriesInstanceUIDs), counts.Announced
	return &entity.ExamCoverage{
		Kind: entity.ExamCoveragePartial, SeriesRead: &read, SeriesAnnounced: &announced, Reason: entity.ExamCoverageReasonViewer,
	}
}

// pickedSeriesCoverage is what a run on picked series is created with while
// runs on a part of an exam are recorded. The gate asked about those series
// only, so the rest of the exam may still be arriving: the run is then one on
// a part of the exam, whose result is provisional. It would otherwise stand
// beside the result of the complete exam, and could be shown in its place
// (the best run is the one with the most eligible videos).
func (service *InferenceCommandService) pickedSeriesCoverage(ctx context.Context, tenantID, studyInstanceUID string, picked int, supported []string, requested string) (*entity.ExamCoverage, error) {
	query, err := service.requestedExamQuery(tenantID, studyInstanceUID)
	if err != nil {
		return nil, err
	}
	decision, facts, err := service.examCompleteness(ctx, query)
	if err != nil {
		return nil, err
	}
	if decision.Complete {
		return examCoverageAtBirth(), nil
	}
	var modalities []string // none: the series of every modality are counted
	if modality, modalityErr := viewerJobModality(supported, requested); modalityErr == nil {
		modalities = []string{modality}
	}
	announced := max(picked, modelSeriesOf(facts, modalities).Announced)
	return &entity.ExamCoverage{
		Kind: entity.ExamCoveragePartial, SeriesRead: &picked, SeriesAnnounced: &announced, Reason: entity.ExamCoverageReasonPickedSeries,
	}, nil
}

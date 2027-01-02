package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	postgresqlTypes "api-pacs/infrastructures/database/postgresql/types"
	"api-pacs/infrastructures/providers/sdk/firebaseadmin"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/repository/types"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

// InferenceQueryRepository handles the inference query repository logic
type InferenceQueryRepository struct {
	FirebaseAdminSDK *firebaseadmin.FirebaseAdminSDK
	postgresqlTypes.PostgresSQLDBHandlerInterface
}

// SelectInferenceModelByID get inference model by id
func (repository *InferenceQueryRepository) SelectInferenceModelByID(ctx context.Context, ID string) (entity.InferenceModel, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}
	defer firestoreClient.Close()

	// get firestore inference model
	var inferenceModel entity.InferenceModel

	firestoreRes, err := firestoreClient.Collection(inferenceModel.GetModelName()).Doc(ID).Get(ctx)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
		}
		log.Println(err)
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}

	err = firestoreRes.DataTo(&inferenceModel)
	if err != nil {
		log.Println(err)
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}

	inferenceModel.ID = firestoreRes.Ref.ID
	return inferenceModel, nil
}

// SelectInferenceModelByContainerID get inference model by container
func (repository *InferenceQueryRepository) SelectInferenceModelByContainer(ctx context.Context, tenantID, containerID string) (entity.InferenceModel, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}
	defer firestoreClient.Close()

	// get firestore inference model
	var inferenceModel entity.InferenceModel

	firestoreRes, err := firestoreClient.Collection(inferenceModel.GetModelName()).Where("tenant_id", "==", tenantID).Where("container_id", "==", containerID).Documents(ctx).GetAll()
	if err != nil {
		log.Println(err)
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}

	if len(firestoreRes) == 0 {
		return entity.InferenceModel{}, errors.New(apiError.MissingRecord)
	}

	err = firestoreRes[0].DataTo(&inferenceModel)
	if err != nil {
		log.Println(err)
		return entity.InferenceModel{}, errors.New(apiError.FirestoreError)
	}

	inferenceModel.ID = firestoreRes[0].Ref.ID
	return inferenceModel, nil
}

// SelectInferenceModels get inference models by tenant id
func (repository *InferenceQueryRepository) SelectInferenceModels(ctx context.Context, tenantID string) ([]entity.InferenceModel, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}
	defer firestoreClient.Close()

	// get firestore inference models
	var inferenceModel entity.InferenceModel

	query := firestoreClient.Collection(inferenceModel.GetModelName()).Where("tenant_id", "==", tenantID)
	docs, err := query.Documents(ctx).GetAll()
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	var inferenceModels []entity.InferenceModel

	for _, doc := range docs {
		var inferenceModel entity.InferenceModel
		if err := doc.DataTo(&inferenceModel); err != nil {
			log.Println(err)
			continue
		}

		inferenceModel.ID = doc.Ref.ID
		inferenceModels = append(inferenceModels, inferenceModel)
	}

	if len(inferenceModels) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return inferenceModels, nil
}

// ListRegisteredModelContainerIDs returns the host-wide scheduling inventory.
// Tenant information is deliberately not returned because the Model Manager
// reconciles Docker runtime state, while authorization remains in the gateways.
func (repository *InferenceQueryRepository) ListRegisteredModelContainerIDs(ctx context.Context) ([]string, error) {
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		return nil, err
	}
	defer firestoreClient.Close()
	var model entity.InferenceModel
	docs, err := firestoreClient.Collection(model.GetModelName()).Documents(ctx).GetAll()
	if err != nil {
		return nil, err
	}
	containerIDs := make([]string, 0, len(docs))
	for _, doc := range docs {
		var registered entity.InferenceModel
		if err := doc.DataTo(&registered); err != nil {
			return nil, fmt.Errorf("decode registered inference model %s: %w", doc.Ref.ID, err)
		}
		containerIDs = append(containerIDs, registered.ContainerID)
	}
	return containerIDs, nil
}

// SelectInferenceIngestionJobs get inference ingestion jobs
func (repository *InferenceQueryRepository) SelectInferenceIngestionJobs(tenantID *string) ([]entity.InferenceIngestionJob, error) {
	var job entity.InferenceIngestionJob
	var jobs []entity.InferenceIngestionJob

	stmt := fmt.Sprintf("SELECT %s FROM %s", entity.InferenceIngestionJobColumns, job.GetModelName())

	// if tenant id is set
	if tenantID != nil {
		stmt = fmt.Sprintf("%s WHERE tenant_id = :tenant_id", stmt)
	}

	stmt = fmt.Sprintf("%s ORDER BY updated_at DESC", stmt)

	err := repository.PostgresSQLDBHandlerInterface.Query(stmt, map[string]interface{}{
		"tenant_id": tenantID,
	}, &jobs)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	} else if len(jobs) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return jobs, nil
}

// SelectInferenceIngestionJobByID get inference ingestion job by ID
func (repository *InferenceQueryRepository) SelectInferenceIngestionJobByID(ID string) (entity.InferenceIngestionJob, error) {
	var job entity.InferenceIngestionJob

	stmt := fmt.Sprintf("SELECT %s FROM %s WHERE id = :id", entity.InferenceIngestionJobColumns, job.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.QueryRow(stmt, map[string]interface{}{
		"id": ID,
	}, &job)
	if err != nil {
		log.Println(err)
		if err == sql.ErrNoRows {
			return entity.InferenceIngestionJob{}, errors.New(apiError.MissingRecord)
		}

		return entity.InferenceIngestionJob{}, errors.New(apiError.DatabaseError)
	}

	return job, nil
}

// SelectInferenceIngestionCandidateByID gets one ingestion candidate by ID
func (repository *InferenceQueryRepository) SelectInferenceIngestionCandidateByID(ID string) (entity.InferenceIngestionCandidate, error) {
	var candidate entity.InferenceIngestionCandidate

	stmt := fmt.Sprintf("SELECT * FROM %s WHERE id = :id", candidate.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.QueryRow(stmt, map[string]interface{}{
		"id": ID,
	}, &candidate)
	if err != nil {
		log.Println(err)
		if err == sql.ErrNoRows {
			return entity.InferenceIngestionCandidate{}, errors.New(apiError.MissingRecord)
		}

		return entity.InferenceIngestionCandidate{}, errors.New(apiError.DatabaseError)
	}

	return candidate, nil
}

// SelectInferenceIngestionProcessingJobByCandidateModel gets the latest run-aware processing job by candidate/model.
// A callback without a run is a diagnostic job's: the execution of another
// procedure phase is never the one it moves.
func (repository *InferenceQueryRepository) SelectInferenceIngestionProcessingJobByCandidateModel(candidateID, modelName string) (entity.InferenceIngestionProcessingJob, error) {
	var processingJob entity.InferenceIngestionProcessingJob

	stmt := fmt.Sprintf(`SELECT jobs.* FROM %s jobs
LEFT JOIN ingestion_processing_runs runs ON runs.id = jobs.processing_run_id
WHERE jobs.candidate_id = :candidate_id AND jobs.model_name = :model_name
	AND jobs.procedure_phase = 'diagnostic'
ORDER BY runs.run_number DESC NULLS LAST, jobs.updated_at DESC, jobs.id DESC
LIMIT 1`, processingJob.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.QueryRow(stmt, map[string]interface{}{
		"candidate_id": candidateID,
		"model_name":   modelName,
	}, &processingJob)
	if err != nil {
		log.Println(err)
		if err == sql.ErrNoRows {
			return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.MissingRecord)
		}

		return entity.InferenceIngestionProcessingJob{}, errors.New(apiError.DatabaseError)
	}

	return processingJob, nil
}

// ListInferenceIngestionCandidates lists ingestion candidates with operator debug filters,
// each with the phase and outcome of its latest run: the run its
// processing_status stands for (migration 000030).
func (repository *InferenceQueryRepository) ListInferenceIngestionCandidates(data types.ListInferenceIngestionCandidates) ([]entity.InferenceIngestionCandidate, error) {
	var candidate entity.InferenceIngestionCandidate
	var candidates []entity.InferenceIngestionCandidate

	stmt := fmt.Sprintf(`SELECT candidates.*, candidate_run.run_phase, candidate_run.run_outcome
FROM %s candidates
LEFT JOIN LATERAL (
	SELECT runs.phase AS run_phase, runs.outcome AS run_outcome
	FROM ingestion_processing_runs runs
	WHERE runs.tenant_id = candidates.tenant_id AND runs.study_instance_uid = candidates.study_instance_uid
		AND candidates.processing_status IS NOT NULL
		AND EXISTS (
			SELECT 1 FROM ingestion_processing_jobs jobs
			WHERE jobs.processing_run_id = runs.id AND jobs.candidate_id = candidates.id
				AND jobs.procedure_phase = 'diagnostic')
	ORDER BY runs.run_number DESC
	LIMIT 1
) candidate_run ON TRUE
WHERE candidates.tenant_id = :tenant_id`, candidate.GetModelName())
	args := map[string]interface{}{
		"tenant_id": data.TenantID,
	}

	if data.IngestionJobID != nil {
		stmt = fmt.Sprintf("%s AND ingestion_job_id = :ingestion_job_id", stmt)
		args["ingestion_job_id"] = *data.IngestionJobID
	}

	if data.StudyInstanceUID != nil {
		stmt = fmt.Sprintf("%s AND study_instance_uid = :study_instance_uid", stmt)
		args["study_instance_uid"] = *data.StudyInstanceUID
	}

	if data.Status != nil {
		stmt = fmt.Sprintf("%s AND status = :status", stmt)
		args["status"] = *data.Status
	}

	if data.RetrievalFailures {
		stmt = fmt.Sprintf("%s AND (status = :failed_status OR last_retrieval_error IS NOT NULL)"+
			" AND COALESCE(last_retrieval_state, '') <> :empty_exam_state", stmt)
		args["failed_status"] = entity.InferenceIngestionCandidateStatusFailed
		args["empty_exam_state"] = entity.InferenceIngestionCandidateRetrievalStateEmptyExam
	}

	stmt = fmt.Sprintf("%s ORDER BY updated_at DESC", stmt)

	err := repository.PostgresSQLDBHandlerInterface.Query(stmt, args, &candidates)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	} else if len(candidates) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return candidates, nil
}

// ListWorklistStudyStatuses returns one current status row per logical study.
// A non-terminal run is preferred; otherwise the latest terminal run is used.
func (repository *InferenceQueryRepository) ListWorklistStudyStatuses(data types.ListWorklistStudyStatuses) (types.WorklistStudyStatusPage, error) {
	statuses := make([]types.WorklistStudyStatus, 0)
	args := map[string]interface{}{
		"tenant_id": data.TenantID,
		"limit":     data.Limit + 1,
		"offset":    data.Offset,
	}

	studyFilter := ""
	if len(data.StudyInstanceUIDs) > 0 {
		studyFilter = "AND candidates.study_instance_uid = ANY(:study_instance_uids)"
		args["study_instance_uids"] = pq.Array(data.StudyInstanceUIDs)
	}
	if data.PrivateFrom != nil {
		studyFilter += " AND " + orthancRepository.ResultsVisibleSQL("candidates.study_instance_uid")
		args["results_viewer"] = data.PrivateFrom.UserID
	}

	// A run made of hidden models only is no run here, and those of the others
	// are counted without them.
	studyFilter += hiddenCandidatesFilter("candidates", args)
	shownRuns := hiddenRunsFilter("selected_run", args)
	hiddenColumns, hiddenCount, shownExecutions := "", "", ""
	if hiddenModelsArgument(args) {
		hiddenColumns = `
	COALESCE(counts.hidden_models, 0) AS hidden_models,
	(runs.cancelled_at IS NOT NULL) AS run_user_cancelled,`
		hiddenCount = `
		(SELECT CAST(COUNT(*) AS int) FROM ingestion_processing_jobs hidden_jobs
		 WHERE hidden_jobs.processing_run_id = runs.id AND ` + modelHiddenSQL("hidden_jobs") + `) AS hidden_models,`
		shownExecutions = hiddenModelsFilter("jobs", args)
	}

	// The run shown is chosen by one rule (the SQL form of
	// service.resultToShow): a run of a model on a part of the exam
	// (partial_exam.go; the automatic one, or one a user asked from the
	// viewer) is shown only for an exam that has no other run;
	// among such runs one that is open comes first, then one that gave a
	// result (a run study-service did not start replaces no result), then
	// the newest. The row then says what the result it shows was made on.
	// It is read whatever the switch says now (provisionalExecutionSQL): a
	// stored provisional result stays one.
	coverageColumn := `
	(SELECT shown.exam_coverage FROM ingestion_processing_jobs shown
	 WHERE shown.processing_run_id = runs.id AND shown.tenant_id = :tenant_id
	   AND shown.status = 'completed' AND shown.exam_coverage IS NOT NULL` + hiddenModelsFilter("shown", args) + `
	 ORDER BY (shown.exam_coverage->>'kind' IS DISTINCT FROM 'whole') DESC, shown.created_at, shown.id
	 LIMIT 1) AS exam_coverage,`
	onAPart := `EXISTS (
			SELECT 1 FROM ingestion_processing_jobs part
			WHERE part.processing_run_id = selected_run.id AND part.tenant_id = :tenant_id
			  AND ` + provisionalExecutionSQL("selected_run", "part") + `)`
	partialRunsLast := onAPart + ` ASC,
		`
	partialRunsOrder := `
		(` + onAPart + ` AND EXISTS (
			SELECT 1 FROM ingestion_processing_jobs gave
			WHERE gave.processing_run_id = selected_run.id AND gave.tenant_id = :tenant_id
			  AND gave.status = 'completed')) DESC,`

	stmt := fmt.Sprintf(`
WITH latest_candidates AS (
	SELECT DISTINCT ON (candidates.study_instance_uid)
		candidates.study_instance_uid,
		candidates.status AS ingestion_status,
		candidates.last_retrieval_state AS retrieval_state,
		candidates.last_retrieval_error AS retrieval_error,
		candidates.updated_at
	FROM ingestion_candidates candidates
	WHERE candidates.tenant_id = :tenant_id
		%s
	ORDER BY candidates.study_instance_uid, candidates.updated_at DESC, candidates.id DESC
)
SELECT
	candidates.study_instance_uid,
	candidates.ingestion_status,
	candidates.retrieval_state,
	candidates.retrieval_error,
	runs.id AS run_id,
	runs.run_number,
	runs.run_trigger,
	runs.phase,
	runs.outcome,
	COALESCE(runs.attention_required, FALSE) AS attention_required,
	COALESCE(runs.attention_reasons, CAST('[]' AS jsonb)) AS attention_reasons,
	COALESCE(counts.expected_models, 0) AS expected_models,
	COALESCE(counts.pending_models, 0) AS pending_models,
	COALESCE(counts.queued_models, 0) AS queued_models,
	COALESCE(counts.running_models, 0) AS running_models,
	COALESCE(counts.completed_models, 0) AS completed_models,
	COALESCE(counts.failed_models, 0) AS failed_models,
	COALESCE(counts.skipped_models, 0) AS skipped_models,
	COALESCE(counts.cancelled_models, 0) AS cancelled_models,
	COALESCE(counts.active_models, 0) AS active_models,
	runs.version,
	runs.started_at,
	runs.completed_at,%s%s
	GREATEST(candidates.updated_at, COALESCE(runs.updated_at, candidates.updated_at)) AS updated_at
FROM latest_candidates candidates
LEFT JOIN LATERAL (
	SELECT selected_run.*
	FROM ingestion_processing_runs selected_run
	WHERE selected_run.tenant_id = :tenant_id
		AND selected_run.study_instance_uid = candidates.study_instance_uid
		AND NOT EXISTS (
			SELECT 1 FROM ingestion_processing_jobs phase_jobs
			WHERE phase_jobs.processing_run_id = selected_run.id
				AND phase_jobs.procedure_phase <> 'diagnostic')%s
	ORDER BY %s(selected_run.phase <> 'TERMINAL') DESC,%s
		selected_run.run_number DESC,
		selected_run.created_at DESC,
		selected_run.id DESC
	LIMIT 1
) runs ON TRUE
LEFT JOIN LATERAL (
	SELECT%s
		CAST(COUNT(jobs.id) AS int) AS expected_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'pending') AS int) AS pending_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'queued') AS int) AS queued_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'running') AS int) AS running_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'completed') AS int) AS completed_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'failed') AS int) AS failed_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'skipped') AS int) AS skipped_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status = 'cancelled') AS int) AS cancelled_models,
		CAST(COUNT(*) FILTER (WHERE jobs.status IN ('pending', 'queued', 'running')) AS int) AS active_models
	FROM ingestion_processing_jobs jobs
	WHERE jobs.processing_run_id = runs.id%s
) counts ON runs.id IS NOT NULL
ORDER BY updated_at DESC, candidates.study_instance_uid ASC
LIMIT :limit OFFSET :offset`, studyFilter, coverageColumn, hiddenColumns, shownRuns, partialRunsLast, partialRunsOrder, hiddenCount, shownExecutions)

	if err := repository.PostgresSQLDBHandlerInterface.Query(stmt, args, &statuses); err != nil {
		log.Println(err)
		return types.WorklistStudyStatusPage{}, errors.New(apiError.DatabaseError)
	}

	hasMore := len(statuses) > data.Limit
	if hasMore {
		statuses = statuses[:data.Limit]
	}

	return types.WorklistStudyStatusPage{Studies: statuses, HasMore: hasMore}, nil
}

// ListCandidatesByJob lists ingestion candidates by ingestion job ID
func (repository *InferenceQueryRepository) ListCandidatesByJob(ingestionJobID string) ([]entity.InferenceIngestionCandidate, error) {
	var candidate entity.InferenceIngestionCandidate
	var candidates []entity.InferenceIngestionCandidate

	stmt := fmt.Sprintf("SELECT * FROM %s WHERE ingestion_job_id = :ingestion_job_id ORDER BY updated_at DESC", candidate.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.Query(stmt, map[string]interface{}{
		"ingestion_job_id": ingestionJobID,
	}, &candidates)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	} else if len(candidates) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return candidates, nil
}

// ListCandidatesReadyForRetrieval lists stable ingestion candidates ready for retrieval
func (repository *InferenceQueryRepository) ListCandidatesReadyForRetrieval(ingestionJobID string, stableBefore time.Time) ([]entity.InferenceIngestionCandidate, error) {
	var candidate entity.InferenceIngestionCandidate
	var candidates []entity.InferenceIngestionCandidate

	stmt := fmt.Sprintf("SELECT * FROM %s WHERE ingestion_job_id = :ingestion_job_id AND status = :status AND last_changed_at <= :stable_before ORDER BY last_changed_at ASC", candidate.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.Query(stmt, map[string]interface{}{
		"ingestion_job_id": ingestionJobID,
		"status":           entity.InferenceIngestionCandidateStatusStable,
		"stable_before":    stableBefore,
	}, &candidates)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	} else if len(candidates) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return candidates, nil
}

// ListCandidatesQueuedForRetrieval lists ingestion candidates queued for retrieval
func (repository *InferenceQueryRepository) ListCandidatesQueuedForRetrieval() ([]entity.InferenceIngestionCandidate, error) {
	var candidate entity.InferenceIngestionCandidate
	var candidates []entity.InferenceIngestionCandidate

	stmt := fmt.Sprintf("SELECT * FROM %s WHERE status = :status ORDER BY retrieval_queued_at ASC NULLS LAST, updated_at ASC", candidate.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.Query(stmt, map[string]interface{}{
		"status": entity.InferenceIngestionCandidateStatusRetrievalQueued,
	}, &candidates)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	} else if len(candidates) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return candidates, nil
}

// ListStaleProcessingCandidates lists candidates whose queued/running processing state has gone stale.
func (repository *InferenceQueryRepository) ListStaleProcessingCandidates(staleBefore time.Time) ([]entity.InferenceIngestionCandidate, error) {
	var candidate entity.InferenceIngestionCandidate
	var candidates []entity.InferenceIngestionCandidate

	stmt := fmt.Sprintf(`SELECT * FROM %s
WHERE processing_status IN (:queued_status, :running_status)
	AND processing_status_at IS NOT NULL
	AND processing_status_at <= :stale_before
ORDER BY processing_status_at ASC, updated_at ASC`, candidate.GetModelName())

	err := repository.PostgresSQLDBHandlerInterface.Query(stmt, map[string]interface{}{
		"queued_status":  entity.InferenceIngestionCandidateProcessingStatusQueued,
		"running_status": entity.InferenceIngestionCandidateProcessingStatusRunning,
		"stale_before":   staleBefore,
	}, &candidates)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.DatabaseError)
	} else if len(candidates) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return candidates, nil
}

// SelectModelFeedbackByUserModelID gets the vote of a user on one model
// version for one report: the one named by data.PreferredID when it is among
// them, else the current one.
func (repository *InferenceQueryRepository) SelectModelFeedbackByUserModelID(ctx context.Context, data types.GetModelFeedbackByUserModelID) (entity.ModelFeedback, error) {
	votes, err := repository.SelectModelFeedbacksOfReport(ctx, data)
	if err != nil {
		return entity.ModelFeedback{}, err
	}
	if len(votes) == 0 {
		return entity.ModelFeedback{}, errors.New(apiError.MissingRecord)
	}
	return votes[0], nil
}

// SelectModelFeedbacksOfReport gets every stored vote of a user on one model
// version for one report (data.ExecutionID). Votes are kept per report: the
// query keeps its three equalities (no composite index needed) and the report
// is picked in Go.
func (repository *InferenceQueryRepository) SelectModelFeedbacksOfReport(ctx context.Context, data types.GetModelFeedbackByUserModelID) ([]entity.ModelFeedback, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	// get firestore model feedback
	var modelFeedback entity.ModelFeedback

	firestoreRes, err := firestoreClient.Collection(modelFeedback.GetModelName()).Where("tenant_id", "==", data.TenantID).Where("user_id", "==", data.UserID).Where("model_id", "==", data.ModelID).Documents(ctx).GetAll()
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	candidates := make([]entity.ModelFeedback, 0, len(firestoreRes))
	for _, doc := range firestoreRes {
		var item entity.ModelFeedback
		if err := doc.DataTo(&item); err != nil {
			log.Println(err)
			return nil, errors.New(apiError.FirestoreError)
		}
		if item.ID == "" {
			item.ID = doc.Ref.ID
		}
		candidates = append(candidates, item)
	}

	return modelFeedbacksOfReport(candidates, data), nil
}

// modelFeedbacksOfReport picks the votes on one report among the votes of a
// user on a model version: those whose execution id equals data.ExecutionID
// (empty matches only votes without one). The vote named by data.PreferredID
// comes first, then the most recently updated, then the smallest id.
func modelFeedbacksOfReport(feedbacks []entity.ModelFeedback, data types.GetModelFeedbackByUserModelID) []entity.ModelFeedback {
	executionID := strings.TrimSpace(data.ExecutionID)
	preferredID := strings.TrimSpace(data.PreferredID)
	votes := []entity.ModelFeedback{}
	for _, feedback := range feedbacks {
		if strings.TrimSpace(feedback.ExecutionID) == executionID &&
			(data.InferenceModelID == "" || feedback.InferenceModelID == data.InferenceModelID) {
			votes = append(votes, feedback)
		}
	}
	sort.SliceStable(votes, func(i, j int) bool {
		if preferred := preferredID != "" && votes[i].ID == preferredID; preferred || votes[j].ID == preferredID {
			return preferred
		}
		return votes[i].Supersedes(votes[j])
	})
	return votes
}

// SelectModelFeedbackAnswersByFeedbackID get model feedback answers by feedback ID
func (repository *InferenceQueryRepository) SelectModelFeedbackAnswersByFeedbackID(ctx context.Context, feedbackID string) ([]entity.ModelFeedbackAnswer, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	// get firestore model feedback answer
	var modelFeedbackAnswer entity.ModelFeedbackAnswer

	query := firestoreClient.Collection(modelFeedbackAnswer.GetModelName()).Where("model_feedback_id", "==", feedbackID)
	docs, err := query.Documents(ctx).GetAll()
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	var modelFeedbackAnswers []entity.ModelFeedbackAnswer

	for _, doc := range docs {
		var modelFeedbackAnswer entity.ModelFeedbackAnswer
		if err := doc.DataTo(&modelFeedbackAnswer); err != nil {
			log.Println(err)
			continue
		}

		modelFeedbackAnswer.ID = doc.Ref.ID
		modelFeedbackAnswers = append(modelFeedbackAnswers, modelFeedbackAnswer)
	}

	if len(modelFeedbackAnswers) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return modelFeedbackAnswers, nil
}

// SelectModelFeedbacksByTenantID selects every current model feedback of a
// tenant: of duplicate votes on one report, only the latest.
// It uses a single-field equality query so no composite index is required.
func (repository *InferenceQueryRepository) SelectModelFeedbacksByTenantID(ctx context.Context, tenantID string) ([]entity.ModelFeedback, error) {
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	var modelFeedback entity.ModelFeedback

	docs, err := firestoreClient.Collection(modelFeedback.GetModelName()).Where("tenant_id", "==", tenantID).Documents(ctx).GetAll()
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	modelFeedbacks := make([]entity.ModelFeedback, 0, len(docs))
	for _, doc := range docs {
		var item entity.ModelFeedback
		if err := doc.DataTo(&item); err != nil {
			log.Println(err)
			continue
		}

		if item.ID == "" {
			item.ID = doc.Ref.ID
		}

		modelFeedbacks = append(modelFeedbacks, item)
	}

	return entity.CurrentModelFeedbacks(modelFeedbacks), nil
}

// modelFeedbackAnswersInChunkSize is the Firestore limit for "in" filters.
const modelFeedbackAnswersInChunkSize = 30

// SelectModelFeedbackAnswersByFeedbackIDs selects the answers of the given model feedbacks
func (repository *InferenceQueryRepository) SelectModelFeedbackAnswersByFeedbackIDs(ctx context.Context, feedbackIDs []string) ([]entity.ModelFeedbackAnswer, error) {
	modelFeedbackAnswers := []entity.ModelFeedbackAnswer{}
	if len(feedbackIDs) == 0 {
		return modelFeedbackAnswers, nil
	}

	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	var modelFeedbackAnswer entity.ModelFeedbackAnswer

	for start := 0; start < len(feedbackIDs); start += modelFeedbackAnswersInChunkSize {
		end := min(start+modelFeedbackAnswersInChunkSize, len(feedbackIDs))

		chunk := make([]interface{}, 0, end-start)
		for _, id := range feedbackIDs[start:end] {
			chunk = append(chunk, id)
		}

		docs, err := firestoreClient.Collection(modelFeedbackAnswer.GetModelName()).Where("model_feedback_id", "in", chunk).Documents(ctx).GetAll()
		if err != nil {
			log.Println(err)
			return nil, errors.New(apiError.FirestoreError)
		}

		for _, doc := range docs {
			var item entity.ModelFeedbackAnswer
			if err := doc.DataTo(&item); err != nil {
				log.Println(err)
				continue
			}

			item.ID = doc.Ref.ID
			modelFeedbackAnswers = append(modelFeedbackAnswers, item)
		}
	}

	return modelFeedbackAnswers, nil
}

// SelectOnboardingModelQuestionnaireAnswers selects onboarding model questionnaire answers
func (repository *InferenceQueryRepository) SelectOnboardingModelQuestionnaireAnswers(ctx context.Context, data types.GetOnboardingModelQuestionnaireAnswer) ([]entity.OnboardingModelQuestionnaireAnswer, error) {
	// firestore client
	firestoreClient, err := repository.FirebaseAdminSDK.App.Firestore(ctx)
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	// get firestore onboarding model questionnaire answers
	var onboardingModelQuestionnaireAnswer entity.OnboardingModelQuestionnaireAnswer

	query := firestoreClient.Collection(onboardingModelQuestionnaireAnswer.GetModelName()).Where("tenant_id", "==", data.TenantID).Where("user_id", "==", data.UserID)

	// if model id is set
	if data.ModelID != nil {
		query = query.Where("model_id", "==", data.ModelID)
	}

	docs, err := query.Documents(ctx).GetAll()
	if err != nil {
		log.Println(err)
		return nil, errors.New(apiError.FirestoreError)
	}

	var onboardingModelQuestionnaireAnswers []entity.OnboardingModelQuestionnaireAnswer

	for _, doc := range docs {
		var onboardingModelQuestionnaireAnswer entity.OnboardingModelQuestionnaireAnswer
		if err := doc.DataTo(&onboardingModelQuestionnaireAnswer); err != nil {
			log.Println(err)
			continue
		}

		onboardingModelQuestionnaireAnswer.ID = doc.Ref.ID
		onboardingModelQuestionnaireAnswers = append(onboardingModelQuestionnaireAnswers, onboardingModelQuestionnaireAnswer)
	}

	if len(onboardingModelQuestionnaireAnswers) == 0 {
		return nil, errors.New(apiError.MissingRecord)
	}

	return onboardingModelQuestionnaireAnswers, nil
}

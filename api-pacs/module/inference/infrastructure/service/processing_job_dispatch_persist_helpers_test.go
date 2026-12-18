package service

import (
	"strings"
	"sync"

	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

// processingJobDispatchPersistTracker is shared by dispatch test doubles for the
// atomic queued/correlation helpers introduced with A7.3 Review 3.
type processingJobDispatchPersistTracker struct {
	mu sync.Mutex
	// StatusByID optionally gates MarkQueuedIfPending / FailedRetry. When unset,
	// MarkQueuedIfPending returns true (pending assumed).
	StatusByID            map[string]entity.InferenceIngestionProcessingJobStatus
	StudyServiceJobIDByID map[string]string
	// IsNewestAttempt mirrors production markQueuedFromFailedRetrySQL: only the
	// job's newest bound attempt_id may reopen FAILED.
	IsNewestAttempt      func(jobID, attemptID string) bool
	QueuedIfPendingCalls []repositoryTypes.MarkQueuedProcessingDispatch
	FailedRetryCalls     []repositoryTypes.MarkQueuedProcessingDispatch
	CorrelateCalls       []string
}

func (t *processingJobDispatchPersistTracker) MarkInferenceIngestionProcessingJobQueuedIfPending(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.QueuedIfPendingCalls = append(t.QueuedIfPendingCalls, data)
	if t.StatusByID != nil {
		status, ok := t.StatusByID[data.ID]
		if ok && status != entity.InferenceIngestionProcessingJobStatusPending {
			return false, nil
		}
	}
	if t.StatusByID != nil {
		t.StatusByID[data.ID] = entity.InferenceIngestionProcessingJobStatusQueued
	}
	if t.StudyServiceJobIDByID != nil && data.StudyServiceJobID != nil {
		t.StudyServiceJobIDByID[data.ID] = strings.TrimSpace(*data.StudyServiceJobID)
	}
	return true, nil
}

func (t *processingJobDispatchPersistTracker) MarkInferenceIngestionProcessingJobQueuedFromFailedRetry(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.FailedRetryCalls = append(t.FailedRetryCalls, data)
	studyServiceJobID := ""
	if data.StudyServiceJobID != nil {
		studyServiceJobID = strings.TrimSpace(*data.StudyServiceJobID)
	}
	if studyServiceJobID == "" {
		return false, nil
	}
	attemptID := strings.TrimSpace(data.ID) + ":" + studyServiceJobID
	if t.IsNewestAttempt != nil && !t.IsNewestAttempt(data.ID, attemptID) {
		return false, nil
	}
	if t.StatusByID != nil {
		status, ok := t.StatusByID[data.ID]
		if !ok || status != entity.InferenceIngestionProcessingJobStatusFailed {
			return false, nil
		}
		prior := ""
		if t.StudyServiceJobIDByID != nil {
			prior = strings.TrimSpace(t.StudyServiceJobIDByID[data.ID])
		}
		if prior != "" && prior == studyServiceJobID {
			return false, nil
		}
		t.StatusByID[data.ID] = entity.InferenceIngestionProcessingJobStatusQueued
	}
	if t.StudyServiceJobIDByID != nil {
		t.StudyServiceJobIDByID[data.ID] = studyServiceJobID
	}
	return true, nil
}

func (t *processingJobDispatchPersistTracker) CorrelateInferenceIngestionProcessingStudyServiceJob(jobID, studyServiceJobID string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.CorrelateCalls = append(t.CorrelateCalls, jobID+":"+studyServiceJobID)
	if t.StudyServiceJobIDByID != nil {
		if strings.TrimSpace(t.StudyServiceJobIDByID[jobID]) == "" {
			t.StudyServiceJobIDByID[jobID] = strings.TrimSpace(studyServiceJobID)
		}
	}
	return nil
}

func (t *processingJobDispatchPersistTracker) MarkInferenceIngestionProcessingJobQueuedAlreadyPresentUnknownVersion(
	data repositoryTypes.MarkQueuedProcessingDispatch,
) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	studyServiceJobID := ""
	if data.StudyServiceJobID != nil {
		studyServiceJobID = strings.TrimSpace(*data.StudyServiceJobID)
	}
	if strings.TrimSpace(data.ID) == "" || studyServiceJobID == "" {
		return false, nil
	}
	if t.StudyServiceJobIDByID != nil && strings.TrimSpace(t.StudyServiceJobIDByID[data.ID]) != "" {
		return false, nil
	}
	if t.StatusByID != nil {
		status, ok := t.StatusByID[data.ID]
		if ok && status != entity.InferenceIngestionProcessingJobStatusPending {
			return false, nil
		}
		t.StatusByID[data.ID] = entity.InferenceIngestionProcessingJobStatusQueued
	}
	if t.StudyServiceJobIDByID != nil {
		t.StudyServiceJobIDByID[data.ID] = studyServiceJobID
	}
	t.QueuedIfPendingCalls = append(t.QueuedIfPendingCalls, data)
	return true, nil
}

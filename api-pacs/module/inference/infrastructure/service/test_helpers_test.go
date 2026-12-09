package service

import (
	"context"

	"api-pacs/module/inference/domain/entity"
)

// Test-only entry points: production code calls the pieces directly.

func (service *InferenceCommandService) dispatchRetrievedCandidateToStudyService(ctx context.Context, job entity.InferenceIngestionJob, candidate entity.InferenceIngestionCandidate, processingRunID, requestID string) error {
	return service.dispatchRetrievedCandidateToStudyServiceWithExecutionID(
		ctx, job, candidate, processingRunID, requestID, "", "",
	)
}

func (service *InferenceCommandService) ensureInferenceContainerReady(ctx context.Context, job entity.InferenceIngestionJob) error {
	resolved, err := service.resolveCurrentIngestionModel(ctx, job)
	if err != nil {
		return err
	}
	return service.ensureResolvedInferenceContainerReady(ctx, resolved)
}

func (cache *availableModelCache) size() int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return len(cache.entries)
}

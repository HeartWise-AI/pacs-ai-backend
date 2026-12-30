package service

import (
	"context"
	"strings"

	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
)

// ExamCoverageRecordReader reads what the executions of an exam were sent
// of it, from api-pacs's own record (migration 000035). A result is final
// or provisional by that record first: what study-service says of the job
// is heard too, and never makes final what the record says is provisional.
type ExamCoverageRecordReader interface {
	ListStudyExamCoverage(ctx context.Context, tenantID, studyInstanceUID string) ([]repositoryTypes.ExecutionExamCoverage, error)
}

// examCoverageRecords are the records of one exam, by the study-service job
// and by the execution a result names.
type examCoverageRecords struct {
	byJob, byExecution map[string]*entity.ExamCoverage
}

// examCoverageRecords loads the records of an exam. An error is the
// caller's to fail on: a result is not shown as final because its record
// could not be read.
func (service *InferenceQueryService) examCoverageRecords(ctx context.Context, tenantID, studyInstanceUID string) (examCoverageRecords, error) {
	records := examCoverageRecords{byJob: map[string]*entity.ExamCoverage{}, byExecution: map[string]*entity.ExamCoverage{}}
	if service.ExamCoverageRecords == nil {
		return records, nil
	}
	rows, err := service.ExamCoverageRecords.ListStudyExamCoverage(ctx, tenantID, studyInstanceUID)
	if err != nil {
		return records, err
	}
	keep := func(index map[string]*entity.ExamCoverage, key string, coverage *entity.ExamCoverage) {
		if key = strings.TrimSpace(key); key != "" {
			index[key] = entity.StrictestExamCoverage(index[key], coverage)
		}
	}
	for _, row := range rows {
		coverage := entity.RecordedExamCoverage(row.ProcessingRunID, row.ExamCoverage)
		keep(records.byJob, row.StudyServiceJobID, coverage)
		keep(records.byExecution, row.ExecutionID, coverage)
	}
	return records, nil
}

// of is the record of a result named by its study-service job, its
// execution and its run: the provisional one when any of them is. Nil:
// api-pacs recorded nothing of it.
func (records examCoverageRecords) of(studyServiceJobID, executionID, processingRunID string) *entity.ExamCoverage {
	recorded := entity.StrictestExamCoverage(records.byJob[strings.TrimSpace(studyServiceJobID)], records.byExecution[strings.TrimSpace(executionID)])
	return entity.StrictestExamCoverage(recorded, entity.RecordedExamCoverage(processingRunID, nil))
}

// with adds what an execution loaded elsewhere says to the record.
func (records examCoverageRecords) with(recorded *entity.ExamCoverage, execution *entity.InferenceIngestionProcessingJob) *entity.ExamCoverage {
	if execution == nil {
		return recorded
	}
	return entity.StrictestExamCoverage(recorded, entity.RecordedExamCoverage(trimmedPointerValue(execution.ProcessingRunID), execution.ExamCoverage))
}

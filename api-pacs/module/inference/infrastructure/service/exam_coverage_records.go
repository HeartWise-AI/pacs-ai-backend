package service

import (
	"context"
	"errors"
	"log"
	"strings"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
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
	// postPCI: a run of the exam was made, or declared by a user, on the images from after a PCI.
	postPCI bool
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
		records.postPCI = records.postPCI || strings.TrimSpace(row.ProcedurePhase) == types.PostPCIRunPhase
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

// ProvisionalResults are, of these study-service jobs of one exam, those whose result was
// read on a part of the exam: by api-pacs's own record or by what study-service says of
// the job, the stricter of the two, as the results of the viewer. The caller has checked
// that the user may read the exam. An error answers nothing: a result is not taken for
// final because its record could not be read.
//
// pci says that the exam has a PCI, by the same two readings. False: nothing says so.
func (service *InferenceQueryService) ProvisionalResults(ctx context.Context, tenantID, studyInstanceUID string, jobIDs []string) (provisional map[string]bool, pci bool, err error) {
	tenantID, studyInstanceUID = strings.TrimSpace(tenantID), strings.TrimSpace(studyInstanceUID)
	if tenantID == "" || studyInstanceUID == "" {
		return nil, false, errors.New(apiError.InvalidPayload)
	}
	if service.StudyResultsProvider == nil {
		return nil, false, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	records, err := service.examCoverageRecords(ctx, tenantID, studyInstanceUID)
	if err != nil {
		log.Printf("[Report templates] exam coverage records failed tenant_id=%s err=%v", tenantID, err)
		return nil, false, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	latest, _, err := service.StudyResultsProvider.GetLatestStudyResults(ctx, tenantID, studyInstanceUID, "", "", types.AllRunPhases)
	if err != nil {
		log.Printf("[Report templates] study-service latest-results failed tenant_id=%s err=%v", tenantID, err)
		return nil, false, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	shown := map[string]*entity.ExamCoverage{}
	hear := func(result types.StudyServiceLatestResult) {
		job := strings.TrimSpace(result.JobID)
		recorded := entity.StrictestExamCoverage(shown[job], records.of(job, trimmedPointerValue(result.ProcessingExecutionID), trimmedPointerValue(result.ProcessingRunID)))
		shown[job] = entity.ShownExamCoverage(recorded, result.SaidExamCoverage())
	}
	for _, result := range latest.Results {
		hear(result)
		for _, run := range result.Runs {
			hear(run)
		}
	}
	provisional = map[string]bool{}
	for _, id := range jobIDs {
		id = strings.TrimSpace(id)
		if id != "" && entity.StrictestExamCoverage(shown[id], records.of(id, "", "")).IsProvisional() {
			provisional[id] = true
		}
	}
	return provisional, records.postPCI || resultsSayPCI(latest, studyInstanceUID), nil
}

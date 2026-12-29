package service

import (
	"context"
	"errors"
	"log"
	"strings"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
	orthancRepository "api-pacs/module/orthanc/infrastructure/repository"
)

// StudyResultVisibility answers whether the signed-in user of ctx may read
// the tenant's results of a study (orthanc UploadResultVisibility).
type StudyResultVisibility interface {
	ResultsVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error)
}

// studyResultsVisible reports whether the signed-in user of ctx may read the
// tenant's results of the study. A nil visibility disables the check.
func studyResultsVisible(ctx context.Context, visibility StudyResultVisibility, tenantID, studyInstanceUID string) (bool, error) {
	if visibility == nil {
		return true, nil
	}
	visible, err := visibility.ResultsVisible(ctx, tenantID, studyInstanceUID)
	if err != nil {
		log.Printf("[Viewer results] study visibility lookup failed tenant_id=%s err=%v", tenantID, err)
		return false, errors.New(apiError.DatabaseError)
	}
	return visible, nil
}

// requireStudyResultsVisible is studyResultsVisible for requests that name one
// study or one of its runs, reads and writes alike: a study the user may not
// read is answered as missing.
func requireStudyResultsVisible(ctx context.Context, visibility StudyResultVisibility, tenantID, studyInstanceUID string) error {
	visible, err := studyResultsVisible(ctx, visibility, tenantID, studyInstanceUID)
	if err != nil {
		return err
	}
	if !visible {
		return errors.New(apiError.MissingRecord)
	}
	return nil
}

func (service *InferenceQueryService) studyVisible(ctx context.Context, tenantID, studyInstanceUID string) (bool, error) {
	return studyResultsVisible(ctx, service.ResultVisibility, tenantID, studyInstanceUID)
}

// RequireStudyVisible answers MissingRecord for a study whose results the user
// of ctx may not read. Used by the report templates.
func (service *InferenceQueryService) RequireStudyVisible(ctx context.Context, tenantID, studyInstanceUID string) error {
	return service.requireStudyVisible(ctx, tenantID, studyInstanceUID)
}

func (service *InferenceQueryService) requireStudyVisible(ctx context.Context, tenantID, studyInstanceUID string) error {
	return requireStudyResultsVisible(ctx, service.ResultVisibility, tenantID, studyInstanceUID)
}

// requireReportReadable refuses a vote unless the report it names exists and
// is one the user can read. All the identifiers given must name that same
// report. An unknown report and one of a study the user may not read are the
// same answer. A vote that names no report is on the model as a whole.
func (service *InferenceCommandService) requireReportReadable(ctx context.Context, data types.UpdateModelFeedback) error {
	runID, executionID, jobID := data.RunID, data.ExecutionID, data.StudyServiceJobID
	if service.ResultVisibility == nil || runID == "" && executionID == "" && jobID == "" {
		return nil
	}
	missing := errors.New(apiError.MissingRecord)

	if strings.HasPrefix(executionID, medlog.RunPrefixDirectPredict) {
		// A direct prediction is stored nowhere but in the AI usage log, and
		// only the user who asked for it was given its result.
		if runID != "" || jobID != "" || service.MedLog == nil {
			return missing
		}
		own, err := service.MedLog.RequestedBy(ctx, data.TenantID, executionID, data.UserID)
		if err != nil {
			log.Printf("[Model feedback] AI usage log lookup failed tenant_id=%s err=%v", data.TenantID, err)
			return errors.New(apiError.DatabaseError)
		}
		if !own {
			return missing
		}
		return nil
	}
	if logged, ok := strings.CutPrefix(executionID, medlog.RunPrefixStudyService); ok {
		// The log's name for a job api-pacs did not dispatch, so one without a
		// run here.
		if logged == "" || runID != "" || jobID != "" && jobID != logged {
			return missing
		}
		executionID, jobID = "", logged
	}

	var study string
	var err error
	diagnostic := true
	if runID == "" && executionID == "" {
		study, diagnostic, err = service.studyOfStudyServiceJob(ctx, data.TenantID, jobID, data.ExecutionID != "")
	} else {
		study, err = service.InferenceProcessingRunRepositoryInterface.SelectReportStudy(ctx, data.TenantID, runID, executionID, jobID)
		var jobs []string
		if err == nil {
			diagnostic, jobs, err = service.reportOfDiagnosticExecution(ctx, data.TenantID, runID, executionID, jobID)
		}
		// A run reclassified in study-service after its dispatch keeps the
		// phase stored here: the job itself is asked, the one the vote names
		// or else the one recorded on the execution.
		if jobID != "" {
			jobs = []string{jobID}
		}
		// Only for a study the user can read: study-service is asked about no
		// other, and its being down says nothing of one.
		if err == nil {
			err = requireStudyResultsVisible(ctx, service.ResultVisibility, data.TenantID, study)
		}
		for _, id := range jobs {
			if err != nil || !diagnostic || service.ProcessingDispatcherInterface == nil {
				break
			}
			job, found, lookupErr := service.ProcessingDispatcherInterface.GetJobByID(ctx, data.TenantID, id)
			if lookupErr != nil {
				log.Printf("[Model feedback] study-service job lookup failed tenant_id=%s err=%v", data.TenantID, lookupErr)
				return errors.New(apiError.InferenceResultServiceUnavailable)
			}
			if found && strings.TrimSpace(job.JobID) == id && trimmedPointerValue(job.TenantID) == data.TenantID {
				diagnostic = job.Diagnostic()
			}
		}
	}
	if err != nil {
		return err
	}
	if runID == "" && executionID == "" {
		// The other branch checked it before asking study-service.
		if err := requireStudyResultsVisible(ctx, service.ResultVisibility, data.TenantID, study); err != nil {
			return err
		}
	}
	if !diagnostic {
		// The run of another procedure phase (post-PCI) has no vote of its
		// own, with an execution here (the user declared its phase) or
		// without: it is refused, never stored with the diagnostic votes. Said only to a user who can read the study.
		return errors.New(apiError.FeedbackPhaseNotSupported)
	}
	return nil
}

// studyOfStudyServiceJob asks study-service, as reading the job's report does:
// it knows the jobs api-pacs did not dispatch, and api-pacs has no index on
// the job ID. With onlyForeign a job for one of api-pacs' own candidates is
// missing: it is logged, and voted on, under its execution.
// diagnostic is false for a job of another procedure phase.
func (service *InferenceCommandService) studyOfStudyServiceJob(ctx context.Context, tenantID, jobID string, onlyForeign bool) (study string, diagnostic bool, err error) {
	if service.ProcessingDispatcherInterface == nil {
		return "", false, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	job, found, err := service.ProcessingDispatcherInterface.GetJobByID(ctx, tenantID, jobID)
	if err != nil {
		log.Printf("[Model feedback] study-service job lookup failed tenant_id=%s err=%v", tenantID, err)
		return "", false, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if !found || strings.TrimSpace(job.JobID) != jobID || trimmedPointerValue(job.TenantID) != tenantID {
		return "", false, errors.New(apiError.MissingRecord)
	}
	if onlyForeign && (trimmedPointerValue(job.CandidateID) != "" || trimmedPointerValue(job.ProcessingRunID) != "" || trimmedPointerValue(job.ProcessingExecutionID) != "") {
		return "", false, errors.New(apiError.MissingRecord)
	}
	return job.StudyInstanceUID, job.Diagnostic(), nil
}

// privateFrom returns the user whose view of a list leaves out other users'
// private uploads, nil when they read every upload of the tenant.
func privateFrom(ctx context.Context, visibility StudyResultVisibility) *repositoryTypes.ResultsViewer {
	if visibility == nil {
		return nil
	}
	userID, viewAll := orthancRepository.UploadViewer(ctx)
	if viewAll {
		return nil
	}
	return &repositoryTypes.ResultsViewer{UserID: userID}
}

// otherProcedurePhase is the phase of an execution of another phase than the
// diagnostic one, "" for a diagnostic execution.
func otherProcedurePhase(execution *entity.InferenceIngestionProcessingJob) string {
	if execution == nil || execution.Diagnostic() {
		return ""
	}
	return strings.TrimSpace(execution.ProcedurePhase)
}

// reportOfDiagnosticExecution tells whether the report a vote names is of the
// diagnostic phase, from the executions api-pacs keeps: the run's own when a
// run is named, else the one execution named. It also returns the
// study-service jobs recorded on those executions.
func (service *InferenceCommandService) reportOfDiagnosticExecution(ctx context.Context, tenantID, runID, executionID, jobID string) (bool, []string, error) {
	if runID == "" {
		reader, ok := service.InferenceProcessingRunRepositoryInterface.(interface {
			SelectExecutionProcedurePhase(ctx context.Context, tenantID, executionID string) (string, string, error)
		})
		if !ok || executionID == "" {
			return true, nil, nil
		}
		phase, job, err := reader.SelectExecutionProcedurePhase(ctx, tenantID, executionID)
		if err != nil {
			return false, nil, err
		}
		var jobs []string
		if job != "" {
			jobs = []string{job}
		}
		return phase == "" || phase == entity.DiagnosticProcedurePhase, jobs, nil
	}
	executions, err := service.InferenceProcessingRunRepositoryInterface.ListProcessingRunExecutions(ctx, tenantID, runID)
	if err != nil {
		return false, nil, err
	}
	var jobs []string
	for index := range executions {
		execution := &executions[index]
		named := executionID == "" && jobID == "" ||
			executionID != "" && execution.ID == executionID ||
			executionID == "" && jobID != "" && execution.StudyServiceJobID != nil && strings.TrimSpace(*execution.StudyServiceJobID) == jobID
		if named && !execution.Diagnostic() {
			return false, nil, nil
		}
		if named && execution.StudyServiceJobID != nil && strings.TrimSpace(*execution.StudyServiceJobID) != "" {
			jobs = append(jobs, strings.TrimSpace(*execution.StudyServiceJobID))
		}
	}
	return true, jobs, nil
}

// resultRunPhase is the phase a result is shown with when it is not a
// diagnostic one: the phase stored at dispatch, else the one the job says.
func resultRunPhase(execution entity.InferenceIngestionProcessingJob, job types.StudyServiceJob) string {
	if phase := otherProcedurePhase(&execution); phase != "" {
		return phase
	}
	if job.Diagnostic() {
		return ""
	}
	if phase, _ := job.Phase(); phase != "" && phase != types.DefaultRunPhase {
		return phase
	}
	// It contradicts itself: not a diagnostic result for certain.
	return "unknown"
}

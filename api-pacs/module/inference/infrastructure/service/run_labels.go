package service

import (
	"context"
	"errors"
	"log"
	"strings"
	"unicode"
	"unicode/utf8"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	"api-pacs/module/inference/application"
	"api-pacs/module/inference/domain/entity"
	"api-pacs/module/inference/infrastructure/service/types"
)

// RunLabelMaxLength is the longest label, in characters, once trimmed and
// with inner whitespace collapsed (study-service applies the same rule).
const RunLabelMaxLength = 40

var errInvalidRunLabel = errors.New("invalid run label")

// NormalizeRunLabel trims a free-text label and collapses its inner
// whitespace. Labels are matched without case by study-service.
func NormalizeRunLabel(text string) (string, error) {
	label := strings.Join(strings.Fields(text), " ")
	if label == "" || utf8.RuneCountInString(label) > RunLabelMaxLength {
		return "", errInvalidRunLabel
	}
	for _, char := range label {
		if unicode.IsControl(char) {
			return "", errInvalidRunLabel
		}
	}
	return label, nil
}

// runLabelError maps a study-service label failure to an API error.
func runLabelError(tenantID, jobID string, err error) error {
	switch {
	case errors.Is(err, errStudyServiceRunLabelNotFound):
		return errors.New(apiError.MissingRecord)
	case errors.Is(err, errStudyServiceRunLabelInvalid):
		return errors.New(apiError.InvalidPayload)
	case errors.Is(err, errStudyServiceRunNotSelectable):
		return errors.New(apiError.RunCannotBeChosen)
	}
	log.Printf("[Run labels] study-service call failed tenant_id=%s job_id=%s err=%v", tenantID, jobID, err)
	return errors.New(apiError.InferenceResultServiceUnavailable)
}

// runLabelsOf checks that the job is one of the tenant's runs of the study
// and of a model the caller may see, and returns its labels.
func (service *InferenceQueryService) runLabelsOf(ctx context.Context, data types.GetRunLabels) (types.StudyServiceJobLabels, error) {
	tenantID := strings.TrimSpace(data.TenantID)
	studyInstanceUID := strings.TrimSpace(data.StudyInstanceUID)
	jobID := strings.TrimSpace(data.StudyServiceJobID)
	if tenantID == "" || studyInstanceUID == "" || jobID == "" || len(studyInstanceUID) > maximumViewerStudyUIDLength {
		return types.StudyServiceJobLabels{}, errors.New(apiError.InvalidPayload)
	}
	if service.RunLabelProvider == nil {
		return types.StudyServiceJobLabels{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	if err := service.requireStudyVisible(ctx, tenantID, studyInstanceUID); err != nil {
		return types.StudyServiceJobLabels{}, err
	}
	labels, found, err := service.RunLabelProvider.GetJobLabels(ctx, tenantID, jobID)
	if err != nil {
		return types.StudyServiceJobLabels{}, runLabelError(tenantID, jobID, err)
	}
	if !found || strings.TrimSpace(labels.JobID) != jobID || strings.TrimSpace(labels.StudyInstanceUID) != studyInstanceUID ||
		entity.ModelIsHidden(labels.ModelName) {
		return types.StudyServiceJobLabels{}, errors.New(apiError.MissingRecord)
	}
	if err := service.authorizeResultModel(ctx, tenantID, labels.ModelName, trimmedPointerValue(labels.ModelVersion), data.AllowModel); err != nil {
		return types.StudyServiceJobLabels{}, err
	}
	return labels, nil
}

func viewerRunLabels(labels types.StudyServiceJobLabels) types.RunLabels {
	list := labels.Labels
	if list == nil {
		list = []types.RunLabel{}
	}
	return types.RunLabels{
		StudyInstanceUID:  labels.StudyInstanceUID,
		StudyServiceJobID: labels.JobID,
		ModelName:         labels.ModelName,
		Modality:          labels.Modality,
		Labels:            list,
	}
}

// GetStudyRunLabels returns the labels of one run of a study.
func (service *InferenceQueryService) GetStudyRunLabels(ctx context.Context, data types.GetRunLabels) (types.RunLabels, error) {
	labels, err := service.runLabelsOf(ctx, data)
	if err != nil {
		return types.RunLabels{}, err
	}
	return viewerRunLabels(labels), nil
}

// AddStudyRunLabel puts a free-text label on one run of a study; added is
// false when the run already carried it (in any case).
func (service *InferenceQueryService) AddStudyRunLabel(ctx context.Context, data types.ChangeRunLabel) (types.RunLabels, bool, error) {
	label, err := NormalizeRunLabel(data.Label)
	if err != nil {
		return types.RunLabels{}, false, errors.New(apiError.InvalidPayload)
	}
	if _, err := service.runLabelsOf(ctx, data.GetRunLabels); err != nil {
		return types.RunLabels{}, false, err
	}
	tenantID, jobID := strings.TrimSpace(data.TenantID), strings.TrimSpace(data.StudyServiceJobID)
	labels, added, err := service.RunLabelProvider.AddJobLabel(ctx, tenantID, jobID, label, data.UserID, service.runLabelAudit(ctx, tenantID, jobID))
	if err != nil {
		return types.RunLabels{}, false, runLabelError(tenantID, jobID, err)
	}
	log.Printf("[Run labels] added tenant_id=%s job_id=%s user_id=%s added=%t", tenantID, jobID, data.UserID, added)
	return viewerRunLabels(labels), added, nil
}

// RemoveStudyRunLabel takes a label off one run of a study.
func (service *InferenceQueryService) RemoveStudyRunLabel(ctx context.Context, data types.ChangeRunLabel) (types.RunLabels, error) {
	label, err := NormalizeRunLabel(data.Label)
	if err != nil {
		return types.RunLabels{}, errors.New(apiError.InvalidPayload)
	}
	if _, err := service.runLabelsOf(ctx, data.GetRunLabels); err != nil {
		return types.RunLabels{}, err
	}
	tenantID, jobID := strings.TrimSpace(data.TenantID), strings.TrimSpace(data.StudyServiceJobID)
	labels, err := service.RunLabelProvider.RemoveJobLabel(ctx, tenantID, jobID, label, data.UserID, service.runLabelAudit(ctx, tenantID, jobID))
	if err != nil {
		return types.RunLabels{}, runLabelError(tenantID, jobID, err)
	}
	log.Printf("[Run labels] removed tenant_id=%s job_id=%s user_id=%s", tenantID, jobID, data.UserID)
	return viewerRunLabels(labels), nil
}

// ReplaceStudyRunLabel puts one label in the place of another on one run of a
// study, in one step: MissingRecord, and nothing changed, when the run does
// not carry the first.
func (service *InferenceQueryService) ReplaceStudyRunLabel(ctx context.Context, data types.ChangeRunLabel) (types.RunLabels, error) {
	label, err := NormalizeRunLabel(data.Label)
	if err != nil {
		return types.RunLabels{}, errors.New(apiError.InvalidPayload)
	}
	replaceWith, err := NormalizeRunLabel(data.ReplaceWith)
	if err != nil {
		return types.RunLabels{}, errors.New(apiError.InvalidPayload)
	}
	if _, err := service.runLabelsOf(ctx, data.GetRunLabels); err != nil {
		return types.RunLabels{}, err
	}
	tenantID, jobID := strings.TrimSpace(data.TenantID), strings.TrimSpace(data.StudyServiceJobID)
	labels, err := service.RunLabelProvider.ReplaceJobLabel(ctx, tenantID, jobID, label, replaceWith, data.UserID, service.runLabelAudit(ctx, tenantID, jobID))
	if err != nil {
		return types.RunLabels{}, runLabelError(tenantID, jobID, err)
	}
	log.Printf("[Run labels] replaced tenant_id=%s job_id=%s user_id=%s", tenantID, jobID, data.UserID)
	return viewerRunLabels(labels), nil
}

// ChooseStudyBestRun makes one completed run the best result of its exam,
// model and phase, before the automatic rule and until it is undone.
func (service *InferenceQueryService) ChooseStudyBestRun(ctx context.Context, data types.ChooseBestRun) (types.BestRun, error) {
	return service.changeBestRun(ctx, data, "chosen", application.RunLabelProviderInterface.ChooseBestRun)
}

// UndoStudyBestRun gives the result back to the automatic rule: MissingRecord
// when the run is not the chosen one.
func (service *InferenceQueryService) UndoStudyBestRun(ctx context.Context, data types.ChooseBestRun) (types.BestRun, error) {
	return service.changeBestRun(ctx, data, "undone", application.RunLabelProviderInterface.UndoBestRun)
}

func (service *InferenceQueryService) changeBestRun(
	ctx context.Context,
	data types.ChooseBestRun,
	done string,
	change func(application.RunLabelProviderInterface, context.Context, string, string, string, types.RunLabelAudit) (types.StudyServiceBestRun, error),
) (types.BestRun, error) {
	// The checks of a label: the study, the run and its model.
	if _, err := service.runLabelsOf(ctx, data.GetRunLabels); err != nil {
		return types.BestRun{}, err
	}
	tenantID, jobID := strings.TrimSpace(data.TenantID), strings.TrimSpace(data.StudyServiceJobID)
	run, err := change(service.RunLabelProvider, ctx, tenantID, jobID, data.UserID, service.runLabelAudit(ctx, tenantID, jobID))
	if err != nil {
		return types.BestRun{}, runLabelError(tenantID, jobID, err)
	}
	log.Printf("[Best run] %s tenant_id=%s job_id=%s user_id=%s", done, tenantID, jobID, data.UserID)
	return types.BestRun{
		StudyInstanceUID: run.StudyInstanceUID, StudyServiceJobID: run.JobID, ModelName: run.ModelName, Modality: run.Modality,
		RunPhase: run.RunPhase, ChosenBy: run.ChosenBy, ChosenAt: run.ChosenAt,
	}, nil
}

// StudyServiceJobExecutionResolver finds the api-pacs execution that
// dispatched a study-service job: ingestion_processing_jobs.id, the run_id
// MedLog logs that run under.
type StudyServiceJobExecutionResolver interface {
	StudyServiceJobExecution(ctx context.Context, tenantID, jobID string) (string, error)
}

// runLabelAudit gathers what study-service needs to log a label change: the
// execution of a run api-pacs dispatched (study-service never receives it)
// and the caller's role. A failed lookup only loses the link.
func (service *InferenceQueryService) runLabelAudit(ctx context.Context, tenantID, jobID string) types.RunLabelAudit {
	audit := types.RunLabelAudit{RaterRole: accessctx.Role(ctx)}
	if service.MedLogRuns == nil {
		return audit
	}
	executionID, err := service.MedLogRuns.StudyServiceJobExecution(ctx, tenantID, jobID)
	if err != nil {
		log.Printf("[Run labels] cannot resolve the execution tenant_id=%s job_id=%s err=%v", tenantID, jobID, err)
		return audit
	}
	audit.ExecutionID = executionID
	return audit
}

// GetRunLabelCatalog lists the labels the tenant has used, for suggestions.
func (service *InferenceQueryService) GetRunLabelCatalog(ctx context.Context, tenantID string) (types.RunLabelCatalog, error) {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return types.RunLabelCatalog{}, errors.New(apiError.InvalidPayload)
	}
	if service.RunLabelProvider == nil {
		return types.RunLabelCatalog{}, errors.New(apiError.InferenceResultServiceUnavailable)
	}
	catalog, err := service.RunLabelProvider.GetRunLabelCatalog(ctx, tenantID)
	if err != nil {
		return types.RunLabelCatalog{}, runLabelError(tenantID, "", err)
	}
	return catalog, nil
}

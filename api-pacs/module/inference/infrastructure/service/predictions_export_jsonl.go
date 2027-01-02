package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/entity"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

const (
	// PredictionsExportPseudonymKeyEnv holds the secret of the export
	// pseudonyms. Without it the JSON Lines export is refused.
	PredictionsExportPseudonymKeyEnv = "PACS_AI_EXPORT_PSEUDONYM_KEY"
	// minimumExportPseudonymKeyLength refuses a key too short to keep
	// pseudonyms from being reversed by trying every MRN.
	minimumExportPseudonymKeyLength = 32

	// MaximumPredictionsJSONLExams bounds one JSON Lines export: each
	// completed execution costs study-service calls. A larger selection is cut
	// to the most recent exams and reported as truncated.
	MaximumPredictionsJSONLExams = 1000
	// MaximumPredictionsJSONLRows bounds the lines of one JSON Lines export.
	MaximumPredictionsJSONLRows = 20000
	// predictionsJSONLWorkers is the number of concurrent study-service calls.
	predictionsJSONLWorkers = 8
	// predictionsJSONLCallTimeout bounds one study-service call.
	predictionsJSONLCallTimeout = 15 * time.Second
)

// Pseudonym kinds of the export. The kind is in the hashed input and in the
// prefix, so a patient and a study never share a pseudonym.
const (
	exportKindPatient   = "patient"
	exportKindStudy     = "study"
	exportKindAccession = "accession"
	exportKindRun       = "run"
	exportKindExecution = "execution"
	exportKindDICOMUID  = "dicom-uid"
)

var exportPseudonymPrefix = map[string]string{
	exportKindPatient: "p_", exportKindStudy: "s_", exportKindAccession: "a_",
	exportKindRun: "r_", exportKindExecution: "e_", exportKindDICOMUID: "u_",
}

// exportDICOMUID matches a DICOM UID (root 0, 1 or 2, at least four
// components), e.g. a series or instance UID a model names in its result.
var exportDICOMUID = regexp.MustCompile(`^[0-2](\.(0|[1-9][0-9]*)){3,}$`)

// pseudonymiseResultUIDs replaces, anywhere in a kept result, every DICOM UID
// (a string value that looks like one, any non-empty string under a key ending
// in "uid", and object keys that look like one) by its export pseudonym, so
// results that point at series or images (e.g. explainability maps) do not
// carry the study's real identifiers. The same UID gets the same pseudonym.
func pseudonymiseResultUIDs(raw json.RawMessage, key []byte, tenantID string) (json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	uid := func(text string) string {
		return ExportPseudonym(key, tenantID, exportKindDICOMUID, strings.TrimSpace(text))
	}
	var walk func(v interface{}, uidField bool) interface{}
	walk = func(v interface{}, uidField bool) interface{} {
		switch typed := v.(type) {
		case string:
			if strings.TrimSpace(typed) != "" && (uidField || exportDICOMUID.MatchString(strings.TrimSpace(typed))) {
				return uid(typed)
			}
			return typed
		case []interface{}:
			for i, item := range typed {
				typed[i] = walk(item, uidField)
			}
			return typed
		case map[string]interface{}:
			out := make(map[string]interface{}, len(typed))
			for name, item := range typed {
				outName := name
				if exportDICOMUID.MatchString(strings.TrimSpace(name)) {
					outName = uid(name)
				}
				out[outName] = walk(item, strings.HasSuffix(strings.ToLower(name), "uid"))
			}
			return out
		default:
			return typed
		}
	}
	encoded, err := json.Marshal(walk(value, false))
	return encoded, err == nil
}

// PredictionsExportResults reads the stored result of a study-service job.
type PredictionsExportResults interface {
	GetJobResultByID(ctx context.Context, tenantID, jobID string) (types.StudyServiceJobResult, bool, error)
}

// PredictionsExportLabels reads the run labels of a study-service job.
type PredictionsExportLabels interface {
	GetJobLabels(ctx context.Context, tenantID, jobID string) (types.StudyServiceJobLabels, bool, error)
}

// PredictionsExportModelIDs resolves a model name and version to its
// model-info modelId with the tenant's viewer model directory, as the
// upstream inputs do. The resolver returns "" when the model is unknown.
type PredictionsExportModelIDs interface {
	ModelIDResolver(ctx context.Context, tenantID string) func(modelName, modelVersion string) string
}

// exportLabelSourceAutomatic marks a label set by the platform from the
// model's facts (e.g. DIAGNOSTIC). Labels typed by users are free text and
// may hold PHI: they are never exported.
const exportLabelSourceAutomatic = "automatic"

var exportLabelCode = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{0,39}$`)

// exportLabelCodes keeps the canonical label codes of a run: labels the
// platform set automatically, upper-cased, that look like a code. Free-text
// user labels are dropped.
func exportLabelCodes(labels []types.RunLabel) []string {
	codes := make([]string, 0, len(labels))
	seen := map[string]bool{}
	for _, label := range labels {
		if !strings.EqualFold(strings.TrimSpace(label.Source), exportLabelSourceAutomatic) {
			continue
		}
		code := strings.ToUpper(strings.TrimSpace(label.Label))
		if !exportLabelCode.MatchString(code) || seen[code] {
			continue
		}
		seen[code] = true
		codes = append(codes, code)
	}
	return codes
}

// PredictionsExportLog logs exports in the AI usage log (MedLog).
type PredictionsExportLog interface {
	StartExport(ctx context.Context, tenantID string, event medlog.ExportEvent, at time.Time) (medlog.Execution, error)
	FinishExport(ctx context.Context, execution medlog.Execution, event medlog.ExportEvent, status string, at time.Time) error
}

// ConfiguredExportPseudonymKey reads PACS_AI_EXPORT_PSEUDONYM_KEY. It returns
// nil, and the JSON Lines export is refused, when the key is unset or shorter
// than 32 characters.
func ConfiguredExportPseudonymKey() []byte {
	value := strings.TrimSpace(os.Getenv(PredictionsExportPseudonymKeyEnv))
	if value == "" {
		return nil
	}
	if len(value) < minimumExportPseudonymKeyLength {
		log.Printf("[AI predictions] %s is shorter than %d characters: the JSON Lines export is disabled",
			PredictionsExportPseudonymKeyEnv, minimumExportPseudonymKeyLength)
		return nil
	}
	return []byte(value)
}

// ExportPseudonym is the pseudonym of an identifier in the JSON Lines export:
// prefix + the first 32 hex characters of
// HMAC-SHA256(key, "pacs-ai/export/v1" NUL tenant NUL kind NUL value).
// The same identifier of the same tenant always gets the same pseudonym, so
// exports link; another tenant gets another one. An empty value stays empty.
func ExportPseudonym(key []byte, tenantID, kind, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("pacs-ai/export/v1\x00" + strings.TrimSpace(tenantID) + "\x00" + kind + "\x00" + value))
	return exportPseudonymPrefix[kind] + hex.EncodeToString(mac.Sum(nil))[:32]
}

func optionalExportPseudonym(key []byte, tenantID, kind string, value *string) *string {
	pseudonym := ExportPseudonym(key, tenantID, kind, trimmedPointerValue(value))
	if pseudonym == "" {
		return nil
	}
	return &pseudonym
}

// exportTrigger maps a run trigger to auto or manual.
func exportTrigger(trigger entity.InferenceIngestionProcessingRunTrigger) string {
	if types.IsAutomaticWorklistTrigger(trigger) {
		return "auto"
	}
	return "manual"
}

// exportExamDate keeps the date of a DICOM StudyDate (YYYYMMDD or
// YYYY-MM-DD) as YYYY-MM-DD, or nil when it is not a date.
func exportExamDate(value *string) *string {
	raw := strings.TrimSpace(trimmedPointerValue(value))
	layout := "20060102"
	if len(raw) == 10 {
		layout = "2006-01-02"
	}
	parsed, err := time.Parse(layout, raw)
	if err != nil {
		return nil
	}
	date := parsed.Format("2006-01-02")
	return &date
}

// exportResultFields keeps the "predictions" and "diagnosis" of a stored
// result, at the top level or one object down (a wrapped result). Anything
// else the result holds (reports, file names, echoed request fields) is left
// out, so no identifier a model echoed reaches the export.
func exportResultFields(raw json.RawMessage) (json.RawMessage, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, false
	}
	pick := func(object map[string]json.RawMessage) (json.RawMessage, bool) {
		kept := map[string]json.RawMessage{}
		for _, name := range []string{"predictions", "diagnosis"} {
			if value, ok := object[name]; ok {
				kept[name] = value
			}
		}
		if len(kept) == 0 {
			return nil, false
		}
		encoded, err := json.Marshal(kept)
		return encoded, err == nil
	}
	if kept, ok := pick(top); ok {
		return kept, true
	}
	for _, value := range top {
		var inner map[string]json.RawMessage
		if json.Unmarshal(value, &inner) == nil {
			if kept, ok := pick(inner); ok {
				return kept, true
			}
		}
	}
	return nil, false
}

// exportJobMatches checks that a study-service job is the one the execution
// names, for this tenant, study and model, and completed. A job stored under
// the model's current name matches an execution with its former name and the
// same version.
func exportJobMatches(job types.StudyServiceJob, tenantID, jobID string, row *repositoryTypes.PredictionExecutionRow) bool {
	// A run of another procedure phase (post-PCI) is not the model's
	// diagnostic reading: its predictions are never exported as such.
	// Nor is a reading made on a part of the exam (a provisional result).
	return job.Diagnostic() &&
		!entity.RecordedExamCoverage(row.RunID, row.ExamCoverage).IsProvisional() && !entity.ShownExamCoverage(nil, job.ExamCoverage).IsProvisional() &&
		strings.TrimSpace(job.JobID) == jobID &&
		trimmedPointerValue(job.TenantID) == tenantID &&
		strings.TrimSpace(job.StudyInstanceUID) == strings.TrimSpace(row.StudyInstanceUID) &&
		(strings.TrimSpace(job.ModelName) == strings.TrimSpace(row.ModelName) ||
			sameRenamedModel(row.ModelName, row.ModelVersion, job.ModelName, job.ModelVersion, nil)) &&
		strings.EqualFold(strings.TrimSpace(job.Status), string(entity.InferenceIngestionProcessingJobStatusCompleted))
}

// exportJobData is what the study-service calls return for one execution.
type exportJobData struct {
	labels       []string
	result       json.RawMessage
	resultStatus string
	// effectivePhase is the phase the result counts as, "" when unknown.
	effectivePhase string
}

// exportMedLogEvent describes the export for the AI usage log, without any
// identifier: the free-text search (an MRN, an accession or a UID) is only
// flagged as used and a launcher user ID is reduced to "user".
func exportMedLogEvent(data types.ListPredictions, options types.PredictionsJSONLOptions) medlog.ExportEvent {
	launchedBy := strings.TrimSpace(data.LaunchedBy)
	if strings.HasPrefix(launchedBy, "user:") {
		launchedBy = "user"
	}
	filters := map[string]string{
		"view": string(data.View), "model": data.Model, "status": data.Status,
		"modality": data.Modality, "launched_by": launchedBy,
	}
	if data.From != nil {
		filters["from"] = data.From.UTC().Format(time.RFC3339)
	}
	if data.To != nil {
		filters["to"] = data.To.UTC().Format(time.RFC3339)
	}
	if filters["view"] == "" {
		filters["view"] = string(types.PredictionsViewMine)
	}
	return medlog.ExportEvent{
		UserID: data.UserID, Format: "jsonl", Filters: filters,
		SearchUsed: strings.TrimSpace(data.Search) != "", IncludeResults: options.IncludeResults,
	}
}

// ExportPredictionsJSONL streams one JSON object per model execution of the
// exams of the view and filters (the CSV export's selection and tenant
// scope), with pseudonymous identifiers, then a summary line. It refuses
// before writing anything when PACS_AI_EXPORT_PSEUDONYM_KEY is not set or
// the export cannot be logged in MedLog.
func (service *InferencePredictionsService) ExportPredictionsJSONL(
	ctx context.Context,
	data types.ListPredictions,
	options types.PredictionsJSONLOptions,
	start func(truncated bool) io.Writer,
) (types.PredictionsExportSummary, error) {
	return service.exportPredictionsJSONL(ctx, data, options, start, nil)
}

// jsonlCohortScope narrows a JSON Lines export to a research cohort: the
// exams of a study list (explicit or frozen) and, for a frozen version, the
// runs created up to the freeze. It names the cohort in the summary line and
// in MedLog.
type jsonlCohortScope struct {
	id       string
	kind     string
	version  int
	frozenAt *time.Time
	// restrict keeps only studies (an empty list exports no exam).
	restrict bool
	studies  []string
}

func (service *InferencePredictionsService) exportPredictionsJSONL(
	ctx context.Context,
	data types.ListPredictions,
	options types.PredictionsJSONLOptions,
	start func(truncated bool) io.Writer,
	cohort *jsonlCohortScope,
) (types.PredictionsExportSummary, error) {
	if len(service.ExportPseudonymKey) < minimumExportPseudonymKeyLength {
		return types.PredictionsExportSummary{}, errors.New(apiError.ExportPseudonymKeyMissing)
	}
	data.Limit, data.Offset = predictionsExportBatch, 0
	query, err := service.predictionsQuery(ctx, data, predictionsExportBatch)
	if err != nil {
		return types.PredictionsExportSummary{}, err
	}
	if cohort != nil {
		query.exams.RestrictToStudies, query.exams.StudyInstanceUIDs = cohort.restrict, cohort.studies
		query.runsCreatedBefore = cohort.frozenAt
	}
	query.exams.LeaveOutProvisional = true
	examQuery := query.exams
	page, err := service.Repository.ListPredictionExams(ctx, examQuery)
	if err != nil {
		return types.PredictionsExportSummary{}, err
	}
	if service.ExportLog == nil {
		return types.PredictionsExportSummary{}, errors.New(apiError.ExportAuditUnavailable)
	}
	event := exportMedLogEvent(data, options)
	if cohort != nil {
		event.CohortID, event.CohortKind, event.CohortVersion = cohort.id, cohort.kind, cohort.version
	}
	logged, err := service.ExportLog.StartExport(ctx, query.exams.TenantID, event, service.now())
	if err != nil {
		log.Printf("[AI predictions] JSON Lines export refused: cannot log it in MedLog: %v", err)
		return types.PredictionsExportSummary{}, errors.New(apiError.ExportAuditUnavailable)
	}

	summary := types.PredictionsExportSummary{Truncated: page.Total > MaximumPredictionsJSONLExams}
	modelID := service.exportModelIDResolver(ctx, query.exams.TenantID)
	writeErr := service.writePredictionsJSONL(ctx, query, examQuery, page, options, start(summary.Truncated), &summary, data.AllowModelName, modelID, cohort)

	event.Rows, event.Exams, event.Truncated = summary.Rows, summary.Exams, summary.Truncated
	status := medlog.ExportCompleted
	if writeErr != nil {
		status = medlog.ExportFailed
	}
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := service.ExportLog.FinishExport(logCtx, logged, event, status, service.now()); err != nil {
		log.Printf("[AI predictions] cannot log the end of JSON Lines export %s: %v", logged.RunID, err)
	}
	return summary, writeErr
}

func (service *InferencePredictionsService) now() time.Time {
	if service.Now != nil {
		return service.Now()
	}
	return time.Now()
}

func (service *InferencePredictionsService) writePredictionsJSONL(
	ctx context.Context,
	query predictionsQuery,
	examQuery repositoryTypes.ListPredictionExams,
	page repositoryTypes.PredictionExamPage,
	options types.PredictionsJSONLOptions,
	writer io.Writer,
	summary *types.PredictionsExportSummary,
	allowModelName func(string) bool,
	modelID func(string, string) string,
	cohort *jsonlCohortScope,
) error {
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	var err error
	for {
		if len(page.Exams) > MaximumPredictionsJSONLExams-summary.Exams {
			page.Exams = page.Exams[:MaximumPredictionsJSONLExams-summary.Exams]
		}
		if err := service.writePredictionsJSONLBatch(ctx, query, page.Exams, options, encoder, summary, allowModelName, modelID); err != nil {
			return err
		}
		summary.Exams += len(page.Exams)
		if summary.Rows >= MaximumPredictionsJSONLRows || len(page.Exams) < examQuery.Limit ||
			summary.Exams >= MaximumPredictionsJSONLExams || summary.Exams >= page.Total {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		examQuery.Offset += examQuery.Limit
		page, err = service.Repository.ListPredictionExams(ctx, examQuery)
		if err != nil {
			return err
		}
	}
	line := types.PredictionsJSONLSummary{
		Record: "summary", Format: types.PredictionsJSONLFormat, Rows: summary.Rows, Exams: summary.Exams,
		Truncated: summary.Truncated, MaxExams: MaximumPredictionsJSONLExams, MaxRows: MaximumPredictionsJSONLRows,
		GeneratedAt: service.now().UTC(),
	}
	if cohort != nil {
		id, version := cohort.id, cohort.version
		line.CohortID, line.CohortVersion = &id, &version
		if cohort.frozenAt != nil {
			frozenAt := cohort.frozenAt.UTC()
			line.CohortFrozenAt = &frozenAt
		}
	}
	return encoder.Encode(line)
}

func (service *InferencePredictionsService) writePredictionsJSONLBatch(
	ctx context.Context,
	query predictionsQuery,
	exams []repositoryTypes.PredictionExamRow,
	options types.PredictionsJSONLOptions,
	encoder *json.Encoder,
	summary *types.PredictionsExportSummary,
	allowModelName func(string) bool,
	modelID func(string, string) string,
) error {
	if len(exams) == 0 {
		return nil
	}
	tenantID := query.exams.TenantID
	uids := make([]string, 0, len(exams))
	byUID := make(map[string]repositoryTypes.PredictionExamRow, len(exams))
	for _, exam := range exams {
		uids = append(uids, exam.StudyInstanceUID)
		byUID[exam.StudyInstanceUID] = exam
	}
	rows, err := service.Repository.ListPredictionExecutions(ctx, repositoryTypes.ListPredictionExecutions{
		TenantID: tenantID, StudyInstanceUIDs: uids, ModelName: query.exams.ModelName,
		LaunchedBy: query.lineScope, RequestedByUserID: query.lineUserID, RunsCreatedBefore: query.runsCreatedBefore,
	})
	if err != nil {
		return err
	}
	grouped := make(map[string][]*repositoryTypes.PredictionExecutionRow, len(exams))
	selected := make([]*repositoryTypes.PredictionExecutionRow, 0, len(rows))
	remaining := MaximumPredictionsJSONLRows - summary.Rows
	for _, uid := range uids {
		for index := range rows {
			row := &rows[index]
			if row.StudyInstanceUID != uid || (allowModelName != nil && !allowModelName(row.ModelName)) {
				continue
			}
			// A run on a part of an exam is no line of a research file: the
			// file is read without the page that marks it provisional, and
			// the run on the whole exam is the model's reading.
			// One that was never sent read nothing: its line says so.
			if coverage := entity.RecordedExamCoverage(row.RunID, row.ExamCoverage); coverage.IsProvisional() &&
				(entity.IsPartialExamRunID(row.RunID) || !coverage.IsUnknown() || !neverSent(row.Status, row.StudyServiceJobID)) {
				continue
			}
			if len(selected) >= remaining {
				summary.Truncated = true
				break
			}
			grouped[uid] = append(grouped[uid], row)
			selected = append(selected, row)
		}
	}
	jobs := service.exportJobData(ctx, tenantID, selected, options, query.stalledBefore)
	// Keep the page order: most recent exam first, newest run first within it.
	for _, uid := range uids {
		exam := byUID[uid]
		for _, row := range grouped[uid] {
			execution := buildPredictionExecution(row, query.userID, nil, query.stalledBefore)
			line := service.predictionJSONLLine(tenantID, exam, row, execution, jobs[row.ExecutionID], options, modelID)
			if err := encoder.Encode(line); err != nil {
				return err
			}
			summary.Rows++
		}
	}
	return nil
}

func (service *InferencePredictionsService) predictionJSONLLine(
	tenantID string,
	exam repositoryTypes.PredictionExamRow,
	row *repositoryTypes.PredictionExecutionRow,
	execution types.PredictionExecution,
	job exportJobData,
	options types.PredictionsJSONLOptions,
	modelID func(string, string) string,
) types.PredictionJSONLLine {
	key := service.ExportPseudonymKey
	modality := execution.Modality
	if trimmedPointerValue(modality) == "" {
		modality = exam.ModalitiesInStudy
	}
	line := types.PredictionJSONLLine{
		Record:             "prediction",
		PatientPseudonym:   optionalExportPseudonym(key, tenantID, exportKindPatient, exam.PatientID),
		StudyPseudonym:     ExportPseudonym(key, tenantID, exportKindStudy, exam.StudyInstanceUID),
		AccessionPseudonym: optionalExportPseudonym(key, tenantID, exportKindAccession, exam.AccessionNumber),
		RunPseudonym:       ExportPseudonym(key, tenantID, exportKindRun, execution.RunID),
		ExecutionPseudonym: ExportPseudonym(key, tenantID, exportKindExecution, execution.ExecutionID),
		Modality:           modality,
		ExamDate:           exportExamDate(exam.StudyDate),
		ModelName:          execution.ModelName,
		ModelVersion:       execution.ModelVersion,
		ModelID:            optionalString(strings.TrimSpace(modelID(execution.ModelName, trimmedPointerValue(execution.ModelVersion)))),
		RunLabels:          job.labels,
		RunPhase:           types.DefaultRunPhase,
		EffectiveRunPhase:  optionalString(job.effectivePhase),
		Status:             string(execution.State),
		RunOutcome:         execution.RunOutcome,
		Trigger:            exportTrigger(execution.Trigger),
		TriggerDetail:      string(execution.Trigger),
		RunNumber:          execution.RunNumber,
		CreatedAt:          execution.CreatedAt.UTC(),
		StartedAt:          execution.StartedAt,
		CompletedAt:        execution.CompletedAt,
		DurationSeconds:    execution.DurationSeconds,
		Result:             job.result,
		ResultStatus:       job.resultStatus,
	}
	if row.SkipReasonCode != nil {
		code := string(*row.SkipReasonCode)
		line.SkipReasonCode = &code
	}
	if line.Result == nil {
		line.Result = json.RawMessage("null")
	}
	switch {
	case !options.IncludeResults:
		line.ResultStatus = types.PredictionResultNotRequested
	case execution.State != types.PredictionStateCompleted:
		line.ResultStatus = types.PredictionResultNotCompleted
	case line.ResultStatus == "":
		line.ResultStatus = types.PredictionResultUnavailable
	}
	return line
}

// exportJobData reads, with bounded concurrency, the run labels of every
// execution that reached study-service and, when asked, the stored result of
// every completed one. A failed call leaves the labels or result null.
func (service *InferencePredictionsService) exportJobData(
	ctx context.Context,
	tenantID string,
	rows []*repositoryTypes.PredictionExecutionRow,
	options types.PredictionsJSONLOptions,
	stalledBefore time.Time,
) map[string]exportJobData {
	out := make(map[string]exportJobData, len(rows))
	if service.ExportResults == nil && service.ExportLabels == nil {
		return out
	}
	var mutex sync.Mutex
	tasks := make(chan *repositoryTypes.PredictionExecutionRow)
	var workers sync.WaitGroup
	for worker := 0; worker < predictionsJSONLWorkers; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for row := range tasks {
				data := service.readExportJob(ctx, tenantID, row, options, stalledBefore)
				mutex.Lock()
				out[row.ExecutionID] = data
				mutex.Unlock()
			}
		}()
	}
	for _, row := range rows {
		if trimmedPointerValue(row.StudyServiceJobID) == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		tasks <- row
	}
	close(tasks)
	workers.Wait()
	return out
}

func (service *InferencePredictionsService) readExportJob(
	ctx context.Context,
	tenantID string,
	row *repositoryTypes.PredictionExecutionRow,
	options types.PredictionsJSONLOptions,
	stalledBefore time.Time,
) exportJobData {
	jobID := strings.TrimSpace(trimmedPointerValue(row.StudyServiceJobID))
	var data exportJobData
	if service.ExportLabels != nil {
		callCtx, cancel := context.WithTimeout(ctx, predictionsJSONLCallTimeout)
		labels, found, err := service.ExportLabels.GetJobLabels(callCtx, tenantID, jobID)
		cancel()
		if err == nil && found && strings.TrimSpace(labels.JobID) == jobID &&
			strings.TrimSpace(labels.StudyInstanceUID) == strings.TrimSpace(row.StudyInstanceUID) {
			data.labels = exportLabelCodes(labels.Labels)
			data.effectivePhase = strings.TrimSpace(labels.RunPhase)
		}
	}
	if !options.IncludeResults || service.ExportResults == nil ||
		predictionExecutionState(row, stalledBefore) != types.PredictionStateCompleted {
		return data
	}
	callCtx, cancel := context.WithTimeout(ctx, predictionsJSONLCallTimeout)
	job, found, err := service.ExportResults.GetJobResultByID(callCtx, tenantID, jobID)
	cancel()
	if err == nil && found && strings.TrimSpace(job.JobID) == jobID && trimmedPointerValue(job.TenantID) == tenantID {
		if phase, consistent := job.Phase(); consistent && job.EffectiveRunPhase != "" {
			data.effectivePhase = phase
		}
	}
	if data.effectivePhase != "" && data.effectivePhase != types.DefaultRunPhase {
		data.resultStatus = types.PredictionResultOtherPhase
		return data
	}
	if err != nil || !found || !exportJobMatches(job.StudyServiceJob, tenantID, jobID, row) ||
		len(bytes.TrimSpace(job.ResultJSON)) == 0 {
		data.resultStatus = types.PredictionResultUnavailable
		return data
	}
	result, ok := exportResultFields(job.ResultJSON)
	if ok {
		result, ok = pseudonymiseResultUIDs(result, service.ExportPseudonymKey, tenantID)
	}
	if !ok {
		data.resultStatus = types.PredictionResultUnrecognized
		return data
	}
	data.result, data.resultStatus = result, types.PredictionResultIncluded
	return data
}

// exportModelIDResolver loads the tenant's model directory once per export.
func (service *InferencePredictionsService) exportModelIDResolver(ctx context.Context, tenantID string) func(string, string) string {
	if service.ExportModelIDs != nil {
		if resolve := service.ExportModelIDs.ModelIDResolver(ctx, tenantID); resolve != nil {
			return resolve
		}
	}
	return func(string, string) string { return "" }
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

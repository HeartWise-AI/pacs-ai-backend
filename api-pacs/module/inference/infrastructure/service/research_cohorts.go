package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	apiError "api-pacs/internal/errors"
	"api-pacs/internal/medlog"
	"api-pacs/module/inference/domain/repository"
	repositoryTypes "api-pacs/module/inference/infrastructure/repository/types"
	"api-pacs/module/inference/infrastructure/service/types"
)

const (
	maximumResearchCohortName        = 120
	maximumResearchCohortDescription = 1000
	// MaximumResearchCohortStudies bounds an explicit study list; it is the
	// JSON Lines export's exam bound, so a whole list fits in one export.
	MaximumResearchCohortStudies  = MaximumPredictionsJSONLExams
	maximumStudyInstanceUIDLength = 64
	// researchCohortLiveVersion selects the live definition of a cohort.
	researchCohortLiveVersion = "live"
)

var researchCohortIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// ResearchCohortLog writes cohort changes in the AI usage log (MedLog) with
// exec: the transaction of the change, so both are kept or neither is.
type ResearchCohortLog interface {
	LogCohortIn(ctx context.Context, exec sqlx.ExecerContext, tenantID string, event medlog.CohortEvent, at time.Time) error
}

// ResearchCohortService stores research cohorts (saved exam selections of
// a tenant) and exports their AI outputs with the AI Predictions JSON Lines
// writer: same pseudonyms, result filtering, bounds and MedLog logging.
// Every method needs research.cohorts and is scoped to the caller's tenant.
type ResearchCohortService struct {
	Repository  repository.ResearchCohortRepositoryInterface
	Predictions *InferencePredictionsService
	// Log records create, freeze and delete in the change's transaction.
	// Fail closed: without it, or when the event cannot be written, the
	// change is refused or rolled back (COHORT_AUDIT_UNAVAILABLE).
	Log ResearchCohortLog
	Now func() time.Time
}

func (service *ResearchCohortService) now() time.Time {
	if service.Now != nil {
		return service.Now()
	}
	return time.Now()
}

func authorizeResearchCohorts(actor types.ResearchCohortActor) error {
	if strings.TrimSpace(actor.TenantID) == "" || strings.TrimSpace(actor.UserID) == "" {
		return errors.New(apiError.UnauthorizedAccess)
	}
	if !actor.CanUseCohorts {
		return errors.New(apiError.ForbiddenAccess)
	}
	return nil
}

func validResearchCohortID(id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !researchCohortIDPattern.MatchString(id) {
		return "", errors.New(apiError.MissingRecord)
	}
	return id, nil
}

func cleanCohortText(value string, maximum int, required bool) (string, bool) {
	value = strings.TrimSpace(value)
	if (required && value == "") || utf8.RuneCountInString(value) > maximum || !utf8.ValidString(value) {
		return "", false
	}
	for _, r := range value {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return "", false
		}
	}
	return value, true
}

// normalizeCohortStudies trims, checks and de-duplicates (first wins) a
// study list. Every entry must be a DICOM UID.
func normalizeCohortStudies(uids []string) ([]string, bool) {
	if len(uids) == 0 || len(uids) > MaximumResearchCohortStudies {
		return nil, false
	}
	seen := make(map[string]bool, len(uids))
	out := make([]string, 0, len(uids))
	for _, uid := range uids {
		uid = strings.TrimSpace(uid)
		if len(uid) > maximumStudyInstanceUIDLength || !exportDICOMUID.MatchString(uid) {
			return nil, false
		}
		if !seen[uid] {
			seen[uid] = true
			out = append(out, uid)
		}
	}
	return out, true
}

// normalizeCohortFilters checks the filters the way the export does and
// returns them in stored form.
func normalizeCohortFilters(actor types.ResearchCohortActor, filters types.ResearchCohortFilters) (types.ResearchCohortFilters, error) {
	filters.View = strings.TrimSpace(filters.View)
	if filters.View == "" {
		filters.View = string(types.PredictionsViewAll)
	}
	if filters.View != string(types.PredictionsViewAll) && filters.View != string(types.PredictionsViewAutomatic) {
		return filters, errors.New(apiError.InvalidPayload)
	}
	filters.Model = strings.TrimSpace(filters.Model)
	filters.Status = strings.TrimSpace(filters.Status)
	if filters.Status == "any" {
		filters.Status = ""
	}
	filters.Modality = strings.ToUpper(strings.TrimSpace(filters.Modality))
	if filters.From != nil {
		from := filters.From.UTC()
		filters.From = &from
	}
	if filters.To != nil {
		to := filters.To.UTC()
		filters.To = &to
	}
	if _, err := buildPredictionsQuery(cohortListPredictions(actor, filters), predictionsExportBatch, time.Time{}); err != nil {
		if err.Error() == apiError.ForbiddenAccess {
			return filters, errors.New(apiError.InvalidPayload)
		}
		return filters, err
	}
	return filters, nil
}

// cohortListPredictions is the export selection of a cohort's filters. A
// research.cohorts holder exports the tenant's exams like the "all" view.
func cohortListPredictions(actor types.ResearchCohortActor, filters types.ResearchCohortFilters) types.ListPredictions {
	return types.ListPredictions{
		TenantID: actor.TenantID, UserID: actor.UserID, Role: actor.Role, CanViewAll: true,
		View: types.PredictionsView(filters.View), Model: filters.Model, Status: filters.Status,
		Modality: filters.Modality, From: filters.From, To: filters.To,
		Limit: predictionsExportBatch, AllowModelName: actor.AllowModelName,
	}
}

func cohortFilterMap(filters *types.ResearchCohortFilters) map[string]string {
	if filters == nil {
		return nil
	}
	out := map[string]string{"view": filters.View, "model": filters.Model, "status": filters.Status, "modality": filters.Modality}
	if filters.From != nil {
		out["from"] = filters.From.UTC().Format(time.RFC3339)
	}
	if filters.To != nil {
		out["to"] = filters.To.UTC().Format(time.RFC3339)
	}
	return out
}

func decodeCohortFilters(row repositoryTypes.ResearchCohortRow) (*types.ResearchCohortFilters, error) {
	if row.Kind != repositoryTypes.ResearchCohortKindFilters {
		return nil, nil
	}
	var filters types.ResearchCohortFilters
	if err := json.Unmarshal(row.FiltersJSON, &filters); err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	return &filters, nil
}

func decodeCohortStudies(raw []byte) ([]string, error) {
	studies := []string{}
	if len(raw) == 0 {
		return studies, nil
	}
	if err := json.Unmarshal(raw, &studies); err != nil {
		return nil, errors.New(apiError.DatabaseError)
	}
	return studies, nil
}

func researchCohortView(row repositoryTypes.ResearchCohortRow) (types.ResearchCohort, error) {
	filters, err := decodeCohortFilters(row)
	if err != nil {
		return types.ResearchCohort{}, err
	}
	return types.ResearchCohort{
		ID: row.ID, Name: row.Name, Description: row.Description, Kind: row.Kind, Filters: filters,
		StudyCount: row.StudyCount, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt.UTC(),
		LatestVersion: row.LatestVersion, LatestFrozenAt: row.LatestFrozen,
	}, nil
}

// cohortAudit returns the MedLog write of a cohort change, run by the
// repository inside the change's transaction. The cohort ID (create) and the
// version (freeze) are known only there.
func (service *ResearchCohortService) cohortAudit(actor types.ResearchCohortActor, event medlog.CohortEvent) (repositoryTypes.ResearchCohortAudit, error) {
	if service.Log == nil {
		log.Printf("[research cohorts] MedLog is not configured: cohort change %s refused", event.Action)
		return nil, errors.New(apiError.CohortAuditUnavailable)
	}
	return func(ctx context.Context, exec sqlx.ExecerContext, cohortID string, version int) error {
		event.UserID, event.CohortID = actor.UserID, cohortID
		if event.Action == medlog.CohortFrozen {
			event.Version = version
		}
		if err := service.Log.LogCohortIn(ctx, exec, actor.TenantID, event, service.now()); err != nil {
			log.Printf("[research cohorts] cohort %s %s rolled back: cannot log it in MedLog: %v", cohortID, event.Action, err)
			return errors.New(apiError.CohortAuditUnavailable)
		}
		return nil
	}, nil
}

// CreateResearchCohort stores a cohort of the caller's tenant.
func (service *ResearchCohortService) CreateResearchCohort(ctx context.Context, data types.CreateResearchCohort) (types.ResearchCohort, error) {
	if err := authorizeResearchCohorts(data.Actor); err != nil {
		return types.ResearchCohort{}, err
	}
	name, okName := cleanCohortText(data.Name, maximumResearchCohortName, true)
	description, okDescription := cleanCohortText(data.Description, maximumResearchCohortDescription, false)
	if !okName || !okDescription || (data.Filters == nil) == (len(data.StudyInstanceUIDs) == 0) {
		return types.ResearchCohort{}, errors.New(apiError.InvalidPayload)
	}
	insert := repositoryTypes.CreateResearchCohort{
		TenantID: data.Actor.TenantID, Name: name, Description: description, CreatedBy: data.Actor.UserID,
		FiltersJSON: "{}", StudiesJSON: "[]",
	}
	event := medlog.CohortEvent{Action: medlog.CohortCreated}
	if data.Filters != nil {
		filters, err := normalizeCohortFilters(data.Actor, *data.Filters)
		if err != nil {
			return types.ResearchCohort{}, err
		}
		encoded, _ := json.Marshal(filters)
		insert.Kind, insert.FiltersJSON = repositoryTypes.ResearchCohortKindFilters, string(encoded)
		event.Filters = cohortFilterMap(&filters)
	} else {
		studies, ok := normalizeCohortStudies(data.StudyInstanceUIDs)
		if !ok {
			return types.ResearchCohort{}, errors.New(apiError.InvalidPayload)
		}
		encoded, _ := json.Marshal(studies)
		insert.Kind, insert.StudiesJSON = repositoryTypes.ResearchCohortKindStudies, string(encoded)
		event.StudyCount = len(studies)
	}
	event.Kind = insert.Kind
	audit, err := service.cohortAudit(data.Actor, event)
	if err != nil {
		return types.ResearchCohort{}, err
	}
	row, err := service.Repository.CreateResearchCohort(ctx, insert, audit)
	if err != nil {
		return types.ResearchCohort{}, err
	}
	return researchCohortView(row)
}

// ListResearchCohorts returns the cohorts of the caller's tenant.
func (service *ResearchCohortService) ListResearchCohorts(ctx context.Context, actor types.ResearchCohortActor) ([]types.ResearchCohort, error) {
	if err := authorizeResearchCohorts(actor); err != nil {
		return nil, err
	}
	rows, err := service.Repository.ListResearchCohorts(ctx, actor.TenantID)
	if err != nil {
		return nil, err
	}
	cohorts := make([]types.ResearchCohort, 0, len(rows))
	for _, row := range rows {
		cohort, err := researchCohortView(row)
		if err != nil {
			return nil, err
		}
		cohorts = append(cohorts, cohort)
	}
	return cohorts, nil
}

func (service *ResearchCohortService) cohortRow(ctx context.Context, data types.ResearchCohortRequest) (repositoryTypes.ResearchCohortRow, error) {
	if err := authorizeResearchCohorts(data.Actor); err != nil {
		return repositoryTypes.ResearchCohortRow{}, err
	}
	id, err := validResearchCohortID(data.CohortID)
	if err != nil {
		return repositoryTypes.ResearchCohortRow{}, err
	}
	return service.Repository.GetResearchCohort(ctx, data.Actor.TenantID, id)
}

// GetResearchCohort returns one cohort and its frozen versions.
func (service *ResearchCohortService) GetResearchCohort(ctx context.Context, data types.ResearchCohortRequest) (types.ResearchCohort, error) {
	row, err := service.cohortRow(ctx, data)
	if err != nil {
		return types.ResearchCohort{}, err
	}
	cohort, err := researchCohortView(row)
	if err != nil {
		return types.ResearchCohort{}, err
	}
	snapshots, err := service.Repository.ListResearchCohortSnapshots(ctx, data.Actor.TenantID, row.ID)
	if err != nil {
		return types.ResearchCohort{}, err
	}
	cohort.Snapshots = make([]types.ResearchCohortSnapshot, 0, len(snapshots))
	for _, snapshot := range snapshots {
		cohort.Snapshots = append(cohort.Snapshots, researchCohortSnapshotView(snapshot))
	}
	return cohort, nil
}

func researchCohortSnapshotView(row repositoryTypes.ResearchCohortSnapshotRow) types.ResearchCohortSnapshot {
	return types.ResearchCohortSnapshot{
		Version: row.Version, StudyCount: row.StudyCount, Truncated: row.Truncated,
		FrozenBy: row.FrozenBy, FrozenAt: row.FrozenAt.UTC(),
	}
}

// DeleteResearchCohort deletes a cohort and its frozen versions. Only its
// creator or a workspace administrator may delete it.
func (service *ResearchCohortService) DeleteResearchCohort(ctx context.Context, data types.ResearchCohortRequest) error {
	row, err := service.cohortRow(ctx, data)
	if err != nil {
		return err
	}
	if row.CreatedBy != data.Actor.UserID && !IsWorkspaceAdministrator(data.Actor.Role) {
		return errors.New(apiError.ForbiddenAccess)
	}
	audit, err := service.cohortAudit(data.Actor, medlog.CohortEvent{Kind: row.Kind, Action: medlog.CohortDeleted, StudyCount: row.StudyCount})
	if err != nil {
		return err
	}
	return service.Repository.DeleteResearchCohort(ctx, data.Actor.TenantID, row.ID, audit)
}

// resolveCohortStudies returns the exams a cohort's live definition selects
// now, most recent activity first, at most MaximumPredictionsJSONLExams, and
// whether more matched.
func (service *ResearchCohortService) resolveCohortStudies(ctx context.Context, actor types.ResearchCohortActor, row repositoryTypes.ResearchCohortRow) ([]string, bool, error) {
	filters := types.ResearchCohortFilters{View: string(types.PredictionsViewAll)}
	var listed []string
	if row.Kind == repositoryTypes.ResearchCohortKindFilters {
		stored, err := decodeCohortFilters(row)
		if err != nil {
			return nil, false, err
		}
		filters = *stored
	} else {
		studies, err := decodeCohortStudies(row.StudiesJSON)
		if err != nil {
			return nil, false, err
		}
		listed = studies
	}
	query, err := service.Predictions.predictionsQuery(ctx, cohortListPredictions(actor, filters), predictionsExportBatch)
	if err != nil {
		return nil, false, err
	}
	if row.Kind == repositoryTypes.ResearchCohortKindStudies {
		query.exams.RestrictToStudies, query.exams.StudyInstanceUIDs = true, listed
	}
	query.exams.LeaveOutProvisional = true
	studies := []string{}
	for {
		page, err := service.Predictions.Repository.ListPredictionExams(ctx, query.exams)
		if err != nil {
			return nil, false, err
		}
		for _, exam := range page.Exams {
			if len(studies) >= MaximumPredictionsJSONLExams {
				return studies, true, nil
			}
			studies = append(studies, exam.StudyInstanceUID)
		}
		if len(page.Exams) < query.exams.Limit || query.exams.Offset+len(page.Exams) >= page.Total {
			return studies, false, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		query.exams.Offset += query.exams.Limit
	}
}

// FreezeResearchCohort stores the exams the cohort selects now as its next
// version, so later exports of that version are reproducible.
func (service *ResearchCohortService) FreezeResearchCohort(ctx context.Context, data types.ResearchCohortRequest) (types.ResearchCohortSnapshot, error) {
	row, err := service.cohortRow(ctx, data)
	if err != nil {
		return types.ResearchCohortSnapshot{}, err
	}
	if service.Log == nil {
		return types.ResearchCohortSnapshot{}, errors.New(apiError.CohortAuditUnavailable)
	}
	studies, truncated, err := service.resolveCohortStudies(ctx, data.Actor, row)
	if err != nil {
		return types.ResearchCohortSnapshot{}, err
	}
	filters, _ := decodeCohortFilters(row)
	audit, err := service.cohortAudit(data.Actor, medlog.CohortEvent{
		Kind: row.Kind, Action: medlog.CohortFrozen, StudyCount: len(studies), Truncated: truncated,
		Filters: cohortFilterMap(filters),
	})
	if err != nil {
		return types.ResearchCohortSnapshot{}, err
	}
	encoded, _ := json.Marshal(studies)
	snapshot, err := service.Repository.CreateResearchCohortSnapshot(ctx, repositoryTypes.CreateResearchCohortSnapshot{
		TenantID: data.Actor.TenantID, CohortID: row.ID, StudiesJSON: string(encoded), StudyCount: len(studies),
		Truncated: truncated, FrozenBy: data.Actor.UserID, FrozenAt: service.now().UTC().Truncate(time.Microsecond),
	}, audit)
	if err != nil {
		return types.ResearchCohortSnapshot{}, err
	}
	return researchCohortSnapshotView(snapshot), nil
}

// ExportResearchCohortJSONL writes the JSON Lines export of a cohort: the
// live definition (filters, or the listed studies) or a frozen version (its
// exams and the runs created up to the freeze). Refusals happen before
// start is called.
func (service *ResearchCohortService) ExportResearchCohortJSONL(
	ctx context.Context,
	data types.ExportResearchCohort,
	start func(truncated bool) io.Writer,
) (types.PredictionsExportSummary, error) {
	row, err := service.cohortRow(ctx, types.ResearchCohortRequest{Actor: data.Actor, CohortID: data.CohortID})
	if err != nil {
		return types.PredictionsExportSummary{}, err
	}
	version := strings.TrimSpace(data.Version)
	frozen := 0
	switch {
	case version == "" && row.LatestVersion > 0:
		frozen = 0 // the latest version, read below
	case version == "" || version == researchCohortLiveVersion:
		frozen = -1
	default:
		number, err := strconv.Atoi(version)
		if err != nil || number <= 0 {
			return types.PredictionsExportSummary{}, errors.New(apiError.InvalidPayload)
		}
		frozen = number
	}

	filters := types.ResearchCohortFilters{View: string(types.PredictionsViewAll)}
	stored, err := decodeCohortFilters(row)
	if err != nil {
		return types.PredictionsExportSummary{}, err
	}
	if stored != nil {
		filters = *stored
	}
	scope := &jsonlCohortScope{id: row.ID, kind: row.Kind}
	if frozen >= 0 {
		snapshot, err := service.Repository.GetResearchCohortSnapshot(ctx, data.Actor.TenantID, row.ID, frozen)
		if err != nil {
			return types.PredictionsExportSummary{}, err
		}
		studies, err := decodeCohortStudies(snapshot.StudiesJSON)
		if err != nil {
			return types.PredictionsExportSummary{}, err
		}
		frozenAt := snapshot.FrozenAt.UTC()
		scope.version, scope.frozenAt, scope.restrict, scope.studies = snapshot.Version, &frozenAt, true, studies
		// The membership is fixed: only the model filter still selects lines.
		filters = types.ResearchCohortFilters{View: string(types.PredictionsViewAll), Model: filters.Model}
	} else if row.Kind == repositoryTypes.ResearchCohortKindStudies {
		studies, err := decodeCohortStudies(row.StudiesJSON)
		if err != nil {
			return types.PredictionsExportSummary{}, err
		}
		scope.restrict, scope.studies = true, studies
	}
	return service.Predictions.exportPredictionsJSONL(ctx, cohortListPredictions(data.Actor, filters), data.Options, start, scope)
}

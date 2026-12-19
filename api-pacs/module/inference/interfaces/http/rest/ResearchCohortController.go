package rest

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/inference/application"
	serviceTypes "api-pacs/module/inference/infrastructure/service/types"
)

// maxResearchCohortBody bounds a cohort definition (1000 UIDs fit in ~70 KB).
const maxResearchCohortBody = 256 << 10

// ResearchCohortController serves /v1/inference/research/cohorts. The tenant,
// user, role and permissions always come from the authenticated session.
type ResearchCohortController struct {
	application.ResearchCohortServiceInterface
	// Now is used for the export file name; time.Now when nil.
	Now func() time.Time
}

// researchCohortActor reads the caller from the session. ok is false when
// the session has no tenant or user.
func researchCohortActor(r *http.Request) (serviceTypes.ResearchCohortActor, bool, error) {
	identity, ok := predictionsRequestIdentity(r)
	if !ok {
		return serviceTypes.ResearchCohortActor{}, false, nil
	}
	access, err := accessctx.Get(r.Context())
	if err != nil {
		return serviceTypes.ResearchCohortActor{}, true, err
	}
	actor := serviceTypes.ResearchCohortActor{
		TenantID: identity.tenantID, UserID: identity.userID, Role: identity.role,
		CanUseCohorts: access.Has(accessEntity.PermResearchCohorts),
	}
	if !access.Unrestricted() {
		actor.AllowModelName = access.AllowsModelName
	}
	return actor, true, nil
}

func writeResearchCohortError(w http.ResponseWriter, errorCode string) {
	status, message := http.StatusInternalServerError, "Please contact technical support."
	switch errorCode {
	case apiError.InvalidPayload, apiError.InvalidRequestPayload:
		status, message = http.StatusBadRequest, "Invalid research cohort request."
	case apiError.UnauthorizedAccess:
		status, message = http.StatusUnauthorized, "Authentication is required."
	case apiError.ForbiddenAccess:
		status, message = http.StatusForbidden, "This needs the research.cohorts permission (and, to delete, being the cohort's creator or a workspace administrator)."
	case apiError.MissingRecord:
		status, message = http.StatusNotFound, "Research cohort not found."
	case apiError.DuplicateRecord:
		status, message = http.StatusConflict, "The cohort was frozen at the same time by another request. Try again."
	case apiError.AccessUnavailable:
		status, message = http.StatusServiceUnavailable, "Access verification is temporarily unavailable."
	case apiError.DatabaseError:
		message = "Database error."
	case apiError.HystrixTimeout:
		status, message = http.StatusServiceUnavailable, "Research cohorts are temporarily unavailable."
	case apiError.ExportPseudonymKeyMissing:
		status, message = http.StatusServiceUnavailable,
			"The JSON Lines export is disabled: the server has no pseudonymisation key (PACS_AI_EXPORT_PSEUDONYM_KEY)."
	case apiError.CohortAuditUnavailable:
		status, message = http.StatusServiceUnavailable,
			"The change cannot be logged in the AI usage log right now, so it was not made."
	case apiError.ExportAuditUnavailable:
		status, message = http.StatusServiceUnavailable,
			"The export cannot be logged in the AI usage log right now, so it was not started."
	default:
		errorCode = apiError.ServerError
	}
	response := viewmodels.HTTPResponseVM{Status: status, Success: false, Message: message, ErrorCode: errorCode}
	response.JSON(w)
}

// requireResearchCohortActor writes the refusal and returns false when the
// caller is not authenticated or access cannot be read.
func requireResearchCohortActor(w http.ResponseWriter, r *http.Request) (serviceTypes.ResearchCohortActor, bool) {
	w.Header().Set("Cache-Control", "no-store")
	actor, ok, err := researchCohortActor(r)
	switch {
	case !ok:
		writeResearchCohortError(w, apiError.UnauthorizedAccess)
		return actor, false
	case err != nil:
		writeResearchCohortError(w, apiError.AccessUnavailable)
		return actor, false
	}
	return actor, true
}

type createResearchCohortBody struct {
	Name              string                              `json:"name"`
	Description       string                              `json:"description"`
	Filters           *serviceTypes.ResearchCohortFilters `json:"filters"`
	StudyInstanceUIDs []string                            `json:"studyInstanceUIDs"`
}

// CreateResearchCohort handles POST /v1/inference/research/cohorts with
// {"name","description", and "filters" or "studyInstanceUIDs"}.
func (controller *ResearchCohortController) CreateResearchCohort(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireResearchCohortActor(w, r)
	if !ok {
		return
	}
	var body createResearchCohortBody
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxResearchCohortBody))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		writeResearchCohortError(w, apiError.InvalidPayload)
		return
	}
	cohort, err := controller.ResearchCohortServiceInterface.CreateResearchCohort(r.Context(), serviceTypes.CreateResearchCohort{
		Actor: actor, Name: body.Name, Description: body.Description,
		Filters: body.Filters, StudyInstanceUIDs: body.StudyInstanceUIDs,
	})
	if err != nil {
		writeResearchCohortError(w, err.Error())
		return
	}
	response := viewmodels.HTTPResponseVM{Status: http.StatusCreated, Success: true, Message: "Research cohort created.", Data: cohort}
	response.JSON(w)
}

// ListResearchCohorts handles GET /v1/inference/research/cohorts.
func (controller *ResearchCohortController) ListResearchCohorts(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireResearchCohortActor(w, r)
	if !ok {
		return
	}
	cohorts, err := controller.ResearchCohortServiceInterface.ListResearchCohorts(r.Context(), actor)
	if err != nil {
		writeResearchCohortError(w, err.Error())
		return
	}
	response := viewmodels.HTTPResponseVM{Status: http.StatusOK, Success: true, Message: "Research cohorts.", Data: cohorts}
	response.JSON(w)
}

func researchCohortRequest(r *http.Request, actor serviceTypes.ResearchCohortActor) serviceTypes.ResearchCohortRequest {
	return serviceTypes.ResearchCohortRequest{Actor: actor, CohortID: chi.URLParam(r, "cohortId")}
}

// GetResearchCohort handles GET /v1/inference/research/cohorts/{cohortId}.
func (controller *ResearchCohortController) GetResearchCohort(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireResearchCohortActor(w, r)
	if !ok {
		return
	}
	cohort, err := controller.ResearchCohortServiceInterface.GetResearchCohort(r.Context(), researchCohortRequest(r, actor))
	if err != nil {
		writeResearchCohortError(w, err.Error())
		return
	}
	response := viewmodels.HTTPResponseVM{Status: http.StatusOK, Success: true, Message: "Research cohort.", Data: cohort}
	response.JSON(w)
}

// DeleteResearchCohort handles DELETE /v1/inference/research/cohorts/{cohortId}.
func (controller *ResearchCohortController) DeleteResearchCohort(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireResearchCohortActor(w, r)
	if !ok {
		return
	}
	if err := controller.ResearchCohortServiceInterface.DeleteResearchCohort(r.Context(), researchCohortRequest(r, actor)); err != nil {
		writeResearchCohortError(w, err.Error())
		return
	}
	response := viewmodels.HTTPResponseVM{Status: http.StatusOK, Success: true, Message: "Research cohort deleted."}
	response.JSON(w)
}

// FreezeResearchCohort handles POST /v1/inference/research/cohorts/{cohortId}/freeze.
func (controller *ResearchCohortController) FreezeResearchCohort(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireResearchCohortActor(w, r)
	if !ok {
		return
	}
	snapshot, err := controller.ResearchCohortServiceInterface.FreezeResearchCohort(r.Context(), researchCohortRequest(r, actor))
	if err != nil {
		writeResearchCohortError(w, err.Error())
		return
	}
	response := viewmodels.HTTPResponseVM{Status: http.StatusCreated, Success: true, Message: "Research cohort frozen.", Data: snapshot}
	response.JSON(w)
}

// ExportResearchCohortJSONL handles GET
// /v1/inference/research/cohorts/{cohortId}/export.jsonl?version=&results=:
// the AI Predictions JSON Lines export of the cohort, with cohort_id,
// cohort_version and cohort_frozen_at in the summary line.
func (controller *ResearchCohortController) ExportResearchCohortJSONL(w http.ResponseWriter, r *http.Request) {
	actor, ok := requireResearchCohortActor(w, r)
	if !ok {
		return
	}
	options := serviceTypes.PredictionsJSONLOptions{IncludeResults: true}
	values := r.URL.Query()
	if value := strings.TrimSpace(values.Get("results")); value != "" {
		include, err := strconv.ParseBool(value)
		if err != nil {
			writeResearchCohortError(w, apiError.InvalidPayload)
			return
		}
		options.IncludeResults = include
	}
	now := time.Now
	if controller.Now != nil {
		now = controller.Now
	}
	cohortID := chi.URLParam(r, "cohortId")
	started := false
	start := func(truncated bool) io.Writer {
		started = true
		header := w.Header()
		header.Set("Content-Type", "application/x-ndjson; charset=utf-8")
		header.Set("Content-Disposition", `attachment; filename="research-cohort-`+safeCohortFileID(cohortID)+"-"+now().UTC().Format("20060102-150405")+`.jsonl"`)
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Export-Truncated", strconv.FormatBool(truncated))
		header.Set("Access-Control-Expose-Headers", "Content-Disposition, X-Export-Truncated")
		w.WriteHeader(http.StatusOK)
		return w
	}
	summary, err := controller.ResearchCohortServiceInterface.ExportResearchCohortJSONL(r.Context(), serviceTypes.ExportResearchCohort{
		Actor: actor, CohortID: cohortID, Version: values.Get("version"), Options: options,
	}, start)
	if err != nil {
		if !started {
			writeResearchCohortError(w, err.Error())
			return
		}
		if !errors.Is(err, r.Context().Err()) || r.Context().Err() == nil {
			log.Printf("[research cohorts] export stopped after %d rows err=%v", summary.Rows, err)
		}
	}
}

// safeCohortFileID keeps the hex digits and dashes of a cohort ID for the file name.
func safeCohortFileID(id string) string {
	var builder strings.Builder
	for _, r := range strings.ToLower(id) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || r == '-' {
			builder.WriteRune(r)
		}
		if builder.Len() >= 36 {
			break
		}
	}
	return builder.String()
}

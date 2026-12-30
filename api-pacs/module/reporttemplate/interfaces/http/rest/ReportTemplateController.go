// Package rest exposes the report templates (docs/report-templates.md).
package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/reporttemplate/domain/entity"
	"api-pacs/module/reporttemplate/infrastructure/repository"
	"api-pacs/module/reporttemplate/infrastructure/service"
)

const maxBody = 256 << 10

// Templates is the service behind the routes.
type Templates interface {
	List(ctx context.Context, actor service.Actor) ([]entity.Template, error)
	Get(ctx context.Context, actor service.Actor, id string) (entity.Template, error)
	Create(ctx context.Context, actor service.Actor, draft service.Draft) (entity.Template, error)
	Duplicate(ctx context.Context, actor service.Actor, id string, name entity.Text, dotPhrase string) (entity.Template, error)
	Update(ctx context.Context, actor service.Actor, id string, draft service.Draft) (entity.Template, error)
	Share(ctx context.Context, actor service.Actor, id string, shared bool) (entity.Template, error)
	Delete(ctx context.Context, actor service.Actor, id string) error
	Versions(ctx context.Context, actor service.Actor, id string) ([]service.Version, error)
	Library(ctx context.Context, actor service.Actor, modality string) (json.RawMessage, error)
	Resolve(ctx context.Context, actor service.Actor, studyInstanceUID string, ids []string) (json.RawMessage, error)
	Render(ctx context.Context, actor service.Actor, id, studyInstanceUID string, answers map[string]entity.Answer) (entity.Report, error)
	GenerateAIField(ctx context.Context, actor service.Actor, id, fieldID string, ask service.AIFieldAsk) (service.AIFieldResult, error)
}

// ReportTemplateController serves /v1/report-templates and the report elements.
type ReportTemplateController struct{ Templates Templates }

func actorOf(r *http.Request) (service.Actor, error) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	userID, _ := r.Context().Value(iamTypes.UserIDCtx).(string)
	actor := service.Actor{TenantID: strings.TrimSpace(tenantID), UserID: strings.TrimSpace(userID)}
	if actor.TenantID == "" || actor.UserID == "" {
		return actor, errors.New(apiError.UnauthorizedAccess)
	}
	access, err := accessctx.Get(r.Context())
	if err != nil {
		return actor, errors.New(apiError.AccessUnavailable)
	}
	actor.CanUse = access.Has(accessEntity.PermReportTemplatesUse)
	actor.CanShare = access.Has(accessEntity.PermReportTemplatesShare)
	actor.CanManage = access.Has(accessEntity.PermReportTemplatesManage)
	if !access.Unrestricted() {
		actor.AllowModel, actor.AllowModelName = access.AllowsModel, access.AllowsModelName
	}
	return actor, nil
}

// handle reads the user and, when body is given, the JSON body, then answers
// with what do returns.
func handle(status int, message string, body func() any, do func(r *http.Request, actor service.Actor, body any) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		actor, err := actorOf(r)
		if err != nil {
			writeError(w, err)
			return
		}
		var decoded any
		if body != nil {
			decoded = body()
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(decoded); err != nil {
				writeError(w, errors.New(apiError.InvalidPayload))
				return
			}
		}
		data, err := do(r, actor, decoded)
		if err != nil {
			writeError(w, err)
			return
		}
		response := viewmodels.HTTPResponseVM{Status: status, Success: true, Message: message, Data: data}
		response.JSON(w)
	}
}

func templateID(r *http.Request) string { return strings.TrimSpace(chi.URLParam(r, "templateId")) }

func newDraft() any { return &service.Draft{} }

type duplicateBody struct {
	Name      entity.Text `json:"name"`
	DotPhrase string      `json:"dotPhrase"`
}

type sharingBody struct {
	Shared *bool `json:"shared"`
}

type renderBody struct {
	StudyInstanceUID string                   `json:"studyInstanceUID"`
	Answers          map[string]entity.Answer `json:"answers"`
}

// aiFieldBody names the exam and the language. The request of the field and the
// elements it reads are those stored in the template: a client cannot send them.
// aiFieldBody names the report the field is asked for: its exam, its answers and the
// basis of the field in it (the aiBasis of its sentence).
type aiFieldBody struct {
	StudyInstanceUID string                   `json:"studyInstanceUID"`
	Language         string                   `json:"language"`
	Basis            string                   `json:"basis"`
	Answers          map[string]entity.Answer `json:"answers"`
}

// resolveBody has no models: the server decides which ones the user may see.
type resolveBody struct {
	Elements []string `json:"elements"`
}

// Handlers are the routes of the feature.
type Handlers struct {
	List, Get, Create, Duplicate, Update, Share, Delete, Versions, Render, Library, Resolve, GenerateAIField http.HandlerFunc
}

// Handlers returns the handlers of the routes.
func (controller *ReportTemplateController) Handlers() Handlers {
	templates := controller.Templates
	return Handlers{
		List: handle(http.StatusOK, "Report templates.", nil, func(r *http.Request, actor service.Actor, _ any) (any, error) {
			return templates.List(r.Context(), actor)
		}),
		Get: handle(http.StatusOK, "Report template.", nil, func(r *http.Request, actor service.Actor, _ any) (any, error) {
			return templates.Get(r.Context(), actor, templateID(r))
		}),
		Create: handle(http.StatusCreated, "Report template created.", newDraft, func(r *http.Request, actor service.Actor, body any) (any, error) {
			return templates.Create(r.Context(), actor, *body.(*service.Draft))
		}),
		Duplicate: handle(http.StatusCreated, "Report template duplicated.", func() any { return &duplicateBody{} },
			func(r *http.Request, actor service.Actor, body any) (any, error) {
				copied := body.(*duplicateBody)
				return templates.Duplicate(r.Context(), actor, templateID(r), copied.Name, copied.DotPhrase)
			}),
		Update: handle(http.StatusOK, "Report template saved.", newDraft, func(r *http.Request, actor service.Actor, body any) (any, error) {
			return templates.Update(r.Context(), actor, templateID(r), *body.(*service.Draft))
		}),
		Share: handle(http.StatusOK, "Report template sharing saved.", func() any { return &sharingBody{} },
			func(r *http.Request, actor service.Actor, body any) (any, error) {
				shared := body.(*sharingBody).Shared
				if shared == nil {
					return nil, errors.New(apiError.InvalidPayload)
				}
				return templates.Share(r.Context(), actor, templateID(r), *shared)
			}),
		Delete: handle(http.StatusOK, "Report template deleted.", nil, func(r *http.Request, actor service.Actor, _ any) (any, error) {
			return nil, templates.Delete(r.Context(), actor, templateID(r))
		}),
		Versions: handle(http.StatusOK, "Report template versions.", nil, func(r *http.Request, actor service.Actor, _ any) (any, error) {
			return templates.Versions(r.Context(), actor, templateID(r))
		}),
		Render: handle(http.StatusOK, "Report.", func() any { return &renderBody{} }, func(r *http.Request, actor service.Actor, body any) (any, error) {
			asked := body.(*renderBody)
			return templates.Render(r.Context(), actor, templateID(r), asked.StudyInstanceUID, asked.Answers)
		}),
		GenerateAIField: handle(http.StatusOK, "Report field.", func() any { return &aiFieldBody{} },
			func(r *http.Request, actor service.Actor, body any) (any, error) {
				asked := body.(*aiFieldBody)
				return templates.GenerateAIField(r.Context(), actor, templateID(r), strings.TrimSpace(chi.URLParam(r, "fieldId")),
					service.AIFieldAsk{StudyInstanceUID: asked.StudyInstanceUID, Language: asked.Language, Basis: asked.Basis, Answers: asked.Answers})
			}),
		Library: handle(http.StatusOK, "Report elements.", nil, func(r *http.Request, actor service.Actor, _ any) (any, error) {
			return templates.Library(r.Context(), actor, r.URL.Query().Get("modality"))
		}),
		Resolve: handle(http.StatusOK, "Report elements of the study.", func() any { return &resolveBody{} },
			func(r *http.Request, actor service.Actor, body any) (any, error) {
				return templates.Resolve(r.Context(), actor, chi.URLParam(r, "studyInstanceUID"), body.(*resolveBody).Elements)
			}),
	}
}

func writeError(w http.ResponseWriter, err error) {
	code, status, message := err.Error(), http.StatusInternalServerError, "Please contact technical support."
	var data any
	var refused *entity.InvalidError
	var taken *repository.DotPhraseTakenError
	var unknown *service.UnknownElementError
	switch {
	case errors.As(err, &refused):
		code, status, message, data = apiError.ReportTemplateInvalid, http.StatusUnprocessableEntity, "The report template is not valid.", refused
	case errors.As(err, &taken):
		status, message = http.StatusConflict, "This dot phrase is already used by another template."
		if taken.Name != (entity.Text{}) {
			data = map[string]entity.Text{"usedBy": taken.Name.Filled()}
		}
	case errors.As(err, &unknown):
		status, message, data = http.StatusUnprocessableEntity, "The report element does not exist.", map[string]string{"element": unknown.Element}
	default:
		switch code {
		case apiError.InvalidPayload:
			status, message = http.StatusBadRequest, "Invalid request."
		case apiError.UnauthorizedAccess:
			status, message = http.StatusUnauthorized, "Authentication is required."
		case apiError.ForbiddenAccess:
			status, message = http.StatusForbidden, "Your role does not allow this."
		case apiError.MissingRecord:
			status, message = http.StatusNotFound, "Not found."
		case apiError.ReportTemplateAIShare:
			status, message = http.StatusForbidden, "Sharing a template that holds an AI field, or changing what the AI field of a shared one reads, needs the permission to manage report templates."
		case apiError.ReportTemplateLimit:
			status, message = http.StatusConflict, "You have the most report templates a user can have. Delete one first."
			data = map[string]int{"limit": entity.MaxTemplatesPerUser}
		case apiError.ReportTemplateChanged:
			status, message = http.StatusConflict, "The template was saved elsewhere since you opened it."
		case apiError.AccessUnavailable:
			status, message = http.StatusServiceUnavailable, "Access verification is temporarily unavailable."
		case apiError.ReportElementsUnavailable:
			status, message = http.StatusServiceUnavailable, "The report elements are temporarily unavailable."
		case apiError.ReportTemplateAuditUnavailable:
			status, message = http.StatusServiceUnavailable, "The change cannot be logged right now, so it was not made."
		case apiError.DatabaseError:
			message = "Database error."
		default:
			code = apiError.ServerError
		}
	}
	response := viewmodels.HTTPResponseVM{Status: status, Success: false, Message: message, ErrorCode: code, Data: data}
	response.JSON(w)
}

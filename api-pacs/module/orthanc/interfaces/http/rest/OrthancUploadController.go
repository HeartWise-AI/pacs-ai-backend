package rest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
	orthancService "api-pacs/module/orthanc/infrastructure/service"
)

// UploadModalityChanger changes the exam type of an uploaded study.
type UploadModalityChanger interface {
	ChangeModality(ctx context.Context, tenantID, userID string, viewAll bool, studyInstanceUID, modality string) error
}

// OrthancUploadController lists the studies uploaded through DICOMweb STOW-RS.
type OrthancUploadController struct {
	Uploads  repository.OrthancStudyUploadRepositoryInterface
	Modality UploadModalityChanger
}

// StudyUploadUserVM names the uploader of a study.
type StudyUploadUserVM struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// StudyUploadVM is one uploaded study.
type StudyUploadVM struct {
	StudyInstanceUID string            `json:"studyInstanceUID"`
	UploadedBy       StudyUploadUserVM `json:"uploadedBy"`
	UploadedAt       string            `json:"uploadedAt"`
	ExpiresAt        string            `json:"expiresAt"`
	InstanceCount    int               `json:"instanceCount"`
}

// ListUploads answers the caller's live uploads, or every upload of the
// tenant when the caller holds uploads.view_all.
func (controller *OrthancUploadController) ListUploads(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	userID, _ := r.Context().Value(iamTypes.UserIDCtx).(string)
	if tenantID == "" || userID == "" {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusUnauthorized, Success: false,
			Message: "Unauthorized access.", ErrorCode: apiError.UnauthorizedAccess,
		}
		response.JSON(w)
		return
	}
	access, err := accessctx.Get(r.Context())
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Access verification is temporarily unavailable.", ErrorCode: apiError.AccessUnavailable,
		}
		response.JSON(w)
		return
	}
	if controller.Uploads == nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusInternalServerError, Success: false,
			Message: "Server error.", ErrorCode: apiError.ServerError,
		}
		response.JSON(w)
		return
	}

	owner := userID
	if access.Has(accessEntity.PermUploadsViewAll) {
		owner = ""
	}
	uploads, err := controller.Uploads.ListUploads(r.Context(), tenantID, owner)
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusInternalServerError, Success: false,
			Message: "Cannot list the uploaded studies.", ErrorCode: apiError.DatabaseError,
		}
		response.JSON(w)
		return
	}
	items := make([]StudyUploadVM, 0, len(uploads))
	for _, upload := range uploads {
		items = append(items, StudyUploadVM{
			StudyInstanceUID: upload.StudyInstanceUID,
			UploadedBy:       StudyUploadUserVM{ID: upload.UploadedByUserID, Name: upload.UploadedByName},
			UploadedAt:       upload.UploadedAt.UTC().Format(time.RFC3339),
			ExpiresAt:        upload.ExpiresAt.UTC().Format(time.RFC3339),
			InstanceCount:    upload.InstanceCount,
		})
	}
	response := viewmodels.HTTPResponseVM{
		Status:  http.StatusOK,
		Success: true,
		Message: "Successfully retrieved the uploaded studies.",
		Data:    items,
	}
	response.JSON(w)
}

// ChangeUploadModalityRequest is the body of PUT /uploads/{studyInstanceUID}/modality.
type ChangeUploadModalityRequest struct {
	Modality string `json:"modality"`
}

// ChangeUploadModality sets the exam type (DX, CR, US, XA or OT) of an
// uploaded study: the caller's own, or any of the tenant's with
// uploads.view_all. The study keeps its UID; its instances are replaced.
func (controller *OrthancUploadController) ChangeUploadModality(w http.ResponseWriter, r *http.Request) {
	tenantID, _ := r.Context().Value(iamTypes.TenantIDCtx).(string)
	userID, _ := r.Context().Value(iamTypes.UserIDCtx).(string)
	if tenantID == "" || userID == "" {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusUnauthorized, Success: false,
			Message: "Unauthorized access.", ErrorCode: apiError.UnauthorizedAccess,
		}
		response.JSON(w)
		return
	}
	access, err := accessctx.Get(r.Context())
	if err != nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusServiceUnavailable, Success: false,
			Message: "Access verification is temporarily unavailable.", ErrorCode: apiError.AccessUnavailable,
		}
		response.JSON(w)
		return
	}
	if !access.Has(accessEntity.PermStudiesUpload) {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusForbidden, Success: false,
			Message: "You are not allowed to change uploaded studies.", ErrorCode: apiError.ForbiddenAccess,
		}
		response.JSON(w)
		return
	}
	if controller.Modality == nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusInternalServerError, Success: false,
			Message: "Server error.", ErrorCode: apiError.ServerError,
		}
		response.JSON(w)
		return
	}
	var request ChangeUploadModalityRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&request); err != nil {
		response := viewmodels.HTTPResponseVM{
			Status: http.StatusBadRequest, Success: false,
			Message: "Invalid request payload.", ErrorCode: apiError.InvalidRequestPayload,
		}
		response.JSON(w)
		return
	}
	err = controller.Modality.ChangeModality(r.Context(), tenantID, userID,
		access.Has(accessEntity.PermUploadsViewAll), chi.URLParam(r, "studyInstanceUID"), request.Modality)
	var response viewmodels.HTTPResponseVM
	switch {
	case err == nil:
		response = viewmodels.HTTPResponseVM{
			Status: http.StatusOK, Success: true,
			Message: "The exam type of the uploaded study was changed.",
		}
	case errors.Is(err, orthancService.ErrUploadModalityInvalid):
		response = viewmodels.HTTPResponseVM{
			Status: http.StatusBadRequest, Success: false,
			Message: "Unknown exam type.", ErrorCode: apiError.InvalidPayload,
		}
	case errors.Is(err, orthancService.ErrUploadNotFound):
		response = viewmodels.HTTPResponseVM{
			Status: http.StatusNotFound, Success: false,
			Message: "Uploaded study not found.", ErrorCode: apiError.OrthancError,
		}
	case errors.Is(err, orthancService.ErrUploadNotChangeable):
		response = viewmodels.HTTPResponseVM{
			Status: http.StatusConflict, Success: false,
			Message: "This study cannot be changed: its images are still arriving, or it holds more than the upload.", ErrorCode: apiError.OrthancError,
		}
	default:
		response = viewmodels.HTTPResponseVM{
			Status: http.StatusBadGateway, Success: false,
			Message: "Cannot change the exam type.", ErrorCode: apiError.OrthancError,
		}
	}
	response.JSON(w)
}

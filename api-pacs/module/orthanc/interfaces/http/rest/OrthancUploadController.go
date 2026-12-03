package rest

import (
	"net/http"
	"time"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// OrthancUploadController lists the studies uploaded through DICOMweb STOW-RS.
type OrthancUploadController struct {
	Uploads repository.OrthancStudyUploadRepositoryInterface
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

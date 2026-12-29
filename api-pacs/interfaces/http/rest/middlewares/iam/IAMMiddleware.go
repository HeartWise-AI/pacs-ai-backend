package iam

import (
	"context"
	"crypto/subtle"
	"net/http"
	"os"
	"strings"

	"api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/iam/application"
	"api-pacs/module/iam/domain/entity"
	userApplication "api-pacs/module/user/application"
)

type IAMMiddleware struct {
	application.IAMCommandServiceInterface
	application.IAMQueryServiceInterface
	userApplication.UserQueryServiceInterface
	// AccessResolver resolves custom-role permissions and model access. When
	// nil, access falls back to the session role alone (no custom roles).
	AccessResolver AccessResolver
}

// AccessResolver resolves the effective access of a signed-in user.
type AccessResolver interface {
	Resolve(ctx context.Context, tenantID, userID, role string) (accessEntity.Access, error)
}

// withAccess attaches a lazy access resolver for the authenticated session.
func (middleware *IAMMiddleware) withAccess(ctx context.Context, tenantID, userID, role string) context.Context {
	if middleware.AccessResolver == nil {
		return ctx
	}
	resolver := middleware.AccessResolver
	return accessctx.WithResolver(ctx, func() (accessEntity.Access, error) {
		return resolver.Resolve(ctx, tenantID, userID, role)
	})
}

// WithUser puts a user that another guard authenticated in the context, with
// the same access resolution as a session: the permission guards then apply.
func (middleware *IAMMiddleware) WithUser(ctx context.Context, tenantID, userID, role string) context.Context {
	ctx = context.WithValue(ctx, types.TenantIDCtx, tenantID)
	ctx = context.WithValue(ctx, types.UserIDCtx, userID)
	ctx = context.WithValue(ctx, types.RoleCtx, role)
	return middleware.withAccess(ctx, tenantID, userID, role)
}

// RequirePermission allows the request only when the authenticated user holds
// permission. OWNER and ADMIN hold every permission. Access that cannot be
// resolved is denied with 503 (fail closed). Mount after a token-session guard.
func (middleware *IAMMiddleware) RequirePermission(permission string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			access, err := accessctx.Get(r.Context())
			if err != nil {
				response := viewmodels.HTTPResponseVM{
					Status:    http.StatusServiceUnavailable,
					Success:   false,
					Message:   "Access verification is temporarily unavailable.",
					ErrorCode: apiError.AccessUnavailable,
				}
				response.JSON(w)
				return
			}
			if !access.Has(permission) {
				response := viewmodels.HTTPResponseVM{
					Status:    http.StatusForbidden,
					Success:   false,
					Message:   "Forbidden access.",
					ErrorCode: apiError.ForbiddenAccess,
				}
				response.JSON(w)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// PolicyAcceptanceGuard blocks protected demo functionality until the signed-in
// user has accepted every current required policy. Policy recovery endpoints are
// deliberately mounted outside this middleware.
func (middleware *IAMMiddleware) PolicyAcceptanceGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantID, tenantOK := r.Context().Value(types.TenantIDCtx).(string)
		userID, userOK := r.Context().Value(types.UserIDCtx).(string)
		if !tenantOK || !userOK || tenantID == "" || userID == "" || middleware.UserQueryServiceInterface == nil {
			writePolicyUnavailable(w, apiError.PolicyConfigurationUnavailable)
			return
		}
		status, err := middleware.UserQueryServiceInterface.GetPolicyStatus(r.Context(), tenantID, userID)
		if err != nil {
			writePolicyUnavailable(w, err.Error())
			return
		}
		if status.EnforcementActive && status.AcceptanceRequired {
			response := viewmodels.HTTPResponseVM{
				Status: http.StatusPreconditionRequired, Success: false,
				Message:   "Acceptance of the current Terms and Privacy Policy is required.",
				ErrorCode: apiError.PolicyAcceptanceRequired,
			}
			response.JSON(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func writePolicyUnavailable(w http.ResponseWriter, errorCode string) {
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusServiceUnavailable, Success: false,
		Message: "Policy acceptance verification is temporarily unavailable.", ErrorCode: errorCode,
	}
	response.JSON(w)
}

// FirebaseSuperUserGuard firebase superuser guard middleware
func (middleware *IAMMiddleware) FirebaseSuperUserGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(os.Getenv("FIREBASE_SUPERUSER_KEY"))
		provided := r.Header.Get("X-FB-SUDO-KEY")
		if expected == "" || subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
			response := viewmodels.HTTPResponseVM{
				Status:    http.StatusUnauthorized,
				Success:   false,
				Message:   "Unauthorized access.",
				ErrorCode: apiError.UnauthorizedAccess,
			}

			response.JSON(w)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// RBACOwnerGuard rbac for owner. The role is the resolved one, never the
// role stored on the session.
func (middleware *IAMMiddleware) RBACOwnerGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		access, err := accessctx.Get(r.Context())
		if err != nil {
			writeAccessUnavailable(w)
			return
		}

		if access.Role != entity.OwnerRole {
			response := viewmodels.HTTPResponseVM{
				Status:    http.StatusForbidden,
				Success:   false,
				Message:   "Forbidden access.",
				ErrorCode: apiError.ForbiddenAccess,
			}

			response.JSON(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RBACOwnerOrAdminGuard rbac for owner and admin. The role is the resolved
// one, never the role stored on the session.
func (middleware *IAMMiddleware) RBACOwnerOrAdminGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		access, err := accessctx.Get(r.Context())
		if err != nil {
			writeAccessUnavailable(w)
			return
		}

		if access.Role != entity.OwnerRole && access.Role != entity.AdminRole {
			response := viewmodels.HTTPResponseVM{
				Status:    http.StatusForbidden,
				Success:   false,
				Message:   "Forbidden access.",
				ErrorCode: apiError.ForbiddenAccess,
			}

			response.JSON(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireAllModels allows the request only when the authenticated user may
// use every model. Workspace-wide processing (reprocessing, ingestion jobs)
// dispatches every ingestion model, so a role restricted to some models
// cannot use it. Fails closed with 503 when access cannot be read.
func (middleware *IAMMiddleware) RequireAllModels(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		access, err := accessctx.Get(r.Context())
		if err != nil {
			response := viewmodels.HTTPResponseVM{
				Status: http.StatusServiceUnavailable, Success: false,
				Message: "Access verification is temporarily unavailable.", ErrorCode: apiError.AccessUnavailable,
			}
			response.JSON(w)
			return
		}
		if !access.AllModels {
			response := viewmodels.HTTPResponseVM{
				Status: http.StatusForbidden, Success: false,
				Message: "This action runs every model and needs a role with access to all models.", ErrorCode: apiError.ForbiddenAccess,
			}
			response.JSON(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// BearerToken returns the session token of a request, or "" without one.
func BearerToken(r *http.Request) string {
	return strings.TrimSpace(strings.Replace(r.Header.Get("Authorization"), "Bearer", "", 1))
}

// TokenSessionAuthGuard is the only session guard, for the API and for the
// DICOMweb proxy. It accepts a session this server signed that is still valid
// in Redis, and slides its expiry. Validity and refresh are one atomic step, so
// a session revoked while a request is in flight is not brought back. While Redis
// cannot answer it refuses with 503, not 401: a 401 makes the viewer sign out.
func (middleware *IAMMiddleware) TokenSessionAuthGuard(next http.Handler) http.Handler {
	return middleware.sessionGuard(func(ctx context.Context, sessionToken string, session entity.TokenSession) error {
		return middleware.IAMCommandServiceInterface.RefreshTokenSession(ctx, sessionToken, session)
	}, next)
}

// TokenSessionRecheckGuard is TokenSessionAuthGuard without the slide: the same
// sessions pass, under the same rule. A long-lived connection repeats it, and so
// ends with the session but never keeps one alive.
func (middleware *IAMMiddleware) TokenSessionRecheckGuard(next http.Handler) http.Handler {
	return middleware.sessionGuard(func(ctx context.Context, sessionToken string, session entity.TokenSession) error {
		return middleware.IAMQueryServiceInterface.CheckTokenSession(ctx, sessionToken, session)
	}, next)
}

func (middleware *IAMMiddleware) sessionGuard(valid func(context.Context, string, entity.TokenSession) error, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessionToken := BearerToken(r)
		if sessionToken == "" {
			writeUnauthorized(w)
			return
		}

		tokenSession, err := middleware.IAMQueryServiceInterface.GetSessionToken(r.Context(), sessionToken)
		if err == nil {
			err = valid(r.Context(), sessionToken, tokenSession)
		}
		if err != nil {
			writeSessionError(w, err)
			return
		}

		// set context and pass
		ctx := context.WithValue(r.Context(), types.TenantIDCtx, tokenSession.TenantID)
		ctx = context.WithValue(ctx, types.UserIDCtx, tokenSession.UserID)
		ctx = context.WithValue(ctx, types.RoleCtx, tokenSession.Role)
		ctx = context.WithValue(ctx, types.BearerTokenCtx, sessionToken)
		ctx = middleware.withAccess(ctx, tokenSession.TenantID, tokenSession.UserID, tokenSession.Role)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func writeAccessUnavailable(w http.ResponseWriter) {
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusServiceUnavailable, Success: false,
		Message: "Access verification is temporarily unavailable.", ErrorCode: apiError.AccessUnavailable,
	}
	response.JSON(w)
}

func writeSessionError(w http.ResponseWriter, err error) {
	if code := err.Error(); code == apiError.MissingRecord || code == apiError.UnauthorizedAccess {
		writeUnauthorized(w)
		return
	}
	response := viewmodels.HTTPResponseVM{
		Status: http.StatusServiceUnavailable, Success: false,
		Message: "Session verification is temporarily unavailable.", ErrorCode: apiError.DatabaseError,
	}
	response.JSON(w)
}

func writeUnauthorized(w http.ResponseWriter) {
	response := viewmodels.HTTPResponseVM{
		Status:    http.StatusUnauthorized,
		Success:   false,
		Message:   "Unauthorized access.",
		ErrorCode: apiError.UnauthorizedAccess,
	}
	response.JSON(w)
}

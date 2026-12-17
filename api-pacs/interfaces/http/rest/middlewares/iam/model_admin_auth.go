package iam

import (
	"context"
	"net/http"
	"strings"
	"time"

	"api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/viewmodels"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/access/accessctx"
	accessEntity "api-pacs/module/access/domain/entity"
	"api-pacs/module/access/identity"
	"api-pacs/module/iam/domain/entity"
	serviceTypes "api-pacs/module/iam/infrastructure/service/types"
)

// ModelAdminAuthGuard authenticates either a normal user session or a
// short-lived per-site machine / delegated credential. Actor and tenant are
// taken only from verified claims. Mount in place of TokenSessionAuthGuard on
// model-administration routes that agents may call.
func (middleware *IAMMiddleware) ModelAdminAuthGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization := r.Header.Get("Authorization")
		raw := strings.TrimSpace(strings.Replace(authorization, "Bearer", "", 1))
		if raw == "" {
			writeUnauthorized(w)
			return
		}

		if principal, ok := middleware.verifyModelAdminToken(raw); ok {
			ctx := context.WithValue(r.Context(), types.TenantIDCtx, principal.TenantID)
			ctx = context.WithValue(ctx, types.UserIDCtx, principal.EffectiveActor())
			ctx = context.WithValue(ctx, types.RoleCtx, entity.UserRole)
			ctx = context.WithValue(ctx, types.BearerTokenCtx, raw)
			ctx = identity.WithPrincipal(ctx, principal)
			ctx = accessctx.WithAccess(ctx, accessFromPrincipal(principal))
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}

		tokenSession, err := middleware.IAMQueryServiceInterface.GetSessionToken(r.Context(), raw)
		if err != nil {
			writeUnauthorized(w)
			return
		}
		suspended, err := middleware.IAMQueryServiceInterface.IsUserSuspended(r.Context(), tokenSession.TenantID, tokenSession.UserID)
		if err != nil || suspended {
			writeUnauthorized(w)
			return
		}
		err = middleware.IAMCommandServiceInterface.SetTokenSession(r.Context(), serviceTypes.SetTokenSession{
			SessionID:           raw,
			TenantID:            tokenSession.TenantID,
			UserID:              tokenSession.UserID,
			Role:                tokenSession.Role,
			ExpireTimeInSeconds: entity.ExpireTimeInSeconds,
		})
		if err != nil {
			writeUnauthorized(w)
			return
		}

		ctx := context.WithValue(r.Context(), types.TenantIDCtx, tokenSession.TenantID)
		ctx = context.WithValue(ctx, types.UserIDCtx, tokenSession.UserID)
		ctx = context.WithValue(ctx, types.RoleCtx, tokenSession.Role)
		ctx = context.WithValue(ctx, types.BearerTokenCtx, raw)
		ctx = middleware.withAccess(ctx, tokenSession.TenantID, tokenSession.UserID, tokenSession.Role)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (middleware *IAMMiddleware) verifyModelAdminToken(raw string) (identity.Principal, bool) {
	if strings.Count(raw, ".") != 1 {
		return identity.Principal{}, false
	}
	siteID := identity.SiteID()
	key := identity.TokenKey()
	if siteID == "" || len(key) == 0 {
		return identity.Principal{}, false
	}
	principal, err := identity.VerifyToken(raw, key, siteID, identity.DefaultAudience(), time.Now().UTC())
	if err != nil {
		return identity.Principal{}, false
	}
	return principal, true
}

// BindSessionPrincipal resolves access once and attaches a trusted user principal.
// No-op when a machine or delegated principal is already bound.
func (middleware *IAMMiddleware) BindSessionPrincipal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := identity.FromContext(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		tenantID, _ := r.Context().Value(types.TenantIDCtx).(string)
		userID, _ := r.Context().Value(types.UserIDCtx).(string)
		access, err := accessctx.Get(r.Context())
		if err != nil {
			response := viewmodels.HTTPResponseVM{
				Status: http.StatusServiceUnavailable, Success: false,
				Message: "Access verification is temporarily unavailable.", ErrorCode: apiError.AccessUnavailable,
			}
			response.JSON(w)
			return
		}
		principal := identity.FromAccess(tenantID, userID, identity.SiteID(), access)
		next.ServeHTTP(w, r.WithContext(identity.WithPrincipal(r.Context(), principal)))
	})
}

func accessFromPrincipal(principal identity.Principal) accessEntity.Access {
	custom := &accessEntity.CustomRole{
		Permissions: append([]string(nil), principal.Scopes...),
		AllModels:   len(principal.RegistrationIDs) == 0,
		ModelIDs:    append([]string(nil), principal.RegistrationIDs...),
	}
	return accessEntity.ForRole(entity.UserRole, custom)
}

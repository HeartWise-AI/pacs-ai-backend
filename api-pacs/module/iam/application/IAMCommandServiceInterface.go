package application

import (
	"context"
	"time"

	"api-pacs/module/iam/domain/entity"
	"api-pacs/module/iam/infrastructure/service/types"
)

// IAMCommandServiceInterface holds the implementable methods for the iam command service
type IAMCommandServiceInterface interface {
	AcquireUserAccessTransition(ctx context.Context, tenantID, userID, ownerToken string, ttl time.Duration) (bool, error)
	ClearUserSuspension(ctx context.Context, tenantID, userID string) error
	ForgotTenantUserPassword(ctx context.Context, tenantID, email, clientIP string) error
	LoginTenantUser(ctx context.Context, data types.LoginTenantUser) (string, error)
	// GetUserSessionEpoch returns the epoch new sessions of the user get.
	GetUserSessionEpoch(ctx context.Context, tenantID, userID string) (int64, error)
	// LogoutTenantUser ends one session on the server. It fails with
	// UnauthorizedAccess when the session is already expired or revoked.
	LogoutTenantUser(ctx context.Context, sessionID string, session entity.TokenSession) error
	// RefreshTokenSession slides the expiry of a session that is still valid,
	// and fails for one that is expired or revoked.
	RefreshTokenSession(ctx context.Context, sessionID string, session entity.TokenSession) error
	// RevokeUserSessions ends every session of the user and returns the epoch
	// a session issued after it must carry.
	RevokeUserSessions(ctx context.Context, tenantID, userID string) (int64, error)
	ReleaseUserAccessTransition(ctx context.Context, tenantID, userID, ownerToken string) error
	SetTokenSession(ctx context.Context, data types.SetTokenSession) error
	SetUserSuspended(ctx context.Context, tenantID, userID string) (bool, error)
	VerifyTenantUserEmail(ctx context.Context, tenantID, email, clientIP string) error
	VerifyTenantUserPassword(ctx context.Context, data types.VerifyTenantUserPassword) error
}

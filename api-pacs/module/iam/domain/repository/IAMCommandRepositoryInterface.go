package repository

import (
	"time"

	"api-pacs/module/iam/domain/entity"
	repositoryTypes "api-pacs/module/iam/infrastructure/repository/types"
)

type IAMCommandRepositoryInterface interface {
	AcquireUserAccessTransition(tenantID, userID, ownerToken string, ttl time.Duration) (bool, error)
	ClearUserSuspension(tenantID, userID string) error
	DeleteTokenSession(key string) error
	EndTokenSession(sessionID string, session entity.TokenSession) (entity.SessionState, error)
	GetRevocationSequence() (int64, error)
	GetUserSessionEpoch(tenantID, userID string) (int64, error)
	RefreshTokenSession(sessionID string, session entity.TokenSession) (entity.SessionState, error)
	RevokeUserSessions(tenantID, userID string) (int64, error)
	ReleaseUserAccessTransition(tenantID, userID, ownerToken string) error
	IncrementPublicEmailRequests(key string, window time.Duration) (int64, error)
	IsEmailCooldownActive(key string) (bool, error)
	SetEmailCooldown(key string) error
	SetTokenSession(data repositoryTypes.SetTokenSession) error
	SetUserSuspended(tenantID, userID string) (bool, error)
}

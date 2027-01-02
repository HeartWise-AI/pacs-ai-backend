package application

import (
	"context"

	"api-pacs/module/iam/domain/entity"
)

// IAMQueryServiceInterface holds the implementable methods for the iam query service
type IAMQueryServiceInterface interface {
	// CheckTokenSession fails like RefreshTokenSession, but does not extend the session
	CheckTokenSession(ctx context.Context, sessionID string, session entity.TokenSession) error
	GetSessionToken(ctx context.Context, key string) (entity.TokenSession, error)
}

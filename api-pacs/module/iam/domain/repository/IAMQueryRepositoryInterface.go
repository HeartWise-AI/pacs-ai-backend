package repository

import (
	"api-pacs/module/iam/domain/entity"
)

// IAMQueryRepositoryInterface reads sessions
type IAMQueryRepositoryInterface interface {
	CheckTokenSession(sessionID string, session entity.TokenSession) (entity.SessionState, error)
	GetTokenSession(key string) (entity.TokenSession, error)
}

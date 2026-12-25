package service

import (
	"context"
	"errors"

	apiError "api-pacs/internal/errors"
	"api-pacs/module/iam/domain/entity"
	"api-pacs/module/iam/domain/repository"
)

// IAMQueryService handles the IAM query service logic
type IAMQueryService struct {
	repository.IAMQueryRepositoryInterface
}

// CheckTokenSession applies the validity rule of RefreshTokenSession to a
// session read from the store, without extending it.
func (service *IAMQueryService) CheckTokenSession(_ context.Context, sessionID string, session entity.TokenSession) error {
	state, err := service.IAMQueryRepositoryInterface.CheckTokenSession(sessionID, session)
	if err != nil {
		return err
	}
	if state != entity.SessionActive {
		return errors.New(apiError.UnauthorizedAccess)
	}
	return nil
}

// GetSessionToken get session token
func (service *IAMQueryService) GetSessionToken(ctx context.Context, key string) (entity.TokenSession, error) {
	session, err := service.IAMQueryRepositoryInterface.GetTokenSession(key)
	if err != nil {
		return entity.TokenSession{}, err
	}

	return session, nil
}

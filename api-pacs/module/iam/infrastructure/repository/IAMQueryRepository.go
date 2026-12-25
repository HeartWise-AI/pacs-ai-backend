package repository

import (
	"encoding/json"
	"errors"
	"log"
	"strings"

	"api-pacs/infrastructures/database/redis/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/iam/domain/entity"
)

// IAMQueryRepository handles iam query repository
type IAMQueryRepository struct {
	types.RedisDBHandlerInterface
}

// GetTokenSession reads a session and checks that this server signed it. It does
// not say the session is still valid: RefreshTokenSession decides that.
func (repository *IAMQueryRepository) GetTokenSession(key string) (entity.TokenSession, error) {
	var session entity.TokenSession

	data, err := repository.RedisDBHandlerInterface.Get(key)
	if err != nil {
		// WRONGTYPE: the token names a set or hash, so no session was issued for it.
		if err.Error() == "empty" || strings.HasPrefix(err.Error(), "WRONGTYPE ") {
			return entity.TokenSession{}, errors.New(apiError.MissingRecord)
		}

		log.Println(err)
		return entity.TokenSession{}, errors.New(apiError.DatabaseError)
	}

	// decode to struct
	if err := json.Unmarshal([]byte(data), &session); err != nil {
		// Another kind of key: no session was issued for this token.
		return entity.TokenSession{}, errors.New(apiError.MissingRecord)
	}
	if session.Generation != entity.SessionGeneration {
		return entity.TokenSession{}, errors.New(apiError.MissingRecord)
	}
	if !validTokenSessionSignature(key, session) {
		return entity.TokenSession{}, errors.New(apiError.MissingRecord)
	}

	return session, nil
}

// CheckTokenSession is the validity rule of RefreshTokenSession without the
// refresh: the session still exists, its epoch is current and its user is not
// suspended. It writes nothing.
func (repository *IAMQueryRepository) CheckTokenSession(sessionID string, session entity.TokenSession) (entity.SessionState, error) {
	return sessionState(repository.RedisDBHandlerInterface.CheckIfCurrent(
		sessionID,
		userSessionEpochKey(session.TenantID, session.UserID),
		userSuspensionKey(session.TenantID, session.UserID),
		session.Epoch,
	))
}

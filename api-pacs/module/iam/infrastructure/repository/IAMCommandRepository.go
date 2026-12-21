package repository

import (
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"time"

	"api-pacs/infrastructures/database/redis/types"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/iam/domain/entity"
	repositoryTypes "api-pacs/module/iam/infrastructure/repository/types"
)

// IAMCommandRepository handles iam command repository
type IAMCommandRepository struct {
	types.RedisDBHandlerInterface
}

func userSuspensionKey(tenantID, userID string) string {
	return "iam:suspended:" + tenantID + ":" + userID
}

func userSessionEpochKey(tenantID, userID string) string {
	return "iam:session-epoch:" + tenantID + ":" + userID
}

func userAccessTransitionKey(tenantID, userID string) string {
	return "iam:access-transition:" + tenantID + ":" + userID
}

// AcquireUserAccessTransition serializes account-state decisions across API replicas.
func (repository *IAMCommandRepository) AcquireUserAccessTransition(tenantID, userID, ownerToken string, ttl time.Duration) (bool, error) {
	acquired, err := repository.RedisDBHandlerInterface.SetIfAbsent(
		userAccessTransitionKey(tenantID, userID), ownerToken, ttl,
	)
	if err != nil {
		log.Println(err)
		return false, errors.New(apiError.DatabaseError)
	}
	return acquired, nil
}

// ReleaseUserAccessTransition removes only the lock owned by this operation.
func (repository *IAMCommandRepository) ReleaseUserAccessTransition(tenantID, userID, ownerToken string) error {
	_, err := repository.RedisDBHandlerInterface.DeleteIfValueMatches(
		userAccessTransitionKey(tenantID, userID), ownerToken,
	)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.DatabaseError)
	}
	return nil
}

// SetUserSuspended installs the fail-closed marker checked by every session write.
// It reports whether this call created the marker so callers never remove one
// that predated their operation during rollback.
func (repository *IAMCommandRepository) SetUserSuspended(tenantID, userID string) (bool, error) {
	created, err := repository.RedisDBHandlerInterface.SetIfAbsent(userSuspensionKey(tenantID, userID), "1", 0)
	if err != nil {
		log.Println(err)
		return false, errors.New(apiError.DatabaseError)
	}
	return created, nil
}

// ClearUserSuspension allows sessions to be created again after reactivation.
func (repository *IAMCommandRepository) ClearUserSuspension(tenantID, userID string) error {
	if err := repository.RedisDBHandlerInterface.Delete(userSuspensionKey(tenantID, userID)); err != nil {
		log.Println(err)
		return errors.New(apiError.DatabaseError)
	}
	return nil
}

// RevokeUserSessions ends every session of one user by raising the user's
// session epoch: sessions issued under an earlier epoch are refused from then
// on and leave Redis when their expiry lapses.
func (repository *IAMCommandRepository) RevokeUserSessions(tenantID, userID string) error {
	epoch, err := repository.RedisDBHandlerInterface.Increment(userSessionEpochKey(tenantID, userID))
	if err != nil {
		log.Println(err)
		return errors.New(apiError.DatabaseError)
	}
	log.Printf("[security] event=user_sessions_revoked users=1 tenant_id=%s user_id=%s epoch=%d", tenantID, userID, epoch)

	return nil
}

// GetUserSessionEpoch returns the epoch new sessions of the user are issued
// under. A user who was never revoked has no counter and is at epoch 0.
func (repository *IAMCommandRepository) GetUserSessionEpoch(tenantID, userID string) (int64, error) {
	value, err := repository.RedisDBHandlerInterface.Get(userSessionEpochKey(tenantID, userID))
	if err != nil {
		if err.Error() == "empty" {
			return 0, nil
		}
		log.Println(err)
		return 0, errors.New(apiError.DatabaseError)
	}
	epoch, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		log.Println(err)
		return 0, errors.New(apiError.DatabaseError)
	}
	return epoch, nil
}

// RefreshTokenSession is the one validity rule for a session read from Redis:
// it slides the expiry and returns SessionActive only while the session still
// exists, its epoch is current and its user is not suspended. The check and the
// write are one atomic step and never create the key, so a session revoked
// after it was read cannot come back.
func (repository *IAMCommandRepository) RefreshTokenSession(sessionID string, session entity.TokenSession) (entity.SessionState, error) {
	result, err := repository.RedisDBHandlerInterface.ExtendIfCurrent(
		sessionID,
		userSessionEpochKey(session.TenantID, session.UserID),
		userSuspensionKey(session.TenantID, session.UserID),
		session.Epoch,
		time.Duration(entity.ExpireTimeInSeconds)*time.Second,
	)
	if err != nil {
		log.Println(err)
		return "", errors.New(apiError.DatabaseError)
	}
	switch result {
	case types.Extended:
		return entity.SessionActive, nil
	case types.ExtendMissing:
		// Also a session that signed out: its key is deleted, and both states are final.
		return entity.SessionExpired, nil
	default:
		return entity.SessionRevoked, nil
	}
}

// DeleteTokenSession delete token session
func (repository *IAMCommandRepository) DeleteTokenSession(key string) error {
	err := repository.RedisDBHandlerInterface.Delete(key)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.DatabaseError)
	}

	return nil
}

// IsEmailCooldownActive checks whether a public email was requested recently.
func (repository *IAMCommandRepository) IsEmailCooldownActive(key string) (bool, error) {
	_, err := repository.RedisDBHandlerInterface.Get(key)
	if err == nil {
		return true, nil
	}
	if err.Error() == "empty" {
		return false, nil
	}

	log.Println(err)
	return false, errors.New(apiError.DatabaseError)
}

// SetEmailCooldown rate-limits public email sends for one minute.
func (repository *IAMCommandRepository) SetEmailCooldown(key string) error {
	err := repository.RedisDBHandlerInterface.Set(key, "1", time.Minute)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.DatabaseError)
	}

	return nil
}

// IncrementPublicEmailRequests atomically counts one request in a fixed window
// that starts with the first request, and returns the count so far.
func (repository *IAMCommandRepository) IncrementPublicEmailRequests(key string, window time.Duration) (int64, error) {
	count, _, err := repository.RedisDBHandlerInterface.IncrementWithExpiry(key, window)
	if err != nil {
		log.Println(err)
		return 0, errors.New(apiError.DatabaseError)
	}

	return count, nil
}

// SetTokenSession issues a new session. Refreshing an existing one goes
// through RefreshTokenSession.
func (repository *IAMCommandRepository) SetTokenSession(data repositoryTypes.SetTokenSession) error {
	var epoch int64
	if data.Epoch != nil {
		epoch = *data.Epoch
	} else {
		current, err := repository.GetUserSessionEpoch(data.TenantID, data.UserID)
		if err != nil {
			return err
		}
		epoch = current
	}

	session := entity.TokenSession{
		TenantID:   data.TenantID,
		UserID:     data.UserID,
		Role:       data.Role,
		Generation: entity.SessionGeneration,
		Epoch:      epoch,
	}
	session.Signature = signTokenSession(data.SessionID, session)

	// convert to string
	encodedStr, _ := json.Marshal(session)

	written, err := repository.RedisDBHandlerInterface.SetIfKeyAbsent(
		userSuspensionKey(data.TenantID, data.UserID),
		data.SessionID,
		encodedStr,
		time.Duration(data.ExpireTimeInSeconds)*time.Second,
	)
	if err != nil {
		log.Println(err)
		return errors.New(apiError.DatabaseError)
	}
	if !written {
		return errors.New(apiError.AccountSuspended)
	}

	return nil
}

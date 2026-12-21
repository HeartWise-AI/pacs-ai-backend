package entity

// SessionState is where one sign-in session stands. Redis enforces it: a
// session is active while its key exists, its epoch is the user's current
// session epoch, and the user is not suspended.
type SessionState string

const (
	// SessionNone is the start: no session was issued for the token yet.
	SessionNone SessionState = "none"
	// SessionActive authorizes requests, and each one slides its expiry.
	SessionActive SessionState = "active"
	// SessionExpired had no request for ExpireTimeInSeconds. Redis removed it.
	SessionExpired SessionState = "expired"
	// SessionRevoked was ended by a sign-out, or by an epoch change or
	// suspension of its user.
	SessionRevoked SessionState = "revoked"
)

// SessionStates lists every state.
var SessionStates = []SessionState{SessionNone, SessionActive, SessionExpired, SessionRevoked}

// sessionTransitions is the only list of allowed moves. Neither expired nor
// revoked leads back to active: signing in again issues a new session under a new
// token. A revoked record still leaves Redis when its expiry lapses, and from then
// on it reads as expired.
var sessionTransitions = map[SessionState][]SessionState{
	SessionNone:    {SessionActive},
	SessionActive:  {SessionActive, SessionExpired, SessionRevoked},
	SessionRevoked: {SessionExpired},
}

// CanBecome reports whether a session in this state may move to next.
func (state SessionState) CanBecome(next SessionState) bool {
	for _, allowed := range sessionTransitions[state] {
		if allowed == next {
			return true
		}
	}
	return false
}

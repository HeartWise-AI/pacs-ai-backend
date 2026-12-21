package types

import "time"

type LoginTenantUser struct {
	TenantID       string
	Email          string
	Password       string
	TurnstileToken string
	ClientIP       string
}

type VerifyTenantUserPassword struct {
	TenantID string
	UserID   string
	Email    string
	Password string
	ClientIP string
}

type LoginAbuseSignals struct {
	TenantID string
	Email    string
	ClientIP string
}

type LoginProtectionDecision struct {
	ChallengeRequired bool
	RetryAfter        time.Duration
	// ChallengeRetryAfter is the longest remaining escalating cooldown (30 s,
	// then 1 min, then 2 min) among the scopes that require a challenge; zero
	// when no wait is running. Cooldown mode refuses attempts while it is
	// positive and advertises it as Retry-After.
	ChallengeRetryAfter time.Duration
}

// LogoutTenantUser names the caller's own session.
type LogoutTenantUser struct {
	SessionID string
	TenantID  string
	UserID    string
}

type SetTokenSession struct {
	SessionID           string
	TenantID            string
	UserID              string
	Role                string
	ExpireTimeInSeconds uint
	// Epoch is the user's session epoch read before the account was checked, so
	// a revoke during the sign-in also ends this session. Nil uses the epoch
	// current when the session is written.
	Epoch *int64
}

package types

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

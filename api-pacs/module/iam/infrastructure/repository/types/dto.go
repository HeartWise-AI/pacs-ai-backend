package types

type SetTokenSession struct {
	SessionID           string
	TenantID            string
	UserID              string
	Role                string
	ExpireTimeInSeconds uint
	// Epoch is the user's session epoch read before the account was checked, so
	// a revoke during the sign-in refuses this session. Zero is the epoch of a
	// user who was never revoked.
	Epoch int64
}

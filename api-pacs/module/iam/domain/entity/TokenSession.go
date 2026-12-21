package entity

const (
	ExpireTimeInSeconds uint = 900 // 15 mins

	// SessionGeneration is written into every session, and a session with any
	// other generation is refused. Raising it invalidates every outstanding
	// session; never lower it.
	SessionGeneration = 2
)

// TokenSession holds the token session entity fields
type TokenSession struct {
	TenantID   string `json:"tenantId"`
	UserID     string `json:"userId"`
	Role       string `json:"role"`
	Generation int    `json:"generation,omitempty"`
	// Epoch is the user's session epoch when the session was issued. Revoking
	// every session of a user raises that epoch. Sessions written before
	// epochs existed have none and read as 0, the epoch of a user who was
	// never revoked, so they stay valid until the first revoke.
	Epoch     int64  `json:"epoch,omitempty"`
	Signature string `json:"signature,omitempty"`
}

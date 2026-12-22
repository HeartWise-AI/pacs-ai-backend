package repository

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"log"
	"os"
	"sync"

	"api-pacs/module/iam/domain/entity"
)

const sessionSigningKeyEnvironment = "IAM_SESSION_SIGNING_KEY"

var ephemeralSessionSigningKey = sync.OnceValue(func() []byte {
	key := make([]byte, sha256.Size)
	if _, err := rand.Read(key); err != nil {
		panic("cannot initialize IAM session signing key: " + err.Error())
	}
	log.Printf("[security] %s is unset; IAM sessions will be invalidated when this process restarts", sessionSigningKeyEnvironment)
	return key
})

func sessionSigningKey() []byte {
	if configured := os.Getenv(sessionSigningKeyEnvironment); configured != "" {
		return []byte(configured)
	}
	return ephemeralSessionSigningKey()
}

// signTokenSession authenticates both the stored session fields and the Redis
// key containing them. Binding the bearer token prevents a valid record copied
// from one Redis key from authorizing a different token.
func signTokenSession(sessionID string, session entity.TokenSession) string {
	mac := hmac.New(sha256.New, sessionSigningKey())
	writeSessionMACField(mac, sessionID)
	writeSessionMACField(mac, session.TenantID)
	writeSessionMACField(mac, session.UserID)
	writeSessionMACField(mac, session.Role)
	var generation [8]byte
	binary.BigEndian.PutUint64(generation[:], uint64(session.Generation))
	_, _ = mac.Write(generation[:])
	// Left out at 0 so sessions signed before epochs existed still verify.
	if session.Epoch != 0 {
		var epoch [8]byte
		binary.BigEndian.PutUint64(epoch[:], uint64(session.Epoch))
		_, _ = mac.Write(epoch[:])
	}
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func validTokenSessionSignature(sessionID string, session entity.TokenSession) bool {
	provided, err := base64.RawURLEncoding.DecodeString(session.Signature)
	if err != nil {
		return false
	}
	expected, err := base64.RawURLEncoding.DecodeString(signTokenSession(sessionID, session))
	return err == nil && hmac.Equal(provided, expected)
}

func writeSessionMACField(mac interface{ Write([]byte) (int, error) }, value string) {
	var length [8]byte
	binary.BigEndian.PutUint64(length[:], uint64(len(value)))
	_, _ = mac.Write(length[:])
	_, _ = mac.Write([]byte(value))
}

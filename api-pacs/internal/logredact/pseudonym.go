package logredact

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Pseudonym kinds. The kind is part of the hashed input, so an email and a
// user ID that happen to be equal never get the same pseudonym.
const (
	KindUser      = "user"
	KindEmail     = "email"
	KindName      = "name"
	KindLicense   = "license"
	KindPatient   = "patient"
	KindStudy     = "study"
	KindSeries    = "series"
	KindInstance  = "instance"
	KindQueryText = "query"
)

// TenantKey derives the tenant's pseudonym key from LOG_REDACTION_KEY:
// HMAC-SHA256(LOG_REDACTION_KEY, "pacs-ai/pseudonym/v1/" + tenantID). Each
// tenant gets its own key, so pseudonyms cannot be joined across tenants.
func TenantKey(tenantID string) []byte {
	mac := hmac.New(sha256.New, hashKey())
	mac.Write([]byte("pacs-ai/pseudonym/v1/" + strings.TrimSpace(tenantID)))
	return mac.Sum(nil)
}

// Pseudonym is the one helper every audit and AI usage log writer uses for a
// person or patient identifier: 64 hex characters,
// HMAC-SHA256(TenantKey(tenantID), kind + ":" + value). Emails are lower-cased
// and all values trimmed first, so the same person always gets the same
// pseudonym within a tenant. An empty value stays empty.
func Pseudonym(tenantID, kind, value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if kind == KindEmail {
		value = strings.ToLower(value)
	}
	mac := hmac.New(sha256.New, TenantKey(tenantID))
	mac.Write([]byte(kind + ":" + value))
	return hex.EncodeToString(mac.Sum(nil))
}

// Pseudonyms applies Pseudonym to each value.
func Pseudonyms(tenantID, kind string, values []string) []string {
	if values == nil {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, Pseudonym(tenantID, kind, value))
	}
	return out
}

// IsPseudonym reports whether value looks like a Pseudonym output.
func IsPseudonym(value string) bool {
	if len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

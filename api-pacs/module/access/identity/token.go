package identity

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	apiError "api-pacs/internal/errors"
)

const (
	tokenVersion     = 1
	defaultAudience  = "pacs-ai-model-admin"
	maxDelegationTTL = 15 * time.Minute
	maxMachineTTL    = 30 * time.Minute
)

// Claims are the signed payload of a machine or delegated credential.
type Claims struct {
	Version         int      `json:"v"`
	Subject         string   `json:"sub"`
	Kind            string   `json:"kind"`
	TenantID        string   `json:"tenant_id"`
	SiteID          string   `json:"site_id"`
	Scopes          []string `json:"scopes"`
	Audience        string   `json:"aud"`
	Issuer          string   `json:"iss"`
	ExpiresAtUnix   int64    `json:"exp"`
	IssuedAtUnix    int64    `json:"iat"`
	OnBehalfOf      string   `json:"obo,omitempty"`
	ServiceID       string   `json:"svc,omitempty"`
	RegistrationIDs []string `json:"regs,omitempty"`
	ParentSubject   string   `json:"parent,omitempty"`
}

// TokenKey returns the HMAC key for site machine and delegation tokens.
func TokenKey() []byte {
	return []byte(strings.TrimSpace(os.Getenv("PACS_SITE_MACHINE_TOKEN_KEY")))
}

// MintToken signs short-lived claims for a per-site machine or delegated agent.
func MintToken(claims Claims, key []byte, now time.Time) (string, error) {
	if len(key) == 0 {
		return "", errors.New(apiError.UnauthorizedAccess)
	}
	claims = normalizeClaims(claims, now)
	if err := validateClaimsForMint(claims, now); err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", errors.New(apiError.InvalidPayload)
	}
	encoded := base64.RawURLEncoding.EncodeToString(payload)
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(encoded))
	signature := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return encoded + "." + signature, nil
}

// VerifyToken verifies a machine or delegated credential against the site key
// and trusted site configuration. Wrong audience, site, expiry or signature fail.
func VerifyToken(raw string, key []byte, expectedSite, expectedAudience string, now time.Time) (Principal, error) {
	empty := Principal{}
	if len(key) == 0 || strings.TrimSpace(raw) == "" {
		return empty, errors.New(apiError.UnauthorizedAccess)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return empty, errors.New(apiError.UnauthorizedAccess)
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(parts[0]))
	expected := mac.Sum(nil)
	got, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || !hmac.Equal(expected, got) {
		return empty, errors.New(apiError.UnauthorizedAccess)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return empty, errors.New(apiError.UnauthorizedAccess)
	}
	var claims Claims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return empty, errors.New(apiError.UnauthorizedAccess)
	}
	if err := validateClaimsForUse(claims, expectedSite, expectedAudience, now); err != nil {
		return empty, err
	}
	return principalFromClaims(claims), nil
}

func normalizeClaims(claims Claims, now time.Time) Claims {
	claims.Version = tokenVersion
	claims.Subject = strings.TrimSpace(claims.Subject)
	claims.Kind = strings.TrimSpace(claims.Kind)
	claims.TenantID = strings.TrimSpace(claims.TenantID)
	claims.SiteID = strings.TrimSpace(claims.SiteID)
	claims.Audience = strings.TrimSpace(claims.Audience)
	claims.Issuer = strings.TrimSpace(claims.Issuer)
	claims.OnBehalfOf = strings.TrimSpace(claims.OnBehalfOf)
	claims.ServiceID = strings.TrimSpace(claims.ServiceID)
	claims.ParentSubject = strings.TrimSpace(claims.ParentSubject)
	if claims.Audience == "" {
		claims.Audience = defaultAudience
	}
	if claims.IssuedAtUnix == 0 {
		claims.IssuedAtUnix = now.Unix()
	}
	scopes := make([]string, 0, len(claims.Scopes))
	seen := map[string]struct{}{}
	for _, scope := range claims.Scopes {
		scope = strings.TrimSpace(scope)
		if scope == "" {
			continue
		}
		if _, ok := seen[scope]; ok {
			continue
		}
		seen[scope] = struct{}{}
		scopes = append(scopes, scope)
	}
	claims.Scopes = scopes
	regs := make([]string, 0, len(claims.RegistrationIDs))
	seenReg := map[string]struct{}{}
	for _, id := range claims.RegistrationIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := seenReg[id]; ok {
			continue
		}
		seenReg[id] = struct{}{}
		regs = append(regs, id)
	}
	claims.RegistrationIDs = regs
	return claims
}

func validateClaimsForMint(claims Claims, now time.Time) error {
	if claims.Subject == "" || claims.TenantID == "" || claims.SiteID == "" || len(claims.Scopes) == 0 {
		return errors.New(apiError.InvalidPayload)
	}
	switch claims.Kind {
	case KindMachine:
		if claims.ServiceID == "" {
			return errors.New(apiError.InvalidPayload)
		}
		if claims.OnBehalfOf != "" {
			return errors.New(apiError.InvalidPayload)
		}
		if claims.ExpiresAtUnix == 0 || time.Unix(claims.ExpiresAtUnix, 0).After(now.Add(maxMachineTTL)) {
			return errors.New(apiError.InvalidPayload)
		}
	case KindDelegated:
		if claims.ServiceID == "" || claims.OnBehalfOf == "" {
			return errors.New(apiError.InvalidPayload)
		}
		if claims.OnBehalfOf == claims.Subject || claims.OnBehalfOf == claims.ServiceID {
			return errors.New(apiError.InvalidPayload)
		}
		// Delegation loops: a credential cannot name itself as its parent.
		if claims.ParentSubject != "" && claims.ParentSubject == claims.Subject {
			return errors.New(apiError.InvalidPayload)
		}
		if claims.ExpiresAtUnix == 0 || time.Unix(claims.ExpiresAtUnix, 0).After(now.Add(maxDelegationTTL)) {
			return errors.New(apiError.InvalidPayload)
		}
	default:
		return errors.New(apiError.InvalidPayload)
	}
	if claims.ExpiresAtUnix <= claims.IssuedAtUnix {
		return errors.New(apiError.InvalidPayload)
	}
	return nil
}

func validateClaimsForUse(claims Claims, expectedSite, expectedAudience string, now time.Time) error {
	if claims.Version != tokenVersion {
		return errors.New(apiError.UnauthorizedAccess)
	}
	if claims.Subject == "" || claims.TenantID == "" || claims.SiteID == "" || len(claims.Scopes) == 0 {
		return errors.New(apiError.UnauthorizedAccess)
	}
	switch claims.Kind {
	case KindMachine:
		if claims.ServiceID == "" || claims.OnBehalfOf != "" {
			return errors.New(apiError.UnauthorizedAccess)
		}
	case KindDelegated:
		if claims.OnBehalfOf == "" || claims.ServiceID == "" {
			return errors.New(apiError.UnauthorizedAccess)
		}
		if claims.OnBehalfOf == claims.Subject || claims.OnBehalfOf == claims.ServiceID {
			return errors.New(apiError.UnauthorizedAccess)
		}
		if claims.ParentSubject != "" && claims.ParentSubject == claims.Subject {
			return errors.New(apiError.UnauthorizedAccess)
		}
	default:
		return errors.New(apiError.UnauthorizedAccess)
	}
	expectedSite = strings.TrimSpace(expectedSite)
	if expectedSite == "" || claims.SiteID != expectedSite {
		return errors.New(apiError.ForbiddenAccess)
	}
	if expectedAudience == "" {
		expectedAudience = defaultAudience
	}
	if claims.Audience != expectedAudience {
		return errors.New(apiError.UnauthorizedAccess)
	}
	if claims.ExpiresAtUnix <= now.Unix() || claims.ExpiresAtUnix <= claims.IssuedAtUnix {
		return errors.New(apiError.UnauthorizedAccess)
	}
	return nil
}

func principalFromClaims(claims Claims) Principal {
	return Principal{
		Subject:          claims.Subject,
		Kind:             claims.Kind,
		TenantID:         claims.TenantID,
		SiteID:           claims.SiteID,
		Scopes:           append([]string(nil), claims.Scopes...),
		Audience:         claims.Audience,
		Issuer:           claims.Issuer,
		ExpiresAt:        time.Unix(claims.ExpiresAtUnix, 0).UTC(),
		IssuedAt:         time.Unix(claims.IssuedAtUnix, 0).UTC(),
		OnBehalfOf:       claims.OnBehalfOf,
		ServiceID:        claims.ServiceID,
		RegistrationIDs:  append([]string(nil), claims.RegistrationIDs...),
		DelegationParent: claims.ParentSubject,
	}
}

// DefaultAudience is the audience bound into model-admin machine tokens.
func DefaultAudience() string {
	return defaultAudience
}

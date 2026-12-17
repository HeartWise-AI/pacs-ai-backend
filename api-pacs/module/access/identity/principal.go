// Package identity binds verified caller claims for model administration.
// Actor, tenant and site always come from trusted context, never from the
// request body. Machine identities and short-lived delegated credentials are
// verified here before API or service authorization.
package identity

import (
	"context"
	"os"
	"strings"
	"time"
)

// Kind identifies how the caller authenticated.
const (
	KindUser      = "user"
	KindMachine   = "machine"
	KindDelegated = "delegated"
	// KindSystem is an internal automatic actor (for example GPU auto-placement).
	// It is never minted as an HTTP credential.
	KindSystem = "system"
)

type ctxKey struct{}

// Principal is the trusted caller for one request or service invocation.
type Principal struct {
	Subject          string
	Kind             string
	TenantID         string
	SiteID           string
	Scopes           []string
	Audience         string
	Issuer           string
	ExpiresAt        time.Time
	OnBehalfOf       string
	ServiceID        string
	RegistrationIDs  []string
	IssuedAt         time.Time
	DelegationParent string
}

// SiteID returns the configured site identity for this api-pacs instance.
// Callers cannot override it; it is derived from trusted configuration only.
func SiteID() string {
	return strings.TrimSpace(os.Getenv("PACS_SITE_ID"))
}

// WithPrincipal attaches a verified principal to context.
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, principal)
}

// FromContext returns the verified principal, if any.
func FromContext(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(ctxKey{}).(Principal)
	return principal, ok
}

// EffectiveActor returns the human attributable for audit and approval checks.
// Delegated machine calls attribute to OnBehalfOf; user sessions use Subject.
func (principal Principal) EffectiveActor() string {
	if principal.Kind == KindDelegated && strings.TrimSpace(principal.OnBehalfOf) != "" {
		return strings.TrimSpace(principal.OnBehalfOf)
	}
	return strings.TrimSpace(principal.Subject)
}

// HasScope reports whether the principal was issued the scope.
func (principal Principal) HasScope(scope string) bool {
	scope = strings.TrimSpace(scope)
	for _, candidate := range principal.Scopes {
		if strings.TrimSpace(candidate) == scope {
			return true
		}
	}
	return false
}

// AllowsRegistration reports whether the principal may touch registrationID.
// An empty allowlist means every registration in the tenant/site.
func (principal Principal) AllowsRegistration(registrationID string) bool {
	registrationID = strings.TrimSpace(registrationID)
	if registrationID == "" {
		return false
	}
	if len(principal.RegistrationIDs) == 0 {
		return true
	}
	for _, allowed := range principal.RegistrationIDs {
		if strings.TrimSpace(allowed) == registrationID {
			return true
		}
	}
	return false
}

// Expired reports whether the credential is past its expiry.
func (principal Principal) Expired(now time.Time) bool {
	if principal.ExpiresAt.IsZero() {
		return false
	}
	return !now.Before(principal.ExpiresAt)
}

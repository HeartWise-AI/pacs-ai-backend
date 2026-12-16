package deploymentaudit

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Emergency access is time-limited, MFA-gated break-glass authority. MFA
// verification itself is owned by the identity provider; this package requires
// an explicit MFAVerified flag, enforces expiry, audits use, and alerts
// immediately. Site MFA enrollment and pager routing remain operator-owned.
var (
	ErrEmergencyMFARequired = errors.New("emergency access requires MFA")
	ErrEmergencyExpired     = errors.New("emergency access has expired")
	ErrEmergencyInvalid     = errors.New("emergency access grant is invalid")
)

// Alerter delivers an immediate emergency-access notification.
type Alerter interface {
	AlertEmergencyAccess(ctx context.Context, grant EmergencyGrant, reason string) error
}

// LogAlerter writes emergency alerts to the process log.
type LogAlerter struct{}

func (LogAlerter) AlertEmergencyAccess(_ context.Context, grant EmergencyGrant, reason string) error {
	log.Printf("[deployment-audit] emergency site=%s tenant=%s grant=%s actor=%s reason=%s expires=%s",
		grant.SiteID, grant.TenantID, grant.ID, grant.ActorID, reason, grant.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}

// EmergencyGrant is one time-limited break-glass authorization.
type EmergencyGrant struct {
	ID          string
	SiteID      string
	TenantID    string
	ActorID     string
	ReasonCode  string
	MFAVerified bool
	ExpiresAt   time.Time
	GrantedAt   time.Time
}

// EmergencyAccess issues and validates break-glass grants.
type EmergencyAccess struct {
	Recorder *Recorder
	Alerter  Alerter
	SiteID   string
	Now      func() time.Time
	NewID    func() string

	mu     sync.Mutex
	grants map[string]EmergencyGrant
}

func (access *EmergencyAccess) now() time.Time {
	if access.Now != nil {
		return access.Now()
	}
	return time.Now().UTC()
}

func (access *EmergencyAccess) newID() string {
	if access.NewID != nil {
		return access.NewID()
	}
	return uuid.NewString()
}

func (access *EmergencyAccess) siteID() string {
	if access != nil && strings.TrimSpace(access.SiteID) != "" {
		return strings.TrimSpace(access.SiteID)
	}
	return SiteID()
}

func (access *EmergencyAccess) alerter() Alerter {
	if access.Alerter != nil {
		return access.Alerter
	}
	return LogAlerter{}
}

// Grant creates a time-limited emergency authorization after MFA.
func (access *EmergencyAccess) Grant(ctx context.Context, tenantID, actorID, reasonCode string, mfaVerified bool, ttl time.Duration) (EmergencyGrant, error) {
	tenantID = strings.TrimSpace(tenantID)
	actorID = strings.TrimSpace(actorID)
	reasonCode = strings.TrimSpace(reasonCode)
	if tenantID == "" || actorID == "" || reasonCode == "" || ttl <= 0 {
		return EmergencyGrant{}, ErrEmergencyInvalid
	}
	if !mfaVerified {
		_ = access.record(ctx, KindEmergencyDenied, tenantID, "pending", reasonCode, Attribution{
			EffectivePrincipal: actorID, RequestingHuman: actorID, Origin: OriginEmergency,
		})
		return EmergencyGrant{}, ErrEmergencyMFARequired
	}
	now := access.now()
	grant := EmergencyGrant{
		ID:          access.newID(),
		SiteID:      access.siteID(),
		TenantID:    tenantID,
		ActorID:     actorID,
		ReasonCode:  reasonCode,
		MFAVerified: true,
		GrantedAt:   now,
		ExpiresAt:   now.Add(ttl),
	}
	access.mu.Lock()
	if access.grants == nil {
		access.grants = make(map[string]EmergencyGrant)
	}
	access.grants[grant.ID] = grant
	access.mu.Unlock()

	attr := Attribution{EffectivePrincipal: actorID, RequestingHuman: actorID, Origin: OriginEmergency}
	if err := access.record(ctx, KindEmergencyGranted, tenantID, grant.ID, reasonCode, attr); err != nil {
		return EmergencyGrant{}, err
	}
	if err := access.alerter().AlertEmergencyAccess(ctx, grant, "granted"); err != nil {
		return EmergencyGrant{}, err
	}
	return grant, nil
}

// Validate checks a grant is still usable and audits the use.
func (access *EmergencyAccess) Validate(ctx context.Context, grantID string) (EmergencyGrant, error) {
	grantID = strings.TrimSpace(grantID)
	access.mu.Lock()
	grant, ok := access.grants[grantID]
	access.mu.Unlock()
	if !ok || !grant.MFAVerified {
		return EmergencyGrant{}, ErrEmergencyInvalid
	}
	if !access.now().Before(grant.ExpiresAt) {
		_ = access.record(ctx, KindEmergencyExpired, grant.TenantID, grant.ID, grant.ReasonCode, Attribution{
			EffectivePrincipal: grant.ActorID, RequestingHuman: grant.ActorID, Origin: OriginEmergency,
		})
		_ = access.alerter().AlertEmergencyAccess(ctx, grant, "expired")
		return EmergencyGrant{}, ErrEmergencyExpired
	}
	attr := Attribution{EffectivePrincipal: grant.ActorID, RequestingHuman: grant.ActorID, Origin: OriginEmergency}
	if err := access.record(ctx, KindEmergencyUsed, grant.TenantID, grant.ID, grant.ReasonCode, attr); err != nil {
		return EmergencyGrant{}, err
	}
	if err := access.alerter().AlertEmergencyAccess(ctx, grant, "used"); err != nil {
		return EmergencyGrant{}, err
	}
	return grant, nil
}

func (access *EmergencyAccess) record(ctx context.Context, kind, tenantID, grantID, reasonCode string, attr Attribution) error {
	if access == nil || access.Recorder == nil {
		return nil
	}
	return access.Recorder.RecordEmergency(ctx, kind, tenantID, grantID, reasonCode, attr)
}

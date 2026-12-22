package entity

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"time"
)

// InviteStatus is the state of an email invite.
type InviteStatus string

const (
	InvitePending  InviteStatus = "pending"  // its code opens one account
	InviteConsumed InviteStatus = "consumed" // an account was registered with it
	InviteRevoked  InviteStatus = "revoked"  // the account of its email was deleted
	InviteExpired  InviteStatus = "expired"  // pending past expires_at; read, never stored
)

// InviteLifetime is how long an issued code can be used.
const InviteLifetime = 7 * 24 * time.Hour

// ErrInviteNotUsable means the invite's status or code does not allow the
// change: for a registration, the code was already used, replaced or revoked.
var ErrInviteNotUsable = errors.New("invite is not usable")

// inviteMoves lists every allowed change. Going to pending issues a new code,
// or gives back a code whose registration failed.
var inviteMoves = map[InviteStatus][]InviteStatus{
	InvitePending:  {InvitePending, InviteConsumed, InviteRevoked, InviteExpired},
	InviteConsumed: {InvitePending, InviteRevoked},
	InviteRevoked:  {InvitePending, InviteRevoked},
	InviteExpired:  {InvitePending, InviteRevoked},
}

// CanMoveTo reports whether an invite may go from status to next.
func (status InviteStatus) CanMoveTo(next InviteStatus) bool {
	return slices.Contains(inviteMoves[status], next)
}

// UserEmailInvite holds the email invite entity fields
type UserEmailInvite struct {
	ID         string       `firestore:"_id,omitempty"`
	TenantID   string       `firestore:"tenant_id"`
	Code       string       `firestore:"code"`
	Email      string       `firestore:"email"`
	Status     InviteStatus `firestore:"status"`
	ExpiresAt  int          `firestore:"expires_at"`
	VerifiedAt *int         `firestore:"verified_at"`
	CreatedAt  int          `firestore:"created_at"`
	UpdatedAt  int          `firestore:"updated_at"`
}

// GetModelName returns the model name of user email invite entity that can be used for naming schemas
func (entity *UserEmailInvite) GetModelName() string {
	return "user_email_invites"
}

// NormalizeInviteEmail returns the form invites are stored and looked up with.
func NormalizeInviteEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// UserEmailInviteDocumentID is the same for every invite of one email in one
// tenant: of two created at once, the store refuses the second.
func UserEmailInviteDocumentID(tenantID, email string) string {
	sum := sha256.Sum256([]byte(tenantID + "\x00" + NormalizeInviteEmail(email)))
	return hex.EncodeToString(sum[:])
}

// StatusAt returns the status of the invite at a time. Invites written before
// the status field have only verified_at, which a resend did not clear: a code
// that expires more than a lifetime after verified_at was issued after it. A
// status this code does not know opens no account: it reads as revoked.
func (entity UserEmailInvite) StatusAt(now time.Time) InviteStatus {
	switch {
	case entity.Status == InviteConsumed || entity.Status == InviteRevoked:
		return entity.Status
	case entity.Status != "" && entity.Status != InvitePending:
		return InviteRevoked
	case entity.VerifiedAt != nil && entity.ExpiresAt <= *entity.VerifiedAt+int(InviteLifetime.Seconds()):
		return InviteConsumed
	case now.Unix() > int64(entity.ExpiresAt):
		return InviteExpired
	}
	return InvitePending
}

// moveTo is the only writer of the status.
func (entity *UserEmailInvite) moveTo(next InviteStatus, now time.Time) error {
	if !entity.StatusAt(now).CanMoveTo(next) {
		return ErrInviteNotUsable
	}
	entity.Status = next
	entity.UpdatedAt = int(now.Unix())
	return nil
}

// Consume uses the code for one registration.
func (entity *UserEmailInvite) Consume(code string, now time.Time) error {
	if code == "" || entity.Code != code {
		return ErrInviteNotUsable
	}
	if err := entity.moveTo(InviteConsumed, now); err != nil {
		return err
	}
	verifiedAt := int(now.Unix())
	entity.VerifiedAt = &verifiedAt
	return nil
}

// GiveBack makes the code usable again after its registration failed.
func (entity *UserEmailInvite) GiveBack(code string, now time.Time) error {
	if entity.StatusAt(now) != InviteConsumed || entity.Code != code {
		return ErrInviteNotUsable
	}
	if err := entity.moveTo(InvitePending, now); err != nil {
		return err
	}
	entity.VerifiedAt = nil
	return nil
}

// Reissue replaces the code; the previous one stops working. A used invite
// belongs to an account, maybe one that is being created right now: it is
// issued again only once the deletion of the account has revoked it. Invites
// used before the status field do not say so: the caller looks for the account.
func (entity *UserEmailInvite) Reissue(code string, now time.Time) error {
	if entity.Status == InviteConsumed {
		return ErrInviteNotUsable
	}
	if err := entity.moveTo(InvitePending, now); err != nil {
		return err
	}
	entity.Code = code
	entity.ExpiresAt = int(now.Add(InviteLifetime).Unix())
	entity.VerifiedAt = nil
	return nil
}

// Revoke ends the invite when the account of its email is deleted.
func (entity *UserEmailInvite) Revoke(now time.Time) error {
	return entity.moveTo(InviteRevoked, now)
}

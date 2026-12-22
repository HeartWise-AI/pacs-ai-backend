package entity

import (
	"testing"
	"time"
)

func inviteIn(status InviteStatus, now time.Time) UserEmailInvite {
	invite := UserEmailInvite{ID: "i", Code: "code", Status: status, ExpiresAt: int(now.Add(time.Hour).Unix())}
	switch status {
	case InviteConsumed:
		verifiedAt := int(now.Unix())
		invite.VerifiedAt = &verifiedAt
	case InviteExpired:
		invite.Status, invite.ExpiresAt = InvitePending, int(now.Add(-time.Hour).Unix())
	}
	return invite
}

func TestInviteMovesEveryPair(t *testing.T) {
	now := time.Now()
	allowed := map[[2]InviteStatus]bool{
		{InvitePending, InvitePending}: true, {InvitePending, InviteConsumed}: true,
		{InvitePending, InviteRevoked}: true, {InvitePending, InviteExpired}: true,
		{InviteConsumed, InvitePending}: true, {InviteConsumed, InviteRevoked}: true,
		{InviteRevoked, InvitePending}: true, {InviteRevoked, InviteRevoked}: true,
		{InviteExpired, InvitePending}: true, {InviteExpired, InviteRevoked}: true,
	}
	all := []InviteStatus{InvitePending, InviteConsumed, InviteRevoked, InviteExpired}
	change := map[InviteStatus]func(*UserEmailInvite) error{
		InvitePending:  func(i *UserEmailInvite) error { return i.Reissue("new", now) },
		InviteConsumed: func(i *UserEmailInvite) error { return i.Consume("code", now) },
		InviteRevoked:  func(i *UserEmailInvite) error { return i.Revoke(now) },
	}
	for _, from := range all {
		if got := inviteIn(from, now).StatusAt(now); got != from {
			t.Fatalf("%s reads as %s", from, got)
		}
		for _, to := range all {
			want := allowed[[2]InviteStatus{from, to}]
			if from.CanMoveTo(to) != want {
				t.Errorf("%s -> %s = %v, want %v", from, to, !want, want)
			}
			if change[to] == nil {
				continue // expired is reached by time only
			}
			invite := inviteIn(from, now)
			move := change[to]
			if from == InviteConsumed && to == InvitePending {
				if invite.Reissue("new", now) == nil {
					t.Error("the invite of an account was issued again")
				}
				move = func(i *UserEmailInvite) error { return i.GiveBack("code", now) }
			}
			err := move(&invite)
			if (err == nil) != want {
				t.Errorf("%s -> %s wrote %v, want allowed=%v", from, to, err, want)
			}
			if err == nil && invite.StatusAt(now) != to {
				t.Errorf("%s -> %s left %s", from, to, invite.StatusAt(now))
			}
			if err != nil && invite.StatusAt(now) != from {
				t.Errorf("refused %s -> %s changed the invite", from, to)
			}
		}
	}
	pending := inviteIn(InvitePending, now)
	if pending.StatusAt(now.Add(2*time.Hour)) != InviteExpired {
		t.Error("a pending invite must expire by itself")
	}
}

func TestInviteCodeChecks(t *testing.T) {
	now := time.Now()
	invite := inviteIn(InvitePending, now)
	if invite.Consume("other", now) == nil || invite.Consume("", now) == nil {
		t.Error("a wrong code was accepted")
	}
	if invite.GiveBack("code", now) == nil {
		t.Error("a pending invite has nothing to give back")
	}
	if err := invite.Consume("code", now); err != nil {
		t.Fatal(err)
	}
	if invite.GiveBack("other", now) == nil {
		t.Error("another registration's code was given back")
	}
	if err := invite.GiveBack("code", now); err != nil || invite.StatusAt(now) != InvitePending || invite.VerifiedAt != nil {
		t.Errorf("give back: %v, %+v", err, invite)
	}
}

func TestInvitesWithoutStatusReadTheirState(t *testing.T) {
	now := time.Now()
	issued := now.Add(-48 * time.Hour)
	verifiedAt := int(issued.Add(time.Hour).Unix())
	legacy := UserEmailInvite{ExpiresAt: int(issued.Add(InviteLifetime).Unix())}
	if legacy.StatusAt(now) != InvitePending || legacy.StatusAt(now.Add(InviteLifetime)) != InviteExpired {
		t.Error("unused legacy invite")
	}
	legacy.VerifiedAt = &verifiedAt
	if legacy.StatusAt(now) != InviteConsumed {
		t.Error("used legacy invite")
	}
	legacy.ExpiresAt = int(now.Add(InviteLifetime).Unix())
	if legacy.StatusAt(now) != InvitePending {
		t.Error("a legacy invite resent after its use has a new, unused code")
	}
}

func TestUnknownInviteStatusOpensNoAccount(t *testing.T) {
	now := time.Now()
	invite := inviteIn("suspended", now)
	if invite.StatusAt(now) != InviteRevoked || invite.Consume("code", now) == nil {
		t.Error("an unknown status was usable")
	}
}

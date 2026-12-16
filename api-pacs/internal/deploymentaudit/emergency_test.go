package deploymentaudit

import (
	"context"
	"sync"
	"testing"
	"time"
)

type recordingAlerter struct {
	mu     sync.Mutex
	events []string
}

func (alerter *recordingAlerter) AlertEmergencyAccess(_ context.Context, grant EmergencyGrant, reason string) error {
	alerter.mu.Lock()
	defer alerter.mu.Unlock()
	alerter.events = append(alerter.events, reason+":"+grant.ID)
	return nil
}

func TestEmergencyAccessRequiresMFAExpiryAndAlerts(t *testing.T) {
	store := NewMemoryStore()
	recorder := &Recorder{Store: store, SiteID: "site-a"}
	alerter := &recordingAlerter{}
	now := time.Unix(1700000000, 0).UTC()
	access := &EmergencyAccess{
		Recorder: recorder,
		Alerter:  alerter,
		SiteID:   "site-a",
		Now:      func() time.Time { return now },
		NewID:    func() string { return "grant-1" },
	}

	if _, err := access.Grant(context.Background(), "tenant-a", "oncall", "break_glass", false, time.Minute); err != ErrEmergencyMFARequired {
		t.Fatalf("mfa = %v", err)
	}
	grant, err := access.Grant(context.Background(), "tenant-a", "oncall", "break_glass", true, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if !grant.MFAVerified || grant.ExpiresAt.Before(now) {
		t.Fatalf("grant = %+v", grant)
	}
	if _, err := access.Validate(context.Background(), grant.ID); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	if _, err := access.Validate(context.Background(), grant.ID); err != ErrEmergencyExpired {
		t.Fatalf("expired = %v", err)
	}
	alerter.mu.Lock()
	defer alerter.mu.Unlock()
	if len(alerter.events) < 3 {
		t.Fatalf("alerts = %v", alerter.events)
	}
	page, err := store.ListByTenant(context.Background(), "tenant-a", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, event := range page.Events {
		kinds[event.Kind] = true
		if event.Attribution.Origin != OriginEmergency {
			t.Fatalf("origin = %s", event.Attribution.Origin)
		}
	}
	for _, kind := range []string{KindEmergencyDenied, KindEmergencyGranted, KindEmergencyUsed, KindEmergencyExpired} {
		if !kinds[kind] {
			t.Fatalf("missing kind %s in %#v", kind, kinds)
		}
	}
}

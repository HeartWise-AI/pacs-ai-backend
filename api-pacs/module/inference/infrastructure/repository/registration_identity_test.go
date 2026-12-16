package repository

import (
	"testing"

	apiError "api-pacs/internal/errors"
)

func TestRegistrationIdentityKeyNormalizesDisplayLabelCase(t *testing.T) {
	first, err := registrationIdentityKey("tenant-a", "CathEF-CLIP")
	if err != nil {
		t.Fatal(err)
	}
	second, err := registrationIdentityKey(" tenant-a ", "cathef-clip")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("renamed display labels must share one key: %q vs %q", first, second)
	}
	if first != "tenant-a/cathef-clip" {
		t.Fatalf("unexpected key %q", first)
	}
}

func TestRegistrationIdentityKeyRejectsEmptyParts(t *testing.T) {
	if _, err := registrationIdentityKey("", "model"); err == nil || err.Error() != apiError.InvalidPayload {
		t.Fatalf("empty tenant: %v", err)
	}
	if _, err := registrationIdentityKey("tenant", " "); err == nil || err.Error() != apiError.InvalidPayload {
		t.Fatalf("empty name: %v", err)
	}
}

func TestRegistrationIdentityKeyKeepsDistinctTenantsSeparate(t *testing.T) {
	left, err := registrationIdentityKey("tenant-a", "Model")
	if err != nil {
		t.Fatal(err)
	}
	right, err := registrationIdentityKey("tenant-b", "Model")
	if err != nil {
		t.Fatal(err)
	}
	if left == right {
		t.Fatal("distinct tenants must not share a registration key")
	}
}

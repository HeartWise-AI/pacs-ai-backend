package logredact

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestPseudonymIsAFullKeyedHashPerTenant(t *testing.T) {
	SetKeyForTest("test-key")

	got := Pseudonym("tenant-a", KindStudy, "1.2.840.113619.2.55.3.604688119")
	if !IsPseudonym(got) {
		t.Fatalf("pseudonym %q is not 64 lower-case hex", got)
	}

	// HMAC(HMAC(key, "pacs-ai/pseudonym/v1/" + tenant), kind + ":" + value)
	tenantKey := hmac.New(sha256.New, []byte("test-key"))
	tenantKey.Write([]byte("pacs-ai/pseudonym/v1/tenant-a"))
	mac := hmac.New(sha256.New, tenantKey.Sum(nil))
	mac.Write([]byte("study:1.2.840.113619.2.55.3.604688119"))
	if want := hex.EncodeToString(mac.Sum(nil)); got != want {
		t.Fatalf("pseudonym = %s, want %s", got, want)
	}

	if Pseudonym("tenant-b", KindStudy, "1.2.840.113619.2.55.3.604688119") == got {
		t.Fatal("two tenants share a pseudonym: the log could be joined across tenants")
	}
	if Pseudonym("tenant-a", KindSeries, "1.2.840.113619.2.55.3.604688119") == got {
		t.Fatal("the kind is not part of the hashed input")
	}
}

func TestPseudonymNormalisesEmailsAndKeepsEmptyValuesEmpty(t *testing.T) {
	SetKeyForTest("test-key")

	if Pseudonym("t", KindEmail, " Dr.Who@Example.org ") != Pseudonym("t", KindEmail, "dr.who@example.org") {
		t.Fatal("the same email in another case gets another pseudonym")
	}
	if Pseudonym("t", KindName, "Who") == Pseudonym("t", KindName, "who") {
		t.Fatal("names must not be case-folded (only emails are)")
	}
	if Pseudonym("t", KindEmail, "  ") != "" {
		t.Fatal("an empty value must stay empty, not hash to a constant")
	}
	if got := Pseudonyms("t", KindSeries, []string{"1.2.3.4.5", ""}); len(got) != 2 || !IsPseudonym(got[0]) || got[1] != "" {
		t.Fatalf("Pseudonyms = %v", got)
	}
	if Pseudonyms("t", KindSeries, nil) != nil {
		t.Fatal("nil in, nil out")
	}
}

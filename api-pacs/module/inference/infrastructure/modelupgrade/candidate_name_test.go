package modelupgrade

import (
	"regexp"
	"strings"
	"testing"
)

func TestNewCandidateContainerNameDNSLabel(t *testing.T) {
	tests := []struct{ name, active, base string }{
		{"first upgrade", "DeepCORO-MACE", "deepcoro-mace"},
		{"reported MACE failure", "DeepCORO-MACE-candidate-3f7ef28600fd-candidate-ef75880bf740", "deepcoro-mace"},
		{"next DeepRV upgrade", "DeepRV-CLIP-candidate-7e73ae582ce8-candidate-93f7bfb9ccbd", "deeprv-clip"},
		{"already overlong", "DeepCORO-MACE-candidate-3f7ef28600fd-candidate-ef75880bf740-candidate-b44676dc6667", "deepcoro-mace"},
		{"Docker name prefix", "/DeepCORO-MACE", "deepcoro-mace"},
		{"non DNS characters", "  My_Model.v2  ", "my-model-v2"},
		{"long base", strings.Repeat("a", 100), strings.Repeat("a", 40)},
		{"truncate at separator", strings.Repeat("a", 39) + "-more", strings.Repeat("a", 39)},
		{"empty", "", "model"},
		{"only separators", "-_./", "model"},
		{"non ASCII", "模型", "model"},
		{"candidate word is not a generated suffix", "model-candidate-special", "model-candidate-special"},
		{"non hex suffix is preserved", "model-candidate-zzzzzzzzzzzz", "model-candidate-zzzzzzzzzzzz"},
	}
	label := regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)
	suffix := regexp.MustCompile(`-candidate-[0-9a-f]{12}$`)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			name, err := newCandidateContainerName(tc.active)
			if err != nil {
				t.Fatal(err)
			}
			if len(name) > 63 || !label.MatchString(name) {
				t.Fatalf("not a DNS-safe label: %q (%d bytes)", name, len(name))
			}
			if !suffix.MatchString(name) || suffix.ReplaceAllString(name, "") != tc.base {
				t.Fatalf("got %q; want base %q plus generated suffix", name, tc.base)
			}
		})
	}
}

func TestNewCandidateContainerNameRepeatedUpgrades(t *testing.T) {
	name := "DeepCORO-MACE"
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		var err error
		name, err = newCandidateContainerName(name)
		if err != nil {
			t.Fatal(err)
		}
		if len(name) > 63 || strings.Count(name, "-candidate-") != 1 || !strings.HasPrefix(name, "deepcoro-mace-candidate-") {
			t.Fatalf("upgrade %d accumulated an unsafe name: %q", i, name)
		}
		if seen[name] {
			t.Fatalf("duplicate candidate name %q", name)
		}
		seen[name] = true
	}
}

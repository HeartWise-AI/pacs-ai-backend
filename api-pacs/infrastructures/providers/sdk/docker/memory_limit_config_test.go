package docker

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	dockertypes "api-pacs/infrastructures/providers/sdk/docker/types"
)

func TestConfiguredMemoryLimit(t *testing.T) {
	for raw, want := range map[string]int64{"": 64, " ": 64, "32": 32, " 128 ": 128, "4": 4, "1024": 1024} {
		var logged bytes.Buffer
		log.SetOutput(&logged)
		sdk, err := NewClient(dockertypes.Config{ModelMemoryLimitGiB: raw})
		log.SetOutput(os.Stderr)
		if err != nil {
			t.Fatalf("%q: %v", raw, err)
		}
		if sdk.ModelMemoryLimit != want*gib {
			t.Errorf("%q: limit = %d, want %d GiB", raw, sdk.ModelMemoryLimit, want)
		}
		if strings.Count(logged.String(), "host memory limit of a model container") != 1 {
			t.Errorf("%q: the limit must be logged once, got %q", raw, logged.String())
		}
	}
	// 17179869184 is a value in bytes; zero would mean no limit.
	for _, raw := range []string{"0", "-1", "3", "1025", "17179869184", "64g", "1.5", "unlimited"} {
		if _, err := NewClient(dockertypes.Config{ModelMemoryLimitGiB: raw}); err == nil || !strings.Contains(err.Error(), "MODEL_CONTAINER_MEMORY_LIMIT_GIB") {
			t.Errorf("%q must be refused by name, got %v", raw, err)
		}
	}
}

// Changing the setting, up or down, reaches the containers api-pacs limited.
func TestSwitchFollowsAChangedSetting(t *testing.T) {
	before, host := switchMemory(&DockerSDK{ModelMemoryLimit: 32 * gib}, 0, nil, false)
	for _, limit := range []int64{24 * gib, 96 * gib} {
		_, next := switchMemory(&DockerSDK{ModelMemoryLimit: limit}, host.Memory, before.Labels, false)
		if next.Memory != limit || next.MemorySwap != limit {
			t.Errorf("limit = %d GiB, swap = %d GiB, want %d GiB", next.Memory/gib, next.MemorySwap/gib, limit/gib)
		}
	}
}

func TestMemoryLimitOverHalfOfTheHostIsAWarning(t *testing.T) {
	for _, test := range []struct {
		limit, host int64
		warn        bool
	}{
		{64 * gib, 62 * gib, true}, // the documented minimum host, setting left out
		{32 * gib, 64*gib - 1, true},
		{32 * gib, 64 * gib, false},
		{64 * gib, 502 * gib, false},
		{64 * gib, 0, false}, // unknown
	} {
		warning := memoryLimitWarning(test.limit, test.host)
		if (warning != "") != test.warn {
			t.Errorf("limit %d GiB on a host with %d GiB: warning = %q", test.limit/gib, test.host/gib, warning)
		}
		if test.warn && !strings.Contains(warning, "MODEL_CONTAINER_MEMORY_LIMIT_GIB") {
			t.Errorf("the warning must name the setting: %q", warning)
		}
	}
}

// The RAM is the Docker daemon's. A daemon that does not answer never keeps
// api-pacs from starting.
func TestNewClientChecksTheLimitAgainstTheHost(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"small host": {http.StatusOK, `{"MemTotal":66571993088}`, "more than half of the 62 GiB of this host"},
		"large host": {http.StatusOK, `{"MemTotal":539021541376}`, ""},
		"no answer":  {http.StatusInternalServerError, `{"message":"down"}`, "cannot compare"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if strings.HasSuffix(r.URL.Path, "/info") {
					w.WriteHeader(test.status)
					_, _ = w.Write([]byte(test.body))
				}
			}))
			defer server.Close()
			t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			if _, err := NewClient(dockertypes.Config{}); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(logged.String(), "WARNING"); got != (test.want != "") || !strings.Contains(logged.String(), test.want) {
				t.Fatalf("log = %q, want %q", logged.String(), test.want)
			}
		})
	}
}

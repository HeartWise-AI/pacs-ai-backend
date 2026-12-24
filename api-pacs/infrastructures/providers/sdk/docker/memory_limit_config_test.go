package docker

import (
	"bytes"
	"log"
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

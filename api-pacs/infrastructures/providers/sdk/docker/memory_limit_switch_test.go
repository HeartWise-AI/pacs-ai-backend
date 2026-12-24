package docker

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"

	dockertypes "api-pacs/infrastructures/providers/sdk/docker/types"
)

const gib int64 = 1 << 30

// switchMemory returns the candidate that would replace a container with this
// memory limit and these labels.
func switchMemory(sdk *DockerSDK, memory int64, labels map[string]string, keep bool) (*container.Config, *container.HostConfig) {
	config, host, _ := sdk.candidateContainerConfigs(dockertypes.CreateCandidateContainer{
		Image: "heartwise/model:2", KeepActiveConfiguration: keep,
	}, container.InspectResponse{
		Name:            "/model",
		HostConfig:      &container.HostConfig{Resources: container.Resources{Memory: memory, MemorySwap: memory}},
		Config:          &container.Config{Labels: labels},
		NetworkSettings: &container.NetworkSettings{},
	})
	return config, host
}

func TestSwitchChoosesTheMemoryLimit(t *testing.T) {
	for name, test := range map[string]struct{ active, want int64 }{
		"no limit":                    {0, 64 * gib},
		"former default":              {16 * gib, 64 * gib}, // OOM-killed large PCI exams on 2026-12-23
		"higher, set by an operator":  {128 * gib, 128 * gib},
		"lower, set by an operator":   {8 * gib, 8 * gib},
		"already the current default": {64 * gib, 64 * gib},
	} {
		for _, keep := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				_, host := switchMemory(&DockerSDK{}, test.active, nil, keep)
				if host.Memory != test.want || host.MemorySwap != test.want {
					t.Fatalf("keep=%v: memory = %d GiB, swap = %d GiB, want %d GiB", keep, host.Memory/gib, host.MemorySwap/gib, test.want/gib)
				}
			})
		}
	}
}

// An operator's limit survives any number of switches, also when it equals the
// former default or was set with docker update on a container made by api-pacs.
func TestOperatorMemoryLimitSurvivesEverySwitch(t *testing.T) {
	sdk := &DockerSDK{}
	for _, operator := range []int64{16 * gib, 32 * gib, 200 * gib} {
		config, _ := switchMemory(sdk, 0, nil, false) // made by api-pacs
		labels := config.Labels
		for generation := 1; generation <= 3; generation++ {
			next, host := switchMemory(sdk, operator, labels, generation == 2)
			if host.Memory != operator {
				t.Fatalf("switch %d: %d GiB became %d GiB", generation, operator/gib, host.Memory/gib)
			}
			labels = next.Labels
		}
	}
}

// The guide raises a running container with docker update to the configured
// value. That is not a limit of its own: it follows a later change, also when
// an earlier switch took it for an operator's.
func TestLimitEqualToTheSettingFollowsLaterChanges(t *testing.T) {
	for _, labels := range []map[string]string{nil, {memoryLimitLabel: operatorMemoryLimit}} {
		config, host := switchMemory(&DockerSDK{ModelMemoryLimit: 64 * gib}, 64*gib, labels, false)
		if host.Memory != 64*gib {
			t.Fatalf("limit = %d GiB, want 64", host.Memory/gib)
		}
		for _, limit := range []int64{32 * gib, 128 * gib} {
			if _, next := switchMemory(&DockerSDK{ModelMemoryLimit: limit}, 64*gib, config.Labels, false); next.Memory != limit {
				t.Errorf("labels %v: limit = %d GiB after the setting changed to %d", labels, next.Memory/gib, limit/gib)
			}
		}
	}
}

func TestEverySwitchLogsWhichRuleChoseTheLimit(t *testing.T) {
	for name, test := range map[string]struct {
		memory int64
		labels map[string]string
		want   string
	}{
		"none":     {0, nil, "memory limit 64.0 GiB: configured value, the active container has none"},
		"former":   {16 * gib, nil, "memory limit 64.0 GiB: configured value, replaces the former default of 16 GiB"},
		"same":     {64 * gib, nil, "memory limit 64.0 GiB: configured value, same as the active container"},
		"api-pacs": {32 * gib, map[string]string{memoryLimitLabel: "34359738368"}, "memory limit 64.0 GiB: configured value, replaces 32.0 GiB chosen by api-pacs"},
		"operator": {48 * gib, nil, "memory limit 48.0 GiB: kept, set by an operator (configured: 64.0 GiB)"},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			defer log.SetOutput(os.Stderr)
			switchMemory(&DockerSDK{}, test.memory, test.labels, false)
			if !strings.Contains(logged.String(), "[docker] candidate for model: "+test.want+"\n") {
				t.Fatalf("log = %q, want %q", logged.String(), test.want)
			}
		})
	}
}

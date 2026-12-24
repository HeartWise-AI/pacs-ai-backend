package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	dockertypes "api-pacs/infrastructures/providers/sdk/docker/types"
)

const (
	modelContainerMemoryMin int64 = 4 * 1024 * 1024 * 1024
	modelContainerMemoryMax int64 = 64 * 1024 * 1024 * 1024
)

func assertFiniteContainerMemory(t *testing.T, host *container.HostConfig) {
	t.Helper()
	if host == nil {
		t.Fatal("host config is missing")
	}
	if host.Memory < modelContainerMemoryMin || host.Memory > modelContainerMemoryMax {
		t.Fatalf("container memory = %d, want a limit from %d to %d", host.Memory, modelContainerMemoryMin, modelContainerMemoryMax)
	}
	if host.MemorySwap != host.Memory {
		t.Fatalf("container memory swap = %d, want the same limit as memory (%d)", host.MemorySwap, host.Memory)
	}
}

func TestCreateContainerSetsAFiniteMemoryLimit(t *testing.T) {
	var created struct {
		HostConfig *container.HostConfig `json:"HostConfig"`
		Labels     map[string]string     `json:"Labels"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/_ping":
			w.Header().Set("API-Version", "1.47")
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"ID":"daemon","Runtimes":{}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/containers/create"):
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				t.Errorf("decode create request: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"Id":"model-id","Warnings":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	api, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()

	id, err := (&DockerSDK{Client: api, Network: "pacs-net", ModelMemoryLimit: 32 * gib}).CreateContainer(context.Background(), dockertypes.CreateContainer{
		Name:  "deepcoro-cto",
		Image: "heartwise/deepcoro-cto:2.0.6",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "model-id" {
		t.Fatalf("container id = %q", id)
	}
	assertFiniteContainerMemory(t, created.HostConfig)
	if created.HostConfig.Memory != 32*gib {
		t.Errorf("memory = %d, want the configured 32 GiB", created.HostConfig.Memory)
	}
	// With another label the next switch would take this limit for an operator's.
	if label := created.Labels[memoryLimitLabel]; label != "34359738368" {
		t.Errorf("label = %q, want the limit in bytes", label)
	}
}

func TestCandidateContainerDoesNotKeepAnUnlimitedMemoryLimit(t *testing.T) {
	sdk := &DockerSDK{Network: "pacs-net"}
	_, hostConfig, _ := sdk.candidateContainerConfigs(dockertypes.CreateCandidateContainer{
		Image: "heartwise/deepcoro-cto:2.0.6",
		Envs:  []string{"SETTING=current"},
	}, container.InspectResponse{
		Name: "/deepcoro-cto",
		HostConfig: &container.HostConfig{
			ShmSize: 2 * 1024 * 1024 * 1024,
		},
		Config:          &container.Config{},
		NetworkSettings: &container.NetworkSettings{},
	})
	assertFiniteContainerMemory(t, hostConfig)
	if hostConfig.ShmSize != 2*1024*1024*1024 {
		t.Fatalf("shared memory = %d", hostConfig.ShmSize)
	}
}

package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/client"

	dockertypes "api-pacs/infrastructures/providers/sdk/docker/types"
)

// A model container with no memory limit can spend the host's RAM. 8 GiB is
// enough for the MACE resident set and still a container limit.
const maxModelContainerMemory = 8 << 30

func assertModelMemoryLimit(t *testing.T, memory int64) {
	t.Helper()
	if memory <= 0 || memory > maxModelContainerMemory {
		t.Fatalf("model container memory limit = %d bytes, want a positive limit of at most %d", memory, maxModelContainerMemory)
	}
}

func TestCreateContainerSetsMemoryLimit(t *testing.T) {
	var created container.HostConfig
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"ID":"daemon","Runtimes":{}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/containers/create"):
			var request struct {
				HostConfig *container.HostConfig `json:"HostConfig"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode create request: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if request.HostConfig != nil {
				created = *request.HostConfig
			}
			_, _ = w.Write([]byte(`{"Id":"model-id","Warnings":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	cli, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	id, err := (&DockerSDK{Client: cli, Network: "pacs-net"}).CreateContainer(context.Background(), dockertypes.CreateContainer{
		Name:  "deepcoro-mace",
		Image: "heartwise/deepcoro-mace:1.0.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "model-id" {
		t.Fatalf("container id = %q", id)
	}
	assertModelMemoryLimit(t, created.Memory)
}

func TestCandidateContainerWithoutMemoryLimitGetsOne(t *testing.T) {
	sdk := &DockerSDK{Network: "pacs-net"}
	active := container.InspectResponse{
		Name: "/deepcoro-mace",
		HostConfig: &container.HostConfig{
			ShmSize: 2 << 30,
		},
		Config: &container.Config{},
		NetworkSettings: &container.NetworkSettings{Networks: map[string]*network.EndpointSettings{
			"pacs-net": {},
		}},
	}
	_, host, _ := sdk.candidateContainerConfigs(dockertypes.CreateCandidateContainer{
		Name:  "deepcoro-mace-candidate",
		Image: "heartwise/deepcoro-mace:1.0.5",
	}, active)
	assertModelMemoryLimit(t, host.Memory)
	if host.ShmSize != 2<<30 {
		t.Fatalf("shared memory = %d", host.ShmSize)
	}
}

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

// Docker Engine 28.3.3 applies a cgroup memory limit only when Memory is
// positive (daemon/daemon_unix.go getMemoryResources). MemorySwap below zero
// requests unlimited swap. 64 GiB is enough for this model's weights and still
// bounds one container.
const maxModelContainerMemory int64 = 64 << 30

func assertContainerMemoryLimit(t *testing.T, host *container.HostConfig) {
	t.Helper()
	if host == nil || host.Memory <= 0 || host.Memory > maxModelContainerMemory || host.MemorySwap < 0 {
		memory, swap := int64(0), int64(0)
		if host != nil {
			memory, swap = host.Memory, host.MemorySwap
		}
		t.Fatalf("container memory limit = %d swap = %d, want a positive memory limit no higher than %d and a non-negative swap limit", memory, swap, maxModelContainerMemory)
	}
}

func TestCreateContainerSetsAMemoryLimit(t *testing.T) {
	var created container.HostConfig
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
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
			_, _ = w.Write([]byte(`{"Id":"model-container","Warnings":[]}`))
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

	id, err := (&DockerSDK{Client: api, Network: "pacs-net"}).CreateContainer(context.Background(), dockertypes.CreateContainer{
		Name:  "medgemma",
		Image: "heartwise/medgemma:1.5.3",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "model-container" {
		t.Fatalf("container id = %q", id)
	}
	assertContainerMemoryLimit(t, &created)
}

func TestCreateCandidateContainerSetsAMemoryLimitWhenActiveHasNone(t *testing.T) {
	var created container.HostConfig
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/active/json"):
			_ = json.NewEncoder(w).Encode(container.InspectResponse{
				ID:   "active-id",
				Name: "/medgemma",
				HostConfig: &container.HostConfig{
					ShmSize: 2 * 1024 * 1024 * 1024,
				},
				Config: &container.Config{
					ExposedPorts: network.PortSet{network.MustParsePort("80/tcp"): struct{}{}},
				},
				NetworkSettings: &container.NetworkSettings{
					Networks: map[string]*network.EndpointSettings{"pacs-net": {}},
				},
			})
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
			_, _ = w.Write([]byte(`{"Id":"candidate-id","Warnings":[]}`))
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

	id, err := (&DockerSDK{Client: api, Network: "pacs-net"}).CreateCandidateContainer(context.Background(), dockertypes.CreateCandidateContainer{
		Name:              "medgemma-candidate",
		Image:             "heartwise/medgemma:1.5.3",
		ActiveContainerID: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "candidate-id" {
		t.Fatalf("candidate id = %q", id)
	}
	assertContainerMemoryLimit(t, &created)
}

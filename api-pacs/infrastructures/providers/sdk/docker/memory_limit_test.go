package docker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	dockertypes "api-pacs/infrastructures/providers/sdk/docker/types"
)

// Docker's getMemoryResources sets a cgroup limit only when Memory > 0
// (moby docker-v29.10.1 daemon/daemon_unix.go). A value above this cap does
// not keep one model container from exhausting the host.
const maxModelContainerMemory int64 = 16 << 30

func TestCreateContainerSetsAHostMemoryLimit(t *testing.T) {
	var created container.CreateRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Runtimes":{}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Id":"model-container"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	apiClient, err := client.NewClientWithOpts(
		client.WithHost(server.URL),
		client.WithAPIVersion("1.57"),
		client.WithHTTPClient(server.Client()),
	)
	if err != nil {
		t.Fatal(err)
	}
	sdk := &DockerSDK{Client: apiClient, Network: "pacs"}
	id, err := sdk.CreateContainer(context.Background(), dockertypes.CreateContainer{
		Name:  "echoprime",
		Image: "example.invalid/echoprime:1.2.4",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "model-container" {
		t.Fatalf("container id = %q", id)
	}
	assertHostMemoryLimit(t, created.HostConfig)
}

func TestCandidateContainerIsMemoryLimitedWhenActiveIsNot(t *testing.T) {
	var created container.CreateRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/containers/active/json"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Name":"/echoprime","Config":{"Image":"example.invalid/echoprime:1.2.4"},"HostConfig":{"ShmSize":2147483648,"Memory":0}}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/containers/create"):
			if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"Id":"candidate-container"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	apiClient, err := client.NewClientWithOpts(
		client.WithHost(server.URL),
		client.WithAPIVersion("1.57"),
		client.WithHTTPClient(server.Client()),
	)
	if err != nil {
		t.Fatal(err)
	}
	sdk := &DockerSDK{Client: apiClient, Network: "pacs"}
	id, err := sdk.CreateCandidateContainer(context.Background(), dockertypes.CreateCandidateContainer{
		Name:              "echoprime-candidate",
		Image:             "example.invalid/echoprime:1.2.4",
		ActiveContainerID: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "candidate-container" {
		t.Fatalf("container id = %q", id)
	}
	assertHostMemoryLimit(t, created.HostConfig)
}

func assertHostMemoryLimit(t *testing.T, hostConfig *container.HostConfig) {
	t.Helper()
	if hostConfig == nil {
		t.Fatal("host config is missing")
	}
	if hostConfig.Memory <= 0 || hostConfig.Memory > maxModelContainerMemory {
		t.Fatalf("container memory limit = %d bytes, want 1 byte through %d", hostConfig.Memory, maxModelContainerMemory)
	}
}

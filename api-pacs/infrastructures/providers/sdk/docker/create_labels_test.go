package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/client"

	dockertypes "api-pacs/infrastructures/providers/sdk/docker/types"
)

func TestCreateContainerAppliesCallerLabels(t *testing.T) {
	var gotLabels map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info"):
			_, _ = w.Write([]byte(`{"ID":"daemon","Runtimes":{}}`))
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/containers/create"):
			var request struct {
				Labels map[string]string `json:"Labels"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Errorf("decode create request: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			gotLabels = request.Labels
			_, _ = w.Write([]byte(`{"Id":"labeled-container","Warnings":[]}`))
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
		Name:  "Labeled-Model",
		Image: "heartwisehub/pacs-ai-labeled-model:1.0.0",
		Labels: map[string]string{
			"ai.heartwise.pacs.registration.attempt": "attempt-1",
			"ai.heartwise.pacs.registration.tenant":  "tenant-a",
			"ai.heartwise.pacs.registration.name":    "Labeled-Model",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if id != "labeled-container" {
		t.Fatalf("container id = %q", id)
	}
	if gotLabels["ai.heartwise.pacs.registration.attempt"] != "attempt-1" {
		t.Fatalf("attempt label = %q", gotLabels["ai.heartwise.pacs.registration.attempt"])
	}
	if gotLabels[gpuPlacementNameLabel] != "Labeled-Model" {
		t.Fatalf("placement label = %q", gotLabels[gpuPlacementNameLabel])
	}
}

func TestCreateContainerWrapsNvidiaInfoFailureAsPreflight(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info") {
			http.Error(w, "info unavailable", http.StatusInternalServerError)
			return
		}
		t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()

	api, err := client.NewClientWithOpts(client.WithHost(server.URL), client.WithVersion("1.47"))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()

	_, err = (&DockerSDK{Client: api, Network: "pacs-net"}).CreateContainer(context.Background(), dockertypes.CreateContainer{
		Name:  "Preflight-Model",
		Image: "heartwisehub/pacs-ai-preflight-model:1.0.0",
	})
	if !dockertypes.IsCreatePreflight(err) {
		t.Fatalf("expected preflight error, got %v", err)
	}
}

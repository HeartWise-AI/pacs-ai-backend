package dockerinference

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLifecycleClientRejectsFailedAndInvalidResponses(t *testing.T) {
	for _, tt := range []struct {
		name, body string
		status     int
	}{
		{"HTTP failure", `{}`, 500},
		{"logical failure", `{"success":false,"data":{"state":"ERROR","loaded":false,"activeRequests":0,"lastUsedAt":null}}`, 200},
		{"missing state", `{"success":true,"data":{}}`, 200},
		{"unknown state", `{"success":true,"data":{"state":"WHAT","loaded":false,"activeRequests":0,"lastUsedAt":null}}`, 200},
		{"inconsistent", `{"success":true,"data":{"state":"UNLOADED","loaded":true,"activeRequests":0,"lastUsedAt":null}}`, 200},
		{"negative active", `{"success":true,"data":{"state":"ERROR","loaded":false,"activeRequests":-1,"lastUsedAt":null}}`, 200},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tt.status); w.Write([]byte(tt.body)) }))
			defer s.Close()
			_, err := (&DockerInferenceAPI{Addresses: serverAddresses(s)}).GetModelRuntime(context.Background(), testContainerName)
			if err == nil {
				t.Fatal("invalid response accepted")
			}
		})
	}
}

type controlTokensFake struct {
	tokens map[string]string
	err    error
}

func (f controlTokensFake) ModelControlToken(_ context.Context, name string) (string, error) {
	return f.tokens[name], f.err
}

func TestLifecyclePresentsTheNamedContainerControlToken(t *testing.T) {
	var authorization []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = append(authorization, r.Header.Get("Authorization"))
		w.Write([]byte(`{"success":true,"data":{"state":"UNLOADED","loaded":false,"activeRequests":0,"lastUsedAt":null}}`))
	}))
	defer s.Close()
	name := testContainerName
	client := &DockerInferenceAPI{ControlTokens: controlTokensFake{tokens: map[string]string{name: "placeholder-token"}}, Addresses: serverAddresses(s)}
	if _, err := client.UnloadModel(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if len(authorization) != 1 || authorization[0] != "Bearer placeholder-token" {
		t.Fatalf("authorization = %v", authorization)
	}

	failing := &DockerInferenceAPI{ControlTokens: controlTokensFake{err: errors.New("no such container")}, Addresses: serverAddresses(s)}
	if _, err := failing.UnloadModel(context.Background(), name); err == nil {
		t.Fatal("unload sent without resolving the container credential")
	}
	if len(authorization) != 1 {
		t.Fatalf("request sent after a credential lookup failure: %v", authorization)
	}
}

func TestLifecycleContextAndRedirects(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := (&DockerInferenceAPI{Addresses: serverAddresses(s)}).LoadModel(ctx, testContainerName)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context lost: %v", err)
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "http://forbidden.invalid", 307) }))
	defer redirect.Close()
	_, err = (&DockerInferenceAPI{Addresses: serverAddresses(redirect)}).LoadModel(context.Background(), testContainerName)
	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Fatalf("redirect followed: %v", err)
	}
	_, err = (&DockerInferenceAPI{}).LoadModel(context.Background(), "host/path")
	if err == nil {
		t.Fatal("arbitrary path accepted")
	}
}

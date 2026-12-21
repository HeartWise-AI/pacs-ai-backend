package docker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"api-pacs/infrastructures/providers/sdk/docker/types"
)

// The client library reports the start of a running container (304) like a real
// one (204); a wake must tell them apart.
func TestStartStoppedContainerKnowsWhoStartedIt(t *testing.T) {
	status := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/start") {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Api-Version", "1.47") // _ping
	}))
	defer server.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(server.URL, "http://"))
	sdk, err := NewClient(types.Config{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		status        int
		started, fail bool
	}{{http.StatusNoContent, true, false}, {http.StatusNotModified, false, false}, {http.StatusInternalServerError, false, true}} {
		status = test.status
		started, err := sdk.StartStoppedContainer(context.Background(), "c1")
		if started != test.started || (err != nil) != test.fail {
			t.Errorf("status %d: started=%v err=%v", test.status, started, err)
		}
	}
}

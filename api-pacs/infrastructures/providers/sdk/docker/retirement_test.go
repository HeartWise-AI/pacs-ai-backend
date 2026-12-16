package docker

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestRetirementOnlyRemovesTheSameExitedContainerWithoutVolumes(t *testing.T) {
	id := strings.Repeat("a", 64)
	finished := time.Unix(100, 123).UTC()
	for _, tc := range []struct {
		name, status, image string
		end                 time.Time
		remove              bool
	}{
		{"eligible", "exited", "sha256:old", finished, true},
		{"running", "running", "sha256:old", finished, false},
		{"changed image", "exited", "sha256:other", finished, false},
		{"subsequent stop", "exited", "sha256:old", finished.Add(time.Second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			removed := make(chan bool, 1)
			sdk := renameTestSDK(t, func(w http.ResponseWriter, r *http.Request) {
				path := "/v1.47/containers/" + id
				switch {
				case r.Method == http.MethodGet && r.URL.Path == path+"/json":
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"Id":"%s","Image":"%s","Name":"/old","State":{"Status":"%s","StartedAt":"1970-01-01T00:00:01Z","FinishedAt":"%s"}}`,
						id, tc.image, tc.status, tc.end.Format(time.RFC3339Nano))
				case r.Method == http.MethodDelete && r.URL.Path == path:
					for _, key := range []string{"force", "v"} {
						if value := r.URL.Query().Get(key); value != "" && value != "0" && value != "false" {
							t.Errorf("unsafe Docker removal option %s=%s", key, value)
						}
					}
					removed <- true
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected Docker call %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			err := sdk.RemoveStoppedPredecessor(context.Background(), id, "sha256:old", finished.UnixNano())
			if (err == nil) != tc.remove || (len(removed) == 1) != tc.remove {
				t.Fatalf("remove=%v calls=%d err=%v", tc.remove, len(removed), err)
			}
		})
	}
}

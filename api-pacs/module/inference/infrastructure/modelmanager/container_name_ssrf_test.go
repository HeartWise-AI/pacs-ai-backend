package modelmanager

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/dockerinference"
	api "api-pacs/infrastructures/providers/api/dockerinference/types"
)

const managerPredictIP = "192.0.2.10"

func TestContainerBackendDoesNotPredictAtAnIPName(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy"} {
		t.Setenv(name, "")
	}
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	var mu sync.Mutex
	var seen []string
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{}}`)
	})}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })

	address, err := netip.ParseAddrPort(ln.Addr().String())
	require.NoError(t, err)
	backend := &ContainerBackend{API: &dockerinference.DockerInferenceAPI{
		Addresses: managerAddresses{managerPredictIP: address},
	}}
	marker := "synthetic-managed-study-marker"
	_, err = backend.Predict(context.Background(), Model{Name: managerPredictIP}, api.PredictRequest{
		SeriesInstanceImages: map[int]map[int]string{1: {1: marker}},
		OutputMode:           api.OutputModeJSON,
	})

	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	if err == nil || len(got) != 0 || strings.Contains(strings.Join(got, "\n"), marker) {
		encoded, _ := json.Marshal(got)
		t.Fatalf("container backend offered the study to %s (err=%v) requests=%s", managerPredictIP, err, encoded)
	}
}

type managerAddresses map[string]netip.AddrPort

func (addresses managerAddresses) ModelAddress(_ context.Context, name string) (netip.AddrPort, error) {
	return addresses[name], nil
}

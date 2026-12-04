package modelmanager

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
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

	allowManagerPort80(t)
	assignManagerLoopback(t, managerPredictIP)
	ln, err := net.Listen("tcp4", net.JoinHostPort(managerPredictIP, "80"))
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

	backend := &ContainerBackend{API: &dockerinference.DockerInferenceAPI{}}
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

func allowManagerPort80(t *testing.T) {
	t.Helper()
	probe, err := net.Listen("tcp4", "127.0.0.1:80")
	if err == nil {
		_ = probe.Close()
		return
	}
	out, sysctlErr := exec.Command("sudo", "-n", "sysctl", "-w", "net.ipv4.ip_unprivileged_port_start=0").CombinedOutput()
	if sysctlErr != nil {
		t.Fatalf("port 80 is not bindable (%v) and sysctl failed: %v %s", err, sysctlErr, out)
	}
}

func assignManagerLoopback(t *testing.T, ip string) {
	t.Helper()
	probe, err := net.Listen("tcp4", net.JoinHostPort(ip, "0"))
	if err == nil {
		_ = probe.Close()
		return
	}
	out, addErr := exec.Command("sudo", "-n", "ip", "addr", "replace", ip+"/32", "dev", "lo").CombinedOutput()
	if addErr != nil {
		t.Fatalf("cannot assign %s to loopback: %v %s", ip, addErr, out)
	}
}

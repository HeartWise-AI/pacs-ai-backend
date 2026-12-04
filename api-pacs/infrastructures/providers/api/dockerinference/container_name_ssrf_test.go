package dockerinference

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

	"api-pacs/infrastructures/providers/api/dockerinference/types"
)

const (
	// publicDocIP is TEST-NET-3. The listener is bound on the loopback
	// interface, so a dial of this address never leaves the machine.
	publicDocIP = "203.0.113.10"
	// privateIP is an RFC1918 address assigned to the loopback interface for
	// the same reason.
	privateIP = "10.255.255.1"

	studyPixelMarker = "synthetic-study-pixel-marker"
	rawStudyMarker   = "synthetic-raw-study-marker"
	streamMarker     = "synthetic-stream-study-marker"
	reportMarker     = "synthetic-stored-report-marker"
	// lifecycleCredentialPlaceholder is not a credential. It only marks a
	// header the lifecycle client must not send to an IP address.
	lifecycleCredentialPlaceholder = "lifecycle-credential-placeholder"
)

type ipRequest struct {
	Method        string
	Path          string
	Host          string
	Authorization string
	Body          string
	Remote        string
}

type ipListener struct {
	server   *http.Server
	listener net.Listener
	mu       sync.Mutex
	seen     []ipRequest
}

func (l *ipListener) reset() {
	l.mu.Lock()
	l.seen = nil
	l.mu.Unlock()
}

func (l *ipListener) requests() []ipRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]ipRequest, len(l.seen))
	copy(out, l.seen)
	return out
}

func (l *ipListener) close() {
	_ = l.server.Close()
	_ = l.listener.Close()
}

func listenOnContainerPort(t *testing.T, ip string) *ipListener {
	t.Helper()
	allowPort80(t)
	assignLoopbackAddress(t, ip)
	ln, err := net.Listen("tcp4", net.JoinHostPort(ip, "80"))
	require.NoError(t, err)
	capture := &ipListener{listener: ln}
	capture.server = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		capture.mu.Lock()
		capture.seen = append(capture.seen, ipRequest{
			Method:        r.Method,
			Path:          r.URL.Path,
			Host:          r.Host,
			Authorization: r.Header.Get("Authorization"),
			Body:          string(body),
			Remote:        r.RemoteAddr,
		})
		capture.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"message":"ok","data":{}}`)
	})}
	go func() { _ = capture.server.Serve(ln) }()
	t.Cleanup(capture.close)
	return capture
}

func allowPort80(t *testing.T) {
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

func assignLoopbackAddress(t *testing.T, ip string) {
	t.Helper()
	if strings.HasPrefix(ip, "127.") {
		return
	}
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

func TestModelClientDoesNotCallContainerNamesThatAreIPAddresses(t *testing.T) {
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "*")
	t.Setenv("no_proxy", "*")

	public := listenOnContainerPort(t, publicDocIP)
	private := listenOnContainerPort(t, privateIP)
	api := &DockerInferenceAPI{ControlTokens: staticControlToken{token: lifecycleCredentialPlaceholder}}
	ctx := context.Background()

	study := types.PredictRequest{
		SeriesInstanceImages: map[int]map[int]string{1: {1: studyPixelMarker}},
		OutputMode:           types.OutputModeJSON,
	}
	raw := types.PredictRequest{Raw: []byte(`{"seriesInstanceImages":{"1":{"1":"` + rawStudyMarker + `"}}}`)}
	streamBody := `{"seriesInstanceImages":{"1":{"1":"` + streamMarker + `"}}}`
	stream := types.PredictRequest{Stream: strings.NewReader(streamBody), StreamLength: int64(len(streamBody))}
	report := types.RenderReportRequest{Result: []byte(`{"marker":"` + reportMarker + `"}`)}

	cases := []struct {
		name     string
		listener *ipListener
		host     string
		call     func() error
	}{
		{name: "predict posts the study to a public address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.Predict(ctx, publicDocIP, study)
			return err
		}},
		{name: "predict posts a prepared body to a private address", listener: private, host: privateIP, call: func() error {
			_, err := api.Predict(ctx, privateIP, raw)
			return err
		}},
		{name: "predict posts a streamed body to a public address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.Predict(ctx, publicDocIP, stream)
			return err
		}},
		{name: "model info is requested from the address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.GetModelInfo(ctx, publicDocIP)
			return err
		}},
		{name: "model facts are requested from the address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.GetModelFacts(ctx, publicDocIP)
			return err
		}},
		{name: "runtime is requested from the address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.GetModelRuntime(ctx, publicDocIP)
			return err
		}},
		{name: "load is requested from the address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.LoadModel(ctx, publicDocIP)
			return err
		}},
		{name: "unload is requested from the address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.UnloadModel(ctx, publicDocIP)
			return err
		}},
		{name: "render report posts the stored result to the address", listener: public, host: publicDocIP, call: func() error {
			_, err := api.RenderReport(ctx, publicDocIP, report, 1<<20)
			return err
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			public.reset()
			private.reset()
			err := tc.call()
			seen := tc.listener.requests()
			if err == nil || len(seen) != 0 {
				encoded, marshalErr := json.Marshal(seen)
				require.NoError(t, marshalErr)
				t.Fatalf("call returned %v; requests to %s: %s", err, tc.host, encoded)
			}
		})
	}
}

type staticControlToken struct{ token string }

func (s staticControlToken) ModelControlToken(context.Context, string) (string, error) {
	return s.token, nil
}

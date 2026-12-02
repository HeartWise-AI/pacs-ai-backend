package dockerinference

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"api-pacs/infrastructures/providers/api/dockerinference/types"
)

// syntheticStudyImage is a stand-in for a selected study image. It is not a
// DICOM instance.
const syntheticStudyImage = "synthetic-study-image"

func TestPredictDoesNotSendStudyPayloadToRedirectTarget(t *testing.T) {
	image := base64.StdEncoding.EncodeToString([]byte(syntheticStudyImage))
	raw := `{"outputMode":"JSON","seriesInstanceImages":{"0":{"0":"` + image + `"}}}`
	encoded := types.PredictRequest{
		OutputMode:           types.OutputModeJSON,
		SeriesInstanceImages: map[int]map[int]string{0: {0: image}},
	}

	cases := []struct {
		name    string
		status  int
		request func() types.PredictRequest
	}{
		{name: "encoded/301", status: http.StatusMovedPermanently, request: func() types.PredictRequest { return encoded }},
		{name: "encoded/302", status: http.StatusFound, request: func() types.PredictRequest { return encoded }},
		{name: "encoded/303", status: http.StatusSeeOther, request: func() types.PredictRequest { return encoded }},
		{name: "encoded/307", status: http.StatusTemporaryRedirect, request: func() types.PredictRequest { return encoded }},
		{name: "encoded/308", status: http.StatusPermanentRedirect, request: func() types.PredictRequest { return encoded }},
		{name: "raw/301", status: http.StatusMovedPermanently, request: func() types.PredictRequest {
			return types.PredictRequest{Raw: json.RawMessage(raw)}
		}},
		{name: "raw/302", status: http.StatusFound, request: func() types.PredictRequest {
			return types.PredictRequest{Raw: json.RawMessage(raw)}
		}},
		{name: "raw/303", status: http.StatusSeeOther, request: func() types.PredictRequest {
			return types.PredictRequest{Raw: json.RawMessage(raw)}
		}},
		{name: "raw/307", status: http.StatusTemporaryRedirect, request: func() types.PredictRequest {
			return types.PredictRequest{Raw: json.RawMessage(raw)}
		}},
		{name: "raw/308", status: http.StatusPermanentRedirect, request: func() types.PredictRequest {
			return types.PredictRequest{Raw: json.RawMessage(raw)}
		}},
		{name: "stream/301", status: http.StatusMovedPermanently, request: func() types.PredictRequest {
			return streamPredictRequest(raw)
		}},
		{name: "stream/302", status: http.StatusFound, request: func() types.PredictRequest {
			return streamPredictRequest(raw)
		}},
		{name: "stream/303", status: http.StatusSeeOther, request: func() types.PredictRequest {
			return streamPredictRequest(raw)
		}},
		{name: "stream/307", status: http.StatusTemporaryRedirect, request: func() types.PredictRequest {
			return streamPredictRequest(raw)
		}},
		{name: "stream/308", status: http.StatusPermanentRedirect, request: func() types.PredictRequest {
			return streamPredictRequest(raw)
		}},
		{name: "rewindable-stream/307", status: http.StatusTemporaryRedirect, request: func() types.PredictRequest {
			return types.PredictRequest{Stream: strings.NewReader(raw), StreamLength: int64(len(raw))}
		}},
		{name: "rewindable-stream/302", status: http.StatusFound, request: func() types.PredictRequest {
			return types.PredictRequest{Stream: strings.NewReader(raw), StreamLength: int64(len(raw))}
		}},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			assertPredictRedirectStaysOffTarget(t, tt.status, tt.request(), image, false)
		})
	}
}

func TestPredictDoesNotFollowHostnameRedirect(t *testing.T) {
	image := base64.StdEncoding.EncodeToString([]byte(syntheticStudyImage))
	request := types.PredictRequest{
		OutputMode:           types.OutputModeJSON,
		SeriesInstanceImages: map[int]map[int]string{0: {0: image}},
	}
	assertPredictRedirectStaysOffTarget(t, http.StatusTemporaryRedirect, request, image, true)
}

func assertPredictRedirectStaysOffTarget(t *testing.T, status int, request types.PredictRequest, image string, hostname bool) {
	t.Helper()

	var target *httptest.Server
	var location string
	targetHits := &redirectCapture{}
	target = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		targetHits.add(redirectHit{method: r.Method, host: r.Host, path: r.URL.RequestURI(), body: string(body)})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"marker":"redirect-target-answered"}}`))
	}))
	t.Cleanup(target.Close)

	if hostname {
		port := target.Listener.Addr().(*net.TCPAddr).Port
		location = "http://localhost:" + strconv.Itoa(port) + "/collect"
		conn, err := net.Dial("tcp", "localhost:"+strconv.Itoa(port))
		if err != nil {
			t.Fatalf("redirect hostname is not reachable from this process: %v", err)
		}
		conn.Close()
	} else {
		location = target.URL + "/collect"
	}

	modelHits := &redirectCapture{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		modelHits.add(redirectHit{method: r.Method, host: r.Host, path: r.URL.RequestURI(), body: string(body)})
		w.Header().Set("Location", location)
		w.WriteHeader(status)
	}))
	t.Cleanup(model.Close)

	response, err := (&DockerInferenceAPI{}).Predict(
		context.Background(),
		strings.TrimPrefix(model.URL, "http://"),
		request,
	)
	if len(modelHits.snapshot()) == 0 {
		t.Fatalf("prediction never reached the model (err=%v)", err)
	}
	hits := targetHits.snapshot()
	if len(hits) != 0 {
		t.Fatalf("prediction client followed HTTP %d to %s: %#v", status, location, hits)
	}
	if strings.Contains(response.Message, "redirect-target-answered") || strings.Contains(mustJSON(response.Data), "redirect-target-answered") {
		t.Fatalf("prediction result came from the redirect target: %#v", response)
	}
	if !strings.Contains(modelHits.snapshot()[0].body, image) {
		t.Fatalf("model did not receive the study image: %#v", modelHits.snapshot())
	}
}

type redirectHit struct {
	method string
	host   string
	path   string
	body   string
}

type redirectCapture struct {
	mu   sync.Mutex
	hits []redirectHit
}

func (c *redirectCapture) add(hit redirectHit) {
	c.mu.Lock()
	c.hits = append(c.hits, hit)
	c.mu.Unlock()
}

func (c *redirectCapture) snapshot() []redirectHit {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]redirectHit, len(c.hits))
	copy(out, c.hits)
	return out
}

// predictStream is the kind of body Predict sends for a streamed study: it
// can be read once, and it is not one of the types net/http rewinds by itself.
type predictStream struct{ r *strings.Reader }

func (s predictStream) Read(p []byte) (int, error) { return s.r.Read(p) }

func streamPredictRequest(raw string) types.PredictRequest {
	return types.PredictRequest{Stream: predictStream{r: strings.NewReader(raw)}, StreamLength: int64(len(raw))}
}

func mustJSON(value interface{}) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(encoded)
}

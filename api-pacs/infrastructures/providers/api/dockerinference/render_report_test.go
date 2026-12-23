package dockerinference

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	types "api-pacs/infrastructures/providers/api/dockerinference/types"
)

func TestRenderReportPostsOnlyStoredResultWithoutCredentials(t *testing.T) {
	var gotPath, gotAuth, gotCookie string
	var gotBody map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.Method + " " + r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		payload, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(payload, &gotBody)
		_, _ = w.Write([]byte(`{"success":true,"data":{"htmlBase64":"PGgxPg==","modelVersion":"1.3.0"}}`))
	}))
	defer server.Close()

	response, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).RenderReport(context.Background(), testContainerName,
		types.RenderReportRequest{Result: json.RawMessage(`{"predictions":{"x":1}}`)}, 1024)

	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "POST /api/inference/render-report" || gotAuth != "" || gotCookie != "" {
		t.Fatalf("unexpected request path=%q auth=%q cookie=%q", gotPath, gotAuth, gotCookie)
	}
	if string(gotBody["result"]) != `{"predictions":{"x":1}}` || len(gotBody) != 1 {
		t.Fatalf("unexpected body %v", gotBody)
	}
	if response.Data.HTMLBase64 != "PGgxPg==" || response.Data.ModelVersion != "1.3.0" {
		t.Fatalf("unexpected response %+v", response)
	}
}

// The language goes in the query, which a model without a language option ignores;
// the body keeps its single key, because models refuse any other one.
func TestRenderReportAsksForAKnownLanguageOnly(t *testing.T) {
	const stored = `{"predictions":{}}`
	var gotQuery, gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		gotQuery, gotBody = r.URL.RawQuery, string(payload)
		_, _ = w.Write([]byte(`{"success":true,"data":{"htmlBase64":"PGgxPg=="}}`))
	}))
	defer server.Close()

	for language, want := range map[string]string{
		"": "", "fr": "language=fr", "en": "language=en", "fr-CA": "language=fr", " EN_us ": "language=en",
		"es": "", "french": "", "test-LNG": "", "fr&x=1": "", "../fr": "",
	} {
		_, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).RenderReport(context.Background(), testContainerName,
			types.RenderReportRequest{Result: json.RawMessage(stored), Language: language}, 1024)
		if err != nil {
			t.Fatal(err)
		}
		if gotQuery != want || gotBody != `{"result":`+stored+`}` {
			t.Fatalf("language %q: query=%q body=%s", language, gotQuery, gotBody)
		}
	}
}

// Results of models with a QC policy (CathEF-CLIP, DeepRV-CLIP since 2026-12-19)
// carry study-service's "qc" summary; the models refuse any key they did not write.
func TestRenderReportSendsTheResultWithoutTheInputQCSummary(t *testing.T) {
	const own = `"diagnosis":"<strong>58.0 %</strong>","modelRecommendations":{"en":"a","fr":"é","presentable":true},"predictions":{"LVEF":{"unit":"%","value":58.0},"n":12345678901234567890}`
	const summary = `{"schema":"pacs-ai-input-qc-v1","policyVersion":"p-1","evaluated":2,"passed":1,"excluded":1,"outcome":"partial","series":[{"index":0,"passed":true,"reasons":[]}]}`
	tests := []struct{ name, stored, want string }{
		{"summary removed", `{` + own + `,"qc":` + summary + `}`, `{` + own + `}`},
		{"later schema version removed", `{"predictions":{},"qc":{"schema":"pacs-ai-input-qc-v2"}}`, `{"predictions":{}}`},
		{"no summary", `{` + own + `}`, `{` + own + `}`},
		{"nested qc kept", `{"predictions":{"qc":` + summary + `}}`, `{"predictions":{"qc":` + summary + `}}`},
		{"the model's own qc kept", `{"predictions":{},"qc":{"score":1}}`, `{"predictions":{},"qc":{"score":1}}`},
		{"qc that is not an object kept", `{"predictions":{},"qc":"passed"}`, `{"predictions":{},"qc":"passed"}`},
		{"null qc kept", `{"predictions":{},"qc":null}`, `{"predictions":{},"qc":null}`},
		{"not an object", `[1,2]`, `[1,2]`},
		{"another schema kept", `{"predictions":{},"qc":{"schema":"other-qc-v1"}}`, `{"predictions":{},"qc":{"schema":"other-qc-v1"}}`},
		{"schema that only contains the prefix kept", `{"predictions":{},"qc":{"schema":"x-pacs-ai-input-qc-v1"}}`, `{"predictions":{},"qc":{"schema":"x-pacs-ai-input-qc-v1"}}`},
		{"numeric schema kept", `{"predictions":{},"qc":{"schema":123}}`, `{"predictions":{},"qc":{"schema":123}}`},
		{"list schema kept", `{"predictions":{},"qc":{"schema":["pacs-ai-input-qc-v1"]}}`, `{"predictions":{},"qc":{"schema":["pacs-ai-input-qc-v1"]}}`},
		{"null result", `null`, `null`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sent types.RenderReportRequest
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
					t.Errorf("body: %v", err)
				}
				_, _ = w.Write([]byte(`{"success":true,"data":{"htmlBase64":"PGgxPg=="}}`))
			}))
			defer server.Close()
			stored := json.RawMessage(tt.stored)

			_, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).RenderReport(context.Background(), testContainerName,
				types.RenderReportRequest{Result: stored}, 1024)

			if err != nil {
				t.Fatal(err)
			}
			// The wire form escapes <, > and &: undo it to compare the numbers and texts as stored.
			got := strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(string(sent.Result))
			if got != tt.want {
				t.Fatalf("sent %s, want %s", got, tt.want)
			}
			if string(stored) != tt.stored {
				t.Fatalf("the stored result was changed: %s", stored)
			}
		})
	}
}

func TestRenderReportMapsStatusesAndEnforcesSizeCap(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   string
		limit  int64
		want   error
	}{
		{"unusable result", http.StatusUnprocessableEntity, `{}`, 1024, types.ErrRenderReportRejected},
		{"endpoint missing", http.StatusNotFound, `{}`, 1024, types.ErrRenderReportUnsupported},
		{"logical failure", http.StatusOK, `{"success":false}`, 1024, types.ErrRenderReportRejected},
		{"too large", http.StatusOK, `{"success":true,"data":{"htmlBase64":"` + strings.Repeat("A", 200) + `"}}`, 64, types.ErrRenderReportTooLarge},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer server.Close()
			_, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).RenderReport(context.Background(), testContainerName,
				types.RenderReportRequest{Result: json.RawMessage(`{}`)}, tt.limit)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
		})
	}
}

func TestRenderReportRejectsInvalidHostAndHonoursDeadline(t *testing.T) {
	if _, err := (&DockerInferenceAPI{}).RenderReport(context.Background(), "evil.example/path", types.RenderReportRequest{}, 1); err == nil {
		t.Fatal("invalid host accepted")
	}
	blocked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-blocked }))
	defer server.Close()
	defer close(blocked)
	ctx, cancel := context.WithTimeout(context.Background(), 20_000_000)
	defer cancel()
	if _, err := (&DockerInferenceAPI{Addresses: serverAddresses(server)}).RenderReport(ctx, testContainerName, types.RenderReportRequest{Result: json.RawMessage(`{}`)}, 1024); err == nil {
		t.Fatal("deadline not enforced")
	}
}

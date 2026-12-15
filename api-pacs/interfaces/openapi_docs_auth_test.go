package interfaces_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"api-pacs/interfaces"
	"api-pacs/interfaces/http/rest"
)

const (
	handoffMarker = "synthetic-handoff-note"
	rolloutMarker = "synthetic-rollout-note"
	openAPIMarker = "synthetic-openapi-document"
	orthancMarker = "synthetic-orthanc-document"
	// Obvious placeholder. This is not a deployed credential.
	configuredDocsPassword = "placeholder-not-a-secret"
)

func TestMain(m *testing.M) {
	interfaces.UseEmptyServiceContainerForTests()
	os.Exit(m.Run())
}

func TestEmptyOpenAPIDocsPasswordDoesNotDiscloseDocsOrDebugVars(t *testing.T) {
	t.Run("unset", func(t *testing.T) {
		t.Setenv("OPENAPI_DOCS_PASSWORD", "placeholder-to-clear")
		os.Unsetenv("OPENAPI_DOCS_PASSWORD")
		assertEmptyDocsPasswordIsRejected(t)
	})
	t.Run("empty", func(t *testing.T) {
		t.Setenv("OPENAPI_DOCS_PASSWORD", "")
		assertEmptyDocsPasswordIsRejected(t)
	})
}

func TestConfiguredOpenAPIDocsPasswordRejectsEmptyAndServesOnlyTheRequestedFile(t *testing.T) {
	t.Setenv("OPENAPI_DOCS_PASSWORD", configuredDocsPassword)
	handler := docsRouter(t)

	denied := request(handler, http.MethodGet, "/docs/signin-handoff.md", "sudo", "", true)
	assertNoDisclosure(t, denied)

	wrongUser := request(handler, http.MethodGet, "/debug/vars", "sudo", "placeholder-wrong", true)
	assertNoDisclosure(t, wrongUser)

	noHeader := request(handler, http.MethodGet, "/docs/openapi.json", "", "", false)
	assertNoDisclosure(t, noHeader)

	handoff := request(handler, http.MethodGet, "/docs/signin-handoff.md", "sudo", configuredDocsPassword, true)
	if handoff.Code != http.StatusOK || !strings.Contains(handoff.Body.String(), handoffMarker) || strings.Contains(handoff.Body.String(), rolloutMarker) {
		t.Fatalf("configured password: handoff status=%d containsHandoff=%t containsRollout=%t", handoff.Code, strings.Contains(handoff.Body.String(), handoffMarker), strings.Contains(handoff.Body.String(), rolloutMarker))
	}

	rollout := request(handler, http.MethodGet, "/docs/realtime-worklist-rollout-runbook.md", "sudo", configuredDocsPassword, true)
	if rollout.Code != http.StatusOK || !strings.Contains(rollout.Body.String(), rolloutMarker) || strings.Contains(rollout.Body.String(), handoffMarker) {
		t.Fatalf("configured password: rollout status=%d containsRollout=%t containsHandoff=%t", rollout.Code, strings.Contains(rollout.Body.String(), rolloutMarker), strings.Contains(rollout.Body.String(), handoffMarker))
	}

	orthanc := request(handler, http.MethodGet, "/docs/orthanc/openapi.json", "sudo", configuredDocsPassword, true)
	if orthanc.Code != http.StatusOK || !strings.Contains(orthanc.Body.String(), orthancMarker) {
		t.Fatalf("configured password: orthanc status=%d containsOrthanc=%t", orthanc.Code, strings.Contains(orthanc.Body.String(), orthancMarker))
	}

	vars := request(handler, http.MethodGet, "/debug/vars", "sudo", configuredDocsPassword, true)
	if vars.Code != http.StatusOK || !strings.Contains(vars.Body.String(), `"cmdline"`) {
		t.Fatalf("configured password: debug vars status=%d", vars.Code)
	}
}

func assertEmptyDocsPasswordIsRejected(t *testing.T) {
	t.Helper()
	handler := docsRouter(t)

	cases := []struct {
		method string
		path   string
		user   string
		auth   bool
	}{
		{http.MethodGet, "/debug/vars", "sudo", true},
		{http.MethodHead, "/debug/vars", "sudo", true},
		{http.MethodPost, "/debug/vars", "sudo", true},
		{http.MethodGet, "/debug/vars?format=json", "sudo", true},
		{http.MethodGet, "/docs/signin-handoff.md", "sudo", true},
		{http.MethodGet, "/docs/realtime-worklist-rollout-runbook.md", "sudo", true},
		{http.MethodGet, "/docs/openapi.json", "sudo", true},
		{http.MethodGet, "/docs/index.html", "sudo", true},
		{http.MethodGet, "/docs/", "sudo", true},
		{http.MethodGet, "/docs", "sudo", true},
		{http.MethodGet, "/docs/orthanc/openapi.json", "sudo", true},
		{http.MethodGet, "/docs/orthanc/index.html", "sudo", true},
		{http.MethodGet, "/docs/orthanc/", "sudo", true},
		{http.MethodGet, "/debug/vars", "sudo", false},
		{http.MethodGet, "/docs/signin-handoff.md", "", false},
		{http.MethodGet, "/debug/vars", "root", true},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := request(handler, tc.method, tc.path, tc.user, "", tc.auth)
			assertNoDisclosure(t, rec)
		})
	}
}

func docsRouter(t *testing.T) http.Handler {
	t.Helper()
	root := t.TempDir()
	docs := filepath.Join(root, "docs")
	orthanc := filepath.Join(docs, "orthanc")
	if err := os.MkdirAll(orthanc, 0o755); err != nil {
		t.Fatalf("mkdir docs: %v", err)
	}
	writeDoc(t, filepath.Join(docs, "signin-handoff.md"), handoffMarker)
	writeDoc(t, filepath.Join(docs, "realtime-worklist-rollout-runbook.md"), rolloutMarker)
	writeDoc(t, filepath.Join(docs, "openapi.json"), openAPIMarker)
	writeDoc(t, filepath.Join(docs, "index.html"), openAPIMarker)
	writeDoc(t, filepath.Join(orthanc, "openapi.json"), orthancMarker)
	writeDoc(t, filepath.Join(orthanc, "index.html"), orthancMarker)

	t.Setenv("STUDY_SERVICE_BASE_URL", "")
	t.Setenv("STUDY_SERVICE_INGEST_TOKEN", "")
	t.Chdir(root)
	return rest.ChiRouter().InitRouter()
}

func writeDoc(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func request(handler http.Handler, method, path, user, password string, withAuth bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if withAuth {
		req.SetBasicAuth(user, password)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertNoDisclosure(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	switch rec.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
	default:
		t.Fatalf("status=%d, want unauthorized, forbidden, or not found", rec.Code)
	}
	body := rec.Body.String()
	for _, marker := range []string{handoffMarker, rolloutMarker, openAPIMarker, orthancMarker, `"cmdline"`, "model_manager_ready", "processing_run_transitions_total"} {
		if strings.Contains(body, marker) {
			t.Fatalf("status=%d disclosed protected content", rec.Code)
		}
	}
}

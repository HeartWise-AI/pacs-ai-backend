package medlogintake

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"api-pacs/internal/medlog"
)

func TestParseTokensNeedsLongTokens(t *testing.T) {
	tokens := ParseTokens("cardio-agent:aaaaaaaaaaaaaaaaaaaaaaaaaaaa, study-service:short, :bbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if len(tokens) != 1 || tokens["aaaaaaaaaaaaaaaaaaaaaaaaaaaa"] != "cardio-agent" {
		t.Fatalf("tokens = %v", tokens)
	}
}

func TestHandlerRefusesWithoutConfigurationOrToken(t *testing.T) {
	request := func(token string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/internal/medlog/events", strings.NewReader(`{"events":[]}`))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		return r
	}
	recorder := httptest.NewRecorder()
	(&Handler{}).ServeHTTP(recorder, request("x"))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured: %d", recorder.Code)
	}
	handler := &Handler{Intake: &medlog.Intake{}, Tokens: ParseTokens("cardio-agent:aaaaaaaaaaaaaaaaaaaaaaaaaaaa")}
	for _, token := range []string{"", "wrong-token-wrong-token-wrong"} {
		recorder = httptest.NewRecorder()
		handler.ServeHTTP(recorder, request(token))
		if recorder.Code != http.StatusUnauthorized {
			t.Fatalf("token %q: %d", token, recorder.Code)
		}
	}
	recorder = httptest.NewRecorder()
	big := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("a", MaxBodyBytes+10)))
	big.Header.Set("Authorization", "Bearer aaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	handler.ServeHTTP(recorder, big)
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("large body: %d", recorder.Code)
	}
	recorder = httptest.NewRecorder()
	unknown := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"events":[{"comment":"x"}]}`))
	unknown.Header.Set("Authorization", "Bearer aaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	handler.ServeHTTP(recorder, unknown)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d %s", recorder.Code, recorder.Body.String())
	}

	recorder = httptest.NewRecorder()
	forged := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
		`{"events":[{"event_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","event_type":"inference-start","run_id":"chat-1","event_time":"2026-12-17T15:00:00.000000Z","tenant_id":"t","deployment":{"action":"transition"}}]}`))
	forged.Header.Set("Authorization", "Bearer aaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	handler.ServeHTTP(recorder, forged)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("deployment payload on clinical event: %d %s", recorder.Code, recorder.Body.String())
	}
}

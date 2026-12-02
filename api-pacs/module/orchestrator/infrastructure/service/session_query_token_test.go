package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/module/orchestrator/domain/entity"
)

// placeholderSessionToken stands in for the caller's live session id.
const placeholderSessionToken = "placeholder-session-token"

func TestGetThreadKeepsSessionTokenOutOfTheChatServiceURL(t *testing.T) {
	t.Setenv("API_BASE_URL", "http://api.example")

	var got *http.Request
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"thread_id":"thread-1","has_dicom_payload":false,"status":"success"}`))
	}))
	defer chat.Close()

	ctx := context.Background()
	ctx = context.WithValue(ctx, iamTypes.TenantIDCtx, "tenant-1")
	ctx = context.WithValue(ctx, iamTypes.UserIDCtx, "user-1")
	ctx = context.WithValue(ctx, iamTypes.BearerTokenCtx, placeholderSessionToken)

	service := &OrchestratorService{
		OrchestratorAPIURL: chat.URL,
		OrchestratorClient: chat.Client(),
		ThreadsByID:        map[string]*entity.Thread{},
	}

	_, err := service.GetThread(ctx, "thread-1")
	if err != nil {
		t.Fatalf("GetThread returned error: %v", err)
	}
	if got == nil {
		t.Fatal("chat service received no request")
	}
	if got.URL.Path != "/threads/thread-1" {
		t.Fatalf("unexpected chat-service path: %s", got.URL.Path)
	}
	if got.URL.Query().Get("api_base_url") != "http://api.example" || got.URL.Query().Get("tenant_id") != "tenant-1" {
		t.Fatalf("callback address or tenant was not forwarded: %s", got.URL.RawQuery)
	}
	if sessionTokenInRequestURL(got, placeholderSessionToken) {
		t.Errorf("session token was placed in the chat-service URL: %s", got.URL.RequestURI())
	}
	if got.Header.Get("Authorization") != "Bearer "+placeholderSessionToken {
		t.Errorf("session token was not sent in the Authorization header: %q", got.Header.Get("Authorization"))
	}
}

func sessionTokenInRequestURL(r *http.Request, token string) bool {
	escaped := url.QueryEscape(token)
	if strings.Contains(r.URL.RequestURI(), token) || strings.Contains(r.URL.RequestURI(), escaped) {
		return true
	}
	if strings.Contains(r.URL.RawQuery, token) || strings.Contains(r.URL.RawQuery, escaped) {
		return true
	}
	for _, values := range r.URL.Query() {
		for _, value := range values {
			if strings.Contains(value, token) {
				return true
			}
		}
	}
	return false
}

package rest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/cloudflare"
	"api-pacs/infrastructures/providers/api/mailchimp"
	mailchimpTypes "api-pacs/infrastructures/providers/api/mailchimp/types"
	"api-pacs/interfaces/http/rest/middlewares/peeraddr"
	leadService "api-pacs/module/lead/infrastructure/service"
)

const (
	leadTurnstileSecret = "test-turnstile-secret"
	leadTurnstileToken  = "test-turnstile-token"
	leadMailchimpListID = "list-test"

	// Public registration uses the same ceilings. The next write must be
	// refused before Mailchimp is called.
	leadWritesPerEmail  = 5
	leadWritesPerClient = 10
)

type recordedMemberWrite struct {
	Method string
	Path   string
	Email  string
	Status string
	// StatusIfNew is the status Mailchimp applies only when the address is new.
	StatusIfNew string
	Tags        []string
}

type mailchimpRecorder struct {
	mu     sync.Mutex
	writes []recordedMemberWrite
}

func (recorder *mailchimpRecorder) handler(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read", http.StatusBadRequest)
		return
	}
	var payload struct {
		EmailAddress string   `json:"email_address"`
		Status       string   `json:"status"`
		StatusIfNew  string   `json:"status_if_new"`
		Tags         []string `json:"tags"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "json", http.StatusBadRequest)
		return
	}
	// A member event (the contact form's message) is not a member write.
	if !strings.HasSuffix(r.URL.Path, "/events") {
		recorder.mu.Lock()
		recorder.writes = append(recorder.writes, recordedMemberWrite{
			Method:      r.Method,
			Path:        r.URL.Path,
			Email:       payload.EmailAddress,
			Status:      payload.Status,
			StatusIfNew: payload.StatusIfNew,
			Tags:        append([]string(nil), payload.Tags...),
		})
		recorder.mu.Unlock()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{}`))
}

func (recorder *mailchimpRecorder) snapshot() []recordedMemberWrite {
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	out := make([]recordedMemberWrite, len(recorder.writes))
	copy(out, recorder.writes)
	return out
}

type leadHarness struct {
	router   http.Handler
	recorder *mailchimpRecorder
}

func newLeadHarness(t *testing.T) leadHarness {
	t.Helper()
	recorder := &mailchimpRecorder{}
	mailchimpServer := httptest.NewServer(http.HandlerFunc(recorder.handler))
	t.Cleanup(mailchimpServer.Close)

	turnstile := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/siteverify", r.URL.Path)
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		success := body["secret"] == leadTurnstileSecret && body["response"] == leadTurnstileToken
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"success":     success,
			"error-codes": []string{},
		}))
	}))
	t.Cleanup(turnstile.Close)
	t.Setenv("CLOUDFLARE_TURNSTILE_BASE_URL", turnstile.URL)

	service := &leadService.LeadCommandService{
		MailchimpAPIInterface: mailchimp.Init(mailchimpTypes.Config{
			BaseURL: mailchimpServer.URL,
			APIKey:  "test-mailchimp-key",
			ListID:  leadMailchimpListID,
		}),
		CloudflareAPIInterface: cloudflare.Init(leadTurnstileSecret),
	}
	controller := LeadCommandController{LeadCommandServiceInterface: service}

	router := chi.NewRouter()
	router.Use(peeraddr.Capture)
	router.Use(middleware.RealIP)
	router.Route("/v1", func(r chi.Router) {
		r.Route("/lead", func(r chi.Router) {
			r.Post("/contact-form", controller.AddContactForm)
			r.Post("/subscribe", controller.Subscribe)
		})
	})
	return leadHarness{router: router, recorder: recorder}
}

func postLead(t *testing.T, handler http.Handler, path, remoteAddr string, payload any, extraHeaders map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.RemoteAddr = remoteAddr
	request.Header.Set("Content-Type", "application/json")
	for key, value := range extraHeaders {
		request.Header.Set(key, value)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

func subscribePayload(email string) map[string]string {
	return map[string]string{"token": leadTurnstileToken, "email": email}
}

func contactPayload(email string) map[string]string {
	return map[string]string{
		"token":   leadTurnstileToken,
		"name":    "Example Person",
		"email":   email,
		"message": "synthetic message",
	}
}

func requirePendingMember(t *testing.T, write recordedMemberWrite, email string, tag string) {
	t.Helper()
	require.Equal(t, email, write.Email)
	require.Equal(t, "pending", write.Status)
	require.Contains(t, []string{http.MethodPost, http.MethodPut}, write.Method)
	require.Contains(t, write.Path, "/lists/"+leadMailchimpListID+"/members")
	require.Contains(t, write.Tags, tag)
}

func TestPublicSubscribeWritesVictimAsPendingMember(t *testing.T) {
	harness := newLeadHarness(t)
	const victim = "victim@example.com"

	response := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.40:40000", subscribePayload(victim), nil)

	require.Equal(t, http.StatusOK, response.Code)
	writes := harness.recorder.snapshot()
	require.Len(t, writes, 1)
	requirePendingMember(t, writes[0], victim, "newsletter")
	require.Empty(t, response.Header().Get("Set-Cookie"))
}

// requireUnsubscribedContactMember accepts a contact-form member write that
// cannot put the address on the audience: either a pending (double opt-in)
// member, or one that only becomes transactional when new and leaves an
// existing member's status alone.
func requireUnsubscribedContactMember(t *testing.T, write recordedMemberWrite, email string) {
	t.Helper()
	require.Equal(t, email, write.Email)
	require.Contains(t, []string{http.MethodPost, http.MethodPut}, write.Method)
	require.Contains(t, write.Path, "/lists/"+leadMailchimpListID+"/members")
	if write.Status != "pending" {
		require.Empty(t, write.Status)
		require.Equal(t, "transactional", write.StatusIfNew)
	}
}

func TestPublicContactFormDoesNotSubscribeVictim(t *testing.T) {
	harness := newLeadHarness(t)
	const victim = "contact-victim@example.com"

	response := postLead(t, harness.router, "/v1/lead/contact-form", "203.0.113.50:40000", contactPayload(victim), nil)

	require.Equal(t, http.StatusOK, response.Code)
	writes := harness.recorder.snapshot()
	require.Len(t, writes, 1)
	requireUnsubscribedContactMember(t, writes[0], victim)
}

func TestSubscribeRateLimitsPerAddressAfterTurnstile(t *testing.T) {
	harness := newLeadHarness(t)
	const email = "repeat-subscriber@example.com"
	for i := 0; i < leadWritesPerEmail; i++ {
		response := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.10:40000", subscribePayload(email), nil)
		require.Equal(t, http.StatusOK, response.Code)
	}
	require.Len(t, harness.recorder.snapshot(), leadWritesPerEmail)

	blocked := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.10:40000", subscribePayload(email), nil)

	require.Equal(t, http.StatusTooManyRequests, blocked.Code)
	require.Len(t, harness.recorder.snapshot(), leadWritesPerEmail)
}

func TestSubscribeRateLimitsPerClientAfterTurnstile(t *testing.T) {
	harness := newLeadHarness(t)
	for i := 0; i < leadWritesPerClient; i++ {
		email := fmt.Sprintf("client-subscriber-%d@example.com", i)
		response := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.20:40000", subscribePayload(email), nil)
		require.Equal(t, http.StatusOK, response.Code)
	}
	require.Len(t, harness.recorder.snapshot(), leadWritesPerClient)

	blocked := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.20:40000", subscribePayload("client-subscriber-extra@example.com"), nil)

	require.Equal(t, http.StatusTooManyRequests, blocked.Code)
	require.Len(t, harness.recorder.snapshot(), leadWritesPerClient)
}

func TestContactFormRateLimitsPerAddressAndClientAfterTurnstile(t *testing.T) {
	harness := newLeadHarness(t)
	const email = "repeat-contact@example.com"
	for i := 0; i < leadWritesPerEmail; i++ {
		response := postLead(t, harness.router, "/v1/lead/contact-form", "203.0.113.30:40000", contactPayload(email), nil)
		require.Equal(t, http.StatusOK, response.Code)
	}
	blockedAddress := postLead(t, harness.router, "/v1/lead/contact-form", "203.0.113.31:40000", contactPayload(email), nil)
	require.Equal(t, http.StatusTooManyRequests, blockedAddress.Code)
	require.Len(t, harness.recorder.snapshot(), leadWritesPerEmail)

	for i := 0; i < leadWritesPerClient-leadWritesPerEmail; i++ {
		other := fmt.Sprintf("client-contact-%d@example.com", i)
		response := postLead(t, harness.router, "/v1/lead/contact-form", "203.0.113.30:40000", contactPayload(other), nil)
		require.Equal(t, http.StatusOK, response.Code)
	}
	blockedClient := postLead(t, harness.router, "/v1/lead/contact-form", "203.0.113.30:40000", contactPayload("client-contact-extra@example.com"), nil)
	require.Equal(t, http.StatusTooManyRequests, blockedClient.Code)
	require.Len(t, harness.recorder.snapshot(), leadWritesPerClient)
}

func TestForwardedHeadersDoNotResetSubscribeClientLimit(t *testing.T) {
	harness := newLeadHarness(t)
	for i := 0; i < leadWritesPerClient; i++ {
		email := fmt.Sprintf("spoof-subscriber-%d@example.com", i)
		response := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.60:40000", subscribePayload(email), map[string]string{
			"X-Forwarded-For": fmt.Sprintf("198.51.100.%d", i+1),
			"X-Real-IP":       "198.51.100.10",
		})
		require.Equal(t, http.StatusOK, response.Code)
	}

	blocked := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.60:40000", subscribePayload("spoof-subscriber-extra@example.com"), map[string]string{
		"X-Forwarded-For": "203.0.113.61",
		"X-Real-IP":       "203.0.113.62",
	})

	require.Equal(t, http.StatusTooManyRequests, blocked.Code)
	require.Len(t, harness.recorder.snapshot(), leadWritesPerClient)
}

func TestRejectedTurnstileDoesNotWriteMemberOrConsumeLimit(t *testing.T) {
	harness := newLeadHarness(t)
	rejected := map[string]string{"token": "rejected-turnstile-token", "email": "ignored@example.com"}
	for i := 0; i < leadWritesPerClient; i++ {
		response := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.70:40000", rejected, nil)
		require.Equal(t, http.StatusUnauthorized, response.Code)
	}
	require.Empty(t, harness.recorder.snapshot())

	response := postLead(t, harness.router, "/v1/lead/subscribe", "203.0.113.70:40000", subscribePayload("allowed@example.com"), nil)
	require.Equal(t, http.StatusOK, response.Code)
	writes := harness.recorder.snapshot()
	require.Len(t, writes, 1)
	requirePendingMember(t, writes[0], "allowed@example.com", "newsletter")
}

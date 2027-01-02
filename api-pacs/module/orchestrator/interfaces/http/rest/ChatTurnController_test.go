package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/module/orchestrator/domain/entity"
	orchestratorService "api-pacs/module/orchestrator/infrastructure/service"
)

const testTurn = "0b7f6a52-94d6-4f0e-8a53-6f1a3f0f9f10"

type turnAnswer struct {
	status int
	header http.Header
	body   string
}

type turnEnvelope struct {
	Success   bool            `json:"success"`
	ErrorCode string          `json:"errorCode"`
	Data      json.RawMessage `json:"data"`
}

// callTurnRoute sends one request through the controller and the real service to a mock chat backend.
func callTurnRoute(t *testing.T, method, path, body string, answer turnAnswer) (*httptest.ResponseRecorder, turnEnvelope, []*http.Request, []string) {
	t.Helper()
	var requests []*http.Request
	var bodies []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ := io.ReadAll(r.Body)
		requests, bodies = append(requests, r), append(bodies, string(received))
		for name, values := range answer.header {
			w.Header()[name] = values
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	defer upstream.Close()
	controller := NewOrchestratorController(&orchestratorService.OrchestratorService{
		OrchestratorAPIURL: upstream.URL,
		OrchestratorClient: orchestratorService.NewOrchestratorClient("service-token", upstream.Client()),
		ThreadsByID:        map[string]*entity.Thread{},
	})
	router := chi.NewRouter()
	router.Post("/threads/{threadID}/chat", controller.CreateMessage)
	router.Get("/threads/{threadID}/turns/{turnID}", controller.GetChatTurn)
	router.Post("/threads/{threadID}/turns/{turnID}/cancel", controller.CancelChatTurn)
	ctx := context.WithValue(context.Background(), iamTypes.UserIDCtx, "user-a")
	ctx = context.WithValue(ctx, iamTypes.TenantIDCtx, "tenant-a")
	ctx = context.WithValue(ctx, iamTypes.BearerTokenCtx, "session-a")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx))
	var envelope turnEnvelope
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &envelope), recorder.Body.String())
	return recorder, envelope, requests, bodies
}

func captureLog(t *testing.T) *bytes.Buffer {
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	return &logs
}

const (
	chatPath  = "/threads/thread-1/chat"
	turnBody  = `{"message":"Summarize","turn_id":"` + testTurn + `"}`
	blocking  = `{"thread_id":"thread-1","status":"success","message_id":"answer-1","message":{"role":"assistant","content":"Hello"}}`
	turnState = `{"turn_id":"` + testTurn + `","user_message_id":"u-1","message_id":"a-1","status":"running","later_field":1}`
)

func TestATurnIsStartedOnceAndItsStateIsRelayedUnchanged(t *testing.T) {
	t.Setenv("CHAT_STREAMING_ENABLED", "true")
	logs := captureLog(t)
	for _, test := range []struct {
		status int
		log    string
	}{{http.StatusAccepted, "chat turn: started"}, {http.StatusOK, "chat turn: repeated"}} {
		logs.Reset()
		recorder, envelope, requests, bodies := callTurnRoute(t, http.MethodPost, chatPath, turnBody, turnAnswer{status: test.status, body: turnState})
		require.Equal(t, test.status, recorder.Code)
		require.True(t, envelope.Success)
		require.JSONEq(t, turnState, string(envelope.Data))
		require.Len(t, requests, 1)
		require.Equal(t, "/chat/thread-1", requests[0].URL.Path)
		require.Equal(t, "Bearer session-a", requests[0].Header.Get("Authorization"))
		require.Equal(t, "service-token", requests[0].Header.Get("X-Service-Token"))
		var sent map[string]any
		require.NoError(t, json.Unmarshal([]byte(bodies[0]), &sent))
		require.Equal(t, testTurn, sent["turn_id"])
		require.Equal(t, "user-a", sent["user_id"])
		require.Equal(t, "tenant-a", sent["tenant_id"])
		require.Contains(t, logs.String(), test.log+" thread=thread-1 turn="+testTurn)
		require.NotContains(t, logs.String(), "Summarize")
	}
}

// The question of an older page, or of any page while the switch is off, goes out byte for byte as before.
func TestAPostWithoutATurnIDIsUnchanged(t *testing.T) {
	const before = `{"message":"Summarize","conversation_id":"thread-1","bearer_token":"session-a","user_id":"user-a","tenant_id":"tenant-a"}`
	t.Setenv("API_BASE_URL", "")
	for name, test := range map[string]struct{ enabled, body string }{
		"switch on, no turn_id":    {"true", `{"message":"Summarize"}`},
		"switch on, null turn_id":  {"true", `{"message":"Summarize","turn_id":null}`},
		"switch off, no turn_id":   {"", `{"message":"Summarize"}`},
		"switch off, with turn_id": {"", turnBody},
		"switch off, odd turn_id":  {"", `{"message":"Summarize","turn_id":12}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("CHAT_STREAMING_ENABLED", test.enabled)
			recorder, envelope, _, bodies := callTurnRoute(t, http.MethodPost, chatPath, test.body, turnAnswer{status: http.StatusOK, body: blocking})
			require.Equal(t, http.StatusOK, recorder.Code)
			require.Equal(t, before, bodies[0])
			require.Contains(t, string(envelope.Data), `"assistant_message_id":"answer-1"`)
			// A 202 was, and stays, an error of a blocking question.
			recorder, _, _, _ = callTurnRoute(t, http.MethodPost, chatPath, test.body, turnAnswer{status: http.StatusAccepted, body: turnState})
			require.Equal(t, http.StatusBadGateway, recorder.Code)
		})
	}
}

// An older chat backend ignores turn_id and answers the question: the answer is not lost.
func TestATurnOnAnOlderChatBackendGetsTheBlockingAnswer(t *testing.T) {
	t.Setenv("CHAT_STREAMING_ENABLED", "true")
	recorder, envelope, _, _ := callTurnRoute(t, http.MethodPost, chatPath, turnBody, turnAnswer{status: http.StatusOK, body: blocking})
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, string(envelope.Data), `"assistant_message_id":"answer-1"`)
	require.NotContains(t, string(envelope.Data), "turn_id")
}

func TestTheFormOfATurnID(t *testing.T) {
	t.Setenv("CHAT_STREAMING_ENABLED", "true")
	for id, accepted := range map[string]bool{
		testTurn: true, strings.ToUpper(testTurn): true, "Turn_1-a": true, strings.Repeat("a", 64): true,
		"": false, "short-1": false, strings.Repeat("a", 65): false, "{" + testTurn + "}": false, testTurn + "\n": false, "turn/../1": false, "t\u00fcrn-1234": false,
	} {
		body, err := json.Marshal(map[string]string{"message": "Summarize", "turn_id": id})
		require.NoError(t, err)
		recorder, envelope, requests, bodies := callTurnRoute(t, http.MethodPost, chatPath, string(body), turnAnswer{status: http.StatusAccepted, body: `{"turn_id":"x","status":"running"}`})
		if !accepted {
			require.Equal(t, http.StatusBadRequest, recorder.Code, id)
			require.False(t, envelope.Success)
			require.Empty(t, requests, id)
			continue
		}
		require.Equal(t, http.StatusAccepted, recorder.Code, id)
		require.Contains(t, bodies[0], `"turn_id":"`+id+`"`)
		recorder, _, requests, _ = callTurnRoute(t, http.MethodGet, "/threads/thread-1/turns/"+id, "", turnAnswer{status: http.StatusOK, body: turnState})
		require.Equal(t, http.StatusOK, recorder.Code, id)
		require.Equal(t, "/chat/thread-1/turns/"+id, requests[0].URL.Path)
	}
	recorder, _, requests, _ := callTurnRoute(t, http.MethodPost, chatPath, `{"message":"Summarize","turn_id":12345678}`, turnAnswer{status: http.StatusAccepted, body: turnState})
	require.Equal(t, http.StatusBadRequest, recorder.Code)
	require.Empty(t, requests)
}

func TestTurnErrorsKeepTheirMeaning(t *testing.T) {
	t.Setenv("CHAT_STREAMING_ENABLED", "true")
	turnPath := "/threads/thread-1/turns/" + testTurn
	for name, test := range map[string]struct {
		answer turnAnswer
		status int
		code   string
		data   string
	}{
		"bad request":       {turnAnswer{status: 400, body: `{"detail":"SECRET"}`}, 400, "chat_turn_invalid", `{}`},
		"bad field":         {turnAnswer{status: 422, body: `{"detail":"SECRET"}`}, 422, "chat_turn_invalid", `{}`},
		"not allowed":       {turnAnswer{status: 403}, 403, "chat_turn_forbidden", `{}`},
		"another's thread":  {turnAnswer{status: 404}, 404, "chat_turn_not_found", `{}`},
		"another turn runs": {turnAnswer{status: 409, body: `{"detail":{"code":"turn_running","message":"An answer is being written.","turn_id":"` + testTurn + `"}}`}, 409, "chat_turn_in_progress", `{"code":"turn_running","message":"An answer is being written.","turn_id":"` + testTurn + `"}`},
		"a turn without id": {turnAnswer{status: 409, body: `{"detail":{"code":"turn_running","message":"An answer is being written.","turn_id":null}}`}, 409, "chat_turn_in_progress", `{"code":"turn_running","message":"An answer is being written.","turn_id":null}`},
		"question pending":  {turnAnswer{status: 409, body: `{"detail":{"code":"question_pending","question_id":"q"}}`}, 409, "chat_turn_in_progress", `{"code":"question_pending","question_id":"q"}`},
		"busy, plain text":  {turnAnswer{status: 409, body: `{"detail":"SECRET"}`}, 409, "chat_turn_in_progress", `{}`},
		"rate limit":        {turnAnswer{status: 429, header: http.Header{"Retry-After": {"12"}}}, 429, "chat_rate_limited", `{}`},
		// Not 401: the viewer signs the user out on a 401, and this session was just accepted.
		"service token refused": {turnAnswer{status: 401}, 502, "chat_upstream_error", `{}`},
		"failure":               {turnAnswer{status: 500, body: "SECRET"}, 502, "chat_upstream_error", `{}`},
		"not JSON":              {turnAnswer{status: 202, body: "SECRET"}, 502, "chat_upstream_error", `{}`},
	} {
		for route, call := range map[string]struct{ method, path, body string }{
			"start": {http.MethodPost, chatPath, turnBody}, "state": {http.MethodGet, turnPath, ""}, "cancel": {http.MethodPost, turnPath + "/cancel", ""},
		} {
			t.Run(name+" "+route, func(t *testing.T) {
				logs := captureLog(t)
				recorder, envelope, _, _ := callTurnRoute(t, call.method, call.path, call.body, test.answer)
				require.Equal(t, test.status, recorder.Code)
				require.Equal(t, test.code, envelope.ErrorCode)
				require.JSONEq(t, test.data, string(envelope.Data))
				require.Equal(t, test.answer.header.Get("Retry-After"), recorder.Header().Get("Retry-After"))
				require.NotContains(t, recorder.Body.String()+logs.String(), "SECRET")
			})
		}
	}
}

func TestTheStateAndTheStopOfATurnAreProxied(t *testing.T) {
	t.Setenv("CHAT_STREAMING_ENABLED", "true")
	state := `{"status":"done","last_seq":9,"user_message_id":"u-1","message_id":"a-1"}`
	for path, method := range map[string]string{"/threads/thread-1/turns/" + testTurn: http.MethodGet, "/threads/thread-1/turns/" + testTurn + "/cancel": http.MethodPost} {
		for _, code := range []int{http.StatusOK, http.StatusAccepted} {
			recorder, envelope, requests, _ := callTurnRoute(t, method, path, "", turnAnswer{status: code, body: state})
			require.Equal(t, code, recorder.Code)
			require.JSONEq(t, state, string(envelope.Data))
			require.Equal(t, "no-store", recorder.Header().Get("Cache-Control"))
			require.Len(t, requests, 1)
			require.Equal(t, method, requests[0].Method)
			require.Equal(t, strings.Replace(path, "/threads/", "/chat/", 1), requests[0].URL.Path)
			require.Equal(t, "Bearer session-a", requests[0].Header.Get("Authorization"))
			require.Equal(t, "service-token", requests[0].Header.Get("X-Service-Token"))
			require.Equal(t, "user-a", requests[0].URL.Query().Get("user_id"))
			require.Equal(t, "tenant-a", requests[0].URL.Query().Get("tenant_id"))
		}
		recorder, _, requests, _ := callTurnRoute(t, method, strings.Replace(path, testTurn, "no.pe", 1), "", turnAnswer{status: 200, body: state})
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Empty(t, requests)
		recorder, _, requests, _ = callTurnRoute(t, method, strings.Replace(path, "thread-1", "a%20b", 1), "", turnAnswer{status: 200, body: state})
		require.Equal(t, http.StatusBadRequest, recorder.Code)
		require.Empty(t, requests)
	}
}

func TestOpenAPIDocumentsTheChatTurns(t *testing.T) {
	payload, err := os.ReadFile("../../../../../docs/openapi.json")
	require.NoError(t, err)
	var document struct {
		Paths map[string]map[string]struct {
			Responses map[string]any `json:"responses"`
		} `json:"paths"`
	}
	require.NoError(t, json.Unmarshal(payload, &document))
	for path, operation := range map[string]struct {
		method   string
		statuses []string
	}{
		"/orchestrator/threads/{threadID}/chat":                  {"post", []string{"200", "202", "400", "401", "403", "404", "409", "413", "422", "428", "429", "502", "503"}},
		"/orchestrator/threads/{threadID}/turns/{turnID}":        {"get", []string{"200", "202", "400", "401", "403", "404", "409", "422", "428", "429", "502", "503"}},
		"/orchestrator/threads/{threadID}/turns/{turnID}/cancel": {"post", []string{"200", "202", "400", "401", "403", "404", "409", "422", "428", "429", "502", "503"}},
		"/orchestrator/threads/{threadID}/stream":                {"get", []string{"101", "400", "401", "403", "404", "426", "428", "429", "503"}},
	} {
		for _, status := range operation.statuses {
			require.Contains(t, document.Paths[path][operation.method].Responses, status, path)
		}
	}
}

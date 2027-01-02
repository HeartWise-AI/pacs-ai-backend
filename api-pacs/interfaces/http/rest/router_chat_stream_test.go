package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	iamMiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	apiError "api-pacs/internal/errors"
	"api-pacs/internal/logredact"
	iamApplication "api-pacs/module/iam/application"
	iamEntity "api-pacs/module/iam/domain/entity"
	"api-pacs/module/orchestrator/domain/entity"
	orchestratorService "api-pacs/module/orchestrator/infrastructure/service"
	orchestratorREST "api-pacs/module/orchestrator/interfaces/http/rest"
	userApplication "api-pacs/module/user/application"
	userServiceTypes "api-pacs/module/user/infrastructure/service/types"
)

const (
	streamThread = "6ac4f6c8-3d6f-4dad-a1ee-f1f415f7c41b"
	streamTurn   = "0b7f6a52-94d6-4f0e-8a53-6f1a3f0f9f10"
	resumeFrame  = `{"type":"resume","turn_id":"` + streamTurn + `","after":0}`
)

// streamSessions is the session store of these tests: token -> session.
type streamSessions struct {
	iamApplication.IAMQueryServiceInterface
	mu       sync.Mutex
	sessions map[string]iamEntity.TokenSession
	down     bool
}

func (s *streamSessions) GetSessionToken(_ context.Context, token string) (iamEntity.TokenSession, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down {
		return iamEntity.TokenSession{}, errors.New(apiError.DatabaseError)
	}
	session, ok := s.sessions[token]
	if !ok {
		return iamEntity.TokenSession{}, errors.New(apiError.MissingRecord)
	}
	return session, nil
}

// CheckTokenSession: these sessions are valid as long as they exist. Epochs and
// suspension are tested on the real services in TestChatStreamEndsWhenAccessIsTakenAway.
func (s *streamSessions) CheckTokenSession(context.Context, string, iamEntity.TokenSession) error {
	return nil
}

func (s *streamSessions) revoke(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, token)
}

// mockChat is the chat backend of contract v1.1, as far as the gateway sees it.
type mockChat struct {
	*httptest.Server
	mu     sync.Mutex
	dials  []*http.Request
	turn   func(*websocket.Conn)
	refuse int // refuse the socket handshake with this status
	http   http.HandlerFunc
	checks int           // owner checks: GET of a turn's state
	slow   chan struct{} // owner checks wait until it is closed
	frames []string
}

func (m *mockChat) checked() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.checks
}

func (m *mockChat) record(frame []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.frames = append(m.frames, string(frame))
}

func (m *mockChat) dialed() []*http.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]*http.Request(nil), m.dials...)
}

func (m *mockChat) received() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.frames...)
}

// echoUntilClosed reads frames until the gateway leaves.
func (m *mockChat) readUntilClosed(conn *websocket.Conn) {
	for {
		_, frame, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		m.record(frame)
	}
}

func newMockChat(t *testing.T) *mockChat {
	mock := &mockChat{}
	mock.turn = mock.readUntilClosed
	router := chi.NewRouter()
	router.Get("/chat/{id}/turns/{turn}", func(w http.ResponseWriter, r *http.Request) {
		if mock.http != nil {
			mock.http(w, r)
			return
		}
		mock.mu.Lock()
		mock.checks++
		mock.mu.Unlock()
		if mock.slow != nil {
			<-mock.slow
		}
		query := r.URL.Query()
		if chi.URLParam(r, "id") != streamThread || r.Header.Get("X-Service-Token") != "service-token" ||
			r.Header.Get("Authorization") != "Bearer session-a" || query.Get("user_id") != "user-a" || query.Get("tenant_id") != "tenant-a" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"turn_id":"` + chi.URLParam(r, "turn") + `","status":"unknown"}`))
	})
	router.Get("/chat/{id}/stream", func(w http.ResponseWriter, r *http.Request) {
		mock.mu.Lock()
		mock.dials = append(mock.dials, r)
		mock.mu.Unlock()
		if mock.refuse != 0 {
			w.WriteHeader(mock.refuse)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(-1)
		mock.turn(conn)
	})
	router.HandleFunc("/*", func(w http.ResponseWriter, r *http.Request) {
		if mock.http == nil {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		mock.http(w, r)
	})
	mock.Server = httptest.NewServer(router)
	t.Cleanup(mock.Close)
	return mock
}

type streamPolicy struct {
	userApplication.UserQueryServiceInterface
	missing atomic.Bool // the user has to accept the policies
}

func (p *streamPolicy) GetPolicyStatus(context.Context, string, string) (userServiceTypes.PolicyStatus, error) {
	return userServiceTypes.PolicyStatus{EnforcementActive: true, AcceptanceRequired: p.missing.Load()}, nil
}

type streamGateway struct {
	*httptest.Server
	sessions *streamSessions
	policy   *streamPolicy
	streams  *orchestratorREST.ChatStreams
	logs     *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newStreamGateway(t *testing.T, upstream string, adjust ...func(*orchestratorREST.ChatStreamConfig)) *streamGateway {
	t.Helper()
	sessions := &streamSessions{sessions: map[string]iamEntity.TokenSession{
		"session-a":            {TenantID: "tenant-a", UserID: "user-a", Role: iamEntity.UserRole},
		"session-other-user":   {TenantID: "tenant-a", UserID: "user-b", Role: iamEntity.OwnerRole},
		"session-other-tenant": {TenantID: "tenant-b", UserID: "user-a", Role: iamEntity.UserRole},
	}}
	gateway := newStreamGatewayFor(t, upstream, &worklistAuthCommandService{}, sessions, adjust...)
	gateway.sessions = sessions
	return gateway
}

// newStreamGatewayFor uses the given session services: the mock above, or the real ones.
func newStreamGatewayFor(t *testing.T, upstream string, command iamApplication.IAMCommandServiceInterface, query iamApplication.IAMQueryServiceInterface, adjust ...func(*orchestratorREST.ChatStreamConfig)) *streamGateway {
	t.Helper()
	t.Setenv("CHAT_STREAMING_ENABLED", "true")
	gateway := &streamGateway{
		policy: &streamPolicy{},
		logs:   &lockedBuffer{},
	}
	previous := log.Writer()
	log.SetOutput(gateway.logs)
	t.Cleanup(func() { log.SetOutput(previous) })
	middleware := &iamMiddleware.IAMMiddleware{
		IAMCommandServiceInterface: command,
		IAMQueryServiceInterface:   query,
		UserQueryServiceInterface:  gateway.policy,
	}
	service := &orchestratorService.OrchestratorService{
		OrchestratorAPIURL:       upstream,
		OrchestratorClient:       orchestratorService.NewOrchestratorClient("service-token", &http.Client{Timeout: 5 * time.Second}),
		ThreadsByID:              map[string]*entity.Thread{},
		ChatFeedbackServiceToken: "service-token",
	}
	config := orchestratorREST.ChatStreamConfigFromEnvironment()
	for _, change := range adjust {
		change(&config)
	}
	gateway.streams = orchestratorREST.NewChatStreams(service, func(next http.Handler) http.Handler {
		return middleware.TokenSessionAuthGuard(middleware.PolicyAcceptanceGuard(next))
	}, func(next http.Handler) http.Handler {
		return middleware.TokenSessionRecheckGuard(middleware.PolicyAcceptanceGuard(next))
	}, config)
	controller := orchestratorREST.NewOrchestratorController(service)
	router := chi.NewRouter()
	router.Use(logredact.AccessLogger())
	router.Route("/v1/orchestrator", func(r chi.Router) {
		mountChatStreamRoutes(r, middleware.TokenSessionAuthGuard, middleware.PolicyAcceptanceGuard, chatStreamHandlers{
			stream: gateway.streams, getTurn: controller.GetChatTurn, cancelTurn: controller.CancelChatTurn,
		})
		r.With(middleware.TokenSessionAuthGuard, middleware.PolicyAcceptanceGuard).Post("/threads/{threadID}/chat", controller.CreateMessage)
	})
	gateway.Server = httptest.NewServer(router)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		gateway.streams.Shutdown(ctx)
		gateway.Close()
	})
	return gateway
}

func (g *streamGateway) dial(t *testing.T, thread, token string, header http.Header) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	if header == nil {
		header = http.Header{"Origin": {g.URL}}
	}
	if token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, response, err := websocket.Dial(ctx, g.URL+"/v1/orchestrator/threads/"+thread+"/stream", &websocket.DialOptions{HTTPHeader: header})
	if conn != nil {
		conn.SetReadLimit(-1)
		t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, response, err
}

// browser opens the socket as the viewer does: no header, the token in the first frame.
func (g *streamGateway) browser(t *testing.T, thread, token string) *websocket.Conn {
	t.Helper()
	conn, _, err := g.dial(t, thread, "", nil)
	require.NoError(t, err)
	send(t, conn, `{"type":"auth","token":"`+token+`"}`)
	return conn
}

// follow signs in as a browser and asks for the turn, as the viewer does.
func (g *streamGateway) follow(t *testing.T, thread, token string) *websocket.Conn {
	t.Helper()
	conn := g.browser(t, thread, token)
	// The gateway may have refused the sign-in already: the close code tells.
	_ = conn.Write(context.Background(), websocket.MessageText, []byte(resumeFrame))
	return conn
}

func send(t *testing.T, conn *websocket.Conn, frame string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(frame)))
}

func receive(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, frame, err := conn.Read(ctx)
	require.NoError(t, err)
	return string(frame)
}

func requireClosed(t *testing.T, conn *websocket.Conn, code int) websocket.CloseError {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, _, err := conn.Read(ctx)
		if err == nil {
			continue
		}
		var closed websocket.CloseError
		require.ErrorAs(t, err, &closed)
		require.Equal(t, code, int(closed.Code), closed.Reason)
		return closed
	}
}

func TestChatStreamRoutesDoNotExistWhileTheFeatureIsOff(t *testing.T) {
	for _, value := range []string{"", "false", "0", "on?"} {
		t.Setenv("CHAT_STREAMING_ENABLED", value)
		calls := 0
		respond := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls++ })
		through := func(next http.Handler) http.Handler { return next }
		router := chi.NewRouter()
		mountChatStreamRoutes(router, through, through, chatStreamHandlers{stream: respond, getTurn: respond, cancelTurn: respond})
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/threads/" + streamThread + "/stream"},
			{http.MethodGet, "/threads/" + streamThread + "/turns/" + streamTurn},
			{http.MethodPost, "/threads/" + streamThread + "/turns/" + streamTurn + "/cancel"},
		} {
			require.Equal(t, http.StatusNotFound, status(router, authenticatedWorklistRequest(route.method, route.path)), route.path)
		}
		require.Zero(t, calls)
	}
}

func TestChatTurnRoutesNeedASessionAndThePolicies(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	mock.http = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"status":"running"}`)) }
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/v1/orchestrator/threads/" + streamThread + "/turns/" + streamTurn},
		{http.MethodPost, "/v1/orchestrator/threads/" + streamThread + "/turns/" + streamTurn + "/cancel"},
	} {
		request := func(token string) int {
			r := httptest.NewRequest(route.method, route.path, nil)
			r.Header.Set("Authorization", "Bearer "+token)
			return status(gateway.Config.Handler, r)
		}
		require.Equal(t, http.StatusOK, request("session-a"))
		require.Equal(t, http.StatusUnauthorized, request("nobody"))
		gateway.policy.missing.Store(true)
		require.Equal(t, http.StatusPreconditionRequired, request("session-a"))
		gateway.policy.missing.Store(false)
	}
}

// Everything about the session is checked before the upgrade when the client can send the header.
func TestChatStreamWithAHeaderIsRefusedBeforeTheUpgrade(t *testing.T) {
	for name, test := range map[string]struct {
		thread, token string
		origin        string
		prepare       func(*streamGateway)
		status        int
	}{
		"unknown session":     {streamThread, "nobody", "", nil, http.StatusUnauthorized},
		"session store down":  {streamThread, "session-a", "", func(g *streamGateway) { g.sessions.down = true }, http.StatusServiceUnavailable},
		"policies not signed": {streamThread, "session-a", "", func(g *streamGateway) { g.policy.missing.Store(true) }, http.StatusPreconditionRequired},
		"not a thread id":     {"a%20b", "session-a", "", nil, http.StatusBadRequest},
		"foreign origin":      {streamThread, "session-a", "https://evil.example", nil, http.StatusForbidden},
		"opaque origin":       {streamThread, "session-a", "null", nil, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			mock := newMockChat(t)
			gateway := newStreamGateway(t, mock.URL)
			if test.prepare != nil {
				test.prepare(gateway)
			}
			var header http.Header
			if test.origin != "" {
				header = http.Header{"Origin": {test.origin}}
			}
			conn, response, err := gateway.dial(t, test.thread, test.token, header)
			require.Error(t, err)
			require.Nil(t, conn)
			require.Equal(t, test.status, response.StatusCode)
			require.Zero(t, mock.checked())
			require.Empty(t, mock.dialed())
		})
	}
}

// A browser cannot send the header: the same guards run on its first frame.
func TestChatStreamChecksTheFirstFrameLikeTheHeader(t *testing.T) {
	for name, test := range map[string]struct {
		token   string
		prepare func(*streamGateway)
		code    int
	}{
		"unknown session":     {"nobody", nil, 4401},
		"empty token":         {"", nil, 4401},
		"session store down":  {"session-a", func(g *streamGateway) { g.sessions.down = true }, 1012},
		"policies not signed": {"session-a", func(g *streamGateway) { g.policy.missing.Store(true) }, 4403},
	} {
		t.Run(name, func(t *testing.T) {
			mock := newMockChat(t)
			gateway := newStreamGateway(t, mock.URL)
			if test.prepare != nil {
				test.prepare(gateway)
			}
			requireClosed(t, gateway.follow(t, streamThread, test.token), test.code)
			require.Zero(t, mock.checked())
			require.Empty(t, mock.dialed())
		})
	}
}

// Whose conversation it is, is asked with the first resume: before the chat
// backend's socket opens, and with the code its own socket would use.
func TestChatStreamChecksTheOwnerBeforeTheUpstreamSocket(t *testing.T) {
	answer := func(status int) func(*mockChat) {
		return func(m *mockChat) { m.http = func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) } }
	}
	refuse := func(status int) func(*mockChat) { return func(m *mockChat) { m.refuse = status } }
	for name, test := range map[string]struct {
		thread, token string
		prepare       func(*mockChat)
		code          int
		dials         int
	}{
		"another user":              {streamThread, "session-other-user", nil, 4404, 0},
		"another workspace":         {streamThread, "session-other-tenant", nil, 4404, 0},
		"unknown thread":            {"11111111-3d6f-4dad-a1ee-f1f415f7c41b", "session-a", nil, 4404, 0},
		"check: not allowed":        {streamThread, "session-a", answer(http.StatusForbidden), 4403, 0},
		"check: conversation ended": {streamThread, "session-a", answer(http.StatusConflict), 4409, 0},
		"check: refused id":         {streamThread, "session-a", answer(http.StatusUnprocessableEntity), 4400, 0},
		"check: rate limit":         {streamThread, "session-a", answer(http.StatusTooManyRequests), 4429, 0},
		"check: fails":              {streamThread, "session-a", answer(http.StatusInternalServerError), 1012, 0},
		"check: no such status":     {streamThread, "session-a", answer(http.StatusNoContent), 1012, 0},
		"check: token refused":      {streamThread, "session-a", answer(http.StatusUnauthorized), 1012, 0},
		"socket: rate limit":        {streamThread, "session-a", refuse(http.StatusTooManyRequests), 4429, 1},
		"socket: refused":           {streamThread, "session-a", refuse(http.StatusForbidden), 4403, 1},
		"socket: fails":             {streamThread, "session-a", refuse(http.StatusInternalServerError), 1012, 1},
	} {
		for _, header := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, header %v", name, header), func(t *testing.T) {
				mock := newMockChat(t)
				gateway := newStreamGateway(t, mock.URL)
				if test.prepare != nil {
					test.prepare(mock)
				}
				var conn *websocket.Conn
				if header {
					var err error
					conn, _, err = gateway.dial(t, test.thread, test.token, nil)
					require.NoError(t, err)
					send(t, conn, resumeFrame)
				} else {
					conn = gateway.follow(t, test.thread, test.token)
				}
				requireClosed(t, conn, test.code)
				require.Len(t, mock.dialed(), test.dials)
				require.Empty(t, mock.received())
			})
		}
	}
}

func TestChatStreamWithoutAHeaderIsRefusedForABadOriginBeforeTheUpgrade(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) {
		c.AllowedOrigins = []string{"https://viewer.example"}
	})
	for _, header := range []http.Header{{"Origin": {"https://evil.example"}}, {"Origin": {"null"}}, {}, {"Origin": {"https://viewer.example.evil.example"}}} {
		conn, response, err := gateway.dial(t, streamThread, "", header)
		require.Error(t, err)
		require.Nil(t, conn)
		require.Equal(t, http.StatusForbidden, response.StatusCode, header)
	}
	conn, _, err := gateway.dial(t, streamThread, "", http.Header{"Origin": {"https://viewer.example"}})
	require.NoError(t, err)
	require.NoError(t, conn.CloseNow())
}

func TestChatStreamClosesAClientThatNeverSignsIn(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.AuthTimeout = 100 * time.Millisecond })
	conn, _, err := gateway.dial(t, streamThread, "", nil)
	require.NoError(t, err)
	requireClosed(t, conn, 4401)
	require.Empty(t, mock.dialed())
}

func TestChatStreamNeedsTheAuthFrameFirst(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	conn, _, err := gateway.dial(t, streamThread, "", nil)
	require.NoError(t, err)
	send(t, conn, resumeFrame)
	requireClosed(t, conn, 4401)
	require.Empty(t, mock.dialed())
}

func TestChatStreamLimitsSocketsThatHaveNotSignedIn(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.MaxUnauthenticated = 1 })
	first, _, err := gateway.dial(t, streamThread, "", nil)
	require.NoError(t, err)
	_, response, err := gateway.dial(t, streamThread, "", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
	send(t, first, `{"type":"auth","token":"session-a"}`)
	send(t, first, resumeFrame)
	require.Eventually(t, func() bool { return len(mock.dialed()) == 1 }, 5*time.Second, 5*time.Millisecond)
	_, _, err = gateway.dial(t, streamThread, "", nil)
	require.NoError(t, err)
}

func TestChatStreamPassesFramesUnchangedAndInOrder(t *testing.T) {
	const events = 300
	mock := newMockChat(t)
	mock.turn = func(conn *websocket.Conn) {
		_, frame, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		mock.record(frame)
		var resume struct {
			After int `json:"after"`
		}
		_ = json.Unmarshal(frame, &resume)
		for seq := resume.After + 1; seq <= events; seq++ {
			// Odd spacing and an unknown field: the gateway must not re-encode.
			_ = conn.Write(context.Background(), websocket.MessageText, []byte(fmt.Sprintf(`{"seq": %d,"type":"step" , "x":"é"}`, seq)))
		}
		_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"type":"ping"}`))
		mock.readUntilClosed(conn)
	}
	gateway := newStreamGateway(t, mock.URL)
	for name, connect := range map[string]func() *websocket.Conn{
		"browser": func() *websocket.Conn { return gateway.browser(t, streamThread, "session-a") },
		"header": func() *websocket.Conn {
			conn, _, err := gateway.dial(t, streamThread, "session-a", nil)
			require.NoError(t, err)
			return conn
		},
	} {
		t.Run(name, func(t *testing.T) {
			mock.mu.Lock()
			mock.frames, mock.dials = nil, nil
			mock.mu.Unlock()
			conn := connect()
			resume := `{"type":"resume", "turn_id":"` + streamTurn + `","after":7}`
			send(t, conn, resume)
			for seq := 8; seq <= events; seq++ {
				require.Equal(t, fmt.Sprintf(`{"seq": %d,"type":"step" , "x":"é"}`, seq), receive(t, conn))
			}
			require.Equal(t, `{"type":"ping"}`, receive(t, conn))
			// The auth frame stays here; only the resume frame goes on.
			require.Equal(t, []string{resume}, mock.received())
			require.Len(t, mock.dialed(), 1)
			upstream := mock.dialed()[0]
			require.Equal(t, "Bearer session-a", upstream.Header.Get("Authorization"))
			require.Equal(t, "service-token", upstream.Header.Get("X-Service-Token"))
			require.Equal(t, "user-a", upstream.URL.Query().Get("user_id"))
			require.Equal(t, "tenant-a", upstream.URL.Query().Get("tenant_id"))
			require.NotContains(t, upstream.URL.String(), "session-a")
			require.NoError(t, conn.Close(websocket.StatusNormalClosure, ""))
		})
	}
}

func TestChatStreamPassesTheCloseCodesOfTheChatBackend(t *testing.T) {
	for _, code := range []int{1000, 1012, 4400, 4401, 4403, 4404, 4409, 4429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			mock := newMockChat(t)
			mock.turn = func(conn *websocket.Conn) { _ = conn.Close(websocket.StatusCode(code), streamTurn) }
			gateway := newStreamGateway(t, mock.URL)
			closed := requireClosed(t, gateway.follow(t, streamThread, "session-a"), code)
			require.Equal(t, streamTurn, closed.Reason)
		})
	}
}

func TestChatStreamAsksToReconnectWhenTheChatBackendDies(t *testing.T) {
	mock := newMockChat(t)
	mock.turn = func(conn *websocket.Conn) { _ = conn.CloseNow() }
	gateway := newStreamGateway(t, mock.URL)
	requireClosed(t, gateway.follow(t, streamThread, "session-a"), 1012)
}

func TestChatStreamWhenTheChatBackendIsDown(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	mock.Close()
	requireClosed(t, gateway.follow(t, streamThread, "session-a"), 1012)
	require.NotContains(t, gateway.logs.String(), "session-a")
}

func TestChatStreamRefusesBadClientFrames(t *testing.T) {
	turn := `"turn_id":"` + streamTurn + `"`
	for name, frame := range map[string]string{
		"unknown type":      `{"type":"message","text":"start a turn"}`,
		"no type":           `{` + turn + `}`,
		"not JSON":          `resume`,
		"array":             `[]`,
		"second auth":       `{"type":"auth","token":"session-a"}`,
		"extra field":       `{"type":"resume",` + turn + `,"message":"hello"}`,
		"other letter case": `{"type":"resume","TYPE":"auth",` + turn + `}`,
		"bad turn id":       `{"type":"resume","turn_id":"../x","after":0}`,
		"no turn id":        `{"type":"resume","after":0}`,
		"negative after":    `{"type":"resume",` + turn + `,"after":-1}`,
		"after null":        `{"type":"resume",` + turn + `,"after":null}`,
		"after not a count": `{"type":"resume",` + turn + `,"after":"0"}`,
		"oversize":          `{"type":"resume",` + turn + `,"after":0` + strings.Repeat(" ", 4096) + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			mock := newMockChat(t)
			gateway := newStreamGateway(t, mock.URL)
			conn := gateway.browser(t, streamThread, "session-a")
			send(t, conn, resumeFrame)
			require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
			send(t, conn, frame)
			requireClosed(t, conn, 4400)
			require.Equal(t, []string{resumeFrame}, mock.received())
		})
	}
	t.Run("binary", func(t *testing.T) {
		mock := newMockChat(t)
		conn := newStreamGateway(t, mock.URL).browser(t, streamThread, "session-a")
		require.NoError(t, conn.Write(context.Background(), websocket.MessageBinary, []byte(resumeFrame)))
		requireClosed(t, conn, 4400)
		require.Empty(t, mock.received())
	})
	t.Run("oversize auth", func(t *testing.T) {
		mock := newMockChat(t)
		requireClosed(t, newStreamGateway(t, mock.URL).browser(t, streamThread, strings.Repeat("a", 5000)), 4400)
	})
	t.Run("a resume of exactly 4 KiB passes", func(t *testing.T) {
		mock := newMockChat(t)
		conn := newStreamGateway(t, mock.URL).browser(t, streamThread, "session-a")
		frame := resumeFrame + strings.Repeat(" ", 4096-len(resumeFrame))
		send(t, conn, frame)
		require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
	})
}

func TestChatStreamLimitsResumeFrames(t *testing.T) {
	mock := newMockChat(t)
	conn := newStreamGateway(t, mock.URL).browser(t, streamThread, "session-a")
	for i := 0; i < 31; i++ {
		send(t, conn, resumeFrame)
	}
	requireClosed(t, conn, 4429)
	require.Len(t, mock.received(), 30)
}

func TestChatStreamCapsServerFrames(t *testing.T) {
	const limit = 2 << 20
	mock := newMockChat(t)
	mock.turn = func(conn *websocket.Conn) {
		_ = conn.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte("a"), limit))
		_ = conn.Write(context.Background(), websocket.MessageText, bytes.Repeat([]byte("a"), limit+1))
		mock.readUntilClosed(conn)
	}
	conn := newStreamGateway(t, mock.URL).follow(t, streamThread, "session-a")
	require.Len(t, receive(t, conn), limit)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _, err := conn.Read(ctx)
	require.Equal(t, websocket.StatusMessageTooBig, websocket.CloseStatus(err))
}

func TestChatStreamLimitsConnections(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.MaxPerThread = 2 })
	first := gateway.follow(t, streamThread, "session-a")
	gateway.follow(t, streamThread, "session-a")
	require.Eventually(t, func() bool { return len(mock.dialed()) == 2 }, 5*time.Second, 5*time.Millisecond)
	requireClosed(t, gateway.browser(t, streamThread, "session-a"), 4429)
	_, response, err := gateway.dial(t, streamThread, "session-a", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusTooManyRequests, response.StatusCode)
	require.Len(t, mock.dialed(), 2)

	require.NoError(t, first.Close(websocket.StatusNormalClosure, ""))
	require.Eventually(t, func() bool {
		conn, _, err := gateway.dial(t, streamThread, "session-a", nil)
		return err == nil && conn != nil
	}, 5*time.Second, 20*time.Millisecond)

	perUser := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.MaxPerUser = 1 })
	_, _, err = perUser.dial(t, streamThread, "session-a", nil)
	require.NoError(t, err)
	_, response, err = perUser.dial(t, streamThread, "session-a", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusTooManyRequests, response.StatusCode)
}

func TestChatStreamPingsKeepIdleSocketsAndReapDeadOnes(t *testing.T) {
	fast := func(c *orchestratorREST.ChatStreamConfig) {
		c.PingInterval, c.PingTimeout = 30*time.Millisecond, 200*time.Millisecond
	}
	t.Run("idle", func(t *testing.T) {
		mock := newMockChat(t)
		var pings atomic.Int32
		gateway := newStreamGateway(t, mock.URL, fast)
		conn, _, err := websocket.Dial(context.Background(), gateway.URL+"/v1/orchestrator/threads/"+streamThread+"/stream", &websocket.DialOptions{
			HTTPHeader:     http.Header{"Authorization": {"Bearer session-a"}},
			OnPingReceived: func(context.Context, []byte) bool { pings.Add(1); return true },
		})
		require.NoError(t, err)
		defer conn.CloseNow()
		read := make(chan string, 1)
		go func() {
			_, frame, _ := conn.Read(context.Background())
			read <- string(frame)
		}()
		require.Eventually(t, func() bool { return pings.Load() > 15 }, 10*time.Second, 10*time.Millisecond)
		send(t, conn, resumeFrame)
		require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
		select {
		case frame := <-read:
			t.Fatalf("the idle socket ended: %q", frame)
		default:
		}
	})
	t.Run("dead client", func(t *testing.T) {
		mock := newMockChat(t)
		left := make(chan struct{})
		mock.turn = func(conn *websocket.Conn) { mock.readUntilClosed(conn); close(left) }
		gateway := newStreamGateway(t, mock.URL, fast)
		// This client never reads, so it never answers a ping.
		conn, _, err := gateway.dial(t, streamThread, "session-a", nil)
		require.NoError(t, err)
		send(t, conn, resumeFrame)
		select {
		case <-left:
		case <-time.After(15 * time.Second):
			t.Fatal("the dead client kept its upstream socket")
		}
		require.Eventually(t, func() bool { return gateway.streams.Open() == 0 }, 5*time.Second, 5*time.Millisecond)
	})
	t.Run("dead chat backend", func(t *testing.T) {
		mock := newMockChat(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		mock.turn = func(*websocket.Conn) { <-release }
		gateway := newStreamGateway(t, mock.URL, fast)
		requireClosed(t, gateway.follow(t, streamThread, "session-a"), 1012)
	})
}

func TestChatStreamEndsWithTheSession(t *testing.T) {
	store := func(gateway *streamGateway, down bool) {
		gateway.sessions.mu.Lock()
		defer gateway.sessions.mu.Unlock()
		gateway.sessions.down = down
	}
	open := func(t *testing.T) (*mockChat, *streamGateway, *websocket.Conn) {
		mock := newMockChat(t)
		gateway := newStreamGateway(t, mock.URL, func(c *orchestratorREST.ChatStreamConfig) { c.SessionCheckInterval = 100 * time.Millisecond })
		conn := gateway.follow(t, streamThread, "session-a")
		require.Eventually(t, func() bool { return len(mock.received()) == 1 }, 5*time.Second, 5*time.Millisecond)
		return mock, gateway, conn
	}
	t.Run("signed out", func(t *testing.T) {
		mock, gateway, conn := open(t)
		// A session store that does not answer for a moment does not end the socket.
		store(gateway, true)
		time.Sleep(150 * time.Millisecond)
		store(gateway, false)
		time.Sleep(250 * time.Millisecond)
		send(t, conn, resumeFrame)
		require.Eventually(t, func() bool { return len(mock.received()) == 2 }, 5*time.Second, 5*time.Millisecond)
		gateway.sessions.revoke("session-a")
		requireClosed(t, conn, 4401)
	})
	t.Run("store down for long", func(t *testing.T) {
		_, gateway, conn := open(t)
		store(gateway, true)
		requireClosed(t, conn, 1012)
	})
	t.Run("store down on resume", func(t *testing.T) {
		mock, gateway, conn := open(t)
		store(gateway, true)
		send(t, conn, resumeFrame)
		requireClosed(t, conn, 1012)
		require.Len(t, mock.received(), 1)
	})
}

func TestChatStreamShutdownClosesClientsWith1012(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	signedIn := gateway.follow(t, streamThread, "session-a")
	require.Eventually(t, func() bool { return len(mock.dialed()) == 1 }, 5*time.Second, 5*time.Millisecond)
	waiting, _, err := gateway.dial(t, streamThread, "", nil)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		gateway.streams.Shutdown(ctx)
	}()
	requireClosed(t, signedIn, 1012)
	requireClosed(t, waiting, 1012)
	<-done
	_, response, err := gateway.dial(t, streamThread, "session-a", nil)
	require.Error(t, err)
	require.Equal(t, http.StatusServiceUnavailable, response.StatusCode)
}

func TestChatStreamLogsNoContentAndNoToken(t *testing.T) {
	mock := newMockChat(t)
	mock.turn = func(conn *websocket.Conn) {
		_, _, _ = conn.Read(context.Background())
		_ = conn.Write(context.Background(), websocket.MessageText, []byte(`{"seq":1,"type":"done","response":"SECRET-ANSWER"}`))
		_ = conn.Close(4409, "SECRET-REASON")
	}
	gateway := newStreamGateway(t, mock.URL)
	conn := gateway.browser(t, streamThread, "session-a")
	send(t, conn, resumeFrame)
	requireClosed(t, conn, 4409)
	require.Eventually(t, func() bool { return strings.Contains(gateway.logs.String(), "code=4409") }, 5*time.Second, 5*time.Millisecond)
	logs := gateway.logs.String()
	for _, wanted := range []string{"thread=" + streamThread, "turn=" + streamTurn, "ended_by=chat_backend", "frames_out=1", "bytes_out=50", "duration_ms="} {
		require.Contains(t, logs, wanted)
	}
	for _, secret := range []string{"SECRET", "session-a"} {
		require.NotContains(t, logs, secret)
	}
}

func TestChatStreamLeavesNoGoroutines(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	cycle := func(i int) {
		conn, _, err := websocket.Dial(context.Background(), gateway.URL+"/v1/orchestrator/threads/"+streamThread+"/stream",
			&websocket.DialOptions{HTTPHeader: http.Header{"Origin": {gateway.URL}}})
		require.NoError(t, err)
		send(t, conn, `{"type":"auth","token":"session-a"}`)
		send(t, conn, resumeFrame)
		if i%2 == 0 {
			_ = conn.CloseNow() // a lost connection
		} else {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}
	}
	settle := func() int {
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
		runtime.GC()
		return runtime.NumGoroutine()
	}
	cycle(0)
	cycle(1)
	time.Sleep(200 * time.Millisecond)
	before := settle()
	for i := 0; i < 200; i++ {
		// A lost connection frees its place a moment later: wait instead of being refused.
		require.Eventually(t, func() bool { return gateway.streams.Open() < 2 }, 10*time.Second, time.Millisecond)
		cycle(i)
	}
	require.Eventually(t, func() bool { return gateway.streams.Open() == 0 && settle() <= before+3 }, 20*time.Second, 50*time.Millisecond,
		"goroutines before %d", before)
}

func TestTheServerStopsWithItsStreams(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	conn := gateway.follow(t, streamThread, "session-a")
	require.Eventually(t, func() bool { return len(mock.dialed()) == 1 }, 5*time.Second, 5*time.Millisecond)
	server := &http.Server{Handler: http.NotFoundHandler()}
	stopped := make(chan struct{})
	go func() { stopServer(server, gateway.streams); close(stopped) }()
	requireClosed(t, conn, 1012)
	<-stopped
	require.ErrorIs(t, server.ListenAndServe(), http.ErrServerClosed)
}

func TestChatStreamIsNotAnOrdinaryGet(t *testing.T) {
	mock := newMockChat(t)
	gateway := newStreamGateway(t, mock.URL)
	response, err := http.Get(gateway.URL + "/v1/orchestrator/threads/" + streamThread + "/stream")
	require.NoError(t, err)
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	require.Equal(t, http.StatusForbidden, response.StatusCode) // no Origin, no session
	request := authenticatedWorklistRequest(http.MethodGet, "/v1/orchestrator/threads/"+streamThread+"/stream")
	require.Equal(t, http.StatusUpgradeRequired, status(gateway.Config.Handler, request))
}

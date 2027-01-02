package rest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"api-pacs/interfaces/http/rest/clientip"
	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	"api-pacs/interfaces/http/rest/middlewares/requestbody"
	apiError "api-pacs/internal/errors"
	"api-pacs/module/orchestrator/application"
	orchestratorService "api-pacs/module/orchestrator/infrastructure/service"
)

// Event socket of a chat thread (docs/chat-streaming.md):
// GET /v1/orchestrator/threads/{threadID}/stream, upgraded to a WebSocket.
//
// One socket to the chat backend per client socket; frames pass unchanged. A
// socket never starts a turn, it only follows one, so the limits of the POST
// cannot be avoided here.

// Close codes of the contract with the viewer and the chat backend.
const (
	closeBadMessage  websocket.StatusCode = 4400
	closeNotSignedIn websocket.StatusCode = 4401
	closeNotAllowed  websocket.StatusCode = 4403
	closeNotFound    websocket.StatusCode = 4404
	closeCaseEnded   websocket.StatusCode = 4409
	closeRateLimited websocket.StatusCode = 4429
	closeReconnect                        = websocket.StatusServiceRestart // 1012
)

const (
	maxChatClientFrame = 4 << 10
	maxChatServerFrame = 2 << 20
	// chatStreamWriteTimeout ends a socket whose peer stopped reading.
	chatStreamWriteTimeout = 10 * time.Second
	// chatStreamCloseGrace is how long a peer may take to answer a close frame
	// before its connection is cut. It stays well below chatStreamStopTimeout.
	chatStreamCloseGrace = time.Second
	// The client is not read while its session is checked and the chat backend's
	// socket opens: together they stay below PingTimeout.
	chatStreamCheckTimeout = 5 * time.Second
	chatStreamOpenTimeout  = 8 * time.Second
	// maxFailedChecks in a row, each without an answer, end the socket.
	maxFailedChecks = 4
	// A resume replays a turn, up to a whole answer: enough for reconnects, not for a loop.
	maxResumesPerMinute = 30
)

// ChatStreamConfig bounds the chat sockets.
type ChatStreamConfig struct {
	// AllowedOrigins are accepted besides the origin the page and the API share.
	AllowedOrigins []string
	// MaxPerUser and MaxPerThread count signed-in sockets; MaxUnauthenticated
	// those still waiting for their auth frame, for the whole server, and
	// MaxUnauthenticatedPerIP for one client address.
	MaxPerUser, MaxPerThread, MaxUnauthenticated, MaxUnauthenticatedPerIP int
	// TrustedProxyCIDRs are the proxies whose X-Real-IP names the client.
	TrustedProxyCIDRs []*net.IPNet
	AuthTimeout       time.Duration
	// PingTimeout must exceed chatStreamWriteTimeout: a pong waits behind a slow write.
	PingInterval, PingTimeout time.Duration
	// SessionCheckInterval is how long a revoked session can still receive events.
	SessionCheckInterval time.Duration
}

// ChatStreamConfigFromEnvironment reads the CHAT_STREAM_* variables.
func ChatStreamConfigFromEnvironment() ChatStreamConfig {
	config := ChatStreamConfig{
		MaxPerUser:              int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_PER_USER", 6)),
		MaxPerThread:            int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_PER_THREAD", 3)),
		MaxUnauthenticated:      int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_UNAUTHENTICATED", 100)),
		MaxUnauthenticatedPerIP: int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_UNAUTHENTICATED_PER_IP", 20)),
		AuthTimeout:             5 * time.Second,
		PingInterval:            25 * time.Second,
		PingTimeout:             15 * time.Second,
		SessionCheckInterval:    15 * time.Second,
	}
	// The setting of the sign-in and registration limits. A wrong value already
	// stops the server where those are built.
	config.TrustedProxyCIDRs, _ = clientip.ParseTrustedProxyCIDRs(os.Getenv("REGISTRATION_TRUSTED_PROXY_CIDRS"))
	for _, origin := range strings.Split(os.Getenv("CHAT_STREAM_ALLOWED_ORIGINS"), ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			config.AllowedOrigins = append(config.AllowedOrigins, origin)
		}
	}
	return config
}

// ChatStreams serves the event sockets and knows the open ones.
type ChatStreams struct {
	service application.OrchestratorServiceInterface
	// signIn is the middleware of the other chat routes: session, then policies.
	// recheck makes the same checks without extending the session.
	signIn, recheck func(http.Handler) http.Handler
	config          ChatStreamConfig

	stopping context.Context
	stop     context.CancelFunc

	mu      sync.Mutex
	places  map[string]int // sockets per user, per thread, and waiting for sign-in
	sockets int            // upgraded and not yet closed
	serving sync.WaitGroup // Add only under mu, before stop
}

// NewChatStreams returns the socket handler. signIn authenticates a request the
// way the other chat routes do. recheck applies the same rules to an open
// socket without extending its session: an open socket is not activity.
func NewChatStreams(service application.OrchestratorServiceInterface, signIn, recheck func(http.Handler) http.Handler, config ChatStreamConfig) *ChatStreams {
	stopping, stop := context.WithCancel(context.Background())
	return &ChatStreams{service: service, signIn: signIn, recheck: recheck, config: config,
		stopping: stopping, stop: stop, places: map[string]int{}}
}

// Shutdown refuses new sockets, closes the open ones with 1012 (reconnect and
// resume) and waits for them, at most until ctx ends.
func (s *ChatStreams) Shutdown(ctx context.Context) {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.serving.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// Open returns the number of open sockets, signed in or not.
func (s *ChatStreams) Open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sockets
}

type chatStreamLimit struct {
	key string
	max int
}

// take reserves one place under every limit, or none.
func (s *ChatStreams) take(limits ...chatStreamLimit) (release func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, limit := range limits {
		if s.places[limit.key] >= limit.max {
			return nil, false
		}
	}
	for _, limit := range limits {
		s.places[limit.key]++
	}
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, limit := range limits {
			if s.places[limit.key]--; s.places[limit.key] == 0 {
				delete(s.places, limit.key)
			}
		}
	}), true
}

func (s *ChatStreams) userLimits(ctx context.Context, threadID string) []chatStreamLimit {
	tenantID, _ := ctx.Value(iamTypes.TenantIDCtx).(string)
	userID, _ := ctx.Value(iamTypes.UserIDCtx).(string)
	// The owner check comes after the place is taken: a thread is counted per
	// user, so that nobody fills the places of another user's thread.
	user := tenantID + "\x00" + userID
	return []chatStreamLimit{
		{"user\x00" + user, s.config.MaxPerUser},
		{"thread\x00" + user + "\x00" + threadID, s.config.MaxPerThread},
	}
}

// ServeHTTP checks everything a client can show before the upgrade, before the
// upgrade. A client that sends the session in the Authorization header gets an
// ordinary HTTP refusal. A browser cannot send it on a WebSocket, so its session
// comes in the first frame and goes through the same guards. Whose conversation
// it is, is checked when the client names the turn, before anything reaches the
// chat backend's socket.
func (s *ChatStreams) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.stopping.Err() != nil {
		s.mu.Unlock()
		writeChatFeedback(w, http.StatusServiceUnavailable, "The server is restarting.", "chat_stream_unavailable", nil)
		return
	}
	s.serving.Add(1)
	s.mu.Unlock()
	defer s.serving.Done()

	threadID := chi.URLParam(r, "threadID")
	if !orchestratorThreadIDPattern.MatchString(threadID) {
		writeChatFeedback(w, http.StatusBadRequest, "Thread ID is invalid.", apiError.InvalidRequestPayload, nil)
		return
	}
	withHeader := r.Header.Get("Authorization") != ""
	if !s.originAllowed(r, withHeader) {
		log.Printf("[security] event=chat_stream_origin_refused thread=%s", threadID)
		writeChatFeedback(w, http.StatusForbidden, "This origin is not allowed.", apiError.ForbiddenAccess, nil)
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		w.Header().Set("Upgrade", "websocket")
		writeChatFeedback(w, http.StatusUpgradeRequired, "This route is a WebSocket.", "chat_stream_upgrade_required", nil)
		return
	}
	if withHeader {
		s.signIn(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.serveSignedIn(w, r, threadID)
		})).ServeHTTP(w, r)
		return
	}
	s.serveBrowser(w, r, threadID)
}

// originAllowed accepts the page's own host and the configured origins. Every
// browser sends Origin on a WebSocket; only a client with the header may omit it.
// An origin is a scheme and a host, nothing else, and a server reached over TLS
// does not accept its plain-text page.
func (s *ChatStreams) originAllowed(r *http.Request, withHeader bool) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return withHeader
	}
	for _, allowed := range s.config.AllowedOrigins {
		if strings.EqualFold(origin, allowed) {
			return true
		}
	}
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || origin != parsed.Scheme+"://"+parsed.Host {
		return false
	}
	overTLS := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	return strings.EqualFold(parsed.Host, r.Host) && (parsed.Scheme == "https" || !overTLS)
}

// clientSocket is an accepted socket with the connection under it. The library
// offers no way to cut a socket while its Close waits for the peer: CloseNow
// then waits as well.
type clientSocket struct {
	*websocket.Conn
	raw net.Conn
}

// end sends the close frame, gives the client a moment to answer and cuts the
// connection. A client that left has had its answer, or cannot get one.
func (client *clientSocket) end(end chatStreamEnd) {
	if end.by == "client" {
		_ = client.CloseNow()
		return
	}
	cut := time.AfterFunc(chatStreamCloseGrace, func() { _ = client.raw.Close() })
	defer cut.Stop()
	// An error only says that the client did not answer; the socket is closed.
	_ = client.Close(end.code, end.reason)
}

// hijackedWriter keeps the connection that the upgrade takes over.
type hijackedWriter struct {
	http.ResponseWriter
	conn net.Conn
}

func (w *hijackedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(w.ResponseWriter).Hijack()
	w.conn = conn
	return conn, buffer, err
}

// accept upgrades the request; left must follow. It returns nil when the
// upgrade failed and was answered.
func (s *ChatStreams) accept(w http.ResponseWriter, r *http.Request) *clientSocket {
	upgraded := &hijackedWriter{ResponseWriter: w}
	conn, err := websocket.Accept(upgraded, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // Origin checked above
	if err != nil {
		return nil
	}
	conn.SetReadLimit(-1) // readFrame applies the limit, to answer with the contract's code
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sockets++
	return &clientSocket{conn, upgraded.conn}
}

func (s *ChatStreams) left(client *clientSocket) {
	_ = client.CloseNow()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sockets--
}

// serveSignedIn runs behind the guards: the request carried the session.
func (s *ChatStreams) serveSignedIn(w http.ResponseWriter, r *http.Request, threadID string) {
	release, ok := s.take(s.userLimits(r.Context(), threadID)...)
	if !ok {
		writeChatTurnError(w, r, errTooManyStreams)
		return
	}
	defer release()
	client := s.accept(w, r)
	if client == nil {
		return
	}
	defer s.left(client)
	// The context of an upgraded request must not be used; its values are kept.
	s.relay(r.Clone(context.WithoutCancel(r.Context())), threadID, client)
}

// serveBrowser upgrades first and reads the session from the auth frame.
func (s *ChatStreams) serveBrowser(w http.ResponseWriter, r *http.Request, threadID string) {
	releaseWaiting, ok := s.take(
		chatStreamLimit{"waiting", s.config.MaxUnauthenticated},
		chatStreamLimit{"waiting\x00" + clientip.Resolve(r, s.config.TrustedProxyCIDRs), s.config.MaxUnauthenticatedPerIP})
	if !ok {
		writeChatFeedback(w, http.StatusServiceUnavailable, "Too many connections. Please try again.", "chat_stream_unavailable", nil)
		return
	}
	defer releaseWaiting()
	client := s.accept(w, r)
	if client == nil {
		return
	}
	defer s.left(client)

	token, refusal := s.readAuthFrame(client)
	if refusal != nil {
		refuse(client, threadID, *refusal)
		return
	}
	request := r.Clone(context.WithoutCancel(r.Context()))
	request.Header.Set("Authorization", "Bearer "+token)
	signedIn, refusal := s.check(request.Context(), s.signIn, request)
	if refusal != nil {
		refuse(client, threadID, *refusal)
		return
	}
	release, ok := s.take(s.userLimits(signedIn.Context(), threadID)...)
	if !ok {
		refuse(client, threadID, chatStreamEnd{closeRateLimited, "too many connections", "gateway"})
		return
	}
	defer release()
	releaseWaiting() // the user's own limits count this socket from here
	s.relay(signedIn, threadID, client)
}

var errTooManyStreams = &orchestratorService.ChatTurnError{Status: http.StatusTooManyRequests}

// openUpstream checks that the user may read the conversation of this turn,
// then opens the chat backend's socket.
func (s *ChatStreams) openUpstream(ctx context.Context, threadID, turnID string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, chatStreamOpenTimeout)
	defer cancel()
	defer context.AfterFunc(s.stopping, cancel)()
	if err := s.service.CheckChatTurn(ctx, threadID, turnID); err != nil {
		log.Printf("chat stream: owner check refused or failed thread=%s turn=%s", threadID, turnID)
		return nil, err
	}
	return s.service.OpenChatStream(ctx, threadID)
}

// closeForError says a refusal over HTTP as the chat backend says it on its socket.
func closeForError(err error) chatStreamEnd {
	var refusal *orchestratorService.ChatTurnError
	if errors.As(err, &refusal) {
		switch refusal.Status {
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			return chatStreamEnd{closeBadMessage, "bad message", "chat_backend"}
		case http.StatusForbidden:
			return chatStreamEnd{closeNotAllowed, "not allowed", "chat_backend"}
		case http.StatusNotFound:
			return chatStreamEnd{closeNotFound, "conversation not found", "chat_backend"}
		case http.StatusConflict:
			return chatStreamEnd{closeCaseEnded, "conversation closed", "chat_backend"}
		case http.StatusTooManyRequests:
			return chatStreamEnd{closeRateLimited, "rate limit", "chat_backend"}
		}
	}
	return chatStreamEnd{closeReconnect, "chat service unavailable", "chat_backend"}
}

func refuse(client *clientSocket, threadID string, end chatStreamEnd) {
	log.Printf("chat stream: refused thread=%s code=%d", threadID, end.code)
	client.end(end)
}

// readAuthFrame waits a short time for {"type":"auth","token":"…"}. The token is
// never logged. Its reader ends at the latest when the socket is closed.
func (s *ChatStreams) readAuthFrame(client *clientSocket) (string, *chatStreamEnd) {
	type result struct {
		token string
		end   *chatStreamEnd
	}
	read := make(chan result, 1)
	go func() {
		kind, frame, end := readFrame(context.Background(), client.Conn, maxChatClientFrame, closeBadMessage, "client")
		if end != nil {
			read <- result{"", end}
			return
		}
		token, end := checkAuthFrame(kind, frame)
		read <- result{token, end}
	}()
	timer := time.NewTimer(s.config.AuthTimeout)
	defer timer.Stop()
	select {
	case got := <-read:
		return got.token, got.end
	case <-timer.C:
		return "", &chatStreamEnd{closeNotSignedIn, "sign in first", "gateway"}
	case <-s.stopping.Done():
		return "", &chatStreamEnd{closeReconnect, "server restart", "gateway"}
	}
}

// check sends the request through the guards and returns it signed in. A guard
// that does not answer in time, or before ctx ends, is left behind.
func (s *ChatStreams) check(ctx context.Context, guards func(http.Handler) http.Handler, request *http.Request) (*http.Request, *chatStreamEnd) {
	type result struct {
		signedIn *http.Request
		status   int
	}
	checked := make(chan result, 1)
	go func() {
		var got result
		answer := &statusRecorder{header: http.Header{}}
		guards(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got.signedIn = r })).ServeHTTP(answer, request)
		got.status = answer.status
		checked <- got
	}()
	timer := time.NewTimer(chatStreamCheckTimeout)
	defer timer.Stop()
	var got result
	select {
	case got = <-checked:
	case <-timer.C:
		got.status = http.StatusServiceUnavailable
	case <-ctx.Done():
		got.status = http.StatusServiceUnavailable
	case <-s.stopping.Done():
		return nil, &chatStreamEnd{closeReconnect, "server restart", "gateway"}
	}
	switch {
	case got.signedIn != nil:
		return got.signedIn, nil
	case got.status == http.StatusUnauthorized:
		return nil, &chatStreamEnd{closeNotSignedIn, "not signed in", "gateway"}
	case got.status == http.StatusServiceUnavailable:
		return nil, &chatStreamEnd{closeReconnect, "try again", "gateway"}
	default:
		return nil, &chatStreamEnd{closeNotAllowed, "policy acceptance required", "gateway"}
	}
}

// statusRecorder keeps the status of a guard's refusal and drops its body.
type statusRecorder struct {
	header http.Header
	status int
}

func (recorder *statusRecorder) Header() http.Header         { return recorder.header }
func (recorder *statusRecorder) WriteHeader(status int)      { recorder.status = status }
func (recorder *statusRecorder) Write(p []byte) (int, error) { return len(p), nil }

// chatStreamEnd says how a socket ends: the code sent to the client, and who ended it.
type chatStreamEnd struct {
	code   websocket.StatusCode
	reason string
	by     string // "client", "chat_backend" or "gateway"
}

// clientLost is a client that went away without a close frame: nobody is left to
// tell, and 1006 is what the log shows.
var clientLost = chatStreamEnd{websocket.StatusAbnormalClosure, "", "client"}

// readFrame reads one frame of at most limit bytes. tooLarge is the close code
// of a longer one. The end of ctx closes the socket.
func readFrame(ctx context.Context, conn *websocket.Conn, limit int64, tooLarge websocket.StatusCode, peer string) (websocket.MessageType, []byte, *chatStreamEnd) {
	kind, reader, err := conn.Reader(ctx)
	var frame []byte
	if err == nil {
		frame, err = io.ReadAll(io.LimitReader(reader, limit+1))
	}
	if err != nil {
		var closed websocket.CloseError
		if errors.As(err, &closed) && (peer == "client" || closed.Code != websocket.StatusNoStatusRcvd) {
			return 0, nil, &chatStreamEnd{closed.Code, closed.Reason, peer}
		}
		if peer == "client" {
			return 0, nil, &clientLost
		}
		return 0, nil, &chatStreamEnd{closeReconnect, "chat service lost", peer}
	}
	if int64(len(frame)) > limit {
		return 0, nil, &chatStreamEnd{tooLarge, "frame too large", "gateway"}
	}
	return kind, frame, nil
}

func writeFrame(ctx context.Context, conn *websocket.Conn, kind websocket.MessageType, frame []byte) error {
	ctx, cancel := context.WithTimeout(ctx, chatStreamWriteTimeout)
	defer cancel()
	return conn.Write(ctx, kind, frame)
}

// frameFields reads a text frame that is a JSON object with a text "type" and no
// field but the given ones. Names are compared exactly: encoding/json ignores
// letter case, the chat backend does not, and both must read the same frame.
func frameFields(kind websocket.MessageType, frame []byte, names ...string) (string, map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	var frameType *string
	if kind != websocket.MessageText || json.Unmarshal(frame, &fields) != nil ||
		json.Unmarshal(fields["type"], &frameType) != nil || frameType == nil {
		return "", nil, false
	}
	for name := range fields {
		if name != "type" && !slices.Contains(names, name) {
			return "", nil, false
		}
	}
	return *frameType, fields, true
}

// checkAuthFrame accepts only {"type":"auth","token":"…"}. A resume in its place
// is a client that did not sign in, not a malformed frame.
func checkAuthFrame(kind websocket.MessageType, frame []byte) (string, *chatStreamEnd) {
	if _, ok := checkResumeFrame(kind, frame); ok {
		return "", &chatStreamEnd{closeNotSignedIn, "sign in first", "gateway"}
	}
	frameType, fields, ok := frameFields(kind, frame, "token")
	var token string
	if !ok || frameType != "auth" || (fields["token"] != nil && json.Unmarshal(fields["token"], &token) != nil) {
		return "", &chatStreamEnd{closeBadMessage, "bad message", "gateway"}
	}
	if token == "" {
		return "", &chatStreamEnd{closeNotSignedIn, "sign in first", "gateway"}
	}
	return token, nil
}

// checkResumeFrame accepts only {"type":"resume","turn_id":…,"after":…} and
// returns the turn id.
func checkResumeFrame(kind websocket.MessageType, frame []byte) (string, bool) {
	frameType, fields, ok := frameFields(kind, frame, "turn_id", "after")
	var turnID string
	var after uint64
	if !ok || frameType != "resume" || json.Unmarshal(fields["turn_id"], &turnID) != nil || !orchestratorService.ChatTurnIDPattern.MatchString(turnID) {
		return "", false
	}
	if raw, present := fields["after"]; present && (bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &after) != nil) {
		return "", false
	}
	return turnID, true
}

// relay follows one signed-in client until it, its session, the chat backend or
// the server ends the socket. The first resume opens the chat backend's socket;
// frames then pass both ways. The turn goes on in the chat backend whatever
// happens here. request is the signed-in request that every check repeats.
func (s *ChatStreams) relay(request *http.Request, threadID string, client *clientSocket) {
	started := time.Now()
	// Each counter belongs to one goroutine and is read after both ended.
	var turnID string
	var framesIn, framesOut, bytesIn, bytesOut int
	ended := make(chan chatStreamEnd, 3)
	ctx, finish := context.WithCancel(request.Context())
	defer finish()
	opened := make(chan *websocket.Conn, 1)
	var running sync.WaitGroup

	// link carries the chat backend's socket. It is cut shortly after the relay ends.
	link, cut := context.WithCancel(request.Context())
	defer cut()
	follow := func(upstream *websocket.Conn) {
		upstream.SetReadLimit(-1) // readFrame applies the limit
		context.AfterFunc(ctx, func() {
			// The chat backend is told only that the socket is over. Nobody waits
			// here for its answer: the library gives up by itself.
			time.AfterFunc(chatStreamCloseGrace, cut)
			_ = upstream.Close(websocket.StatusNormalClosure, "")
		})
		for {
			kind, frame, end := readFrame(link, upstream, maxChatServerFrame, websocket.StatusMessageTooBig, "chat_backend")
			if end != nil {
				ended <- *end
				return
			}
			if writeFrame(context.Background(), client.Conn, kind, frame) != nil {
				ended <- clientLost
				return
			}
			framesOut, bytesOut = framesOut+1, bytesOut+len(frame)
		}
	}
	running.Go(func() { // client to chat backend
		var upstream *websocket.Conn
		resumes, minute := 0, time.Now()
		for {
			kind, frame, end := readFrame(context.Background(), client.Conn, maxChatClientFrame, closeBadMessage, "client")
			if end != nil {
				ended <- *end
				return
			}
			turn, ok := checkResumeFrame(kind, frame)
			if !ok {
				ended <- chatStreamEnd{closeBadMessage, "bad message", "gateway"}
				return
			}
			if time.Since(minute) > time.Minute {
				resumes, minute = 0, time.Now()
			}
			if resumes++; resumes > maxResumesPerMinute {
				ended <- chatStreamEnd{closeRateLimited, "too many resumes", "gateway"}
				return
			}
			if _, refusal := s.check(ctx, s.recheck, request); refusal != nil {
				ended <- *refusal
				return
			}
			if turnID = turn; upstream == nil {
				conn, err := s.openUpstream(ctx, threadID, turn)
				if err != nil {
					ended <- closeForError(err)
					return
				}
				upstream = conn
				opened <- conn
				running.Go(func() { follow(conn) })
			}
			if writeFrame(link, upstream, kind, frame) != nil {
				// The chat backend may have closed: its reader knows the code.
				return
			}
			framesIn, bytesIn = framesIn+1, bytesIn+len(frame)
		}
	})
	running.Go(func() { ended <- s.watch(ctx, request, client, opened) })

	end := <-ended
	finish()
	client.end(end) // ends its reader and a write that hangs
	running.Wait()
	log.Printf("chat stream: closed thread=%s turn=%s ended_by=%s code=%d frames_in=%d bytes_in=%d frames_out=%d bytes_out=%d duration_ms=%d",
		threadID, turnID, end.by, end.code, framesIn, bytesIn, framesOut, bytesOut, time.Since(started).Milliseconds())
}

// watch keeps idle sockets open with pings, finds dead ones, and ends the
// socket when the user lost access or the server stops. It returns when ctx ends.
func (s *ChatStreams) watch(ctx context.Context, request *http.Request, client *clientSocket, opened <-chan *websocket.Conn) chatStreamEnd {
	ping := time.NewTicker(s.config.PingInterval)
	defer ping.Stop()
	session := time.NewTicker(s.config.SessionCheckInterval)
	defer session.Stop()
	var upstream *websocket.Conn
	failed := 0
	for {
		if s.stopping.Err() != nil {
			return chatStreamEnd{closeReconnect, "server restart", "gateway"}
		}
		select {
		case <-ctx.Done():
			return chatStreamEnd{}
		case <-s.stopping.Done():
		case upstream = <-opened:
		case <-session.C:
			_, refusal := s.check(ctx, s.recheck, request)
			if refusal == nil {
				failed = 0
				continue
			}
			// No answer is not a refusal, but it does not hold for long.
			if failed++; refusal.code != closeReconnect || failed >= maxFailedChecks {
				return *refusal
			}
		case <-ping.C:
			if !s.alive(ctx, client.Conn) {
				return clientLost
			}
			if upstream != nil && !s.alive(ctx, upstream) {
				return chatStreamEnd{closeReconnect, "chat service lost", "chat_backend"}
			}
		}
	}
}

// alive sends a ping and waits for its pong, or for the end of the relay or the server.
func (s *ChatStreams) alive(relay context.Context, conn *websocket.Conn) bool {
	ctx, cancel := context.WithTimeout(relay, s.config.PingTimeout)
	defer cancel()
	defer context.AfterFunc(s.stopping, cancel)()
	return conn.Ping(ctx) == nil || relay.Err() != nil || s.stopping.Err() != nil
}

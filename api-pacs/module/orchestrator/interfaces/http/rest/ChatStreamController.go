package rest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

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
	closeRateLimited websocket.StatusCode = 4429
	closeReconnect                        = websocket.StatusServiceRestart // 1012
)

const (
	maxChatClientFrame = 4 << 10
	maxChatServerFrame = 2 << 20
	// chatStreamWriteTimeout ends a socket whose peer stopped reading.
	chatStreamWriteTimeout = 10 * time.Second
	// A resume replays a turn, up to a whole answer: enough for reconnects, not for a loop.
	maxResumesPerMinute = 30
)

// ChatStreamConfig bounds the chat sockets.
type ChatStreamConfig struct {
	// AllowedOrigins are accepted besides the origin the page and the API share.
	AllowedOrigins []string
	// MaxPerUser and MaxPerThread count signed-in sockets; MaxUnauthenticated
	// those still waiting for their auth frame, for the whole server.
	MaxPerUser, MaxPerThread, MaxUnauthenticated int
	AuthTimeout                                  time.Duration
	// PingTimeout must exceed chatStreamWriteTimeout: a pong waits behind a slow write.
	PingInterval, PingTimeout time.Duration
	SessionCheckInterval      time.Duration
}

// ChatStreamConfigFromEnvironment reads the CHAT_STREAM_* variables.
func ChatStreamConfigFromEnvironment() ChatStreamConfig {
	config := ChatStreamConfig{
		MaxPerUser:           int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_PER_USER", 6)),
		MaxPerThread:         int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_PER_THREAD", 3)),
		MaxUnauthenticated:   int(requestbody.PositiveInt64FromEnvironment("CHAT_STREAM_MAX_UNAUTHENTICATED", 100)),
		AuthTimeout:          5 * time.Second,
		PingInterval:         25 * time.Second,
		PingTimeout:          15 * time.Second,
		SessionCheckInterval: time.Minute,
	}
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
	// guard is the middleware of the other chat routes: session, then policies.
	guard        func(http.Handler) http.Handler
	sessionEnded func(context.Context) bool
	config       ChatStreamConfig

	stopping context.Context
	stop     context.CancelFunc

	mu      sync.Mutex
	open    map[string]int // sockets per user, per thread, and waiting for sign-in
	serving sync.WaitGroup // Add only under mu, before stop
}

// NewChatStreams returns the socket handler. guard authenticates a request the
// way the other chat routes do; sessionEnded reports a session revoked since.
func NewChatStreams(service application.OrchestratorServiceInterface, guard func(http.Handler) http.Handler, sessionEnded func(context.Context) bool, config ChatStreamConfig) *ChatStreams {
	stopping, stop := context.WithCancel(context.Background())
	return &ChatStreams{service: service, guard: guard, sessionEnded: sessionEnded, config: config,
		stopping: stopping, stop: stop, open: map[string]int{}}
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

// Open returns the number of places taken, for tests and shutdown checks.
func (s *ChatStreams) Open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.open)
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
		if s.open[limit.key] >= limit.max {
			return nil, false
		}
	}
	for _, limit := range limits {
		s.open[limit.key]++
	}
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, limit := range limits {
			if s.open[limit.key]--; s.open[limit.key] == 0 {
				delete(s.open, limit.key)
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
// upgrade. A client that sends the session in the Authorization header is
// checked completely and gets an ordinary HTTP refusal. A browser cannot send
// it on a WebSocket, so its session comes in the first frame and goes through
// the same guard; until then nothing is sent to the chat backend.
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
		s.guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.serveSignedIn(w, r, threadID)
		})).ServeHTTP(w, r)
		return
	}
	s.serveBrowser(w, r, threadID)
}

// originAllowed accepts the page's own host and the configured origins. Every
// browser sends Origin on a WebSocket; only a client with the header may omit it.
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
	return err == nil && parsed.Host != "" && strings.EqualFold(parsed.Host, r.Host)
}

// serveSignedIn runs behind the guard: the request carried the session.
func (s *ChatStreams) serveSignedIn(w http.ResponseWriter, r *http.Request, threadID string) {
	release, ok := s.take(s.userLimits(r.Context(), threadID)...)
	if !ok {
		writeChatTurnError(w, r, errTooManyStreams)
		return
	}
	defer release()
	upstream, err := s.openUpstream(r.Context(), threadID)
	if err != nil {
		writeChatTurnError(w, r, err)
		return
	}
	defer func() { _ = upstream.CloseNow() }()
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // Origin checked above
	if err != nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	s.relay(context.WithoutCancel(r.Context()), threadID, client, upstream)
}

// serveBrowser upgrades first and reads the session from the auth frame.
func (s *ChatStreams) serveBrowser(w http.ResponseWriter, r *http.Request, threadID string) {
	releaseWaiting, ok := s.take(chatStreamLimit{"waiting", s.config.MaxUnauthenticated})
	if !ok {
		writeChatFeedback(w, http.StatusServiceUnavailable, "Too many connections. Please try again.", "chat_stream_unavailable", nil)
		return
	}
	defer releaseWaiting()
	client, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}) // Origin checked above
	if err != nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	client.SetReadLimit(-1) // readFrame applies the limit, to answer with the contract's code

	token, refusal := s.readAuthFrame(client)
	if refusal != nil {
		refuse(client, threadID, *refusal)
		return
	}
	ctx, refusal := s.authenticate(r, token)
	if refusal != nil {
		refuse(client, threadID, *refusal)
		return
	}
	release, ok := s.take(s.userLimits(ctx, threadID)...)
	if !ok {
		refuse(client, threadID, chatStreamEnd{closeRateLimited, "too many connections", "gateway"})
		return
	}
	defer release()
	upstream, err := s.openUpstream(ctx, threadID)
	if err != nil {
		refuse(client, threadID, closeForError(err))
		return
	}
	defer func() { _ = upstream.CloseNow() }()
	releaseWaiting()
	s.relay(ctx, threadID, client, upstream)
}

var errTooManyStreams = &orchestratorService.ChatTurnError{Status: http.StatusTooManyRequests}

// openUpstream checks that the thread is the user's, then opens the chat backend's socket.
func (s *ChatStreams) openUpstream(ctx context.Context, threadID string) (*websocket.Conn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.stopping, cancel)()
	if err := s.service.CheckChatThread(ctx, threadID); err != nil {
		var refusal *orchestratorService.ChatTurnError
		if errors.As(err, &refusal) {
			return nil, err
		}
		log.Printf("chat stream: thread owner check failed thread=%s", threadID)
		return nil, orchestratorService.ErrChatUpstream
	}
	return s.service.OpenChatStream(ctx, threadID)
}

func closeForError(err error) chatStreamEnd {
	var refusal *orchestratorService.ChatTurnError
	if errors.As(err, &refusal) {
		switch refusal.Status {
		case http.StatusForbidden:
			return chatStreamEnd{closeNotAllowed, "not allowed", "chat_backend"}
		case http.StatusNotFound:
			return chatStreamEnd{closeNotFound, "conversation not found", "chat_backend"}
		case http.StatusTooManyRequests:
			return chatStreamEnd{closeRateLimited, "rate limit", "chat_backend"}
		}
	}
	return chatStreamEnd{closeReconnect, "chat service unavailable", "chat_backend"}
}

func refuse(client *websocket.Conn, threadID string, end chatStreamEnd) {
	log.Printf("chat stream: refused thread=%s code=%d", threadID, end.code)
	_ = client.Close(end.code, end.reason)
}

// readAuthFrame waits a short time for {"type":"auth","token":"…"}. The token is never logged.
func (s *ChatStreams) readAuthFrame(client *websocket.Conn) (string, *chatStreamEnd) {
	type result struct {
		frame []byte
		end   *chatStreamEnd
	}
	read := make(chan result, 1)
	go func() {
		_, frame, end := readFrame(client, maxChatClientFrame, closeBadMessage, "client")
		read <- result{frame, end}
	}()
	timer := time.NewTimer(s.config.AuthTimeout)
	defer timer.Stop()
	select {
	case got := <-read:
		if got.end != nil {
			return "", got.end
		}
		var frame struct {
			Type  string `json:"type"`
			Token string `json:"token"`
		}
		if json.Unmarshal(got.frame, &frame) != nil || frame.Type != "auth" || frame.Token == "" {
			return "", &chatStreamEnd{closeNotSignedIn, "sign in first", "gateway"}
		}
		return frame.Token, nil
	case <-timer.C:
		return "", &chatStreamEnd{closeNotSignedIn, "sign in first", "gateway"}
	case <-s.stopping.Done():
		return "", &chatStreamEnd{closeReconnect, "server restart", "gateway"}
	}
}

// authenticate sends the token through the guard of the other chat routes, as
// the Authorization header it would have been, and returns the signed-in context.
func (s *ChatStreams) authenticate(r *http.Request, token string) (context.Context, *chatStreamEnd) {
	// The context of an upgraded request must not be used; its values are kept.
	request := r.Clone(context.WithoutCancel(r.Context()))
	request.Header.Set("Authorization", "Bearer "+token)
	var signedIn context.Context
	answer := &statusRecorder{header: http.Header{}}
	s.guard(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { signedIn = r.Context() })).ServeHTTP(answer, request)
	switch {
	case signedIn != nil:
		return signedIn, nil
	case answer.status == http.StatusUnauthorized:
		return nil, &chatStreamEnd{closeNotSignedIn, "not signed in", "gateway"}
	case answer.status == http.StatusServiceUnavailable:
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
// of a longer one.
func readFrame(conn *websocket.Conn, limit int64, tooLarge websocket.StatusCode, peer string) (websocket.MessageType, []byte, *chatStreamEnd) {
	kind, reader, err := conn.Reader(context.Background()) // ended by closing the socket
	var frame []byte
	if err == nil {
		frame, err = io.ReadAll(io.LimitReader(reader, limit+1))
	}
	if err != nil {
		var closed websocket.CloseError
		if errors.As(err, &closed) {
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

func writeFrame(conn *websocket.Conn, kind websocket.MessageType, frame []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), chatStreamWriteTimeout)
	defer cancel()
	return conn.Write(ctx, kind, frame)
}

// checkResumeFrame accepts only {"type":"resume","turn_id":…,"after":…} and
// returns the turn id. Names are compared exactly: encoding/json ignores
// letter case, the chat backend does not, and both must read the same frame.
func checkResumeFrame(kind websocket.MessageType, frame []byte) (string, bool) {
	var fields map[string]json.RawMessage
	if kind != websocket.MessageText || json.Unmarshal(frame, &fields) != nil {
		return "", false
	}
	for name := range fields {
		if name != "type" && name != "turn_id" && name != "after" {
			return "", false
		}
	}
	var frameType, turnID string
	var after uint64
	if json.Unmarshal(fields["type"], &frameType) != nil || frameType != "resume" ||
		json.Unmarshal(fields["turn_id"], &turnID) != nil || !orchestratorService.ChatTurnIDPattern.MatchString(turnID) {
		return "", false
	}
	if raw, present := fields["after"]; present && json.Unmarshal(raw, &after) != nil {
		return "", false
	}
	return turnID, true
}

// relay passes frames both ways until one side, the session or the server ends.
// The turn itself goes on in the chat backend whatever happens here.
func (s *ChatStreams) relay(ctx context.Context, threadID string, client, upstream *websocket.Conn) {
	client.SetReadLimit(-1) // readFrame applies the limits
	upstream.SetReadLimit(-1)
	started := time.Now()
	// Each counter belongs to one goroutine and is read after both ended.
	var turnID string
	var framesIn, framesOut, bytesIn, bytesOut int
	ended := make(chan chatStreamEnd, 3)
	finished := make(chan struct{})
	var running sync.WaitGroup

	running.Go(func() { // client to chat backend
		resumes, minute := 0, time.Now()
		for {
			kind, frame, end := readFrame(client, maxChatClientFrame, closeBadMessage, "client")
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
			if writeFrame(upstream, kind, frame) != nil {
				// The chat backend may have closed: its reader knows the code.
				return
			}
			turnID, framesIn, bytesIn = turn, framesIn+1, bytesIn+len(frame)
		}
	})
	running.Go(func() { // chat backend to client
		for {
			kind, frame, end := readFrame(upstream, maxChatServerFrame, websocket.StatusMessageTooBig, "chat_backend")
			if end != nil {
				ended <- *end
				return
			}
			if writeFrame(client, kind, frame) != nil {
				ended <- clientLost
				return
			}
			framesOut, bytesOut = framesOut+1, bytesOut+len(frame)
		}
	})
	running.Go(func() { ended <- s.watch(ctx, finished, client, upstream) })

	end := <-ended
	close(finished)
	// Closing both sockets ends their readers. The chat backend is told only
	// that the socket is over; the turn is its own.
	var closing sync.WaitGroup
	closing.Go(func() { _ = client.Close(end.code, end.reason) })
	closing.Go(func() { _ = upstream.Close(websocket.StatusNormalClosure, "") })
	closing.Wait()
	running.Wait()
	log.Printf("chat stream: closed thread=%s turn=%s ended_by=%s code=%d frames_in=%d bytes_in=%d frames_out=%d bytes_out=%d duration_ms=%d",
		threadID, turnID, end.by, end.code, framesIn, bytesIn, framesOut, bytesOut, time.Since(started).Milliseconds())
}

// watch keeps idle sockets open with pings, finds dead ones, and ends the
// socket when the session ends or the server stops.
func (s *ChatStreams) watch(ctx context.Context, finished <-chan struct{}, client, upstream *websocket.Conn) chatStreamEnd {
	ping := time.NewTicker(s.config.PingInterval)
	defer ping.Stop()
	session := time.NewTicker(s.config.SessionCheckInterval)
	defer session.Stop()
	for {
		select {
		case <-finished:
			return chatStreamEnd{}
		case <-s.stopping.Done():
			return chatStreamEnd{closeReconnect, "server restart", "gateway"}
		case <-session.C:
			if s.sessionEnded(ctx) {
				return chatStreamEnd{closeNotSignedIn, "session ended", "gateway"}
			}
		case <-ping.C:
			if !s.alive(finished, client) {
				return clientLost
			}
			if !s.alive(finished, upstream) {
				return chatStreamEnd{closeReconnect, "chat service lost", "chat_backend"}
			}
		}
	}
}

// alive sends a ping and waits for its pong, or for the end of the relay or the server.
func (s *ChatStreams) alive(finished <-chan struct{}, conn *websocket.Conn) bool {
	ctx, cancel := context.WithTimeout(s.stopping, s.config.PingTimeout)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-finished:
			cancel()
		case <-done:
		}
	}()
	err := conn.Ping(ctx)
	return err == nil || s.stopping.Err() != nil
}

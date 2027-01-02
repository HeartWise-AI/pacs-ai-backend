package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/coder/websocket"

	"api-pacs/module/orchestrator/infrastructure/service/types"
)

// Chat turns (docs/chat-streaming.md): a question sent with a turn_id runs in
// the chat backend without its request, and is followed on a socket. The chat
// backend checks that the thread belongs to the user and workspace this
// gateway names, as for every other chat route.

const (
	chatTurnTimeout       = 10 * time.Second
	chatStreamDialTimeout = 10 * time.Second
	// maxChatTurnBody bounds an answer about a turn; an older chat backend may
	// send a whole chat answer instead.
	maxChatTurnBody = 32 << 20
)

// ChatTurnError is a refusal by the chat backend that the user can act on.
type ChatTurnError struct {
	// Status is the chat backend's HTTP status: 400, 403, 404, 409, 422 or 429.
	Status     int
	RetryAfter string
	// Detail is the JSON object a 409 explains itself with, unchanged: code,
	// message and the turn_id that runs, null when that question had none.
	Detail json.RawMessage
}

func (e *ChatTurnError) Error() string {
	return fmt.Sprintf("chat backend refused the turn: status %d", e.Status)
}

// ChatTurnIDPattern is what the chat backend accepts as a turn id. Letter case
// counts: ids that differ in it are two turns.
var ChatTurnIDPattern = regexp.MustCompile(`\A[A-Za-z0-9_-]{8,64}\z`)

var chatRetryAfterPattern = regexp.MustCompile(`\A[0-9]{1,6}\z`)

// StartChatTurn sends a question with its turn_id. Sending it again returns the
// state of the same turn: the chat backend never runs a turn_id twice.
func (service *OrchestratorService) StartChatTurn(ctx context.Context, request types.CreateMessageRequest) (types.ChatTurnReply, error) {
	resp, err := service.postChatMessage(ctx, request)
	if err != nil {
		return types.ChatTurnReply{}, err
	}
	defer resp.Body.Close()
	reply, err := readChatTurn(resp)
	if err != nil {
		return types.ChatTurnReply{}, err
	}
	var state struct {
		TurnID string `json:"turn_id"`
	}
	if err := json.Unmarshal(reply.State, &state); err != nil {
		return types.ChatTurnReply{}, fmt.Errorf("%w: unexpected answer to a turn", ErrChatUpstream)
	}
	if state.TurnID == "" {
		// An older chat backend: this is the answer itself.
		resp.Body = io.NopCloser(bytes.NewReader(reply.State))
		answer, err := service.readChatAnswer(request, resp)
		if err != nil {
			return types.ChatTurnReply{}, err
		}
		return types.ChatTurnReply{Status: http.StatusOK, Answer: &answer}, nil
	}
	// One line per turn started. The AI usage log (MedLog) entry of the turn is
	// written once by the chat backend, under the id of its answer.
	event := "started"
	if reply.Status == http.StatusOK {
		event = "repeated"
	}
	log.Printf("chat turn: %s thread=%s turn=%s", event, request.ThreadID, request.TurnID)
	return reply, nil
}

// GetChatTurn returns the state of one turn.
func (service *OrchestratorService) GetChatTurn(ctx context.Context, threadID, turnID string) (types.ChatTurnReply, error) {
	return service.chatTurn(ctx, http.MethodGet, threadID, turnID, "")
}

// CancelChatTurn stops one turn.
func (service *OrchestratorService) CancelChatTurn(ctx context.Context, threadID, turnID string) (types.ChatTurnReply, error) {
	return service.chatTurn(ctx, http.MethodPost, threadID, turnID, "/cancel")
}

func (service *OrchestratorService) chatTurn(ctx context.Context, method, threadID, turnID, action string) (types.ChatTurnReply, error) {
	ctx, cancel := context.WithTimeout(ctx, chatTurnTimeout)
	defer cancel()
	resp, err := service.sendChatTurn(ctx, method, threadID, turnID, action)
	if err != nil {
		return types.ChatTurnReply{}, err
	}
	defer resp.Body.Close()
	return readChatTurn(resp)
}

func (service *OrchestratorService) sendChatTurn(ctx context.Context, method, threadID, turnID, action string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method,
		service.chatUserURL(ctx, fmt.Sprintf("/chat/%s/turns/%s%s", url.PathEscape(threadID), url.PathEscape(turnID), action)), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+service.extractBearerTokenFromContext(ctx))
	return service.OrchestratorClient.Do(req)
}

// chatUserURL names the authenticated user and workspace as the chat progress route does.
func (service *OrchestratorService) chatUserURL(ctx context.Context, path string) string {
	query := url.Values{"user_id": {service.extractUserIDFromContext(ctx)}}
	if tenantID := service.extractTenantIDFromContext(ctx); tenantID != "" {
		query.Set("tenant_id", tenantID)
	}
	return service.OrchestratorAPIURL + path + "?" + query.Encode()
}

func readChatTurn(resp *http.Response) (types.ChatTurnReply, error) {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return types.ChatTurnReply{}, chatTurnError(resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxChatTurnBody))
	if err != nil {
		return types.ChatTurnReply{}, err
	}
	if !json.Valid(body) {
		return types.ChatTurnReply{}, fmt.Errorf("%w: invalid JSON about a turn", ErrChatUpstream)
	}
	return types.ChatTurnReply{Status: resp.StatusCode, State: body}, nil
}

// chatTurnError keeps the status of a refusal the user can act on, and the
// details of a 409. Everything else, a 401 included, is a failure of the chat service: the
// session was just accepted here, and a 401 makes the viewer sign the user out.
func chatTurnError(resp *http.Response) error {
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict,
		http.StatusUnprocessableEntity, http.StatusTooManyRequests:
	default:
		return fmt.Errorf("%w: status %d", ErrChatUpstream, resp.StatusCode)
	}
	refusal := &ChatTurnError{Status: resp.StatusCode}
	if value := resp.Header.Get("Retry-After"); chatRetryAfterPattern.MatchString(value) {
		refusal.RetryAfter = value
	}
	if resp.StatusCode == http.StatusConflict && resp.Body != nil {
		var body struct {
			Detail json.RawMessage `json:"detail"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body) == nil && bytes.HasPrefix(body.Detail, []byte("{")) {
			refusal.Detail = body.Detail
		}
	}
	return refusal
}

// CheckChatTurn returns nil when the signed-in user may read the conversation
// of this turn, in their workspace. It asks for the state of the turn, which the
// chat backend refuses to anyone else, known turn or not, and reads no message.
// Any doubt is a refusal.
func (service *OrchestratorService) CheckChatTurn(ctx context.Context, threadID, turnID string) error {
	ctx, cancel := context.WithTimeout(ctx, chatTurnTimeout)
	defer cancel()
	resp, err := service.sendChatTurn(ctx, http.MethodGet, threadID, turnID, "")
	if err != nil {
		// The error names the URL, with the user in it.
		return fmt.Errorf("%w: the owner check did not get an answer", ErrChatUpstream)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return chatTurnError(resp)
	}
	return nil
}

// OpenChatStream opens the event socket of one thread, with the headers of the
// other chat routes. The connection outlives ctx, which bounds the handshake.
func (service *OrchestratorService) OpenChatStream(ctx context.Context, threadID string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, chatStreamDialTimeout)
	defer cancel()
	header := http.Header{"Authorization": {"Bearer " + service.extractBearerTokenFromContext(ctx)}}
	conn, resp, err := websocket.Dial(ctx, service.chatUserURL(ctx, "/chat/"+url.PathEscape(threadID)+"/stream"),
		&websocket.DialOptions{HTTPClient: service.OrchestratorClient, HTTPHeader: header})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, chatTurnError(resp)
		}
		// The library's error names the URL, with the user in it.
		return nil, fmt.Errorf("%w: the event socket did not open", ErrChatUpstream)
	}
	return conn, nil
}

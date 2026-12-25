package rest

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"

	"github.com/go-chi/chi/v5"

	apiError "api-pacs/internal/errors"
	orchestratorService "api-pacs/module/orchestrator/infrastructure/service"
	"api-pacs/module/orchestrator/infrastructure/service/types"
)

// Chat turns (docs/chat-streaming.md), mounted while CHAT_STREAMING_ENABLED is true:
// POST /v1/orchestrator/threads/{threadID}/chat with a turn_id      starts a turn, once
// GET  /v1/orchestrator/threads/{threadID}/turns/{turnID}           its state
// POST /v1/orchestrator/threads/{threadID}/turns/{turnID}/cancel    stops it

func (controller *OrchestratorController) startChatTurn(w http.ResponseWriter, r *http.Request, request types.CreateMessageRequest, rawTurnID json.RawMessage) {
	if !orchestratorThreadIDPattern.MatchString(request.ThreadID) {
		writeChatFeedback(w, http.StatusBadRequest, "Thread ID is invalid.", apiError.InvalidRequestPayload, nil)
		return
	}
	if json.Unmarshal(rawTurnID, &request.TurnID) != nil || !orchestratorService.ChatTurnIDPattern.MatchString(request.TurnID) {
		writeChatFeedback(w, http.StatusBadRequest, "turn_id must be a lowercase UUID.", apiError.InvalidRequestPayload, nil)
		return
	}
	reply, err := controller.OrchestratorServiceInterface.StartChatTurn(r.Context(), request)
	if err == nil && reply.Answer != nil {
		writeChatFeedback(w, http.StatusOK, "Message created successfully.", "", *reply.Answer)
		return
	}
	writeChatTurn(w, r, reply, err)
}

// GetChatTurn returns the state of one turn.
func (controller *OrchestratorController) GetChatTurn(w http.ResponseWriter, r *http.Request) {
	controller.chatTurn(w, r, controller.OrchestratorServiceInterface.GetChatTurn)
}

// CancelChatTurn stops one turn.
func (controller *OrchestratorController) CancelChatTurn(w http.ResponseWriter, r *http.Request) {
	controller.chatTurn(w, r, controller.OrchestratorServiceInterface.CancelChatTurn)
}

func (controller *OrchestratorController) chatTurn(w http.ResponseWriter, r *http.Request, call func(context.Context, string, string) (types.ChatTurnReply, error)) {
	threadID, turnID := chi.URLParam(r, "threadID"), chi.URLParam(r, "turnID")
	if !orchestratorThreadIDPattern.MatchString(threadID) || !orchestratorService.ChatTurnIDPattern.MatchString(turnID) {
		writeChatFeedback(w, http.StatusBadRequest, "Thread ID or turn ID is invalid.", apiError.InvalidRequestPayload, nil)
		return
	}
	reply, err := call(r.Context(), threadID, turnID)
	writeChatTurn(w, r, reply, err)
}

// writeChatTurn relays the chat backend's status and, as data, its JSON unchanged.
func writeChatTurn(w http.ResponseWriter, r *http.Request, reply types.ChatTurnReply, err error) {
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		writeChatTurnError(w, r, err)
		return
	}
	writeChatFeedback(w, reply.Status, "Chat turn retrieved successfully.", "", reply.State)
}

func writeChatTurnError(w http.ResponseWriter, r *http.Request, err error) {
	var refusal *orchestratorService.ChatTurnError
	switch {
	case errors.As(err, &refusal):
		if refusal.RetryAfter != "" {
			w.Header().Set("Retry-After", refusal.RetryAfter)
		}
		switch refusal.Status {
		case http.StatusForbidden:
			writeChatFeedback(w, refusal.Status, "This chat action is not allowed.", "chat_turn_forbidden", nil)
		case http.StatusNotFound:
			writeChatFeedback(w, refusal.Status, "Conversation or answer not found.", "chat_turn_not_found", nil)
		case http.StatusConflict:
			data := map[string]string{}
			if refusal.Code != "" {
				data["code"] = refusal.Code
			}
			if refusal.TurnID != "" {
				data["turn_id"] = refusal.TurnID
			}
			writeChatFeedback(w, refusal.Status, "The previous answer in this chat is not finished. Wait for it, or start a new chat.",
				orchestratorService.ErrChatTurnInProgress.Error(), data)
		case http.StatusTooManyRequests:
			writeChatFeedback(w, refusal.Status, "Too many questions. Please wait a moment.", "chat_rate_limited", nil)
		default:
			writeChatFeedback(w, refusal.Status, "The chat service refused this request.", "chat_turn_invalid", nil)
		}
	case errors.Is(err, context.Canceled) && errors.Is(r.Context().Err(), context.Canceled):
		// Logged as 503 client_gone=true. The turn, once started, goes on.
		writeChatFeedback(w, http.StatusServiceUnavailable, "The request was cancelled by the client.", "chat_client_gone", nil)
	default:
		if !errors.Is(err, orchestratorService.ErrChatUpstream) {
			// The URL in the error names the user.
			var failed *url.Error
			if errors.As(err, &failed) {
				err = failed.Err
			}
			log.Printf("chat turn: request failed: %v", err)
		}
		writeChatFeedback(w, http.StatusBadGateway, "The chat service could not answer. Please try again.", orchestratorService.ErrChatUpstream.Error(), nil)
	}
}

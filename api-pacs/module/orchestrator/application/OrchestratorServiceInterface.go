package application

import (
	"context"
	"encoding/json"
	"net/url"

	"github.com/coder/websocket"

	"api-pacs/module/orchestrator/infrastructure/service/types"
)

// OrchestratorServiceInterface defines the interface for the orchestrator service
type OrchestratorServiceInterface interface {
	// CreateThread creates a new thread with authentication from context
	CreateThread(ctx context.Context, request types.CreateThreadRequest) (types.CreateThreadResponse, error)

	// CreateMessage creates a new message in a thread and gets a response with authentication from context
	CreateMessage(ctx context.Context, request types.CreateMessageRequest) (types.CreateMessageResponse, error)

	// StartChatTurn sends a question as a turn that runs without this request and is followed on the socket
	StartChatTurn(ctx context.Context, request types.CreateMessageRequest) (types.ChatTurnReply, error)

	// GetChatTurn returns the state of one turn
	GetChatTurn(ctx context.Context, threadID, turnID string) (types.ChatTurnReply, error)

	// CancelChatTurn stops one turn (Stop button)
	CancelChatTurn(ctx context.Context, threadID, turnID string) (types.ChatTurnReply, error)

	// CheckChatTurn returns nil when the signed-in user may read the conversation of the turn
	CheckChatTurn(ctx context.Context, threadID, turnID string) error

	// OpenChatStream opens the chat backend's event socket of one thread for the signed-in user
	OpenChatStream(ctx context.Context, threadID string) (*websocket.Conn, error)

	// UploadDicomPayload uploads a DICOM payload to a thread with authentication from context
	UploadDicomPayload(ctx context.Context, request types.DicomPayloadRequest) (any, error)

	// GetThread gets thread information with authentication from context
	GetThread(ctx context.Context, threadID string) (types.GetThreadResponse, error)

	// GetChatProgress gets the steps so far of the chat request in flight for a thread
	GetChatProgress(ctx context.Context, threadID string) (types.ChatProgressResponse, error)

	// SubmitChatFeedback creates or replaces the caller's thumbs up/down on one chat answer
	SubmitChatFeedback(ctx context.Context, threadID, messageID string, vote types.ChatFeedbackVote) (map[string]interface{}, error)

	// RemoveChatFeedback removes the caller's vote on one chat answer
	RemoveChatFeedback(ctx context.Context, threadID, messageID string) error

	// ListChatFeedback lists the workspace's votes on chat answers (admin panel, feedback.view)
	ListChatFeedback(ctx context.Context, query url.Values) (json.RawMessage, error)

	// ListChatThreads lists the signed-in user's chat threads about one study (chat history)
	ListChatThreads(ctx context.Context, studyInstanceUID string, limit int) (json.RawMessage, error)

	// GetChatThreadHistory returns one of the signed-in user's threads with its messages and votes
	GetChatThreadHistory(ctx context.Context, threadID string) (json.RawMessage, error)

	// GetChatSettings returns the chat backend's settings the viewer needs (default answer language)
	GetChatSettings(ctx context.Context) (types.ChatSettingsResponse, error)

	// CountChatFeedback counts the workspace's votes on chat answers (admin panel, feedback.view)
	CountChatFeedback(ctx context.Context, query url.Values) (json.RawMessage, error)

	// GetChatFeedback returns one vote with the tool calls behind the answer (admin panel, feedback.view)
	GetChatFeedback(ctx context.Context, feedbackID string) (json.RawMessage, error)
}

package types

import "encoding/json"

// ChatTurnReply is what the chat backend answered about one turn.
type ChatTurnReply struct {
	// Status is the chat backend's own: 202 for a turn it started, 200 for one it already had.
	Status int
	// State is its JSON, unchanged.
	State json.RawMessage
	// Answer is set instead of State when an older chat backend, which does not
	// know turn_id, answered the question itself.
	Answer *CreateMessageResponse
}

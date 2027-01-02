package entity

import (
	"os"
	"strconv"
	"strings"
)

// ChatStreamingEnabled reports whether CHAT_STREAMING_ENABLED turns chat
// streaming on. Off by default: the turn and socket routes do not exist and a
// turn_id sent with a question is ignored, as before.
func ChatStreamingEnabled() bool {
	on, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("CHAT_STREAMING_ENABLED")))
	return err == nil && on
}

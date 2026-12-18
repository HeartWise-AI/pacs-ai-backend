package medlog

import (
	"fmt"
	"strings"
)

// Deployment audit writer selection. A5 remains the default; MedLog is opt-in.
const (
	WriterA5     = "a5"
	WriterMedLog = "medlog"
	WriterEnv    = "DEPLOYMENT_AUDIT_WRITER"
)

// ParseDeploymentWriterSelection returns the configured writer name.
// Empty / unset defaults to a5. Unknown values are errors (no silent fallback).
func ParseDeploymentWriterSelection(raw string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(raw))
	switch value {
	case "", WriterA5:
		return WriterA5, nil
	case WriterMedLog:
		return WriterMedLog, nil
	default:
		return "", fmt.Errorf("%w: %s", ErrWriterMisconfigured, ErrCodeWriterMisconfigured)
	}
}

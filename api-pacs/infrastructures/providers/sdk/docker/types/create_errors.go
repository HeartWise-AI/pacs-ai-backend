package types

import (
	"errors"

	cerrdefs "github.com/containerd/errdefs"
)

// CreatePreflightError wraps failures that happen before ContainerCreate is
// called (NVIDIA runtime probe, GPU placement validation, and similar).
type CreatePreflightError struct {
	Err error
}

func (e *CreatePreflightError) Error() string {
	if e == nil || e.Err == nil {
		return "container create preflight failed"
	}
	return e.Err.Error()
}

func (e *CreatePreflightError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsCreatePreflight reports whether err is a preflight failure before Docker
// create was reached.
func IsCreatePreflight(err error) bool {
	var target *CreatePreflightError
	return errors.As(err, &target)
}

// IsContainerNameConflict reports a Docker name conflict (HTTP 409) or an
// already-exists response for the requested container name.
func IsContainerNameConflict(err error) bool {
	return cerrdefs.IsConflict(err) || cerrdefs.IsAlreadyExists(err)
}

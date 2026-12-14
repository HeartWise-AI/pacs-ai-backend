package types

import (
	"context"
	"errors"
)

// UpstreamInputsDeriverInterface asks a model container which input values it
// would compute from upstream results (POST /api/inference/derive-inputs).
// Implementations must never forward end-user credentials to the container.
type UpstreamInputsDeriverInterface interface {
	DeriveInputs(ctx context.Context, containerName string, request DeriveInputsRequest, maxResponseBytes int64) (DeriveInputsResponse, error)
}

// ErrDeriveInputsUnsupported means the container does not implement the endpoint.
var ErrDeriveInputsUnsupported = errors.New("model does not implement derive-inputs")

// ErrDeriveInputsRejected means the container refused the request (HTTP 4xx).
var ErrDeriveInputsRejected = errors.New("model rejected the derive-inputs request")

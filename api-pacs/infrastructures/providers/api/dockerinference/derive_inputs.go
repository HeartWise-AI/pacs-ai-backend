package dockerinference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	types "api-pacs/infrastructures/providers/api/dockerinference/types"
)

// DeriveInputs posts upstream results to POST /api/inference/derive-inputs.
// Only Content-Type is sent: no Authorization or cookie from the user request.
func (d *DockerInferenceAPI) DeriveInputs(
	ctx context.Context,
	containerName string,
	request types.DeriveInputsRequest,
	maxResponseBytes int64,
) (types.DeriveInputsResponse, error) {
	if maxResponseBytes <= 0 {
		return types.DeriveInputsResponse{}, fmt.Errorf("derive-inputs response limit must be positive")
	}
	url, err := d.modelURL(ctx, containerName, "/api/inference/derive-inputs")
	if err != nil {
		return types.DeriveInputsResponse{}, err
	}
	body, err := json.Marshal(request)
	if err != nil {
		return types.DeriveInputsResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return types.DeriveInputsResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := renderReportClient.Do(req)
	if err != nil {
		return types.DeriveInputsResponse{}, fmt.Errorf("derive-inputs: %w", err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		return types.DeriveInputsResponse{}, types.ErrDeriveInputsUnsupported
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return types.DeriveInputsResponse{}, types.ErrDeriveInputsRejected
	case resp.StatusCode != http.StatusOK:
		return types.DeriveInputsResponse{}, fmt.Errorf("derive-inputs HTTP status %d", resp.StatusCode)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return types.DeriveInputsResponse{}, fmt.Errorf("derive-inputs response: %w", err)
	}
	if int64(len(payload)) > maxResponseBytes {
		return types.DeriveInputsResponse{}, fmt.Errorf("derive-inputs response exceeds %d bytes", maxResponseBytes)
	}
	var response types.DeriveInputsResponse
	if err = json.Unmarshal(payload, &response); err != nil {
		return types.DeriveInputsResponse{}, fmt.Errorf("derive-inputs response: %w", err)
	}
	if !response.Success {
		return types.DeriveInputsResponse{}, types.ErrDeriveInputsRejected
	}
	return response, nil
}

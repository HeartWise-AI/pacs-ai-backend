package dockerinference

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

func newMetadataClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // Container traffic must not leave through environment proxies.
	return &http.Client{Transport: transport, Timeout: 2 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// ReadModelMetadata preserves all metadata fields and languages. The caller
// supplies a Docker-inspected container name, never a URL from the HTTP request.
func (d *DockerInferenceAPI) ReadModelMetadata(ctx context.Context, name, endpoint string) (json.RawMessage, error) {
	if endpoint != "model-info" && endpoint != "model-facts" {
		return nil, fmt.Errorf("invalid model metadata target")
	}
	url, err := d.modelURL(ctx, name, "/api/inference/"+endpoint)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	client := *metadataClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model metadata HTTP status %d", resp.StatusCode)
	}
	const maxBytes = 4 << 20
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil || len(body) > maxBytes {
		return nil, fmt.Errorf("model metadata response unavailable or too large")
	}
	var envelope struct {
		Success *bool                      `json:"success"`
		Data    map[string]json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &envelope) != nil || (envelope.Success != nil && !*envelope.Success) || envelope.Data == nil {
		return nil, fmt.Errorf("invalid model metadata response")
	}
	return body, nil
}

package dockerinference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	types "api-pacs/infrastructures/providers/api/dockerinference/types"
)

// renderReportClient has no default timeout: callers bound every call with a
// context deadline. Redirects are refused so a model cannot bounce the request.
var renderReportClient = &http.Client{
	Timeout: 5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// inputQCSchemaPrefix starts the "schema" of the input QC summary that study-service
// adds to a stored result (cardio-agent study-service/src/services/input_qc.py).
const inputQCSchemaPrefix = "pacs-ai-input-qc-"

// examCoverageSchemaPrefix starts the "schema" of what study-service adds
// to a stored result to say what the run was sent of its exam (cardio-agent
// study-service/src/services/study_inference_pipeline.py).
const examCoverageSchemaPrefix = "pacs-ai-exam-coverage-"

// platformKeySchemas are the top-level keys study-service adds to a stored
// result that no model wrote, each with the start of its "schema".
var platformKeySchemas = map[string]string{
	"qc":           inputQCSchemaPrefix,
	"examCoverage": examCoverageSchemaPrefix,
}

// withoutPlatformKeys returns the stored result as the model wrote it.
// study-service adds a top-level "qc" summary to the result of every model
// with a QC policy, and a top-level "examCoverage" to the result of a run
// that was told what it was sent of its exam; models accept only their own
// keys and refuse the report otherwise. A key of these names of any other
// kind belongs to the model and stays. The stored result is unchanged.
func withoutPlatformKeys(result json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(result, &fields) != nil {
		return result
	}
	removed := false
	for key, prefix := range platformKeySchemas {
		var added struct {
			Schema string `json:"schema"`
		}
		if json.Unmarshal(fields[key], &added) != nil || !strings.HasPrefix(added.Schema, prefix) {
			continue
		}
		delete(fields, key)
		removed = true
	}
	if !removed {
		return result
	}
	stripped, err := json.Marshal(fields)
	if err != nil {
		return result
	}
	return stripped
}

// reportLanguage returns the language to ask the model for, "en" or "fr", from a
// language tag ("fr-CA" is "fr"). Anything else is "": the model then draws its
// default report, and no text of the user request reaches the model URL.
func reportLanguage(tag string) string {
	code, _, _ := strings.Cut(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(tag)), "_", "-"), "-")
	if code == "en" || code == "fr" {
		return code
	}
	return ""
}

// RenderReport posts a stored JSON-mode result to POST /api/inference/render-report,
// without the keys study-service added to it (withoutPlatformKeys), and asks for the report
// in request.Language when it is one of reportLanguage.
// Only Content-Type is sent: no Authorization or cookie from the user request.
func (d *DockerInferenceAPI) RenderReport(
	ctx context.Context,
	containerName string,
	request types.RenderReportRequest,
	maxResponseBytes int64,
) (types.RenderReportResponse, error) {
	if maxResponseBytes <= 0 {
		return types.RenderReportResponse{}, fmt.Errorf("render-report response limit must be positive")
	}
	url, err := d.modelURL(ctx, containerName, "/api/inference/render-report")
	if err != nil {
		return types.RenderReportResponse{}, err
	}
	if language := reportLanguage(request.Language); language != "" {
		url += "?language=" + language
	}
	request.Result = withoutPlatformKeys(request.Result)
	body, err := json.Marshal(request)
	if err != nil {
		return types.RenderReportResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return types.RenderReportResponse{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := renderReportClient.Do(req)
	if err != nil {
		return types.RenderReportResponse{}, fmt.Errorf("render-report: %w", err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed:
		return types.RenderReportResponse{}, types.ErrRenderReportUnsupported
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return types.RenderReportResponse{}, types.ErrRenderReportRejected
	case resp.StatusCode != http.StatusOK:
		return types.RenderReportResponse{}, fmt.Errorf("render-report HTTP status %d", resp.StatusCode)
	}

	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return types.RenderReportResponse{}, fmt.Errorf("render-report response: %w", err)
	}
	if int64(len(payload)) > maxResponseBytes {
		return types.RenderReportResponse{}, types.ErrRenderReportTooLarge
	}
	var response types.RenderReportResponse
	if err = json.Unmarshal(payload, &response); err != nil {
		return types.RenderReportResponse{}, fmt.Errorf("render-report response: %w", err)
	}
	if !response.Success {
		return types.RenderReportResponse{}, types.ErrRenderReportRejected
	}
	return response, nil
}

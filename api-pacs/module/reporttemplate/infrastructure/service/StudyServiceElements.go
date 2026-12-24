package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"

	apiError "api-pacs/internal/errors"
)

const elementsMaxBytes = 8 << 20

// StudyServiceElements reads the report element registry of study-service
// (REPORT_ELEMENTS_ENABLED there) with the operator token, like stored results.
type StudyServiceElements struct {
	BaseURL       string
	OperatorToken string
	Client        *http.Client
}

// Library returns the declared elements, as study-service gives them.
func (elements *StudyServiceElements) Library(ctx context.Context, tenantID, modality string) (json.RawMessage, error) {
	path := "/models/report-elements"
	if modality = strings.TrimSpace(modality); modality != "" {
		path += "?" + url.Values{"modality": {modality}}.Encode()
	}
	return elements.call(ctx, http.MethodGet, tenantID, path, nil)
}

// Resolve returns the values of elements for one study. models is the list of
// models the user may see, or "all".
func (elements *StudyServiceElements) Resolve(ctx context.Context, tenantID, studyInstanceUID string, ids []string, models any) (json.RawMessage, error) {
	return elements.call(ctx, http.MethodPost, tenantID,
		"/studies/"+url.PathEscape(studyInstanceUID)+"/report-elements/resolve",
		map[string]any{"elements": ids, "models": models})
}

func (elements *StudyServiceElements) call(ctx context.Context, method, tenantID, path string, body any) (json.RawMessage, error) {
	unavailable := func(err error) (json.RawMessage, error) {
		log.Printf("[report templates] study-service report elements: %v", err)
		return nil, errors.New(apiError.ReportElementsUnavailable)
	}
	baseURL := strings.TrimRight(strings.TrimSpace(elements.BaseURL), "/")
	if baseURL == "" || strings.TrimSpace(tenantID) == "" {
		return unavailable(errors.New("no base URL or tenant"))
	}
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return unavailable(err)
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, baseURL+path, payload)
	if err != nil {
		return unavailable(errors.New("invalid request"))
	}
	request.Header.Set("X-Tenant-ID", strings.TrimSpace(tenantID))
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token := strings.TrimSpace(elements.OperatorToken); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := elements.Client.Do(request)
	if err != nil {
		var urlError *url.Error // its text holds the study UID
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return unavailable(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return unavailable(fmt.Errorf("status %d", response.StatusCode))
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, elementsMaxBytes+1))
	if err != nil || len(raw) > elementsMaxBytes || !json.Valid(raw) {
		return unavailable(errors.New("unreadable answer"))
	}
	return raw, nil
}

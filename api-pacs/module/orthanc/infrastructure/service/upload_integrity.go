package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"api-pacs/module/orthanc/domain/entity"
	"api-pacs/module/orthanc/domain/repository"
)

// CountStudyInstances asks Orthanc's DICOMweb QIDO-RS (dicomWebBase is
// ORTHANC_BASE_URL + "/dicom-web") how many instances the study holds, and
// whether it exists at all.
func CountStudyInstances(ctx context.Context, client *http.Client, dicomWebBase, studyInstanceUID string) (int, bool, error) {
	results, err := dicomWebSearch(ctx, client, dicomWebBase, "/studies", url.Values{
		"StudyInstanceUID": {studyInstanceUID},
		"includefield":     {"00201208"},
	})
	if err != nil || len(results) == 0 {
		return 0, false, err
	}
	total := 0
	for _, result := range results {
		count, ok := numberOfStudyRelatedInstances(result)
		if !ok {
			instances, err := dicomWebSearch(ctx, client, dicomWebBase, "/instances", url.Values{"StudyInstanceUID": {studyInstanceUID}})
			if err != nil {
				return 0, true, err
			}
			return len(instances), true, nil
		}
		total += count
	}
	return total, true, nil
}

func dicomWebSearch(ctx context.Context, client *http.Client, dicomWebBase, path string, query url.Values) ([]json.RawMessage, error) {
	endpoint := strings.TrimSuffix(dicomWebBase, "/") + path + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/dicom+json")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent || response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil, fmt.Errorf("QIDO-RS %s answered %d", path, response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var results []json.RawMessage
	if err := json.Unmarshal(body, &results); err != nil {
		return nil, fmt.Errorf("cannot decode QIDO-RS answer: %w", err)
	}
	return results, nil
}

// numberOfStudyRelatedInstances reads 00201208 of a QIDO-RS study result.
func numberOfStudyRelatedInstances(result json.RawMessage) (int, bool) {
	var attributes map[string]json.RawMessage
	if err := json.Unmarshal(result, &attributes); err != nil {
		return 0, false
	}
	var count struct {
		Value []json.Number `json:"Value"`
	}
	if err := json.Unmarshal(attributes["00201208"], &count); err != nil || len(count.Value) != 1 {
		return 0, false
	}
	value, err := strconv.Atoi(strings.TrimSpace(count.Value[0].String()))
	if err != nil {
		return 0, false
	}
	return value, true
}

// UploadIntegrity tells whether an uploaded study still holds only the
// instances its upload stored. Answers are cached for TTL per upload and
// recorded count, since a viewer reads a study in many requests.
type UploadIntegrity struct {
	Uploads func() repository.OrthancStudyUploadRepositoryInterface
	// OrthancBaseURL is Orthanc's REST root; read at each check when empty
	// from ORTHANC_BASE_URL by the caller.
	OrthancBaseURL func() string
	Client         *http.Client
	TTL            time.Duration

	mu    sync.Mutex
	cache map[string]integrityAnswer
}

type integrityAnswer struct {
	intact  bool
	expires time.Time
}

// Intact reports whether the study holds no instance the upload did not store.
func (integrity *UploadIntegrity) Intact(ctx context.Context, upload entity.StudyUpload) (bool, error) {
	key := upload.ID + "|" + strconv.Itoa(upload.InstanceCount) + "|" + strconv.Itoa(upload.AcceptedRequests)
	now := time.Now()
	integrity.mu.Lock()
	if answer, ok := integrity.cache[key]; ok && now.Before(answer.expires) {
		integrity.mu.Unlock()
		return answer.intact, nil
	}
	integrity.mu.Unlock()

	client := integrity.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	instances := &uploadInstances{uploads: integrity.Uploads(), orthancBaseURL: integrity.OrthancBaseURL(), client: client}
	_, others, _, err := instances.split(ctx, upload, false)
	if err != nil {
		return false, err
	}
	intact := len(others) == 0

	integrity.mu.Lock()
	defer integrity.mu.Unlock()
	if integrity.cache == nil || len(integrity.cache) > 10000 {
		integrity.cache = map[string]integrityAnswer{}
	}
	ttl := integrity.TTL
	if ttl <= 0 {
		ttl = 5 * time.Second
	}
	integrity.cache[key] = integrityAnswer{intact: intact, expires: now.Add(ttl)}
	return intact, nil
}

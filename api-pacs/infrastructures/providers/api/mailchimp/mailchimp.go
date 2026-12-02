package mailchimp

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	types "api-pacs/infrastructures/providers/api/mailchimp/types"
	apiError "api-pacs/internal/errors"
)

type MailchimpAPI struct {
	BaseURL string
	APIKey  string
	ListID  string
}

type mailchimpContactRequest struct {
	EmailAddress string                `json:"email_address"`
	Status       types.MailchimpStatus `json:"status"`
	MergeFields  mergeField            `json:"merge_fields"`
	Tags         []string              `json:"tags"`
}

type mailchimpMergeFieldsUpdate struct {
	MergeFields mergeField `json:"merge_fields"`
}

type mergeField struct {
	Name    string `json:"NAME"`
	Message string `json:"MESSAGE"`
}

type mailchimpErrorResponse struct {
	Title string `json:"title"`
}

const memberExistsTitle = "Member Exists"

var (
	client *http.Client = &http.Client{Timeout: 30 * time.Second}
)

// Init initializes the mailchimp api
func Init(config types.Config) *MailchimpAPI {
	return &MailchimpAPI{
		BaseURL: config.BaseURL,
		APIKey:  config.APIKey,
		ListID:  config.ListID,
	}
}

// AddContactForm adds a contact form to the mailchimp list
func (m *MailchimpAPI) AddContactForm(ctx context.Context, request types.AddContactFormRequest) error {
	fields := mergeField{
		Name:    request.Name,
		Message: request.Message,
	}

	statusCode, response, err := m.send(ctx, http.MethodPost, m.membersURL(), mailchimpContactRequest{
		EmailAddress: request.Email,
		Status:       types.PendingStatus,
		MergeFields:  fields,
		Tags:         []string{"contact-form"},
	})
	if err != nil {
		return err
	}

	// An existing member keeps the status its owner chose; only the contact
	// fields are updated.
	if statusCode == http.StatusBadRequest && isMemberExists(response) {
		memberHash := fmt.Sprintf("%x", md5.Sum([]byte(strings.ToLower(request.Email))))
		statusCode, response, err = m.send(ctx, http.MethodPatch, m.membersURL()+"/"+memberHash, mailchimpMergeFieldsUpdate{
			MergeFields: fields,
		})
		if err != nil {
			return err
		}
	}

	return checkResponse(statusCode, response)
}

// Subscribe adds an email to the list as pending until its owner confirms
func (m *MailchimpAPI) Subscribe(ctx context.Context, email string) error {
	statusCode, response, err := m.send(ctx, http.MethodPost, m.membersURL(), map[string]interface{}{
		"email_address": email,
		"status":        types.PendingStatus,
		"tags":          []string{"newsletter"},
	})
	if err != nil {
		return err
	}

	return checkResponse(statusCode, response)
}

func (m *MailchimpAPI) membersURL() string {
	return fmt.Sprintf("%s/lists/%s/members", m.BaseURL, m.ListID)
}

func (m *MailchimpAPI) send(ctx context.Context, method, url string, payload interface{}) (int, []byte, error) {
	buf := new(bytes.Buffer)
	if err := json.NewEncoder(buf).Encode(payload); err != nil {
		return 0, nil, err
	}

	req, err := http.NewRequest(method, url, buf)
	if err != nil {
		return 0, nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("anystring", m.APIKey)

	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		log.Printf("Error: %v", err)
		return 0, nil, errors.New(apiError.MailchimpAPIError)
	}
	defer resp.Body.Close()

	response, err := io.ReadAll(resp.Body)
	if err != nil {
		log.Printf("Error: %v", err)
		return 0, nil, errors.New(apiError.MailchimpAPIError)
	}

	return resp.StatusCode, response, nil
}

func checkResponse(statusCode int, response []byte) error {
	if statusCode < 200 || statusCode > 299 {
		log.Println("Error:", string(response))
		return errors.New(apiError.MailchimpAPIError)
	}

	return nil
}

func isMemberExists(response []byte) bool {
	var body mailchimpErrorResponse
	return json.Unmarshal(response, &body) == nil && body.Title == memberExistsTitle
}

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

// ensureMemberRequest only carries fields that Mailchimp applies when the
// address is new, so an existing member's status and merge fields are untouched.
type ensureMemberRequest struct {
	EmailAddress string                `json:"email_address"`
	StatusIfNew  types.MailchimpStatus `json:"status_if_new"`
}

type memberEventRequest struct {
	Name       string            `json:"name"`
	Properties map[string]string `json:"properties"`
}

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

// AddContactForm records a contact form submission as an event on the list member.
// The submitter is unauthenticated, so it must never change an existing member's
// status or merge fields, and a new address is created as transactional only.
func (m *MailchimpAPI) AddContactForm(ctx context.Context, request types.AddContactFormRequest) error {
	memberURL := fmt.Sprintf("%s/lists/%s/members/%x", m.BaseURL, m.ListID, md5.Sum([]byte(strings.ToLower(request.Email))))

	err := m.send(ctx, http.MethodPut, memberURL, ensureMemberRequest{
		EmailAddress: request.Email,
		StatusIfNew:  types.TransactionalStatus,
	})
	if err != nil {
		return err
	}

	return m.send(ctx, http.MethodPost, memberURL+"/events", memberEventRequest{
		Name: "contact_form",
		Properties: map[string]string{
			"name":    request.Name,
			"message": request.Message,
		},
	})
}

func (m *MailchimpAPI) send(ctx context.Context, method, url string, payload any) error {
	buf := new(bytes.Buffer)
	err := json.NewEncoder(buf).Encode(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequest(method, url, buf)
	if err != nil {
		return err
	}

	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("anystring", m.APIKey)

	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}

		errorMessage := string(response)
		log.Println("Error:", errorMessage)

		return errors.New(apiError.MailchimpAPIError)
	}

	return nil
}

// Subscribe adds an email to the list as pending: Mailchimp sends the double
// opt-in confirmation and the address joins the audience only once its owner
// confirms.
func (m *MailchimpAPI) Subscribe(ctx context.Context, email string) error {
	buf := new(bytes.Buffer)
	err := json.NewEncoder(buf).Encode(map[string]interface{}{
		"email_address": email,
		"status":        types.PendingStatus,
		"tags":          []string{"newsletter"},
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/lists/%s/members", m.BaseURL, m.ListID), buf)
	if err != nil {
		return err
	}

	// set headers
	req.Header.Set("Content-Type", "application/json")
	req.SetBasicAuth("anystring", m.APIKey)

	// request with context
	resp, err := client.Do(req.WithContext(ctx))
	if err != nil {
		log.Printf("Error: %v", err)
		return errors.New(apiError.MailchimpAPIError)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			log.Printf("Error: %v", err)
			return errors.New(apiError.MailchimpAPIError)
		}

		errorMessage := string(response)
		log.Println("Error:", errorMessage)

		return errors.New(apiError.MailchimpAPIError)
	}

	return nil
}

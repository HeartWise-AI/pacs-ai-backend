package rest

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"api-pacs/infrastructures/providers/api/cloudflare"
	mailchimpAPI "api-pacs/infrastructures/providers/api/mailchimp"
	mailchimpTypes "api-pacs/infrastructures/providers/api/mailchimp/types"
	"api-pacs/interfaces/http/rest/middlewares/requestbody"
	leadService "api-pacs/module/lead/infrastructure/service"
)

// marketingAudience is the subset of the Mailchimp Marketing API these tests
// call. Member writes follow the published add-or-update, update, and get
// member operations: PUT creates a missing member and updates a present one,
// status sets the member's current status, status_if_new applies only when
// the address is new, and merge_fields writes the values of defined tags.
type marketingAudience struct {
	listID          string
	apiKey          string
	turnstileSecret string
	turnstileToken  string

	mu      sync.Mutex
	tags    map[string]struct{}
	members map[string]*audienceMember
}

type audienceMember struct {
	email  string
	status string
	merge  map[string]string
}

type memberBody struct {
	EmailAddress string         `json:"email_address"`
	Status       *string        `json:"status"`
	StatusIfNew  *string        `json:"status_if_new"`
	MergeFields  map[string]any `json:"merge_fields"`
}

func newMarketingAudience(listID, apiKey, turnstileSecret, turnstileToken string) *marketingAudience {
	return &marketingAudience{
		listID:          listID,
		apiKey:          apiKey,
		turnstileSecret: turnstileSecret,
		turnstileToken:  turnstileToken,
		tags: map[string]struct{}{
			"FNAME":   {},
			"NAME":    {},
			"MESSAGE": {},
		},
		members: map[string]*audienceMember{},
	}
}

func (audience *marketingAudience) seed(email, status, name, message, firstName string) {
	audience.mu.Lock()
	defer audience.mu.Unlock()
	audience.members[subscriberHash(email)] = &audienceMember{
		email:  strings.ToLower(email),
		status: status,
		merge: map[string]string{
			"FNAME":   firstName,
			"NAME":    name,
			"MESSAGE": message,
		},
	}
}

func (audience *marketingAudience) lookup(email string) (audienceMember, bool) {
	audience.mu.Lock()
	defer audience.mu.Unlock()
	member := audience.members[subscriberHash(email)]
	if member == nil {
		return audienceMember{}, false
	}
	return audienceMember{
		email:  member.email,
		status: member.status,
		merge:  cloneMerge(member.merge),
	}, true
}

func (audience *marketingAudience) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.URL.Path == "/siteverify" {
		audience.siteverify(writer, request)
		return
	}
	user, password, ok := request.BasicAuth()
	if !ok || user == "" || password != audience.apiKey {
		writeProblem(writer, http.StatusUnauthorized, "API Key Invalid", "Your API key may be invalid, or you've attempted to access the wrong datacenter.")
		return
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		writeProblem(writer, http.StatusBadRequest, "Bad Request", "The request body could not be read.")
		return
	}

	parts := strings.Split(strings.Trim(request.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "lists" || parts[1] != audience.listID || parts[2] != "members" {
		writeProblem(writer, http.StatusNotFound, "Resource Not Found", "The requested resource could not be found.")
		return
	}
	if len(parts) == 3 {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	member, found := audience.find(parts[3])
	switch request.Method {
	case http.MethodGet:
		if !found {
			writeProblem(writer, http.StatusNotFound, "Resource Not Found", "The requested resource could not be found.")
			return
		}
		writeMember(writer, audience.listID, member)
	case http.MethodPut:
		audience.putMember(writer, member, found, body)
	case http.MethodPatch:
		if !found {
			writeProblem(writer, http.StatusNotFound, "Resource Not Found", "The requested resource could not be found.")
			return
		}
		audience.patchMember(writer, member, body)
	default:
		writeProblem(writer, http.StatusMethodNotAllowed, "Method Not Allowed", "The requested method and resource are not compatible.")
	}
}

func (audience *marketingAudience) siteverify(writer http.ResponseWriter, request *http.Request) {
	var payload map[string]string
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	success := payload["secret"] == audience.turnstileSecret && payload["response"] == audience.turnstileToken
	writer.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(writer).Encode(map[string]any{"success": success, "error-codes": []string{}})
}

func (audience *marketingAudience) putMember(writer http.ResponseWriter, member *audienceMember, found bool, body []byte) {
	payload, merge, ok := audience.decodeMember(writer, body)
	if !ok {
		return
	}
	if !found {
		if payload.EmailAddress == "" {
			writeProblem(writer, http.StatusBadRequest, "Invalid Resource", "email_address is required when the address is not already present on the list.")
			return
		}
		status := ""
		if payload.Status != nil {
			status = *payload.Status
		} else if payload.StatusIfNew != nil {
			status = *payload.StatusIfNew
		}
		if !allowedStatus(status) {
			writeProblem(writer, http.StatusBadRequest, "Invalid Resource", "status must be one of the documented member statuses.")
			return
		}
		member = &audienceMember{
			email:  strings.ToLower(payload.EmailAddress),
			status: status,
			merge:  map[string]string{},
		}
		audience.mu.Lock()
		audience.members[subscriberHash(member.email)] = member
		audience.mu.Unlock()
	} else if payload.Status != nil {
		if !allowedStatus(*payload.Status) {
			writeProblem(writer, http.StatusBadRequest, "Invalid Resource", "status must be one of the documented member statuses.")
			return
		}
		member.status = *payload.Status
	}
	for tag, value := range merge {
		member.merge[tag] = value
	}
	writeMember(writer, audience.listID, member)
}

func (audience *marketingAudience) patchMember(writer http.ResponseWriter, member *audienceMember, body []byte) {
	payload, merge, ok := audience.decodeMember(writer, body)
	if !ok {
		return
	}
	if payload.Status != nil {
		if !allowedStatus(*payload.Status) {
			writeProblem(writer, http.StatusBadRequest, "Invalid Resource", "status must be one of the documented member statuses.")
			return
		}
		member.status = *payload.Status
	}
	for tag, value := range merge {
		member.merge[tag] = value
	}
	writeMember(writer, audience.listID, member)
}

func (audience *marketingAudience) decodeMember(writer http.ResponseWriter, body []byte) (memberBody, map[string]string, bool) {
	var payload memberBody
	if len(body) > 0 {
		if err := json.Unmarshal(body, &payload); err != nil {
			writeProblem(writer, http.StatusBadRequest, "JSON Parse Exception", "The JSON sent in the request body is not valid JSON.")
			return memberBody{}, nil, false
		}
	}
	merge := map[string]string{}
	var invalid []map[string]string
	for tag, value := range payload.MergeFields {
		if _, defined := audience.tags[tag]; !defined {
			invalid = append(invalid, map[string]string{"field": tag, "message": "This merge field is not defined on the audience."})
			continue
		}
		text, isText := value.(string)
		if !isText {
			invalid = append(invalid, map[string]string{"field": tag, "message": "Please enter a value"})
			continue
		}
		if len(text) > 255 {
			text = text[:255]
		}
		merge[tag] = text
	}
	if len(invalid) > 0 {
		writer.Header().Set("Content-Type", "application/problem+json")
		writer.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"title":  "Invalid Resource",
			"status": http.StatusBadRequest,
			"detail": "Your merge fields were invalid.",
			"errors": invalid,
		})
		return memberBody{}, nil, false
	}
	return payload, merge, true
}

func (audience *marketingAudience) find(reference string) (*audienceMember, bool) {
	audience.mu.Lock()
	defer audience.mu.Unlock()
	if member := audience.members[strings.ToLower(reference)]; member != nil {
		return member, true
	}
	for hash, member := range audience.members {
		if strings.EqualFold(reference, member.email) || strings.EqualFold(reference, hash) {
			return member, true
		}
	}
	return nil, false
}

func subscriberHash(email string) string {
	sum := md5.Sum([]byte(strings.ToLower(email)))
	return hex.EncodeToString(sum[:])
}

func cloneMerge(fields map[string]string) map[string]string {
	copy := make(map[string]string, len(fields))
	for tag, value := range fields {
		copy[tag] = value
	}
	return copy
}

func allowedStatus(status string) bool {
	switch status {
	case "subscribed", "unsubscribed", "cleaned", "pending", "transactional":
		return true
	default:
		return false
	}
}

func writeMember(writer http.ResponseWriter, listID string, member *audienceMember) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"id":            subscriberHash(member.email),
		"email_address": member.email,
		"list_id":       listID,
		"status":        member.status,
		"merge_fields":  member.merge,
	})
}

func writeProblem(writer http.ResponseWriter, status int, title, detail string) {
	writer.Header().Set("Content-Type", "application/problem+json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"type":   "/marketing/api-concepts/errors",
		"title":  title,
		"status": status,
		"detail": detail,
	})
}

func postContactForm(t *testing.T, audience *marketingAudience, email, name, message string) {
	t.Helper()
	listID := "audience-list"
	apiKey := strings.Join([]string{"test", "-mailchimp", "-key"}, "")
	turnstileSecret := strings.Join([]string{"test", "-turnstile", "-secret"}, "")
	turnstileToken := strings.Join([]string{"solved", "-turnstile", "-token"}, "")
	audience.listID = listID
	audience.apiKey = apiKey
	audience.turnstileSecret = turnstileSecret
	audience.turnstileToken = turnstileToken

	provider := httptest.NewServer(audience)
	t.Cleanup(provider.Close)
	t.Setenv("CLOUDFLARE_TURNSTILE_BASE_URL", provider.URL)
	originalClient := cloudflare.Client
	cloudflare.Client = provider.Client()
	t.Cleanup(func() { cloudflare.Client = originalClient })

	controller := LeadCommandController{
		LeadCommandServiceInterface: &leadService.LeadCommandService{
			MailchimpAPIInterface: mailchimpAPI.Init(mailchimpTypes.Config{
				BaseURL: provider.URL,
				APIKey:  apiKey,
				ListID:  listID,
			}),
			CloudflareAPIInterface: cloudflare.Init(turnstileSecret),
		},
	}
	router := chi.NewRouter()
	router.Route("/v1", func(router chi.Router) {
		router.Use(requestbody.Limit(requestbody.DefaultAPIMaxBytes))
		router.Post("/lead/contact-form", controller.AddContactForm)
	})

	body, err := json.Marshal(map[string]string{
		"token":   turnstileToken,
		"name":    name,
		"email":   email,
		"message": message,
	})
	require.NoError(t, err)
	request := httptest.NewRequest(http.MethodPost, "/v1/lead/contact-form", strings.NewReader(string(body)))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
}

func TestContactFormDoesNotReplaceExistingSubscriberMergeFields(t *testing.T) {
	audience := newMarketingAudience("", "", "", "")
	const email = "subscriber@example.com"
	audience.seed(email, "subscribed", "Original Name", "Original message", "Kept")

	postContactForm(t, audience, "Subscriber@Example.com", "Chosen Name", "Chosen message")

	member, found := audience.lookup(email)
	require.True(t, found)
	require.Equal(t, "subscribed", member.status)
	require.Equal(t, "Original Name", member.merge["NAME"])
	require.Equal(t, "Original message", member.merge["MESSAGE"])
	require.Equal(t, "Kept", member.merge["FNAME"])
}

func TestContactFormDoesNotForceAnUnsubscribedAddressToSubscribed(t *testing.T) {
	audience := newMarketingAudience("", "", "", "")
	const email = "former@example.com"
	audience.seed(email, "unsubscribed", "Original Name", "Original message", "Kept")

	postContactForm(t, audience, email, "Chosen Name", "Chosen message")

	member, found := audience.lookup(email)
	require.True(t, found)
	require.Equal(t, "unsubscribed", member.status)
	require.Equal(t, "Original Name", member.merge["NAME"])
	require.Equal(t, "Original message", member.merge["MESSAGE"])
	require.Equal(t, "Kept", member.merge["FNAME"])
}

func TestContactFormDoesNotCreateASubscribedAudienceMember(t *testing.T) {
	audience := newMarketingAudience("", "", "", "")
	const email = "new-person@example.com"

	postContactForm(t, audience, email, "Chosen Name", "Chosen message")

	member, found := audience.lookup(email)
	if found {
		require.NotEqual(t, "subscribed", member.status)
		require.Empty(t, member.merge["NAME"])
		require.Empty(t, member.merge["MESSAGE"])
	}
}

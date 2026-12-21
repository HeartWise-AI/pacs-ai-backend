package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/elastic/go-elasticsearch/v8/typedapi/core/index"
	"github.com/stretchr/testify/require"

	mailgunsdk "api-pacs/infrastructures/providers/sdk/mailgun"
	mailgunTypes "api-pacs/infrastructures/providers/sdk/mailgun/types"
	iamTypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	apiError "api-pacs/internal/errors"
	elasticsearchApplication "api-pacs/module/elasticsearch/application"
	elasticsearchTypes "api-pacs/module/elasticsearch/infrastructure/service/types"
	iamEntity "api-pacs/module/iam/domain/entity"
	tenantApplication "api-pacs/module/tenant/application"
	tenantTypes "api-pacs/module/tenant/infrastructure/service/types"
	"api-pacs/module/user/domain/entity"
	"api-pacs/module/user/domain/repository"
	repositoryTypes "api-pacs/module/user/infrastructure/repository/types"
	userrest "api-pacs/module/user/interfaces/http/rest"
)

const (
	credentialRecipient    = "person@example.com"
	attackerDisplayName    = `Ada <a href="https://attacker.example/phish">Review account</a>`
	attackerAnchorFragment = "<a\thref=https://attacker.example>"
	// attackerAnchorAddress passes the email validator used on invite and
	// registration requests. The tab is whitespace inside an HTML tag.
	attackerAnchorAddress = "\"" + attackerAnchorFragment + "\"@example.com"
)

type submittedMail struct {
	Subject string
	HTML    string
	Text    string
	To      []string
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

type credentialMailHarness struct {
	service   *UserCommandService
	users     *credentialUserRepository
	submitted chan submittedMail
}

func newCredentialMailHarness(t *testing.T) *credentialMailHarness {
	t.Helper()
	t.Setenv("APP_URL", "https://app.example")
	t.Setenv("MAILGUN_SENDER_EMAIL", "notices@example.com")

	sdk, err := mailgunsdk.NewMailgun(mailgunTypes.Config{
		Domain: "example.com",
		APIKey: "placeholder-mailgun-key",
	})
	require.NoError(t, err)

	submitted := make(chan submittedMail, 4)
	sdk.MailgunImpl.SetClient(&http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		message, err := readSubmittedMail(request)
		if err != nil {
			t.Errorf("reading submitted mail: %v", err)
		}
		submitted <- message
		response := &http.Response{
			StatusCode: http.StatusOK,
			Status:     "200 OK",
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"id":"<queued@example.com>","message":"Queued. Thank you."}`)),
			Request:    request,
		}
		response.Header.Set("Content-Type", "application/json")
		return response, nil
	})})

	users := &credentialUserRepository{}
	service := &UserCommandService{}
	service.UserCommandRepositoryInterface = users
	service.UserQueryRepositoryInterface = users
	service.MailgunSDKInterface = sdk
	service.TenantQueryServiceInterface = credentialTenantQuery{}
	service.ElasticsearchCommandServiceInterface = credentialElasticsearch{}

	return &credentialMailHarness{service: service, users: users, submitted: submitted}
}

func readSubmittedMail(request *http.Request) (submittedMail, error) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return submittedMail{}, err
	}
	mediaType, params, err := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if err != nil {
		return submittedMail{}, err
	}
	if mediaType != "multipart/form-data" {
		return submittedMail{}, errors.New("mail submit is not multipart form data")
	}
	form, err := multipart.NewReader(bytes.NewReader(body), params["boundary"]).ReadForm(1 << 20)
	if err != nil {
		return submittedMail{}, err
	}
	defer form.RemoveAll()
	return submittedMail{
		Subject: firstValue(form.Value["subject"]),
		HTML:    firstValue(form.Value["html"]),
		Text:    firstValue(form.Value["text"]),
		To:      form.Value["to"],
	}, nil
}

func firstValue(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func (harness *credentialMailHarness) awaitMail(t *testing.T) submittedMail {
	t.Helper()
	select {
	case message := <-harness.submitted:
		return message
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the credential message to be submitted")
		return submittedMail{}
	}
}

func (harness *credentialMailHarness) requireNoMail(t *testing.T) {
	t.Helper()
	select {
	case <-harness.submitted:
		t.Fatal("message was submitted")
	case <-time.After(200 * time.Millisecond):
	}
}

// requireSafeHTML fails while attacker markup is posted in the html field that
// mailgun-go v4.12.0 sends as the HTML body (Message.SetHtml / plainMessage.addValues).
func requireSafeHTML(t *testing.T, message submittedMail, markup string, password string) {
	t.Helper()
	if message.HTML != "" && strings.Contains(message.HTML, markup) {
		t.Fatalf("html part contains submitted markup; generated password in that part: %t", password != "" && strings.Contains(message.HTML, password))
	}
	if password == "" {
		return
	}
	if !strings.Contains(message.HTML, password) && !strings.Contains(message.Text, password) {
		t.Fatal("credential message does not include the generated password")
	}
}

func requireNoSideEffects(t *testing.T, harness *credentialMailHarness) {
	t.Helper()
	require.Zero(t, harness.users.insertUserCalls)
	require.Zero(t, harness.users.insertInviteCalls)
	require.Zero(t, harness.users.updateInviteCalls)
	harness.requireNoMail(t)
}

type credentialUserRepository struct {
	repository.UserCommandRepositoryInterface
	repository.UserQueryRepositoryInterface
	insertUserCalls   int
	insertInviteCalls int
	updateInviteCalls int
	storedInvite      entity.UserEmailInvite
	verificationLink  string
}

func (users *credentialUserRepository) InsertTenantUser(context.Context, repositoryTypes.CreateTenantUser) (string, error) {
	users.insertUserCalls++
	return "user-id", nil
}

func (users *credentialUserRepository) InsertTenantUserEmailInvite(context.Context, repositoryTypes.CreateTenantUserEmailInvite) error {
	users.insertInviteCalls++
	return nil
}

func (users *credentialUserRepository) ChangeTenantUserEmailInvite(context.Context, string, string, func(*entity.UserEmailInvite) error) error {
	users.updateInviteCalls++
	return nil
}

func (users *credentialUserRepository) SelectTenantUserByEmail(context.Context, string, string) (repositoryTypes.GetTenantUser, error) {
	return repositoryTypes.GetTenantUser{}, errors.New(apiError.MissingRecord)
}

func (users *credentialUserRepository) SelectTenantUserEmailInviteByEmail(context.Context, string, string) (entity.UserEmailInvite, error) {
	return entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
}

func (users *credentialUserRepository) SelectTenantUserEmailInviteByID(context.Context, string, string) (entity.UserEmailInvite, error) {
	if users.storedInvite.ID == "" {
		return entity.UserEmailInvite{}, errors.New(apiError.MissingRecord)
	}
	return users.storedInvite, nil
}

func (users *credentialUserRepository) GenerateTenantUserEmailVerificationLink(context.Context, string, string) (string, error) {
	if users.verificationLink == "" {
		return "https://app.example/verify", nil
	}
	return users.verificationLink, nil
}

type credentialTenantQuery struct {
	tenantApplication.TenantQueryServiceInterface
}

func (credentialTenantQuery) GetTenantByID(context.Context, string) (tenantTypes.GetTenantResult, error) {
	return tenantTypes.GetTenantResult{ID: "tenant-a", Name: "Tenant A"}, nil
}

type credentialElasticsearch struct {
	elasticsearchApplication.ElasticsearchCommandServiceInterface
}

func (credentialElasticsearch) CreateAdminMemberLog(context.Context, elasticsearchTypes.CreateAdminMemberLog) (*index.Response, error) {
	return nil, nil
}

func (credentialElasticsearch) CreateAdminInviteLog(context.Context, elasticsearchTypes.CreateAdminInviteLog) (*index.Response, error) {
	return nil, nil
}

func memberContext(request *http.Request) *http.Request {
	ctx := context.WithValue(request.Context(), iamTypes.TenantIDCtx, "tenant-a")
	ctx = context.WithValue(ctx, iamTypes.RoleCtx, iamEntity.OwnerRole)
	return request.WithContext(ctx)
}

func postJSON(method, target string, payload any) *http.Request {
	body, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return httptest.NewRequest(method, target, bytes.NewReader(body))
}

func TestCreateTenantUserCredentialEmailDoesNotRenderDisplayName(t *testing.T) {
	harness := newCredentialMailHarness(t)
	controller := userrest.UserCommandController{UserCommandServiceInterface: harness.service}
	recorder := httptest.NewRecorder()
	request := memberContext(postJSON(http.MethodPost, "/v1/user/add", map[string]string{
		"role":      iamEntity.UserRole,
		"name":      attackerDisplayName,
		"email":     credentialRecipient,
		"licenseNo": "license",
		"specialty": "cardiology",
	}))

	controller.CreateTenantUser(recorder, request)

	if recorder.Code != http.StatusCreated {
		requireNoSideEffects(t, harness)
		return
	}
	message := harness.awaitMail(t)
	require.Equal(t, []string{credentialRecipient}, message.To)
	require.Equal(t, "[PACS AI]: New account credentials", message.Subject)
	var response struct {
		Data struct {
			Password string `json:"password"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	requireSafeHTML(t, message, attackerDisplayName, response.Data.Password)
}

func TestCreateTenantOwnerCredentialEmailDoesNotRenderDisplayName(t *testing.T) {
	harness := newCredentialMailHarness(t)
	controller := userrest.UserCommandController{UserCommandServiceInterface: harness.service}
	recorder := httptest.NewRecorder()
	request := postJSON(http.MethodPost, "/v1/user/owner/add", map[string]string{
		"tenantId":  "tenant-a",
		"role":      iamEntity.OwnerRole,
		"name":      attackerDisplayName,
		"email":     credentialRecipient,
		"licenseNo": "license",
		"specialty": "cardiology",
	})

	controller.CreateTenantOwner(recorder, request)

	if recorder.Code != http.StatusCreated {
		requireNoSideEffects(t, harness)
		return
	}
	message := harness.awaitMail(t)
	require.Equal(t, []string{credentialRecipient}, message.To)
	var response struct {
		Data struct {
			Password string `json:"password"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	requireSafeHTML(t, message, attackerDisplayName, response.Data.Password)
}

func TestCreateTenantUserCredentialEmailDoesNotRenderRecipientMarkup(t *testing.T) {
	harness := newCredentialMailHarness(t)
	controller := userrest.UserCommandController{UserCommandServiceInterface: harness.service}
	recorder := httptest.NewRecorder()
	request := memberContext(postJSON(http.MethodPost, "/v1/user/add", map[string]string{
		"role":      iamEntity.UserRole,
		"name":      "Ada",
		"email":     attackerAnchorAddress,
		"licenseNo": "license",
		"specialty": "cardiology",
	}))

	controller.CreateTenantUser(recorder, request)

	if recorder.Code != http.StatusCreated {
		requireNoSideEffects(t, harness)
		return
	}
	message := harness.awaitMail(t)
	var response struct {
		Data struct {
			Password string `json:"password"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	requireSafeHTML(t, message, attackerAnchorFragment, response.Data.Password)
}

func TestInviteEmailDoesNotRenderAddressMarkup(t *testing.T) {
	harness := newCredentialMailHarness(t)
	controller := userrest.UserCommandController{UserCommandServiceInterface: harness.service}
	recorder := httptest.NewRecorder()
	request := memberContext(postJSON(http.MethodPost, "/v1/user/invite", map[string]string{
		"email": attackerAnchorAddress,
	}))

	controller.SendTenantEmailInvite(recorder, request)

	if recorder.Code != http.StatusCreated {
		requireNoSideEffects(t, harness)
		return
	}
	message := harness.awaitMail(t)
	require.Equal(t, "[PACS AI]: Invitation to join workspace", message.Subject)
	requireSafeHTML(t, message, attackerAnchorFragment, "")
}

func TestResendInviteEmailDoesNotRenderStoredAddressMarkup(t *testing.T) {
	harness := newCredentialMailHarness(t)
	harness.users.storedInvite = entity.UserEmailInvite{
		ID:       "invite-1",
		TenantID: "tenant-a",
		Email:    attackerAnchorAddress,
		Code:     "previous-code",
	}
	controller := userrest.UserCommandController{UserCommandServiceInterface: harness.service}
	recorder := httptest.NewRecorder()
	request := memberContext(postJSON(http.MethodPost, "/v1/user/invite/resend", map[string]string{
		"id": "invite-1",
	}))

	controller.ResendTenantEmailInvite(recorder, request)

	if recorder.Code != http.StatusOK {
		require.Zero(t, harness.users.updateInviteCalls)
		harness.requireNoMail(t)
		return
	}
	message := harness.awaitMail(t)
	requireSafeHTML(t, message, attackerAnchorFragment, "")
}

func TestVerificationEmailDoesNotRenderAddressMarkup(t *testing.T) {
	harness := newCredentialMailHarness(t)

	err := harness.service.SendTenantUserEmailVerification(context.Background(), "tenant-a", attackerAnchorAddress)
	if err != nil {
		harness.requireNoMail(t)
		return
	}
	message := harness.awaitMail(t)
	require.Equal(t, "[PACS AI]: Verify your email", message.Subject)
	require.Equal(t, []string{attackerAnchorAddress}, message.To)
	requireSafeHTML(t, message, attackerAnchorFragment, "")
}

package rest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	redistypes "api-pacs/infrastructures/database/redis/types"
	iammiddleware "api-pacs/interfaces/http/rest/middlewares/iam"
	iamtypes "api-pacs/interfaces/http/rest/middlewares/iam/types"
	iamapplication "api-pacs/module/iam/application"
	iamentity "api-pacs/module/iam/domain/entity"
	iamrepository "api-pacs/module/iam/infrastructure/repository"
	repositorytypes "api-pacs/module/iam/infrastructure/repository/types"
	iamservice "api-pacs/module/iam/infrastructure/service"
	orchestratorservice "api-pacs/module/orchestrator/infrastructure/service"
	userapplication "api-pacs/module/user/application"
	usertypes "api-pacs/module/user/infrastructure/service/types"
)

// placeholderSessionToken stands in for the caller's live session id.
const placeholderSessionToken = "placeholder-session-token"

func TestAcceptedUserThreadLookupDoesNotPutSessionTokenInTheChatServiceURL(t *testing.T) {
	t.Setenv("API_BASE_URL", "http://api.example")

	store := &sessionStore{values: map[string]string{}}
	commandRepository := &iamrepository.IAMCommandRepository{RedisDBHandlerInterface: store}
	err := commandRepository.SetTokenSession(repositorytypes.SetTokenSession{
		SessionID:           placeholderSessionToken,
		TenantID:            "tenant-1",
		UserID:              "user-1",
		Role:                iamentity.UserRole,
		ExpireTimeInSeconds: iamentity.ExpireTimeInSeconds,
	})
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}

	sessions := &recordingSessions{IAMCommandServiceInterface: &iamservice.IAMCommandService{
		IAMCommandRepositoryInterface: commandRepository,
	}}
	guard := &iammiddleware.IAMMiddleware{
		IAMCommandServiceInterface: sessions,
		IAMQueryServiceInterface: &iamservice.IAMQueryService{
			IAMQueryRepositoryInterface: &iamrepository.IAMQueryRepository{RedisDBHandlerInterface: store},
		},
		UserQueryServiceInterface: acceptedPolicyQuery{},
	}

	var got *http.Request
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"thread_id":"thread-1","has_dicom_payload":false,"status":"success"}`))
	}))
	defer chat.Close()

	service := &orchestratorservice.OrchestratorService{
		OrchestratorAPIURL: chat.URL,
		OrchestratorClient: chat.Client(),
	}
	router := chi.NewRouter()
	router.Route("/v1/orchestrator", func(r chi.Router) {
		r.Use(guard.TokenSessionAuthGuard)
		r.Use(guard.PolicyAcceptanceGuard)
		r.Get("/threads/{threadID}", NewOrchestratorController(service).GetThread)
	})

	response := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/v1/orchestrator/threads/thread-1", nil)
	request.Header.Set("Authorization", "Bearer "+placeholderSessionToken)
	router.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("thread lookup status %d: %s", response.Code, response.Body.String())
	}
	if got == nil {
		t.Fatal("chat service received no request")
	}
	if got.URL.Path != "/threads/thread-1" {
		t.Fatalf("unexpected chat-service path: %s", got.URL.Path)
	}

	copied := got.URL.Query().Get("bearer_token")
	if copied != "" {
		replayed := httptest.NewRecorder()
		replay := httptest.NewRequest(http.MethodGet, "/v1/studies", nil)
		replay.Header.Set("Authorization", "Bearer "+copied)
		var replayUser, replayTenant string
		guard.TokenSessionAuthGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			replayUser, _ = r.Context().Value(iamtypes.UserIDCtx).(string)
			replayTenant, _ = r.Context().Value(iamtypes.TenantIDCtx).(string)
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(replayed, replay)

		if replayed.Code != http.StatusOK {
			t.Errorf("session token copied from the chat-service URL was rejected: status %d", replayed.Code)
		}
		if copied != placeholderSessionToken {
			t.Errorf("query bearer_token is not the caller's session")
		}
		if replayUser != "user-1" || replayTenant != "tenant-1" {
			t.Errorf("replayed session identity user=%q tenant=%q", replayUser, replayTenant)
		}
		if sessions.lastID != copied || sessions.last.UserID != "user-1" || sessions.last.TenantID != "tenant-1" {
			t.Errorf("replay did not refresh the caller's session: %+v", sessions.last)
		}
		if store.ttl[copied] != time.Duration(iamentity.ExpireTimeInSeconds)*time.Second {
			t.Errorf("session store TTL = %s", store.ttl[copied])
		}
	}

	if sessionTokenInRequestURL(got, placeholderSessionToken) {
		t.Errorf("session token was placed in the chat-service URL: %s", got.URL.RequestURI())
	}
	if got.Header.Get("Authorization") != "Bearer "+placeholderSessionToken {
		t.Errorf("session token was not sent in the Authorization header: %q", got.Header.Get("Authorization"))
	}
}

func sessionTokenInRequestURL(r *http.Request, token string) bool {
	escaped := url.QueryEscape(token)
	target := r.URL.RequestURI()
	if strings.Contains(target, token) || strings.Contains(target, escaped) || strings.Contains(r.URL.RawQuery, token) || strings.Contains(r.URL.RawQuery, escaped) {
		return true
	}
	for _, values := range r.URL.Query() {
		for _, value := range values {
			if strings.Contains(value, token) {
				return true
			}
		}
	}
	return false
}

type acceptedPolicyQuery struct {
	userapplication.UserQueryServiceInterface
}

func (acceptedPolicyQuery) GetPolicyStatus(context.Context, string, string) (usertypes.PolicyStatus, error) {
	return usertypes.PolicyStatus{EnforcementActive: true, AcceptanceRequired: false}, nil
}

type recordingSessions struct {
	iamapplication.IAMCommandServiceInterface
	mu     sync.Mutex
	lastID string
	last   iamentity.TokenSession
}

func (sessions *recordingSessions) RefreshTokenSession(ctx context.Context, sessionID string, session iamentity.TokenSession) error {
	sessions.mu.Lock()
	sessions.lastID, sessions.last = sessionID, session
	sessions.mu.Unlock()
	return sessions.IAMCommandServiceInterface.RefreshTokenSession(ctx, sessionID, session)
}

// sessionStore keeps sessions under their id, as Redis does.
type sessionStore struct {
	redistypes.RedisDBHandlerInterface
	mu     sync.Mutex
	values map[string]string
	ttl    map[string]time.Duration
}

func (store *sessionStore) Get(key string) (string, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	value, ok := store.values[key]
	if !ok {
		return "", errors.New("empty")
	}
	return value, nil
}

// ExtendIfCurrent follows the script in RedisDBHandler.
func (store *sessionStore) ExtendIfCurrent(key, counterKey, blockingKey string, expected int64, exp time.Duration) (redistypes.KeyResult, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, ok := store.values[key]; !ok {
		return redistypes.KeyMissing, nil
	}
	epoch, ok := store.values[counterKey]
	if !ok {
		epoch = "0"
	}
	if _, blocked := store.values[blockingKey]; blocked || epoch != strconv.FormatInt(expected, 10) {
		return redistypes.KeyOutdated, nil
	}
	store.ttl[key] = exp
	return redistypes.KeyWritten, nil
}

// SetIfCurrent follows the script in RedisDBHandler.
func (store *sessionStore) SetIfCurrent(key, counterKey, blockingKey string, val interface{}, expected int64, exp time.Duration) (redistypes.KeyResult, error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, blocked := store.values[blockingKey]; blocked {
		return redistypes.KeyBlocked, nil
	}
	epoch, ok := store.values[counterKey]
	if !ok {
		epoch = "0"
	}
	if _, taken := store.values[key]; taken || epoch != strconv.FormatInt(expected, 10) {
		return redistypes.KeyOutdated, nil
	}
	store.values[key] = fmt.Sprintf("%s", val)
	if store.ttl == nil {
		store.ttl = map[string]time.Duration{}
	}
	store.ttl[key] = exp
	return redistypes.KeyWritten, nil
}

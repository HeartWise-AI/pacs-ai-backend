package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stretchr/testify/require"

	"api-pacs/internal/logredact"
	"api-pacs/module/orchestrator/application"
	orchestratorService "api-pacs/module/orchestrator/infrastructure/service"
	serviceTypes "api-pacs/module/orchestrator/infrastructure/service/types"
)

type chatMessageServiceStub struct {
	application.OrchestratorServiceInterface
	err error
}

func (stub *chatMessageServiceStub) CreateMessage(_ context.Context, _ serviceTypes.CreateMessageRequest) (serviceTypes.CreateMessageResponse, error) {
	return serviceTypes.CreateMessageResponse{}, stub.err
}

func chatMessageRequest(threadID string) *http.Request {
	request := httptest.NewRequest(http.MethodPost, "/v1/orchestrator/threads/thread/chat", bytes.NewBufferString(`{"message":"Summarize"}`))
	request.Header.Set("Content-Type", "application/json")
	routeContext := chi.NewRouteContext()
	routeContext.URLParams.Add("threadID", threadID)
	return request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routeContext))
}

func TestCreateMessageTellsTheUserWhyItFailedAndThatItCanBeRetried(t *testing.T) {
	tests := map[string]struct {
		err       error
		status    int
		errorCode string
		message   string
	}{
		"thread busy":       {orchestratorService.ErrChatTurnInProgress, http.StatusConflict, "chat_turn_in_progress", "still being written"},
		"chat backend 500":  {fmt.Errorf("%w: status 500", orchestratorService.ErrChatUpstream), http.StatusBadGateway, "chat_upstream_error", "try again"},
		"chat backend down": {errors.New("dial tcp 10.0.0.1:8585: connection refused"), http.StatusInternalServerError, "chat_request_failed", "try again"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()

			NewOrchestratorController(&chatMessageServiceStub{err: test.err}).CreateMessage(recorder, chatMessageRequest("thread-1"))

			require.Equal(t, test.status, recorder.Code)
			var body struct {
				Success   bool   `json:"success"`
				ErrorCode string `json:"errorCode"`
				Message   string `json:"message"`
			}
			require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &body))
			require.False(t, body.Success)
			require.Equal(t, test.errorCode, body.ErrorCode)
			require.Contains(t, body.Message, test.message)
			require.NotContains(t, body.Message, "technical support")
			// Upstream error text (addresses, ports) is not echoed to the client.
			require.NotContains(t, recorder.Body.String(), "10.0.0.1")
		})
	}
}

// A page reloaded while its answer is written: the client leaves, nobody reads the
// status. The access log then has the 503 client_gone line of the other routes, not a 500.
func TestCreateMessageLogsAClientThatLeftAsGoneNotAsAnInternalError(t *testing.T) {
	received := make(chan struct{}, 1)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		received <- struct{}{}
		<-release
	}))
	defer upstream.Close()
	defer close(release)
	controller := NewOrchestratorController(&orchestratorService.OrchestratorService{
		OrchestratorAPIURL: upstream.URL,
		OrchestratorClient: upstream.Client(),
	})
	request := chatMessageRequest("thread-1")
	ctx, leave := context.WithCancel(request.Context())
	defer leave()
	go func() {
		<-received
		leave()
	}()

	var accessLog, serverLog bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&serverLog)
	defer log.SetOutput(previous)
	formatter := &logredact.AccessLogFormatter{DefaultLogFormatter: middleware.DefaultLogFormatter{Logger: log.New(&accessLog, "", 0), NoColor: true}}
	middleware.RequestLogger(formatter)(http.HandlerFunc(controller.CreateMessage)).
		ServeHTTP(httptest.NewRecorder(), request.WithContext(ctx))

	require.Contains(t, accessLog.String(), " 503 ")
	require.True(t, strings.HasSuffix(accessLog.String(), " client_gone=true\n"), accessLog.String())
	require.NotContains(t, serverLog.String(), "request failed")
}

// Only a request cancelled by its own client is "gone": other failures keep their status.
func TestCreateMessageKeepsTheStatusOfARealFailure(t *testing.T) {
	canceled := func(ctx context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		return ctx, cancel
	}
	expired := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithDeadline(ctx, time.Now().Add(-time.Second))
	}
	connected := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithCancel(ctx)
	}
	for name, test := range map[string]struct {
		ctx    func(context.Context) (context.Context, context.CancelFunc)
		err    error
		status int
	}{
		"client left, chat backend had failed": {canceled, fmt.Errorf("%w: status 500", orchestratorService.ErrChatUpstream), http.StatusBadGateway},
		"client left, other failure":           {canceled, errors.New("connection refused"), http.StatusInternalServerError},
		"client connected, call cancelled":     {connected, context.Canceled, http.StatusInternalServerError},
		"deadline passed":                      {expired, context.DeadlineExceeded, http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			request := chatMessageRequest("thread-1")
			ctx, cancel := test.ctx(request.Context())
			defer cancel()
			recorder := httptest.NewRecorder()
			NewOrchestratorController(&chatMessageServiceStub{err: test.err}).CreateMessage(recorder, request.WithContext(ctx))
			require.Equal(t, test.status, recorder.Code)
		})
	}
}

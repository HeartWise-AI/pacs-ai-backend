package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type closeCounter struct {
	io.ReadCloser
	open *atomic.Int32
}

func (c closeCounter) Close() error {
	c.open.Add(-1)
	return c.ReadCloser.Close()
}

type countingTransport struct{ open atomic.Int32 }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		c.open.Add(1)
		resp.Body = closeCounter{resp.Body, &c.open}
	}
	return resp, err
}

// The WebSocket library closes the body of a refused handshake; the owner check closes its own.
func TestARefusedChatStreamLeavesNoOpenBody(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusConflict, http.StatusTooManyRequests, http.StatusInternalServerError} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write(make([]byte, 64<<10))
		}))
		transport := &countingTransport{}
		service := &OrchestratorService{OrchestratorAPIURL: upstream.URL, OrchestratorClient: &http.Client{Transport: transport}}
		_, err := service.OpenChatStream(context.Background(), "thread-1")
		require.Error(t, err)
		require.Error(t, service.CheckChatTurn(context.Background(), "thread-1", "turn-0001"))
		require.Zero(t, transport.open.Load(), status)
		upstream.Close()
	}
}

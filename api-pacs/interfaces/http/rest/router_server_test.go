package rest

import (
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestNewHTTPServerUsesSafeTimeoutDefaults(t *testing.T) {
	t.Setenv("HTTP_SERVER_READ_HEADER_TIMEOUT_SECONDS", "")
	t.Setenv("HTTP_SERVER_READ_TIMEOUT_SECONDS", "invalid")
	t.Setenv("HTTP_SERVER_IDLE_TIMEOUT_SECONDS", "0")

	server := newHTTPServer(8000, http.NotFoundHandler())

	require.Equal(t, ":8000", server.Addr)
	require.Equal(t, defaultReadHeaderTimeout, server.ReadHeaderTimeout)
	require.Equal(t, defaultReadTimeout, server.ReadTimeout)
	require.Equal(t, defaultIdleTimeout, server.IdleTimeout)
	require.Zero(t, server.WriteTimeout)
}

func TestNewHTTPServerUsesConfiguredTimeouts(t *testing.T) {
	t.Setenv("HTTP_SERVER_READ_HEADER_TIMEOUT_SECONDS", "7")
	t.Setenv("HTTP_SERVER_READ_TIMEOUT_SECONDS", "45")
	t.Setenv("HTTP_SERVER_IDLE_TIMEOUT_SECONDS", "90")

	server := newHTTPServer(9000, http.NotFoundHandler())

	require.Equal(t, 7*time.Second, server.ReadHeaderTimeout)
	require.Equal(t, 45*time.Second, server.ReadTimeout)
	require.Equal(t, 90*time.Second, server.IdleTimeout)
}

func TestServeHTTPWithShutdownWaitsForInFlightAndBackgroundStop(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var handlerDone atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		handlerDone.Store(true)
		w.WriteHeader(http.StatusOK)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	server := &http.Server{Handler: handler}
	var bgStopped atomic.Bool
	bgStarted := make(chan struct{})
	onShutdown := func() {
		close(bgStarted)
		time.Sleep(20 * time.Millisecond)
		bgStopped.Store(true)
	}

	shutdown := make(chan struct{})
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveHTTPWithShutdownFn(
			func() error { return server.Serve(ln) },
			server,
			shutdown,
			time.Second,
			onShutdown,
		)
	}()

	reqDone := make(chan struct{})
	go func() {
		resp, getErr := http.Get("http://" + ln.Addr().String() + "/")
		if getErr == nil {
			_ = resp.Body.Close()
		}
		close(reqDone)
	}()
	<-started
	close(shutdown)

	select {
	case <-bgStarted:
	case <-time.After(time.Second):
		t.Fatal("onShutdown not called")
	}
	select {
	case early := <-serveDone:
		t.Fatalf("Serve returned early while request in flight: %v", early)
	case <-time.After(40 * time.Millisecond):
	}

	close(release)
	<-reqDone
	require.NoError(t, <-serveDone)
	require.True(t, handlerDone.Load(), "in-flight handler must finish before Serve returns")
	require.True(t, bgStopped.Load(), "background stop must finish before Serve returns")
}

func TestServeHTTPWithShutdownReturnsImmediatelyOnServeError(t *testing.T) {
	bindErr := errors.New("listen tcp :8000: bind: address already in use")
	shutdown := make(chan struct{}) // never closed — no signal arrives
	var onShutdownCalls atomic.Int32
	server := &http.Server{}

	done := make(chan error, 1)
	go func() {
		done <- serveHTTPWithShutdownFn(
			func() error { return bindErr },
			server,
			shutdown,
			time.Second,
			func() { onShutdownCalls.Add(1) },
		)
	}()

	select {
	case err := <-done:
		require.Equal(t, bindErr, err)
		require.Zero(t, onShutdownCalls.Load(), "onShutdown must not run on bind failure")
	case <-time.After(500 * time.Millisecond):
		t.Fatal("serveHTTPWithShutdownFn hung waiting for shutdown after serve error")
	}
}

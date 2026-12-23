package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/config"
	"github.com/inngest/inngest/pkg/event"
	"github.com/inngest/inngest/pkg/logger"
	"github.com/stretchr/testify/require"
)

func reserveFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	require.NoError(t, ln.Close())
	return port
}

func waitForAPIReady(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get("http://" + addr + HealthPath)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("API server at %s did not become ready", addr)
}

func TestAPIShutdownCancelsStreamingRequest(t *testing.T) {
	port := reserveFreePort(t)
	cfg := config.Config{}
	cfg.EventAPI.Addr = "127.0.0.1"
	cfg.EventAPI.Port = port

	r, err := NewAPI(Options{
		Config: cfg,
		Logger: logger.StdlibLogger(context.Background()),
	})
	require.NoError(t, err)
	a := r.(*API)

	streamStarted := make(chan struct{})
	streamCanceled := make(chan struct{})
	a.Get("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(streamStarted)
		<-r.Context().Done()
		close(streamCanceled)
	})

	runCtx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() {
		startErr <- a.Start(runCtx)
	}()

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	waitForAPIReady(t, addr)

	// Keep the streaming response open until the server closes it so a client
	// disconnect cannot mask missing BaseContext cancellation.
	reqDone := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/stream")
		if err != nil {
			reqDone <- err
			return
		}
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
		reqDone <- err
	}()

	select {
	case <-streamStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("streaming request did not start")
	}

	// Verify the stream is still open before cancel() is called.
	select {
	case <-streamCanceled:
		t.Fatal("stream handler cancelled before server shutdown")
	case <-time.After(50 * time.Millisecond):
	}

	cancel()

	select {
	case <-streamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("streaming request context was not cancelled on server shutdown")
	}

	select {
	case err := <-startErr:
		require.True(t, err == nil || errors.Is(err, context.Canceled), "unexpected Start error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return promptly after cancel")
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()
	require.NoError(t, a.Stop(stopCtx))

	select {
	case err := <-reqDone:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("streaming client did not finish after server shutdown")
	}
}

func TestAPIShutdownForcesCloseOnStuckHandler(t *testing.T) {
	port := reserveFreePort(t)
	cfg := config.Config{}
	cfg.EventAPI.Addr = "127.0.0.1"
	cfg.EventAPI.Port = port

	r, err := NewAPI(Options{
		Config: cfg,
		Logger: logger.StdlibLogger(context.Background()),
	})
	require.NoError(t, err)
	a := r.(*API)

	handlerStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	t.Cleanup(func() { close(releaseHandler) })
	a.Get("/stuck", func(w http.ResponseWriter, r *http.Request) {
		close(handlerStarted)
		<-releaseHandler
	})

	runCtx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() {
		startErr <- a.Start(runCtx)
	}()

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	waitForAPIReady(t, addr)

	reqDone := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/stuck")
		if err == nil {
			_ = resp.Body.Close()
		}
		reqDone <- err
	}()

	select {
	case <-handlerStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("stuck handler did not start")
	}

	cancel()

	select {
	case err := <-startErr:
		require.True(t, err == nil || errors.Is(err, context.Canceled), "unexpected Start error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return after cancel")
	}

	// Stop respects the caller's graceful context deadline, then forces Close()
	// so stuck connections terminate instead of remaining open.
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer stopCancel()

	start := time.Now()
	require.NoError(t, a.Stop(stopCtx))
	require.Less(t, time.Since(start), 1500*time.Millisecond)

	// Verify the blocked client request ended BEFORE releasing the handler,
	// proving srv.Close() actively tore down the connection.
	select {
	case err := <-reqDone:
		require.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("blocked client request stayed open after Stop forced close")
	}
}

func TestReceiveEventCanceledMidBatchDoesNotReturn200(t *testing.T) {
	reqCtx, cancelReq := context.WithCancel(context.Background())

	handled := 0
	r, err := NewAPI(Options{
		Config: config.Config{},
		Logger: logger.StdlibLogger(context.Background()),
		EventHandler: func(ctx context.Context, evt *event.Event, seed *event.SeededID) (string, error) {
			handled++
			if handled == 1 {
				// Simulate graceful shutdown canceling the request context after
				// the first event succeeds, while ParseStream still has more
				// events queued in the batch.
				cancelReq()
			}
			return fmt.Sprintf("evt-%d", handled), nil
		},
	})
	require.NoError(t, err)

	body := `[{"name":"test/one","data":{}},{"name":"test/two","data":{}},{"name":"test/three","data":{}}]`
	req := httptest.NewRequest(http.MethodPost, "/e/test-key", strings.NewReader(body)).WithContext(reqCtx)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	require.Equal(t, http.StatusServiceUnavailable, rec.Code, "mid-batch cancellation must not return HTTP 200")
	var resp struct {
		Status int    `json:"status"`
		Error  string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, http.StatusServiceUnavailable, resp.Status)
	require.NotEmpty(t, resp.Error)
}

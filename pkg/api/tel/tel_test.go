package tel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/inngest/version"
	"github.com/stretchr/testify/require"
)

func enableTelemetry(t *testing.T) {
	t.Helper()
	original := version.Version
	version.Version = "test"
	t.Cleanup(func() {
		version.Version = original
	})
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("CI", "")
}

func TestSendAndWait(t *testing.T) {
	enableTelemetry(t)
	var received atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		received.Add(1)
		_, _ = w.Write([]byte(`{"ids":["1"],"status":200}`))
	}))
	defer server.Close()
	t.Setenv("INNGEST_EVENT_API_BASE_URL", server.URL)
	evt := NewMetadata(t.Context()).Event("cli/test")

	SendAndWait(t.Context(), evt)
	require.EqualValues(t, 1, received.Load())

	t.Setenv("DO_NOT_TRACK", "1")
	SendAndWait(t.Context(), evt)
	t.Setenv("DO_NOT_TRACK", "")
	t.Setenv("CI", "true")
	SendAndWait(t.Context(), evt)
	require.EqualValues(t, 1, received.Load())
}

func TestSendAndWaitStopsAtDeadline(t *testing.T) {
	enableTelemetry(t)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer server.Close()
	defer close(release)
	t.Setenv("INNGEST_EVENT_API_BASE_URL", server.URL)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	SendAndWait(ctx, NewMetadata(ctx).Event("cli/test"))
	require.Less(t, time.Since(start), 2*time.Second)
}

func TestClientIgnoresDevMode(t *testing.T) {
	t.Setenv("INNGEST_DEV", "1")
	dev, ok := client.(interface{ IsDev() bool })
	require.True(t, ok)
	require.False(t, dev.IsDev())
}

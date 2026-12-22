package listener

import (
	"context"
	"errors"
	"testing"
	"time"

	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestSanitizeLogValue(t *testing.T) {
	require.Equal(t, "plain-value", sanitizeLogValue("plain-value"))
	require.Equal(t, "line1line2", sanitizeLogValue("line1\nline2"))
	require.Equal(t, "line1line2line3", sanitizeLogValue("line1\r\nline2\rline3"))
	require.Equal(t, "", sanitizeLogValue("\r\n\n\r"))
}

func TestMonotonicMetadataTimestampPerRunSpan(t *testing.T) {
	l := &listener{}
	runA := ulid.Make()
	runB := ulid.Make()
	base := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	// Another run 5ms ahead must not prevent runA's same-microsecond emissions
	// from being strictly ordered.
	_ = l.monotonicMetadataTimestamp(runB, "span-b", base.Add(5*time.Millisecond))

	t1 := l.monotonicMetadataTimestamp(runA, "span-a", base)
	t2 := l.monotonicMetadataTimestamp(runA, "span-a", base)
	require.True(t, t2.After(t1), "expected %v > %v", t2, t1)
	require.Equal(t, time.Microsecond, t2.Sub(t1))

	// Intentionally backdated (>1ms behind same run/span) is preserved as-is.
	old := base.Add(-10 * time.Millisecond)
	require.Equal(t, old, l.monotonicMetadataTimestamp(runA, "span-a", old))
}

type errCloseInserter struct {
	closeErr error
}

func (e errCloseInserter) InsertSpans(context.Context, []tracingv3.Span) error              { return nil }
func (e errCloseInserter) InsertEvents(context.Context, []tracingv3.Event) error            { return nil }
func (e errCloseInserter) InsertRunMetadata(context.Context, []tracingv3.RunMetadata) error { return nil }
func (e errCloseInserter) Close() error                                                     { return e.closeErr }

func TestBatchingSinkClosePrefersCloseErrOverExpiredCtx(t *testing.T) {
	wantErr := errors.New("inserter close failure")
	sink := NewBatchingSink(errCloseInserter{closeErr: wantErr})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// Run multiple times to ensure select randomness cannot return context.Canceled.
	for range 20 {
		err := sink.Close(ctx)
		require.ErrorIs(t, err, wantErr)
	}
}

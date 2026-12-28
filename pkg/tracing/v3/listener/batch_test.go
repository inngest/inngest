package listener

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/logger"
	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

var (
	errTransient = errors.New("transient flush error")
	errDisabled  = errors.New("backend permanently disabled")
)

type testClassifier struct{}

func (testClassifier) IsRetryableFlushError(err error) bool {
	return errors.Is(err, errTransient)
}

func (testClassifier) IsDisabledFlushError(err error) bool {
	return errors.Is(err, errDisabled)
}

func testEvent(id, name string) tracingv3.Event {
	now := time.Now().UTC().Truncate(time.Millisecond)
	return tracingv3.Event{
		AccountID:  uuid.New(),
		EnvID:      uuid.New(),
		InternalID: ulid.Make(),
		ReceivedAt: now,
		Source:     "test",
		EventID:    id,
		EventName:  name,
		EventTS:    now,
		EventData:  json.RawMessage(`{}`),
		EventMeta:  json.RawMessage(`{}`),
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func logCtx(t *testing.T) (context.Context, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	l := logger.FromSlog(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})), slog.LevelDebug)
	return logger.WithStdlib(t.Context(), l), buf
}

func fastRetry(o batcherOpts) batcherOpts {
	o.classifier = testClassifier{}
	o.retryBaseDelay = 5 * time.Millisecond
	o.retryMaxDelay = 20 * time.Millisecond
	return o
}

func TestBatcherStopsFlushingOnceDisabled(t *testing.T) {
	var attempts atomic.Int64
	flush := func(context.Context, []tracingv3.Event) error {
		attempts.Add(1)
		return errDisabled
	}

	ctx, logs := logCtx(t)
	ch := make(chan tracingv3.Event, 100)
	b := newBatcher("events", ch, flush, batcherOpts{
		maxSize:       1,
		flushInterval: 10 * time.Millisecond,
		classifier:    testClassifier{},
		disabled:      &disabledState{backend: "clickhouse"},
	})

	done := make(chan struct{})
	go func() {
		b.run(ctx)
		close(done)
	}()
	t.Cleanup(b.stop)

	ch <- testEvent("1", "a")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("batcher kept running after backend reported disabled")
	}

	require.Equal(t, int64(1), attempts.Load())
	require.True(t, b.opts.disabled.disabled())
	require.Contains(t, logs.String(), "clickhouse dual-write permanently disabled")

	ch <- testEvent("2", "b")
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, int64(1), attempts.Load())
}

func TestDisabledStateSharedAcrossBatchersLogsOnce(t *testing.T) {
	shared := &disabledState{backend: "test"}
	var attempts atomic.Int64

	discoverer := make(chan tracingv3.Event, 10)
	bystander := make(chan tracingv3.RunMetadata, 10)

	b1 := newBatcher("events", discoverer, func(context.Context, []tracingv3.Event) error {
		attempts.Add(1)
		return errDisabled
	}, batcherOpts{maxSize: 1, flushInterval: 10 * time.Millisecond, disabled: shared, classifier: testClassifier{}})
	b2 := newBatcher("run_metadata", bystander, func(context.Context, []tracingv3.RunMetadata) error {
		attempts.Add(1)
		return errDisabled
	}, batcherOpts{maxSize: 1, flushInterval: 10 * time.Millisecond, disabled: shared, classifier: testClassifier{}})

	done1, done2 := make(chan struct{}), make(chan struct{})
	go func() { b1.run(context.Background()); close(done1) }()
	go func() { b2.run(context.Background()); close(done2) }()
	t.Cleanup(func() { b1.stop(); b2.stop() })

	discoverer <- testEvent("1", "a")

	for _, done := range []chan struct{}{done1, done2} {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("batcher kept running after shared disabled state was set")
		}
	}

	require.Equal(t, int64(1), attempts.Load())
	logged := 0
	shared.once.Do(func() { logged++ })
	require.Equal(t, 0, logged, "the warning must already have been logged exactly once")
}

func TestBatcherDropsNonRetryableFlushFailure(t *testing.T) {
	ctx, logs := logCtx(t)
	var calls atomic.Int64
	flush := func(context.Context, []tracingv3.Event) error {
		calls.Add(1)
		return errors.New("permanent schema error")
	}
	ch := make(chan tracingv3.Event, 10)
	b := newBatcher("events", ch, flush, fastRetry(batcherOpts{maxSize: 1, flushInterval: time.Hour}))
	done := make(chan struct{})
	go func() { b.run(ctx); close(done) }()

	ch <- testEvent("1", "a")
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "dualwrite: dropping batch after flush failure")
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(1), calls.Load(), "no retry")

	b.stop()
	<-done
	require.Equal(t, int64(1), calls.Load(), "dropped batch isn't flushed again on stop")
}

func TestBatcherGivesUpAfterMaxAttempts(t *testing.T) {
	ctx, logs := logCtx(t)
	var calls atomic.Int64
	flush := func(context.Context, []tracingv3.Event) error {
		calls.Add(1)
		return errTransient
	}
	ch := make(chan tracingv3.Event, 10)
	b := newBatcher("events", ch, flush, fastRetry(batcherOpts{maxSize: 1, flushInterval: time.Hour, maxAttempts: 3}))
	go b.run(ctx)
	defer b.stop()

	ch <- testEvent("1", "a")
	require.Eventually(t, func() bool {
		return strings.Contains(logs.String(), "dualwrite: dropping batch after flush failure")
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, int64(3), calls.Load())
}

func TestBatcherStopDuringBackoffKeepsBatchForFinalFlush(t *testing.T) {
	var calls atomic.Int64
	var flushed atomic.Int64
	firstFailed := make(chan struct{})
	flush := func(_ context.Context, items []tracingv3.Event) error {
		if calls.Add(1) == 1 {
			close(firstFailed)
			return errTransient
		}
		flushed.Add(int64(len(items)))
		return nil
	}
	ch := make(chan tracingv3.Event, 10)
	b := newBatcher("events", ch, flush, batcherOpts{
		maxSize: 1, flushInterval: time.Hour,
		classifier:     testClassifier{},
		retryBaseDelay: time.Hour, retryMaxDelay: time.Hour,
	})
	done := make(chan struct{})
	go func() { b.run(t.Context()); close(done) }()

	ch <- testEvent("1", "a")
	<-firstFailed
	b.stop()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("batcher did not exit after stop during backoff")
	}
	require.Equal(t, int64(2), calls.Load())
	require.Equal(t, int64(1), flushed.Load())
}

func TestBatcherFinalFlushIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flush func(ctx context.Context, _ []tracingv3.Event) error
	}{
		{"always conflicts", func(context.Context, []tracingv3.Event) error { return errTransient }},
		{"hangs until ctx ends", func(ctx context.Context, _ []tracingv3.Event) error {
			<-ctx.Done()
			return ctx.Err()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := make(chan tracingv3.Event, 10)
			b := newBatcher("events", ch, tc.flush, batcherOpts{
				maxSize: 100, flushInterval: time.Hour,
				classifier:       testClassifier{},
				maxAttempts:      1000,
				retryBaseDelay:   10 * time.Millisecond,
				retryMaxDelay:    10 * time.Millisecond,
				finalFlushBudget: 200 * time.Millisecond,
			})
			ch <- testEvent("1", "a")
			b.stop()

			start := time.Now()
			done := make(chan struct{})
			go func() { b.run(t.Context()); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("final flush hung shutdown")
			}
			require.Less(t, time.Since(start), 2*time.Second)
		})
	}
}

func TestBatcherRetriesOnlyUncommittedPart(t *testing.T) {
	for _, stopDuringBackoff := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop during backoff %v", stopDuringBackoff), func(t *testing.T) {
			var flushes, retries atomic.Int64
			failed := make(chan struct{})
			retried := make(chan struct{})
			retry := func(context.Context) error {
				if retries.Add(1) == 1 && !stopDuringBackoff {
					return errTransient
				}
				close(retried)
				return nil
			}
			flush := func(context.Context, []tracingv3.Event) error {
				if flushes.Add(1) == 1 {
					close(failed)
					return &tracingv3.PartialFlushError{Err: errTransient, Retry: retry}
				}
				return nil
			}
			opts := fastRetry(batcherOpts{maxSize: 1, flushInterval: time.Hour})
			if stopDuringBackoff {
				opts.retryBaseDelay, opts.retryMaxDelay = time.Hour, time.Hour
			}
			ch := make(chan tracingv3.Event, 10)
			b := newBatcher("run_trace_spans", ch, flush, opts)
			done := make(chan struct{})
			go func() { b.run(t.Context()); close(done) }()

			ch <- testEvent("1", "a")
			<-failed
			if stopDuringBackoff {
				b.stop()
			}
			select {
			case <-retried:
			case <-time.After(5 * time.Second):
				t.Fatal("retry never ran")
			}
			if !stopDuringBackoff {
				b.stop()
			}
			<-done
			require.Equal(t, int64(1), flushes.Load())
			want := int64(2)
			if stopDuringBackoff {
				want = 1
			}
			require.Equal(t, want, retries.Load())
		})
	}
}

func TestBatcherKeepsResumeInterruptedAgain(t *testing.T) {
	for i := range 20 {
		var flushes, retries atomic.Int64
		var succeeded atomic.Bool
		failed := make(chan struct{})
		retry := func(context.Context) error {
			if retries.Add(1) == 1 {
				return errTransient
			}
			succeeded.Store(true)
			return nil
		}
		var got []string
		flush := func(_ context.Context, items []tracingv3.Event) error {
			if flushes.Add(1) == 1 {
				close(failed)
				return &tracingv3.PartialFlushError{Err: errTransient, Retry: retry}
			}
			for _, it := range items {
				got = append(got, it.EventName)
			}
			return nil
		}
		opts := batcherOpts{
			maxSize: 1, flushInterval: time.Hour,
			classifier:     testClassifier{},
			retryBaseDelay: 100 * time.Millisecond, retryMaxDelay: 100 * time.Millisecond,
		}
		ch := make(chan tracingv3.Event, 10)
		b := newBatcher("run_trace_spans", ch, flush, opts)
		done := make(chan struct{})
		go func() { b.run(t.Context()); close(done) }()

		ch <- testEvent("1", "a")
		<-failed
		ch <- testEvent("2", "b")
		b.stop()
		<-done
		require.True(t, succeeded.Load(), "run %d: the uncommitted part was dropped", i)
		require.Equal(t, []string{"b"}, got, "run %d", i)
	}
}

type classifyingMemInserter struct {
	memInserter
	testClassifier
	failCount atomic.Int64
}

func (c *classifyingMemInserter) InsertEvents(ctx context.Context, events []tracingv3.Event) error {
	if c.failCount.Add(-1) >= 0 {
		return errTransient
	}
	return c.memInserter.InsertEvents(ctx, events)
}

func TestBatchingSinkAutoWiresInserterClassifier(t *testing.T) {
	ins := &classifyingMemInserter{}
	ins.failCount.Store(2)

	sink := NewBatchingSink(
		ins,
		WithBatchMaxSize(1),
		WithBatchInterval(time.Hour),
		WithRetryBounds(4, 5*time.Millisecond, 10*time.Millisecond),
	)
	t.Cleanup(func() { _ = sink.Close(context.Background()) })

	sink.SendEvent(context.Background(), testEvent("1", "auto-retried"))

	require.Eventually(t, func() bool {
		_, events, _ := ins.snapshot()
		return len(events) == 1 && events[0].EventName == "auto-retried"
	}, 2*time.Second, 10*time.Millisecond)
}

type closeCountingInserter struct {
	memInserter
	closeCalls atomic.Int64
	closeErr   error
}

func (c *closeCountingInserter) Close() error {
	c.closeCalls.Add(1)
	return c.closeErr
}

func TestBatchingSinkCloseIdempotentAndConcurrent(t *testing.T) {
	wantErr := errors.New("close failed")
	ins := &closeCountingInserter{closeErr: wantErr}
	sink := NewBatchingSink(ins, WithBatchInterval(time.Hour))

	const callers = 8
	errs := make([]error, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = sink.Close(context.Background())
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		require.ErrorIs(t, err, wantErr, "caller %d", i)
	}
	// A subsequent Close after completion must also be safe and return the same error.
	require.ErrorIs(t, sink.Close(context.Background()), wantErr)
	require.Equal(t, int64(1), ins.closeCalls.Load(), "underlying inserter Close must run once")
}

func TestListenerMonotonicMetadataTimestamp(t *testing.T) {
	l := &listener{}
	runID := ulid.Make()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	t1 := l.monotonicMetadataTimestamp(runID, "span-1", base)
	t2 := l.monotonicMetadataTimestamp(runID, "span-1", base)
	t3 := l.monotonicMetadataTimestamp(runID, "span-1", base.Add(200*time.Nanosecond))
	require.True(t, t2.After(t1), "t2=%v should be after t1=%v", t2, t1)
	require.True(t, t3.After(t2), "t3=%v should be after t2=%v", t3, t2)
	require.Equal(t, time.Microsecond, t2.Sub(t1))
	require.Equal(t, time.Microsecond, t3.Sub(t2))

	// Intentionally backdated timestamp (>1ms earlier) is preserved untouched.
	old := base.Add(-5 * time.Second)
	require.Equal(t, old, l.monotonicMetadataTimestamp(runID, "span-1", old))
}

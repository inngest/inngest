package listener

import (
	"context"
	"sync"
	"sync/atomic"

	tracingv3 "github.com/inngest/inngest/pkg/tracing/v3"
)

// BatchingSink buffers each entity type on its own bounded channel, drained
// by a background batcher (batch.go) that flushes through an Inserter. Sends
// never block: a full channel drops the entity and counts it.
type BatchingSink struct {
	spans    chan tracingv3.Span
	events   chan tracingv3.Event
	metadata chan tracingv3.RunMetadata

	droppedSpans    atomic.Int64
	droppedEvents   atomic.Int64
	droppedMetadata atomic.Int64

	ins      tracingv3.Inserter
	batchers []interface{ stop() }
	wg       sync.WaitGroup

	closeOnce sync.Once
	closeDone chan struct{}
	closeErr  error
}

// NewBatchingSink returns a BatchingSink flushing through ins, with its
// batcher goroutines already running. They run until Close.
//
// If ins implements tracingv3.FlushErrorClassifier (and no explicit
// WithErrorClassifier option was passed), the batchers automatically use it to
// classify retryable and terminal-disabled flush failures.
func NewBatchingSink(ins tracingv3.Inserter, opts ...Option) *BatchingSink {
	o := defaultSetupOpts()
	for _, apply := range opts {
		if apply != nil {
			apply(&o)
		}
	}
	classifier := o.classifier
	if classifier == nil {
		if c, ok := ins.(tracingv3.FlushErrorClassifier); ok {
			classifier = c
		}
	}

	s := newBatchingSinkChannels(o.spansCap, o.eventsCap, o.metadataCap)
	s.ins = ins

	// One shared disabledState across every batcher, so a backend's terminal
	// disabled state stops the whole dual-write path and is logged once rather
	// than once per entity.
	bopts := batcherOpts{
		maxSize:        o.batchMaxSize,
		flushInterval:  o.batchInterval,
		disabled:       &disabledState{backend: o.backendName},
		classifier:     classifier,
		maxAttempts:    o.maxAttempts,
		retryBaseDelay: o.retryBaseDelay,
		retryMaxDelay:  o.retryMaxDelay,
	}
	startBatcher(s, newBatcher("run_trace_spans", s.spans, ins.InsertSpans, bopts))
	startBatcher(s, newBatcher("events", s.events, ins.InsertEvents, bopts))
	startBatcher(s, newBatcher("run_metadata", s.metadata, ins.InsertRunMetadata, bopts))
	return s
}

// newBatchingSinkChannels returns a BatchingSink with its channels but no
// batchers, so tests can observe buffering and drops directly.
func newBatchingSinkChannels(spansCap, eventsCap, metadataCap int) *BatchingSink {
	return &BatchingSink{
		spans:     make(chan tracingv3.Span, spansCap),
		events:    make(chan tracingv3.Event, eventsCap),
		metadata:  make(chan tracingv3.RunMetadata, metadataCap),
		closeDone: make(chan struct{}),
	}
}

// startBatcher runs b on its own goroutine until Close, registering it for
// Close.
func startBatcher[T any](s *BatchingSink, b *batcher[T]) {
	s.batchers = append(s.batchers, b)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		b.run(context.Background())
	}()
}

func (s *BatchingSink) SendSpan(_ context.Context, sp tracingv3.Span) {
	select {
	case s.spans <- sp:
	default:
		s.droppedSpans.Add(1)
	}
}

func (s *BatchingSink) SendEvent(_ context.Context, e tracingv3.Event) {
	select {
	case s.events <- e:
	default:
		s.droppedEvents.Add(1)
	}
}

func (s *BatchingSink) SendRunMetadata(_ context.Context, m tracingv3.RunMetadata) {
	select {
	case s.metadata <- m:
	default:
		s.droppedMetadata.Add(1)
	}
}

// Dropped returns how many entities of each type were dropped because their
// channel was full.
func (s *BatchingSink) Dropped() (spans, events, metadata int64) {
	return s.droppedSpans.Load(), s.droppedEvents.Load(), s.droppedMetadata.Load()
}

// Close stops every batcher, waits (bounded by ctx) for them to drain and
// flush, then closes the Inserter if it implements interface{ Close() error }.
//
// Safe to call repeatedly or concurrently: shutdown runs once, and every caller
// receives the same result (or ctx.Err() if a concurrent caller's context
// expires before shutdown finishes).
//
// If ctx expires before every batcher has drained, Close does not wait
// forever: it closes the Inserter anyway so a wedged backend call is unblocked
// rather than leaking permanently.
func (s *BatchingSink) Close(ctx context.Context) error {
	s.closeOnce.Do(func() {
		defer close(s.closeDone)

		for _, b := range s.batchers {
			b.stop()
		}

		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-ctx.Done():
		}

		if c, ok := s.ins.(interface{ Close() error }); ok {
			s.closeErr = c.Close()
		}
	})

	// Prefer closeErr if shutdown already finished, even if ctx also expired
	// during the drain (Go's multi-case select would otherwise pick randomly).
	select {
	case <-s.closeDone:
		return s.closeErr
	default:
	}

	select {
	case <-s.closeDone:
		return s.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

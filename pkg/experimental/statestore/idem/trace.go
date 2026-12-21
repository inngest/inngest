package idem

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/oklog/ulid/v2"
)

// TraceEventKind identifies a protocol step emitted directly by idem Apply
// operations for TLA+ conformance tracing (`IdemColocation.tla`).
type TraceEventKind uint8

const (
	TraceClaimCreated TraceEventKind = iota + 1
	TraceClaimHit
	TraceTombstone
	TraceReleaseClaim
	TraceSweepExpired
	TraceColocatedClaimAndCreate
	TraceExternalClaimWithOutbox
	TraceExternalResolve
)

// TraceEvent captures the protocol transition executed by an idem operation.
type TraceEvent struct {
	Kind            TraceEventKind
	Key             Key
	RunID           ulid.ULID
	Status          ClaimStatus
	ExpiresAtMS     int64
	OrigExpiresAtMS int64
	PartitionSeq    partition.PartitionSeq
	OpID            partition.PartitionSeq
	DestPartID      partition.PartitionID
	Outcome         outbox.Outcome
	Created         bool
	Tombstoned      bool
	Released        bool
	RetiredThrough  partition.PartitionSeq
}

// TraceSink receives code-emitted idem protocol events. Production callers omit
// a sink for zero overhead.
type TraceSink interface {
	RecordIdemEvent(ev TraceEvent)
}

// TraceSinkFunc adapts a function to TraceSink.
type TraceSinkFunc func(ev TraceEvent)

// RecordIdemEvent invokes f(ev).
func (f TraceSinkFunc) RecordIdemEvent(ev TraceEvent) {
	if f != nil {
		f(ev)
	}
}

type tracedBatchWriter struct {
	inner outbox.BatchWriter
	sink  TraceSink
}

func (t *tracedBatchWriter) Set(logicalKey, value []byte) error {
	return t.inner.Set(logicalKey, value)
}

func (t *tracedBatchWriter) Delete(logicalKey []byte) error {
	return t.inner.Delete(logicalKey)
}

func (t *tracedBatchWriter) DeleteRange(startLogical, endLogical []byte) error {
	return t.inner.DeleteRange(startLogical, endLogical)
}

type batchWriterUnwrapper interface {
	UnwrapBatchWriter() outbox.BatchWriter
}

func (t *tracedBatchWriter) UnwrapBatchWriter() outbox.BatchWriter {
	return t.inner
}

// WithTraceSink wraps w so idem Apply helpers emit TraceEvents to sink after
// recording their storage mutations. Passing a nil sink returns w unchanged.
func WithTraceSink(w outbox.BatchWriter, sink TraceSink) outbox.BatchWriter {
	if w == nil || sink == nil {
		return w
	}
	return &tracedBatchWriter{inner: w, sink: sink}
}

func emitTrace(w outbox.BatchWriter, ev TraceEvent) {
	for w != nil {
		switch tw := w.(type) {
		case *tracedBatchWriter:
			if tw.sink != nil {
				evCopy := ev
				if len(evCopy.Outcome.Meta) > 0 {
					mc := make([]byte, len(evCopy.Outcome.Meta))
					copy(mc, evCopy.Outcome.Meta)
					evCopy.Outcome.Meta = mc
				}
				tw.sink.RecordIdemEvent(evCopy)
			}
			w = tw.inner
		case batchWriterUnwrapper:
			w = tw.UnwrapBatchWriter()
		default:
			return
		}
	}
}

func unwrapBatchWriter(w outbox.BatchWriter) outbox.BatchWriter {
	for w != nil {
		switch tw := w.(type) {
		case *outbox.Overlay:
			return tw
		case *tracedBatchWriter:
			w = tw.inner
		case batchWriterUnwrapper:
			w = tw.UnwrapBatchWriter()
		default:
			return w
		}
	}
	return w
}

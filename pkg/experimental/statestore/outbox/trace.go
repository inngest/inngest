package outbox

import "github.com/inngest/inngest/pkg/experimental/statestore/partition"

// TraceEventKind identifies a protocol step emitted directly by outbox Apply
// operations for TLA+ conformance tracing (OutboxOutcome.tla).
type TraceEventKind uint8

const (
	TraceStageIntent TraceEventKind = iota + 1
	TraceImplicitCommit
	TraceResolution
	TraceAbortPending
	TraceDeliveryFresh
	TraceDeliveryCached
	TraceDeliveryAlreadyRetired
	TraceRetire
)

// TraceEvent captures the protocol transition executed by an outbox operation,
// including the operation identity (OpID) and local partition sequence number
// (PartSeq) when supplied to the operation.
type TraceEvent struct {
	Kind           TraceEventKind
	Key            OpKey
	OpID           partition.PartitionSeq
	PartSeq        partition.PartitionSeq
	DestPartID     partition.PartitionID
	AnchorKey      []byte
	Outcome        Outcome
	Aborted        bool
	RetiredThrough partition.PartitionSeq
}

// TraceSink receives code-emitted outbox protocol events. Production callers
// omit a sink for zero overhead.
type TraceSink interface {
	RecordOutboxEvent(ev TraceEvent)
}

// TraceSinkFunc adapts a function to TraceSink.
type TraceSinkFunc func(ev TraceEvent)

// RecordOutboxEvent invokes f(ev).
func (f TraceSinkFunc) RecordOutboxEvent(ev TraceEvent) {
	if f != nil {
		f(ev)
	}
}

type tracedBatchWriter struct {
	inner BatchWriter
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

// WithTraceSink wraps w so outbox Apply helpers emit TraceEvents to sink after
// recording their storage mutations. Passing a nil sink returns w unchanged.
func WithTraceSink(w BatchWriter, sink TraceSink) BatchWriter {
	if w == nil || sink == nil {
		return w
	}
	return &tracedBatchWriter{inner: w, sink: sink}
}

func cloneTraceEvent(ev TraceEvent) TraceEvent {
	if len(ev.AnchorKey) > 0 {
		ac := make([]byte, len(ev.AnchorKey))
		copy(ac, ev.AnchorKey)
		ev.AnchorKey = ac
	}
	if len(ev.Outcome.Meta) > 0 {
		mc := make([]byte, len(ev.Outcome.Meta))
		copy(mc, ev.Outcome.Meta)
		ev.Outcome.Meta = mc
	}
	return ev
}

type batchWriterUnwrapper interface {
	UnwrapBatchWriter() BatchWriter
}

func (t *tracedBatchWriter) UnwrapBatchWriter() BatchWriter {
	return t.inner
}

func emitTrace(w BatchWriter, ev TraceEvent) {
	for w != nil {
		switch tw := w.(type) {
		case *Overlay:
			tw.bufferTrace(cloneTraceEvent(ev))
			return
		case *tracedBatchWriter:
			if tw.sink != nil {
				tw.sink.RecordOutboxEvent(cloneTraceEvent(ev))
			}
			w = tw.inner
		case batchWriterUnwrapper:
			w = tw.UnwrapBatchWriter()
		default:
			return
		}
	}
}

func unwrapBatchWriter(w BatchWriter) BatchWriter {
	for w != nil {
		switch tw := w.(type) {
		case *Overlay:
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

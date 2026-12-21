package outbox

import "github.com/inngest/inngest/pkg/experimental/statestore/partition"

// TraceEventKind identifies a protocol step emitted directly by outbox Apply
// operations for TLA+ conformance tracing (OutboxOutcome.tla).
type TraceEventKind uint8

const (
	TraceStageIntent TraceEventKind = iota + 1
	TraceImplicitCommit
	TraceGuardCleared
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

type tracedTxn struct {
	inner Txn
	sink  TraceSink
}

func (t *tracedTxn) Get(logicalKey []byte) ([]byte, bool, error) {
	return t.inner.Get(logicalKey)
}

func (t *tracedTxn) ScanPrefix(prefix []byte, fn func(key, val []byte) error) error {
	return t.inner.ScanPrefix(prefix, fn)
}

func (t *tracedTxn) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	return t.inner.ScanRange(start, end, fn)
}

func (t *tracedTxn) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	return t.inner.ScanKeys(start, end, fn)
}

func (t *tracedTxn) Set(logicalKey, value []byte) error {
	return t.inner.Set(logicalKey, value)
}

func (t *tracedTxn) Delete(logicalKey []byte) error {
	return t.inner.Delete(logicalKey)
}

func (t *tracedTxn) DeleteRange(startLogical, endLogical []byte) error {
	return t.inner.DeleteRange(startLogical, endLogical)
}

func (t *tracedTxn) UnwrapBatchWriter() BatchWriter {
	return t.inner
}

func (t *tracedTxn) UnwrapTxn() Txn {
	return t.inner
}

// WithTraceSink wraps tx so outbox Apply helpers emit TraceEvents to sink
// after recording their storage mutations. Passing a nil sink returns tx
// unchanged. Composes cleanly with idem.WithTraceSink in any nesting order.
func WithTraceSink(tx Txn, sink TraceSink) Txn {
	if tx == nil || sink == nil {
		return tx
	}
	return &tracedTxn{inner: tx, sink: sink}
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

func emitTrace(w BatchWriter, ev TraceEvent) {
	evCopy := cloneTraceEvent(ev)
	var above []TraceSink
	for cur := w; cur != nil; {
		switch tw := cur.(type) {
		case *Overlay:
			ov := tw
			aboveCopy := above
			ov.DeferOnFlush(func() {
				for _, s := range aboveCopy {
					s.RecordOutboxEvent(cloneTraceEvent(evCopy))
				}
				emitTrace(ov.dst, evCopy)
			})
			return
		case *tracedTxn:
			if tw.sink != nil {
				above = append(above, tw.sink)
			}
			cur = tw.inner
		case *multiBatchWriter:
			for _, s := range above {
				s.RecordOutboxEvent(cloneTraceEvent(evCopy))
			}
			for _, child := range tw.writers {
				emitTrace(child, evCopy)
			}
			return
		case batchWriterUnwrapper:
			cur = tw.UnwrapBatchWriter()
		default:
			cur = nil
		}
	}
	for _, s := range above {
		s.RecordOutboxEvent(cloneTraceEvent(evCopy))
	}
}

// MultiBatchChildren returns the child BatchWriters of w if w is a
// MultiBatchWriter, or nil otherwise. Used by sibling trace wrappers (such as
// package idem) to forward deferred traces across MultiBatchWriter fan-out.
func MultiBatchChildren(w BatchWriter) []BatchWriter {
	if mw, ok := w.(*multiBatchWriter); ok {
		return mw.writers
	}
	return nil
}

// OverlayDst returns the underlying flush destination BatchWriter of ov, or
// nil if ov is nil.
func OverlayDst(ov *Overlay) BatchWriter {
	if ov == nil {
		return nil
	}
	return ov.dst
}

func unwrapBatchWriter(w BatchWriter) BatchWriter {
	for w != nil {
		switch tw := w.(type) {
		case *Overlay:
			return tw
		case *tracedTxn:
			w = tw.inner
		case batchWriterUnwrapper:
			w = tw.UnwrapBatchWriter()
		default:
			return w
		}
	}
	return w
}

package idem

import (
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/oklog/ulid/v2"
)

// TraceEventKind identifies a protocol step emitted directly by idem Apply
// operations for TLA+ conformance tracing (IdemColocation.tla).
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

type tracedTxn struct {
	inner outbox.Txn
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

func (t *tracedTxn) UnwrapBatchWriter() outbox.BatchWriter {
	return t.inner
}

func (t *tracedTxn) UnwrapTxn() outbox.Txn {
	return t.inner
}

type batchWriterUnwrapper interface {
	UnwrapBatchWriter() outbox.BatchWriter
}

// WithTraceSink wraps tx so idem Apply helpers emit TraceEvents to sink after
// recording their storage mutations. Passing a nil sink returns tx unchanged.
// Composes cleanly with outbox.WithTraceSink in any nesting order.
func WithTraceSink(tx outbox.Txn, sink TraceSink) outbox.Txn {
	if tx == nil || sink == nil {
		return tx
	}
	return &tracedTxn{inner: tx, sink: sink}
}

func cloneTraceEvent(ev TraceEvent) TraceEvent {
	if len(ev.Outcome.Meta) > 0 {
		mc := make([]byte, len(ev.Outcome.Meta))
		copy(mc, ev.Outcome.Meta)
		ev.Outcome.Meta = mc
	}
	return ev
}

func emitTrace(w outbox.BatchWriter, ev TraceEvent) {
	evCopy := cloneTraceEvent(ev)
	var above []TraceSink
	for cur := w; cur != nil; {
		switch tw := cur.(type) {
		case *outbox.Overlay:
			ov := tw
			aboveCopy := above
			ov.DeferOnFlush(func() {
				for _, s := range aboveCopy {
					s.RecordIdemEvent(cloneTraceEvent(evCopy))
				}
				emitTrace(outbox.OverlayDst(ov), evCopy)
			})
			return
		case *tracedTxn:
			if tw.sink != nil {
				above = append(above, tw.sink)
			}
			cur = tw.inner
		case batchWriterUnwrapper:
			cur = tw.UnwrapBatchWriter()
		default:
			if children := outbox.MultiBatchChildren(cur); len(children) > 0 {
				for _, s := range above {
					s.RecordIdemEvent(cloneTraceEvent(evCopy))
				}
				for _, child := range children {
					emitTrace(child, evCopy)
				}
				return
			}
			cur = nil
		}
	}
	for _, s := range above {
		s.RecordIdemEvent(cloneTraceEvent(evCopy))
	}
}

func unwrapBatchWriter(w outbox.BatchWriter) outbox.BatchWriter {
	for w != nil {
		switch tw := w.(type) {
		case *outbox.Overlay:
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

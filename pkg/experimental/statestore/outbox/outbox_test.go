package outbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/stretchr/testify/require"
)

type testPartition interface {
	Reader() outbox.PartitionReader
	Apply(fn func(w outbox.BatchWriter) error, seq partition.PartitionSeq) error
	Export(ctx context.Context) (pebblepool.PartitionMeta, []pebblepool.Entry, error)
	Close() error
}

type testBackend interface {
	Name() string
	CreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (testPartition, error)
	ImportPartition(ctx context.Context, groupID uint32, partID partition.PartitionID, meta pebblepool.PartitionMeta, entries []pebblepool.Entry) (testPartition, error)
	Close() error
}

type pebbleTestPart struct {
	h *pebblepool.PartitionHandle
}

func (p *pebbleTestPart) Reader() outbox.PartitionReader { return outbox.NewPebbleReader(p.h) }
func (p *pebbleTestPart) Apply(fn func(w outbox.BatchWriter) error, seq partition.PartitionSeq) error {
	return p.h.Apply(func(w *pebblepool.PartitionWriter) error {
		return fn(outbox.NewPebbleWriter(w))
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: uint64(seq)}, uint64(seq))
}
func (p *pebbleTestPart) Export(ctx context.Context) (pebblepool.PartitionMeta, []pebblepool.Entry, error) {
	var entries []pebblepool.Entry
	meta, err := pebblepool.ExportPartition(ctx, p.h, func(lk, val []byte) error {
		kc := append([]byte(nil), lk...)
		vc := append([]byte(nil), val...)
		entries = append(entries, pebblepool.Entry{Key: kc, Value: vc})
		return nil
	})
	return meta, entries, err
}
func (p *pebbleTestPart) Close() error { return p.h.Close() }

type pebbleTestBackend struct {
	pool *pebblepool.Pool
}

func newPebbleTestBackend(t *testing.T) testBackend {
	t.Helper()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	return &pebbleTestBackend{pool: pool}
}

func (b *pebbleTestBackend) Name() string { return "pebble" }
func (b *pebbleTestBackend) CreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (testPartition, error) {
	h, err := b.pool.CreatePartition(ctx, groupID, partID, epoch)
	if err != nil {
		return nil, err
	}
	return &pebbleTestPart{h: h}, nil
}
func (b *pebbleTestBackend) ImportPartition(ctx context.Context, groupID uint32, partID partition.PartitionID, meta pebblepool.PartitionMeta, entries []pebblepool.Entry) (testPartition, error) {
	db := b.pool.DBForGroup(groupID)
	meta.State = pebblepool.StateActive
	meta.OwnershipEpoch++
	if _, err := pebblepool.ImportPartition(ctx, db, groupID, partID, meta, pebblepool.NewSliceEntryIterator(entries)); err != nil {
		return nil, err
	}
	h, err := b.pool.OpenPartition(groupID, partID)
	if err != nil {
		return nil, err
	}
	return &pebbleTestPart{h: h}, nil
}
func (b *pebbleTestBackend) Close() error { return b.pool.Close() }

type memTestPart struct {
	h *pebblepool.MemPartitionHandle
}

func (p *memTestPart) Reader() outbox.PartitionReader { return outbox.NewMemReader(p.h) }
func (p *memTestPart) Apply(fn func(w outbox.BatchWriter) error, seq partition.PartitionSeq) error {
	return p.h.Apply(func(w *pebblepool.MemPartitionWriter) error {
		return fn(outbox.NewMemWriter(w))
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: uint64(seq)}, uint64(seq))
}
func (p *memTestPart) Export(ctx context.Context) (pebblepool.PartitionMeta, []pebblepool.Entry, error) {
	var entries []pebblepool.Entry
	meta, err := pebblepool.ExportMemPartition(ctx, p.h, func(lk, val []byte) error {
		kc := append([]byte(nil), lk...)
		vc := append([]byte(nil), val...)
		entries = append(entries, pebblepool.Entry{Key: kc, Value: vc})
		return nil
	})
	return meta, entries, err
}
func (p *memTestPart) Close() error { return p.h.Close() }

type memTestBackend struct {
	pool *pebblepool.MemPool
}

func newMemTestBackend(t *testing.T) testBackend {
	t.Helper()
	pool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
	require.NoError(t, err)
	return &memTestBackend{pool: pool}
}

func (b *memTestBackend) Name() string { return "mempool" }
func (b *memTestBackend) CreatePartition(ctx context.Context, groupID uint32, partID partition.PartitionID, epoch uint64) (testPartition, error) {
	h, err := b.pool.CreatePartition(ctx, groupID, partID, epoch)
	if err != nil {
		return nil, err
	}
	return &memTestPart{h: h}, nil
}
func (b *memTestBackend) ImportPartition(ctx context.Context, groupID uint32, partID partition.PartitionID, meta pebblepool.PartitionMeta, entries []pebblepool.Entry) (testPartition, error) {
	db := b.pool.DBForGroup(groupID)
	meta.State = pebblepool.StateActive
	meta.OwnershipEpoch++
	if _, err := pebblepool.ImportMemPartition(ctx, db, groupID, partID, meta, pebblepool.NewSliceEntryIterator(entries)); err != nil {
		return nil, err
	}
	h, err := b.pool.OpenPartition(groupID, partID)
	if err != nil {
		return nil, err
	}
	return &memTestPart{h: h}, nil
}
func (b *memTestBackend) Close() error { return b.pool.Close() }

func forEachBackend(t *testing.T, fn func(t *testing.T, b testBackend)) {
	for _, makeBackend := range []func(*testing.T) testBackend{newPebbleTestBackend, newMemTestBackend} {
		b := makeBackend(t)
		t.Run(b.Name(), func(t *testing.T) {
			defer func() { require.NoError(t, b.Close()) }()
			fn(t, b)
		})
	}
}

func TestOutOfOrderResolutionAndPartitionSeqGaps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dst1    partition.PartitionID = 20
			dst2    partition.PartitionID = 30
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()

		r := src.Reader()

		// Stage op 1 -> dst1, non-outbox write at seq 2, op 3 -> dst1, op 4 -> dst2, op 5 -> dst1.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.StageNoopIntent(r, w, srcPart, 1, dst1, 101)
		}, 1))
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return w.Set([]byte{0x02, 's', 't', 'e', 'p'}, []byte("non-outbox"))
		}, 2))
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.StageNoopIntent(r, w, srcPart, 3, dst1, 103)
		}, 3))
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.StageNoopIntent(r, w, srcPart, 4, dst2, 104)
		}, 4))
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.StageNoopIntent(r, w, srcPart, 5, dst1, 105)
		}, 5))

		// Resolve op 3 (dst1) out of order while op 1 is still pending.
		var ack partition.PartitionSeq
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dst1, 3, outbox.Accepted())
			return rErr
		}, 6))
		require.Equal(t, partition.PartitionSeq(0), ack, "AckedThrough must not pass pending op 1")
		sparse, err := outbox.SourceSparseResolved(r, dst1)
		require.NoError(t, err)
		require.Equal(t, []partition.PartitionSeq{3}, sparse)

		// Resolve op 4 (dst2): advances dst2 independently of dst1's pending op 1.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dst2, 4, outbox.Accepted())
			return rErr
		}, 7))
		require.Equal(t, partition.PartitionSeq(4), ack)
		sparse2, err := outbox.SourceSparseResolved(r, dst2)
		require.NoError(t, err)
		require.Empty(t, sparse2)

		// Resolve op 1 (dst1): bridges non-outbox gap seq=2 and coalesces sparse {3},
		// advancing straight to 3 while not passing still-pending op 5.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dst1, 1, outbox.Accepted())
			return rErr
		}, 8))
		require.Equal(t, partition.PartitionSeq(3), ack)
		sparse, err = outbox.SourceSparseResolved(r, dst1)
		require.NoError(t, err)
		require.Empty(t, sparse)

		// Duplicate resolution of already-acked op 1 is idempotent.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dst1, 1, outbox.Accepted())
			return rErr
		}, 8))
		require.Equal(t, partition.PartitionSeq(3), ack)

		// Resolve op 5 (dst1): no pending intents left, jumps to 5 with empty sparse set.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dst1, 5, outbox.Accepted())
			return rErr
		}, 9))
		require.Equal(t, partition.PartitionSeq(5), ack)
		pending, err := outbox.PendingIntents(r, 0)
		require.NoError(t, err)
		require.Empty(t, pending)
		sparse, err = outbox.SourceSparseResolved(r, dst1)
		require.NoError(t, err)
		require.Empty(t, sparse)
	})
}

func TestStageIntentDuplicateAndAnchorGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dstPart partition.PartitionID = 20
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		r := src.Reader()

		// Oversized anchor key (> MaxAnchorKeyBytes) rejected.
		err = src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  make([]byte, outbox.MaxAnchorKeyBytes+1),
			})
		}, 1)
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)

		// Stage valid anchored intent at op 1.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("run-1"),
			})
		}, 1))

		// Duplicate pending intent at same (destPart, opID) rejected.
		err = src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("run-other"),
			})
		}, 2)
		require.ErrorIs(t, err, outbox.ErrDuplicateIntent)

		// Staging a different opID against an already-pending anchor rejected.
		err = src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("run-1"),
			})
		}, 2)
		require.ErrorIs(t, err, outbox.ErrAnchorAlreadyPending)
	})
}

func TestGuardedAbortPendingVsImplicitCommitAndAnchorChecks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dstPart partition.PartitionID = 20
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		r := src.Reader()

		anchor1 := []byte("run-1")
		anchor1DataKey := []byte{0x02, 'r', 'u', 'n', '1'}
		anchor2 := []byte("run-2")
		anchor2DataKey := []byte{0x02, 'r', 'u', 'n', '2'}

		// Stage two anchored intents and one unanchored intent.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			if err := w.Set(anchor1DataKey, []byte("live-run-1")); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor1,
			})
		}, 1))
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			if err := w.Set(anchor2DataKey, []byte("pending-run-2")); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor2,
			})
		}, 2))
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.StageNoopIntent(r, w, srcPart, 3, dstPart, 333)
		}, 3))

		// ApplyResolution rejects OutcomeRejected on an anchored intent with ErrAnchorRequiresAbort.
		err = src.Apply(func(w outbox.BatchWriter) error {
			_, rErr := outbox.ApplyResolution(r, w, dstPart, 2, outbox.Rejected(1))
			return rErr
		}, 4)
		require.ErrorIs(t, err, outbox.ErrAnchorRequiresAbort)

		// ApplyAbortPending rejects OutcomeAccepted with ErrInvalidOutcome,
		// leaving both pending intent and pending-anchor guard intact.
		err = src.Apply(func(w outbox.BatchWriter) error {
			_, _, aErr := outbox.ApplyAbortPending(r, w, dstPart, 2, outbox.Accepted(), nil)
			return aErr
		}, 4)
		require.ErrorIs(t, err, outbox.ErrInvalidOutcome)
		gotOp, ok, err := outbox.HasPendingAnchor(r, anchor2)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, partition.PartitionSeq(2), gotOp)

		// ApplyImplicitCommitResolve rejects OutcomeRejected with ErrInvalidOutcome.
		err = src.Apply(func(w outbox.BatchWriter) error {
			_, _, cErr := outbox.ApplyImplicitCommitResolve(r, w, dstPart, 2, anchor2, outbox.Rejected(1))
			return cErr
		}, 4)
		require.ErrorIs(t, err, outbox.ErrInvalidOutcome)

		// Implicit commit clears pending-anchor guard for anchor1.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyImplicitCommit(w, anchor1)
		}, 4))
		_, ok, err = outbox.HasPendingAnchor(r, anchor1)
		require.NoError(t, err)
		require.False(t, ok)

		// Late racing ApplyAbortPending on anchor1 does not invoke onAbort and
		// preserves anchor1DataKey while still resolving pending op 1.
		abortCalled := false
		var aborted bool
		var retThrough partition.PartitionSeq
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var aErr error
			aborted, retThrough, aErr = outbox.ApplyAbortPending(r, w, dstPart, 1, outbox.Rejected(1), func(bw outbox.BatchWriter) error {
				abortCalled = true
				return bw.Delete(anchor1DataKey)
			})
			return aErr
		}, 5))
		require.False(t, aborted)
		require.False(t, abortCalled)
		require.Equal(t, partition.PartitionSeq(1), retThrough)

		val, exists, err := r.Get(anchor1DataKey)
		require.NoError(t, err)
		require.True(t, exists, "live anchor record must survive late abort after implicit commit")
		require.Equal(t, []byte("live-run-1"), val)

		// Genuine rejection on anchor2 (guard still present and matches op 2):
		// invokes onAbort, deletes anchor2DataKey, clears guard, and resolves op 2 in 1 batch.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var aErr error
			aborted, retThrough, aErr = outbox.ApplyAbortPending(r, w, dstPart, 2, outbox.Rejected(2), func(bw outbox.BatchWriter) error {
				abortCalled = true
				return bw.Delete(anchor2DataKey)
			})
			return aErr
		}, 6))
		require.True(t, aborted)
		require.True(t, abortCalled)
		require.Equal(t, partition.PartitionSeq(2), retThrough)

		_, exists, err = r.Get(anchor2DataKey)
		require.NoError(t, err)
		require.False(t, exists)
		_, ok, err = outbox.HasPendingAnchor(r, anchor2)
		require.NoError(t, err)
		require.False(t, ok)

		// Subsequent duplicate ApplyAbortPending on already-resolved op 2 is a safe no-op.
		abortCalled = false
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var aErr error
			aborted, retThrough, aErr = outbox.ApplyAbortPending(r, w, dstPart, 2, outbox.Rejected(2), func(bw outbox.BatchWriter) error {
				abortCalled = true
				return nil
			})
			return aErr
		}, 6))
		require.False(t, aborted)
		require.False(t, abortCalled)
		require.Equal(t, partition.PartitionSeq(2), retThrough)
	})
}

func TestOverlayRYOWAndChainedHandlerTraceSemantics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart   partition.PartitionID = 10
			dstPart   partition.PartitionID = 20
			chainPart partition.PartitionID = 30
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()

		dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst.Close()) }()

		var calls int
		var traceEvents []outbox.TraceEvent
		sink := outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
			traceEvents = append(traceEvents, ev)
		})

		const (
			kindChainAccept outbox.OpKind = 1010
			kindChainReject outbox.OpKind = 1011
		)
		reg := outbox.NewDestRegistry()
		require.NoError(t, reg.Register(kindChainAccept, func(_ context.Context, r outbox.PartitionReader, w outbox.BatchWriter, destPartSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			calls++
			// Verify RYOW inside handler.
			if err := w.Set([]byte{0x02, 'k'}, []byte("v1")); err != nil {
				return outbox.Outcome{}, err
			}
			got, ok, err := r.Get([]byte{0x02, 'k'})
			if err != nil || !ok || string(got) != "v1" {
				return outbox.Outcome{}, fmt.Errorf("expected RYOW read v1, got ok=%v val=%q err=%v", ok, got, err)
			}
			// Stage a chained outbox intent using destPartSeq as SourceOpID.
			if err := outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: dstPart, SourceOpID: destPartSeq},
				DestPartID: chainPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("chained-run"),
			}); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Accepted([]byte("chained")), nil
		}))
		require.NoError(t, reg.Register(kindChainReject, func(_ context.Context, r outbox.PartitionReader, w outbox.BatchWriter, destPartSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			// Stage a chained intent then return Rejected; both writes and trace event must be discarded.
			if err := outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: dstPart, SourceOpID: destPartSeq},
				DestPartID: chainPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("discarded-run"),
			}); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Rejected(55), nil
		}))

		// 1. Two duplicate ApplyDelivery calls in one Overlay batch do not double-execute.
		intent1 := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
			DestPartID: dstPart,
			Kind:       kindChainAccept,
		}
		var r1, r2 outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			tw := outbox.WithTraceSink(w, sink)
			ov := outbox.NewOverlay(dst.Reader(), tw)
			var err error
			r1, err = outbox.ApplyDelivery(ctx, dstPart, 100, ov, ov, intent1, reg)
			if err != nil {
				return err
			}
			r2, err = outbox.ApplyDelivery(ctx, dstPart, 101, ov, ov, intent1, reg)
			if err != nil {
				return err
			}
			return ov.Flush()
		}, 1))
		require.Equal(t, 1, calls, "duplicate delivery in one Overlay batch must execute once")
		require.Equal(t, outbox.DeliveryApplied, r1.Status)
		require.Equal(t, outbox.DeliveryCachedOutcome, r2.Status)
		require.Equal(t, r1.Outcome, r2.Outcome)
		// Verify chained intent committed and emitted TraceStageIntent on Accepted.
		chained, err := outbox.PendingIntentsForDest(dst.Reader(), chainPart, 10)
		require.NoError(t, err)
		require.Len(t, chained, 1)
		require.Equal(t, partition.PartitionSeq(100), chained[0].Key.SourceOpID)
		require.Len(t, traceEvents, 3) // TraceStageIntent (chained), TraceDeliveryFresh, TraceDeliveryCached
		require.Equal(t, outbox.TraceStageIntent, traceEvents[0].Kind)
		require.Equal(t, outbox.TraceDeliveryFresh, traceEvents[1].Kind)
		require.Equal(t, outbox.TraceDeliveryCached, traceEvents[2].Kind)

		// 2. Rejected chained handler discards both chained writes and buffered TraceStageIntent.
		traceEvents = traceEvents[:0]
		intent2 := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
			DestPartID: dstPart,
			Kind:       kindChainReject,
		}
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			tw := outbox.WithTraceSink(w, sink)
			res, err := outbox.ApplyDelivery(ctx, dstPart, 102, dst.Reader(), tw, intent2, reg)
			require.NoError(t, err)
			require.Equal(t, outbox.OutcomeRejected, res.Outcome.Code)
			return nil
		}, 2))
		chained, err = outbox.PendingIntentsForDest(dst.Reader(), chainPart, 10)
		require.NoError(t, err)
		require.Len(t, chained, 1, "rejected handler's chained intent must be discarded")
		require.Len(t, traceEvents, 1, "rejected handler's buffered TraceStageIntent must be discarded")
		require.Equal(t, outbox.TraceDeliveryFresh, traceEvents[0].Kind)

		// 3. ApplyRetire(10) + ApplyRetire(5) in one Overlay batch does not regress RetiredThrough to 5.
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(dst.Reader(), w)
			if err := outbox.ApplyRetire(ov, ov, dstPart, dstPart, srcPart, 10); err != nil {
				return err
			}
			if err := outbox.ApplyRetire(ov, ov, dstPart, dstPart, srcPart, 5); err != nil {
				return err
			}
			return ov.Flush()
		}, 3))
		rt, err := outbox.RetiredThrough(dst.Reader(), srcPart)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(10), rt)
		cnt, err := outbox.SparseOutcomeCount(dst.Reader(), srcPart)
		require.NoError(t, err)
		require.Zero(t, cnt)

		// 4. ApplyImplicitCommit + ApplyAbortPending in one Overlay batch preserves the guard.
		anchorKey := []byte("run-overlay")
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			if err := w.Set([]byte{0x02, 'o', 'v'}, []byte("alive")); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(src.Reader(), w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchorKey,
			})
		}, 1))
		abortRan := false
		var aborted bool
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(src.Reader(), w)
			if err := outbox.ApplyImplicitCommit(ov, anchorKey); err != nil {
				return err
			}
			var aErr error
			aborted, _, aErr = outbox.ApplyAbortPending(ov, ov, dstPart, 1, outbox.Rejected(1), func(bw outbox.BatchWriter) error {
				abortRan = true
				return bw.Delete([]byte{0x02, 'o', 'v'})
			})
			if aErr != nil {
				return aErr
			}
			return ov.Flush()
		}, 2))
		require.False(t, aborted)
		require.False(t, abortRan)
		val, ok, err := src.Reader().Get([]byte{0x02, 'o', 'v'})
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("alive"), val)

		// 5. Two ApplyResolutions for the same dest in one Overlay batch coalesce without stranding sparse entries.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(src.Reader(), w)
			if err := outbox.StageNoopIntent(ov, ov, srcPart, 2, dstPart, 2); err != nil {
				return err
			}
			if err := outbox.StageNoopIntent(ov, ov, srcPart, 4, dstPart, 4); err != nil {
				return err
			}
			return ov.Flush()
		}, 3))
		var finalAck partition.PartitionSeq
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(src.Reader(), w)
			// Resolve op 4 first (sparse={4}), then op 2 in the same Overlay batch to advance straight to 4.
			ack1, err := outbox.ApplyResolution(ov, ov, dstPart, 4, outbox.Accepted())
			if err != nil {
				return err
			}
			require.Equal(t, partition.PartitionSeq(1), ack1)
			finalAck, err = outbox.ApplyResolution(ov, ov, dstPart, 2, outbox.Accepted())
			if err != nil {
				return err
			}
			return ov.Flush()
		}, 4))
		require.Equal(t, partition.PartitionSeq(4), finalAck)
		sparse, err := outbox.SourceSparseResolved(src.Reader(), dstPart)
		require.NoError(t, err)
		require.Empty(t, sparse, "no sparse entries may be stranded after same-batch Overlay resolutions")
	})
}

func TestDestHandlerAtomicityAndAddressingGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart   partition.PartitionID = 10
			dstPart   partition.PartitionID = 20
			otherPart partition.PartitionID = 99
		)
		dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst.Close()) }()
		r := dst.Reader()

		reg := outbox.NewDestRegistry()
		require.ErrorIs(t, reg.Register(0, func(context.Context, outbox.PartitionReader, outbox.BatchWriter, partition.PartitionSeq, outbox.Intent) (outbox.Outcome, error) {
			return outbox.Accepted(), nil
		}), outbox.ErrUnknownOpKind)

		const (
			kindBuggyReject    outbox.OpKind = 1001
			kindBuggyTransient outbox.OpKind = 1002
		)
		leakedKey := []byte{0x02, 'l', 'e', 'a', 'k'}
		transientKey := []byte{0x02, 't', 'r', 'a', 'n', 's'}
		var transientCalls int

		require.NoError(t, reg.Register(kindBuggyReject, func(_ context.Context, _ outbox.PartitionReader, w outbox.BatchWriter, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
			if err := w.Set(leakedKey, []byte("must-not-commit")); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Rejected(99, []byte("singleton-exists")), nil
		}))
		require.ErrorIs(t, reg.Register(kindBuggyReject, func(context.Context, outbox.PartitionReader, outbox.BatchWriter, partition.PartitionSeq, outbox.Intent) (outbox.Outcome, error) {
			return outbox.Accepted(), nil
		}), outbox.ErrDuplicateOpKind)

		errTransient := errors.New("overlay full")
		require.NoError(t, reg.Register(kindBuggyTransient, func(_ context.Context, _ outbox.PartitionReader, w outbox.BatchWriter, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
			transientCalls++
			if err := w.Set(transientKey, []byte("attempt")); err != nil {
				return outbox.Outcome{}, err
			}
			if transientCalls == 1 {
				return outbox.Outcome{}, errTransient
			}
			return outbox.Accepted([]byte("ok-on-retry")), nil
		}))

		// Partition addressing guards reject misrouted Delivery and Retire calls.
		err = dst.Apply(func(w outbox.BatchWriter) error {
			_, dErr := outbox.ApplyDelivery(ctx, dstPart, 1, r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: otherPart,
				Kind:       kindBuggyReject,
			}, reg)
			return dErr
		}, 1)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		err = dst.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyRetire(r, w, dstPart, otherPart, srcPart, 1)
		}, 1)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		// 1. Rejection discards leakedKey and persists only the sparse Rejected outcome.
		var res outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			res, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       kindBuggyReject,
			}, reg)
			return dErr
		}, 1))
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeRejected, res.Outcome.Code)
		require.Equal(t, uint16(99), res.Outcome.Reason)

		_, leaked, err := r.Get(leakedKey)
		require.NoError(t, err)
		require.False(t, leaked)

		// 2. Transient error writes nothing.
		intent2 := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
			DestPartID: dstPart,
			Kind:       kindBuggyTransient,
		}
		err = dst.Apply(func(w outbox.BatchWriter) error {
			_, dErr := outbox.ApplyDelivery(ctx, dstPart, 2, r, w, intent2, reg)
			return dErr
		}, 2)
		require.ErrorIs(t, err, errTransient)

		_, exists, err := r.Get(transientKey)
		require.NoError(t, err)
		require.False(t, exists)
		_, found, err := outbox.SparseOutcome(r, intent2.Key)
		require.NoError(t, err)
		require.False(t, found)

		// 3. Retry succeeds and commits both transientKey and Accepted outcome.
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			res, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, r, w, intent2, reg)
			return dErr
		}, 2))
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeAccepted, res.Outcome.Code)
		val, exists, err := r.Get(transientKey)
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, []byte("attempt"), val)

		// 4. Unknown OpKind fails closed.
		err = dst.Apply(func(w outbox.BatchWriter) error {
			_, dErr := outbox.ApplyDelivery(ctx, dstPart, 3, r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3},
				DestPartID: dstPart,
				Kind:       9999,
			}, reg)
			return dErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrUnknownOpKind)
	})
}

func TestPendingIntentsFairRoundRobin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dest1   partition.PartitionID = 100
			dest2   partition.PartitionID = 200
			dest3   partition.PartitionID = 300
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()

		// Backlog dest1 with 50 intents; stage 2 intents each for dest2 and dest3.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(src.Reader(), w)
			var seq partition.PartitionSeq
			for range 50 {
				seq++
				if err := outbox.StageNoopIntent(ov, ov, srcPart, seq, dest1, uint64(seq)); err != nil {
					return err
				}
			}
			for range 2 {
				seq++
				if err := outbox.StageNoopIntent(ov, ov, srcPart, seq, dest2, uint64(seq)); err != nil {
					return err
				}
			}
			for range 2 {
				seq++
				if err := outbox.StageNoopIntent(ov, ov, srcPart, seq, dest3, uint64(seq)); err != nil {
					return err
				}
			}
			return ov.Flush()
		}, 54))

		// Fair scan with perDestLimit=2, totalLimit=6 visits dest1(2), dest2(2), dest3(2)
		// without being starved by dest1's 50-item backlog.
		batch1, nextCursor, err := outbox.PendingIntentsFair(src.Reader(), 0, 2, 6)
		require.NoError(t, err)
		require.Len(t, batch1, 6)
		require.Equal(t, dest1, batch1[0].DestPartID)
		require.Equal(t, dest1, batch1[1].DestPartID)
		require.Equal(t, dest2, batch1[2].DestPartID)
		require.Equal(t, dest2, batch1[3].DestPartID)
		require.Equal(t, dest3, batch1[4].DestPartID)
		require.Equal(t, dest3, batch1[5].DestPartID)
		require.Equal(t, dest3+1, nextCursor)

		// Wrapping cursor from dest3+1 wraps back to dest1 cleanly.
		batch2, _, err := outbox.PendingIntentsFair(src.Reader(), nextCursor, 1, 2)
		require.NoError(t, err)
		require.Len(t, batch2, 2)
		require.Equal(t, dest1, batch2[0].DestPartID)
		require.Equal(t, dest2, batch2[1].DestPartID)
	})
}

func TestLivePartitionMigrationPreservesOutboxState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 100
			dstPart partition.PartitionID = 200
		)

		src1, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src1.Close()) }()

		dst1, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst1.Close()) }()

		var handlerCalls atomic.Int64
		reg := outbox.NewDestRegistry()
		require.NoError(t, reg.Register(outbox.OpKindNoop, func(_ context.Context, _ outbox.PartitionReader, w outbox.BatchWriter, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			handlerCalls.Add(1)
			k := []byte(fmt.Sprintf("\x02eff-%d", intent.Key.SourceOpID))
			if err := w.Set(k, intent.Payload); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Accepted(intent.Payload), nil
		}))

		// Stage ops 1, 2, 3 on src1.
		for seq := partition.PartitionSeq(1); seq <= 3; seq++ {
			require.NoError(t, src1.Apply(func(w outbox.BatchWriter) error {
				return outbox.ApplyStageIntent(src1.Reader(), w, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: seq},
					DestPartID: dstPart,
					Kind:       outbox.OpKindNoop,
					AnchorKey:  []byte(fmt.Sprintf("run-%d", seq)),
					Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: uint64(seq)}),
				})
			}, seq))
		}

		// Deliver ops 1 and 2 to dst1.
		pending, err := outbox.PendingIntents(src1.Reader(), 0)
		require.NoError(t, err)
		require.Len(t, pending, 3)

		var res1, res2 outbox.DeliveryResult
		require.NoError(t, dst1.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			res1, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, dst1.Reader(), w, pending[0], reg)
			return dErr
		}, 1))
		require.NoError(t, dst1.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			res2, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, dst1.Reader(), w, pending[1], reg)
			return dErr
		}, 2))
		require.Equal(t, int64(2), handlerCalls.Load())

		// Resolve op 1 on src1 (AckedThrough = 1), leave op 2 and op 3 pending.
		var ret1 partition.PartitionSeq
		require.NoError(t, src1.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ret1, rErr = outbox.ApplyResolution(src1.Reader(), w, dstPart, 1, res1.Outcome)
			return rErr
		}, 4))
		require.Equal(t, partition.PartitionSeq(1), ret1)

		// Retire op 1 on dst1 (RetiredThrough = 1, sparse outcome {2} remains).
		require.NoError(t, dst1.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyRetire(dst1.Reader(), w, dstPart, dstPart, srcPart, ret1)
		}, 3))

		// Live migrate source partition from group 1 -> group 11.
		srcMeta, srcEntries, err := src1.Export(ctx)
		require.NoError(t, err)
		src2, err := b.ImportPartition(ctx, 11, srcPart, srcMeta, srcEntries)
		require.NoError(t, err)
		defer func() { require.NoError(t, src2.Close()) }()

		// Live migrate destination partition from group 2 -> group 12.
		dstMeta, dstEntries, err := dst1.Export(ctx)
		require.NoError(t, err)
		dst2, err := b.ImportPartition(ctx, 12, dstPart, dstMeta, dstEntries)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst2.Close()) }()

		// Verify migrated source preserved AckedThrough=1, pending=[2, 3], and pending anchors.
		acked, err := outbox.SourceAckedThrough(src2.Reader(), dstPart)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(1), acked)
		migPending, err := outbox.PendingIntents(src2.Reader(), 0)
		require.NoError(t, err)
		require.Len(t, migPending, 2)
		require.Equal(t, partition.PartitionSeq(2), migPending[0].Key.SourceOpID)
		require.Equal(t, partition.PartitionSeq(3), migPending[1].Key.SourceOpID)
		anchorOp, hasAnchor, err := outbox.HasPendingAnchor(src2.Reader(), []byte("run-2"))
		require.NoError(t, err)
		require.True(t, hasAnchor)
		require.Equal(t, partition.PartitionSeq(2), anchorOp)

		// Migrated destination suppresses delayed post-retire duplicate (op 1) with zero handler calls.
		var lateDup outbox.DeliveryResult
		require.NoError(t, dst2.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			lateDup, dErr = outbox.ApplyDelivery(ctx, dstPart, 4, dst2.Reader(), w, pending[0], reg)
			return dErr
		}, 4))
		require.Equal(t, outbox.DeliveryAlreadyRetired, lateDup.Status)
		require.Equal(t, int64(2), handlerCalls.Load())

		// Migrated destination replays cached sparse outcome for op 2 with zero handler calls.
		var cachedDup outbox.DeliveryResult
		require.NoError(t, dst2.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			cachedDup, dErr = outbox.ApplyDelivery(ctx, dstPart, 4, dst2.Reader(), w, migPending[0], reg)
			return dErr
		}, 4))
		require.Equal(t, outbox.DeliveryCachedOutcome, cachedDup.Status)
		require.Equal(t, res2.Outcome, cachedDup.Outcome)
		require.Equal(t, int64(2), handlerCalls.Load())

		// Deliver fresh op 3 on migrated destination, resolve 2 & 3 on migrated source, retire on migrated destination.
		var res3 outbox.DeliveryResult
		require.NoError(t, dst2.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			res3, dErr = outbox.ApplyDelivery(ctx, dstPart, 5, dst2.Reader(), w, migPending[1], reg)
			return dErr
		}, 5))
		require.Equal(t, outbox.DeliveryApplied, res3.Status)
		require.Equal(t, int64(3), handlerCalls.Load())

		var retFinal partition.PartitionSeq
		require.NoError(t, src2.Apply(func(w outbox.BatchWriter) error {
			_, rErr := outbox.ApplyResolution(src2.Reader(), w, dstPart, 2, cachedDup.Outcome)
			return rErr
		}, 5))
		require.NoError(t, src2.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			retFinal, rErr = outbox.ApplyResolution(src2.Reader(), w, dstPart, 3, res3.Outcome)
			return rErr
		}, 6))
		require.Equal(t, partition.PartitionSeq(3), retFinal)

		require.NoError(t, dst2.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyRetire(dst2.Reader(), w, dstPart, dstPart, srcPart, retFinal)
		}, 6))

		// Monotonic stale retire must be a no-op.
		require.NoError(t, dst2.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyRetire(dst2.Reader(), w, dstPart, dstPart, srcPart, 1)
		}, 6))
		rt, err := outbox.RetiredThrough(dst2.Reader(), srcPart)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(3), rt)

		cnt, err := outbox.SparseOutcomeCount(dst2.Reader(), srcPart)
		require.NoError(t, err)
		require.Zero(t, cnt)
	})
}

func TestBoundedMemoryStress10000Ops(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, pool.Close()) }()

	const (
		srcPart   partition.PartitionID = 10
		dstPart   partition.PartitionID = 20
		totalOps                        = 10_000
		batchSize                       = 100
	)
	srcH, err := pool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, srcH.Close()) }()

	dstH, err := pool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, dstH.Close()) }()

	reg := outbox.NewDestRegistry()
	require.NoError(t, outbox.RegisterNoopHandler(reg))

	srcR := outbox.NewPebbleReader(srcH)
	dstR := outbox.NewPebbleReader(dstH)

	var srcSeq, dstSeq uint64
	var lastOpID partition.PartitionSeq
	for batchIdx := 0; batchIdx < totalOps/batchSize; batchIdx++ {
		// 1. Stage batchSize strictly distinct intents via Overlay inside one atomic Apply.
		intents := make([]outbox.Intent, 0, batchSize)
		require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
			for range batchSize {
				srcSeq++
				opID := partition.PartitionSeq(srcSeq)
				lastOpID = opID
				intent := outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: opID},
					DestPartID: dstPart,
					Kind:       outbox.OpKindNoop,
					Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: srcSeq}),
				}
				intents = append(intents, intent)
				if err := outbox.ApplyStageIntent(ov, ov, intent); err != nil {
					return err
				}
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: srcSeq}, srcSeq))

		// 2. Deliver the batch via RYOW Overlay (safe even if duplicates were present).
		outcomes := make([]outbox.Outcome, len(intents))
		require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
			for idx, intent := range intents {
				dstSeq++
				res, dErr := outbox.ApplyDelivery(ctx, dstPart, partition.PartitionSeq(dstSeq), ov, ov, intent, reg)
				if dErr != nil {
					return dErr
				}
				if res.Status != outbox.DeliveryApplied {
					return fmt.Errorf("unexpected status %v for op %d", res.Status, intent.Key.SourceOpID)
				}
				outcomes[idx] = res.Outcome
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: dstSeq}, dstSeq))

		// 3. Resolve the batch via RYOW Overlay inside one atomic source Apply.
		var lastRet partition.PartitionSeq
		srcSeq++
		require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
			for idx, intent := range intents {
				var rErr error
				lastRet, rErr = outbox.ApplyResolution(ov, ov, dstPart, intent.Key.SourceOpID, outcomes[idx])
				if rErr != nil {
					return rErr
				}
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: srcSeq}, srcSeq))
		require.Equal(t, lastOpID, lastRet)

		// 4. Retire batch on destination using O(1) DeleteRange.
		dstSeq++
		require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
			return outbox.ApplyRetire(dstR, outbox.NewPebbleWriter(w), dstPart, dstPart, srcPart, lastRet)
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: dstSeq}, dstSeq))
	}

	cnt, err := outbox.SparseOutcomeCount(dstR, srcPart)
	require.NoError(t, err)
	require.Zero(t, cnt, "destination sparse outcomes must be completely pruned")

	pending, err := outbox.PendingIntents(srcR, 0)
	require.NoError(t, err)
	require.Empty(t, pending, "source pending intents must be completely resolved")

	sparseSrc, err := outbox.SourceSparseResolved(srcR, dstPart)
	require.NoError(t, err)
	require.Empty(t, sparseSrc)

	acked, err := outbox.SourceAckedThrough(srcR, dstPart)
	require.NoError(t, err)
	require.Equal(t, lastOpID, acked)

	retired, err := outbox.RetiredThrough(dstR, srcPart)
	require.NoError(t, err)
	require.Equal(t, lastOpID, retired)
}

type panickingDoneCtx struct {
	context.Context
}

func (panickingDoneCtx) Done() <-chan struct{} {
	panic("synthetic ctx.Done panic")
}

func TestWaiterHubConcurrencySubscribeCloseAndPanicSafe(t *testing.T) {
	t.Parallel()

	hub := outbox.NewWaiterHub()
	key1 := outbox.OpKey{SourcePartID: 1, SourceOpID: 10}
	key2 := outbox.OpKey{SourcePartID: 1, SourceOpID: 20}
	key3 := outbox.OpKey{SourcePartID: 1, SourceOpID: 30}

	// Invalid key rejected immediately.
	_, err := hub.Wait(context.Background(), outbox.OpKey{})
	require.ErrorIs(t, err, outbox.ErrInvalidOpKey)

	// 1. Two-phase Subscribe -> Resolve BEFORE sub.Wait(ctx) delivers exact Outcome with zero missed wakeup.
	subPre, cancelPre := hub.Subscribe(key3)
	defer cancelPre()
	require.Equal(t, 1, hub.Len())
	hub.Resolve(key3, outbox.Accepted([]byte("pre-resolved")))
	require.Equal(t, 0, hub.Len())
	preOut, err := subPre.Wait(context.Background())
	require.NoError(t, err)
	require.Equal(t, outbox.OutcomeAccepted, preOut.Code)
	require.Equal(t, []byte("pre-resolved"), preOut.Meta)

	// 2. Panic inside ctx.Done() cleans up subscription via defer with zero leak.
	func() {
		defer func() {
			r := recover()
			require.NotNil(t, r)
		}()
		_, _ = hub.Wait(panickingDoneCtx{Context: context.Background()}, key2)
	}()
	require.Equal(t, 0, hub.Len(), "panic in ctx.Done() must not leak waiter entry")

	// 3. Multiple waiters share one key and receive independent cloned outcomes.
	const numWaiters = 8
	var wg sync.WaitGroup
	results := make([]outbox.Outcome, numWaiters)
	errs := make([]error, numWaiters)
	for i := range numWaiters {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = hub.Wait(context.Background(), key1)
		}(i)
	}
	require.Eventually(t, func() bool {
		return hub.Len() == 1 && hub.WaiterCount(key1) == numWaiters
	}, time.Second, time.Millisecond)

	hub.Resolve(key1, outbox.Accepted([]byte("shared-meta")))
	wg.Wait()
	require.Equal(t, 0, hub.Len())

	for i := range numWaiters {
		require.NoError(t, errs[i])
		require.Equal(t, outbox.OutcomeAccepted, results[i].Code)
		require.Equal(t, []byte("shared-meta"), results[i].Meta)
		results[i].Meta[0] = byte('A' + i)
	}

	// 4. Context cancellation cleans up without leaking entries.
	ctxCancel, cancel := context.WithCancel(context.Background())
	doneCh := make(chan error, 1)
	go func() {
		_, wErr := hub.Wait(ctxCancel, key2)
		doneCh <- wErr
	}()
	require.Eventually(t, func() bool {
		return hub.Len() == 1 && hub.WaiterCount(key2) == 1
	}, time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-doneCh, context.Canceled)
	require.Equal(t, 0, hub.Len(), "cancelled waiter must not leak hub entry")

	// 5. CancelAll wakes active waiters and latches closed state for subsequent Subscribe/Wait calls.
	errStepDown := errors.New("primary stepped down")
	var wg2 sync.WaitGroup
	cancelErrs := make([]error, 4)
	for i := range 4 {
		wg2.Add(1)
		go func(idx int) {
			defer wg2.Done()
			k := outbox.OpKey{SourcePartID: 2, SourceOpID: partition.PartitionSeq(idx + 1)}
			_, cancelErrs[idx] = hub.Wait(context.Background(), k)
		}(i)
	}
	require.Eventually(t, func() bool { return hub.Len() == 4 }, time.Second, time.Millisecond)
	hub.CancelAll(errStepDown)
	wg2.Wait()
	require.Equal(t, 0, hub.Len())
	for _, ce := range cancelErrs {
		require.ErrorIs(t, ce, errStepDown)
	}
	subAfterCancel, cancelAfterCancel := hub.Subscribe(key2)
	defer cancelAfterCancel()
	_, err = subAfterCancel.Wait(context.Background())
	require.ErrorIs(t, err, errStepDown)
	_, err = hub.Wait(context.Background(), key2)
	require.ErrorIs(t, err, errStepDown)

	// 6. Close cancels active waiters and latches closedErr on a fresh hub.
	hub2 := outbox.NewWaiterHub()
	errClosed := errors.New("hub closed")
	subLive, cancelLive := hub2.Subscribe(key1)
	defer cancelLive()
	closedCh := make(chan error, 1)
	go func() {
		_, wErr := subLive.Wait(context.Background())
		closedCh <- wErr
	}()
	hub2.Close(errClosed)
	require.ErrorIs(t, <-closedCh, errClosed)

	subAfter, cancelAfter := hub2.Subscribe(key2)
	defer cancelAfter()
	_, err = subAfter.Wait(context.Background())
	require.ErrorIs(t, err, errClosed)
	_, err = hub2.Wait(context.Background(), key2)
	require.ErrorIs(t, err, errClosed)
}

// TestSparseAbovePendingNotFoldedIntoAckedThrough (mutant-killing probe T2)
// verifies that sparse resolved ops above a still-pending intent are never
// folded into AckedThroughOpID until the lower pending intent resolves.
func TestSparseAbovePendingNotFoldedIntoAckedThrough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dstPart partition.PartitionID = 20
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		r := src.Reader()

		for _, seq := range []partition.PartitionSeq{1, 3, 4} {
			require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
				return outbox.StageNoopIntent(r, w, srcPart, seq, dstPart, uint64(seq))
			}, seq))
		}

		var ack partition.PartitionSeq
		// Resolve op 4 -> sparse {4}, ack stays 0.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dstPart, 4, outbox.Accepted())
			return rErr
		}, 5))
		require.Equal(t, partition.PartitionSeq(0), ack)

		// Resolve op 1 -> ack advances to 1 (not 4), op 3 still pending, sparse {4} retained.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dstPart, 1, outbox.Accepted())
			return rErr
		}, 6))
		require.Equal(t, partition.PartitionSeq(1), ack)
		pending, err := outbox.PendingIntentsForDest(r, dstPart, 10)
		require.NoError(t, err)
		require.Len(t, pending, 1)
		require.Equal(t, partition.PartitionSeq(3), pending[0].Key.SourceOpID)
		sparse, err := outbox.SourceSparseResolved(r, dstPart)
		require.NoError(t, err)
		require.Equal(t, []partition.PartitionSeq{4}, sparse)

		// Resolve op 3 -> ack jumps to 4 and sparse set is pruned to empty.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(r, w, dstPart, 3, outbox.Accepted())
			return rErr
		}, 7))
		require.Equal(t, partition.PartitionSeq(4), ack)
		sparse, err = outbox.SourceSparseResolved(r, dstPart)
		require.NoError(t, err)
		require.Empty(t, sparse)
	})
}

// TestMultiSourceIsolationOnDestination (mutant-killing probe T1) verifies
// that sparse outcomes and RetiredThroughOpID watermarks on a destination
// partition are strictly isolated per SourcePartID.
func TestMultiSourceIsolationOnDestination(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcA    partition.PartitionID = 10
			srcB    partition.PartitionID = 11
			dstPart partition.PartitionID = 20
		)
		dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst.Close()) }()
		r := dst.Reader()

		calls := map[partition.PartitionID]int{}
		const kindMulti outbox.OpKind = 1060
		reg := outbox.NewDestRegistry()
		require.NoError(t, reg.Register(kindMulti, func(_ context.Context, _ outbox.PartitionReader, _ outbox.BatchWriter, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			calls[intent.Key.SourcePartID]++
			if intent.Key.SourcePartID == srcB && intent.Key.SourceOpID == 7 {
				return outbox.Rejected(42), nil
			}
			return outbox.Accepted(), nil
		}))

		// Both srcA and srcB deliver op 7 to dst.
		var resA, resB outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			resA, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcA, SourceOpID: 7},
				DestPartID: dstPart,
				Kind:       kindMulti,
			}, reg)
			return dErr
		}, 1))
		require.Equal(t, outbox.DeliveryApplied, resA.Status)
		require.Equal(t, outbox.OutcomeAccepted, resA.Outcome.Code)

		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			resB, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcB, SourceOpID: 7},
				DestPartID: dstPart,
				Kind:       kindMulti,
			}, reg)
			return dErr
		}, 2))
		require.Equal(t, outbox.DeliveryApplied, resB.Status)
		require.Equal(t, outbox.OutcomeRejected, resB.Outcome.Code)
		require.Equal(t, uint16(42), resB.Outcome.Reason)

		// Retiring srcA through 100 must not affect srcB.
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyRetire(r, w, dstPart, dstPart, srcA, 100)
		}, 3))

		var resB50 outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
			var dErr error
			resB50, dErr = outbox.ApplyDelivery(ctx, dstPart, 4, r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcB, SourceOpID: 50},
				DestPartID: dstPart,
				Kind:       kindMulti,
			}, reg)
			return dErr
		}, 4))
		require.Equal(t, outbox.DeliveryApplied, resB50.Status)
		require.Equal(t, outbox.OutcomeAccepted, resB50.Outcome.Code)

		cntA, err := outbox.SparseOutcomeCount(r, srcA)
		require.NoError(t, err)
		require.Zero(t, cntA)

		cntB, err := outbox.SparseOutcomeCount(r, srcB)
		require.NoError(t, err)
		require.Equal(t, 2, cntB)
		require.Equal(t, 1, calls[srcA])
		require.Equal(t, 2, calls[srcB])
	})
}

// TestAnchorReuseLateAbortPreservesNewerGuard verifies the guardOpID == opID
// fencing check: a late abort for op 1 on a reused anchor does not invoke
// onAbort and preserves op 3's newer pending-anchor guard.
func TestAnchorReuseLateAbortPreservesNewerGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dstPart partition.PartitionID = 20
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		r := src.Reader()

		anchor := []byte("run-1")
		// Stage op 1 on anchor "run-1".
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor,
			})
		}, 1))

		// Implicit commit clears guard for op 1.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyImplicitCommit(w, anchor)
		}, 2))

		// Stage op 3 reusing anchor "run-1".
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			return outbox.ApplyStageIntent(r, w, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor,
			})
		}, 3))

		// Late ApplyAbortPending for op 1 must NOT abort and must preserve op 3's guard.
		onAbortCalled := false
		var aborted bool
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var aErr error
			aborted, _, aErr = outbox.ApplyAbortPending(r, w, dstPart, 1, outbox.Rejected(1), func(bw outbox.BatchWriter) error {
				onAbortCalled = true
				return nil
			})
			return aErr
		}, 4))
		require.False(t, aborted)
		require.False(t, onAbortCalled)

		gotOp, found, err := outbox.HasPendingAnchor(r, anchor)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, partition.PartitionSeq(3), gotOp)
	})
}

func TestDestHandlerTimeoutAndSlowHandlerWarn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b := newMemTestBackend(t)
	defer func() { require.NoError(t, b.Close()) }()

	const (
		srcPart partition.PartitionID = 10
		dstPart partition.PartitionID = 20
	)
	dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, dst.Close()) }()
	r := dst.Reader()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	var slowCalled atomic.Int64
	var slowKind outbox.OpKind
	var slowKey outbox.OpKey
	var slowElapsed time.Duration

	reg := outbox.NewDestRegistry()
	reg.SetHandlerTimeout(500 * time.Millisecond)
	reg.SetSlowHandlerWarn(5*time.Millisecond, logger, func(kind outbox.OpKind, key outbox.OpKey, elapsed time.Duration) {
		slowCalled.Add(1)
		slowKind = kind
		slowKey = key
		slowElapsed = elapsed
	})

	const (
		kindSlow    outbox.OpKind = 1070
		kindTimeout outbox.OpKind = 1071
	)
	require.NoError(t, reg.Register(kindSlow, func(_ context.Context, _ outbox.PartitionReader, w outbox.BatchWriter, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		time.Sleep(10 * time.Millisecond)
		if err := w.Set([]byte("\x02slow-ok"), []byte("yes")); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))
	require.NoError(t, reg.Register(kindTimeout, func(hCtx context.Context, _ outbox.PartitionReader, w outbox.BatchWriter, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		if err := w.Set([]byte("\x02timeout-leak"), []byte("must-discard")); err != nil {
			return outbox.Outcome{}, err
		}
		<-hCtx.Done()
		return outbox.Outcome{}, hCtx.Err()
	}))

	// 1. Slow handler exceeding threshold triggers onSlow callback and injected logger warning.
	slowIntent := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       kindSlow,
	}
	var res outbox.DeliveryResult
	require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
		var dErr error
		res, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, r, w, slowIntent, reg)
		return dErr
	}, 1))
	require.Equal(t, outbox.DeliveryApplied, res.Status)
	require.Equal(t, outbox.OutcomeAccepted, res.Outcome.Code)
	require.Equal(t, int64(1), slowCalled.Load())
	require.Equal(t, kindSlow, slowKind)
	require.Equal(t, slowIntent.Key, slowKey)
	require.GreaterOrEqual(t, slowElapsed, 5*time.Millisecond)
	require.Contains(t, logBuf.String(), "slow destination handler")

	// 2. Handler exceeding HandlerTimeout discards Overlay and returns ErrHandlerTimeout wrapping DeadlineExceeded.
	reg.SetHandlerTimeout(20 * time.Millisecond)
	timeoutIntent := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
		DestPartID: dstPart,
		Kind:       kindTimeout,
	}
	err = dst.Apply(func(w outbox.BatchWriter) error {
		_, dErr := outbox.ApplyDelivery(ctx, dstPart, 2, r, w, timeoutIntent, reg)
		return dErr
	}, 2)
	require.ErrorIs(t, err, outbox.ErrHandlerTimeout)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	_, leaked, err := r.Get([]byte("\x02timeout-leak"))
	require.NoError(t, err)
	require.False(t, leaked, "timed-out handler writes must be discarded")
	_, hasOutcome, err := outbox.SparseOutcome(r, timeoutIntent.Key)
	require.NoError(t, err)
	require.False(t, hasOutcome, "timed-out handler must not persist sparse outcome")

	// 3. Slow onSlow hook crossing handlerTimeout AFTER handler returns must NOT flip success into ErrHandlerTimeout.
	reg2 := outbox.NewDestRegistry()
	reg2.SetHandlerTimeout(30 * time.Millisecond)
	reg2.SetSlowHandlerWarn(1*time.Millisecond, nil, func(_ outbox.OpKind, _ outbox.OpKey, _ time.Duration) {
		time.Sleep(45 * time.Millisecond)
	})
	const kindFastWithSlowHook outbox.OpKind = 1072
	require.NoError(t, reg2.Register(kindFastWithSlowHook, func(_ context.Context, _ outbox.PartitionReader, _ outbox.BatchWriter, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		time.Sleep(5 * time.Millisecond)
		return outbox.Accepted([]byte("ok")), nil
	}))
	var hookRes outbox.DeliveryResult
	require.NoError(t, dst.Apply(func(w outbox.BatchWriter) error {
		var dErr error
		hookRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 3, r, w, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3},
			DestPartID: dstPart,
			Kind:       kindFastWithSlowHook,
		}, reg2)
		return dErr
	}, 3))
	require.Equal(t, outbox.DeliveryApplied, hookRes.Status)
	require.Equal(t, outbox.OutcomeAccepted, hookRes.Outcome.Code)

	// 4. Shorter parent context deadline expiring must NOT be misclassified as ErrHandlerTimeout.
	reg3 := outbox.NewDestRegistry()
	reg3.SetHandlerTimeout(5 * time.Second)
	require.NoError(t, reg3.Register(kindTimeout, func(hCtx context.Context, _ outbox.PartitionReader, _ outbox.BatchWriter, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		<-hCtx.Done()
		return outbox.Outcome{}, hCtx.Err()
	}))
	parentCtx, parentCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer parentCancel()
	err = dst.Apply(func(w outbox.BatchWriter) error {
		_, dErr := outbox.ApplyDelivery(parentCtx, dstPart, 4, r, w, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 4},
			DestPartID: dstPart,
			Kind:       kindTimeout,
		}, reg3)
		return dErr
	}, 4)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, outbox.ErrHandlerTimeout)
}

func TestOverlayScanMutationsDuringCallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		part, err := b.CreatePartition(ctx, 1, 77, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, part.Close()) }()

		// Seed base keys k1, k2, k3, k4.
		require.NoError(t, part.Apply(func(w outbox.BatchWriter) error {
			for _, kv := range [][2]string{
				{"\x02k1", "base1"},
				{"\x02k2", "base2"},
				{"\x02k3", "base3"},
				{"\x02k4", "base4"},
			} {
				if err := w.Set([]byte(kv[0]), []byte(kv[1])); err != nil {
					return err
				}
			}
			return nil
		}, 1))

		// Case 1: ScanRange with empty live overlay mutating a later base key must NOT panic
		// and must present a consistent point-in-time snapshot.
		require.NoError(t, part.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(part.Reader(), w)
			var seenKeys []string
			var seenVals []string
			if err := ov.ScanPrefix([]byte("\x02"), func(k, v []byte) error {
				seenKeys = append(seenKeys, string(k))
				seenVals = append(seenVals, string(v))
				if string(k) == "\x02k1" {
					if err := ov.Set([]byte("\x02k2"), []byte("mutated2")); err != nil {
						return err
					}
					if err := ov.Delete([]byte("\x02k3")); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			require.Equal(t, []string{"\x02k1", "\x02k2", "\x02k3", "\x02k4"}, seenKeys)
			require.Equal(t, []string{"base1", "base2", "base3", "base4"}, seenVals)

			// Subsequent reads on ov observe the staged mutations.
			v2, ok2, gErr := ov.Get([]byte("\x02k2"))
			require.NoError(t, gErr)
			require.True(t, ok2)
			require.Equal(t, []byte("mutated2"), v2)
			_, ok3, gErr := ov.Get([]byte("\x02k3"))
			require.NoError(t, gErr)
			require.False(t, ok3)

			// Case 2: ScanKeys with pre-staged live key k4 mutating k2 and deleting k4 mid-scan.
			require.NoError(t, ov.Set([]byte("\x02k4"), []byte("staged4")))
			var keysOnly []string
			if err := ov.ScanKeys([]byte("\x02"), []byte("\x03"), func(k []byte) error {
				keysOnly = append(keysOnly, string(k))
				if string(k) == "\x02k1" {
					if err := ov.Set([]byte("\x02k3"), []byte("revived3")); err != nil {
						return err
					}
					if err := ov.Delete([]byte("\x02k4")); err != nil {
						return err
					}
					if err := ov.DeleteRange([]byte("\x02k2"), []byte("\x02k4")); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			// Snapshot at ScanKeys start had {k1, k2 (mutated2), k4 (staged4)} and k3 deleted.
			require.Equal(t, []string{"\x02k1", "\x02k2", "\x02k4"}, keysOnly)
			return ov.Flush()
		}, 2))
	})
}

func TestApplyImplicitCommitResolveWrongDestPreservesGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			destA   partition.PartitionID = 20
			destB   partition.PartitionID = 21
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		r := src.Reader()

		anchor := []byte("run-anchor-destA")
		// Stage op 1 anchored on destA, and stage + resolve op 2 on destB so destB's AckedThrough = 2 >= 1.
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			ov := outbox.NewOverlay(r, w)
			if err := outbox.ApplyStageIntent(ov, ov, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: destA,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor,
			}); err != nil {
				return err
			}
			if err := outbox.StageNoopIntent(ov, ov, srcPart, 2, destB, 2); err != nil {
				return err
			}
			if _, err := outbox.ApplyResolution(ov, ov, destB, 2, outbox.Accepted()); err != nil {
				return err
			}
			return ov.Flush()
		}, 2))

		// Calling ApplyImplicitCommitResolve with wrong destB (whose curAcked=2 >= 1) must NOT clear destA's guard!
		var committed bool
		require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
			var cErr error
			committed, _, cErr = outbox.ApplyImplicitCommitResolve(r, w, destB, 1, anchor, outbox.Accepted())
			return cErr
		}, 3))
		require.False(t, committed)

		gotOp, hasGuard, err := outbox.HasPendingAnchor(r, anchor)
		require.NoError(t, err)
		require.True(t, hasGuard, "wrong destPartID must not delete active anchor guard belonging to destA")
		require.Equal(t, partition.PartitionSeq(1), gotOp)
	})
}

func TestApplyAbortPendingOnAbortEmitsOutboxTrace(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	b := newMemTestBackend(t)
	defer func() { require.NoError(t, b.Close()) }()

	const (
		srcPart partition.PartitionID = 10
		dstPart partition.PartitionID = 20
		dst2    partition.PartitionID = 21
	)
	src, err := b.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, src.Close()) }()
	r := src.Reader()

	require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
		return outbox.ApplyStageIntent(r, w, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
			DestPartID: dstPart,
			Kind:       outbox.OpKindEnqueue,
			AnchorKey:  []byte("run-abort-trace"),
		})
	}, 1))

	var events []outbox.TraceEvent
	require.NoError(t, src.Apply(func(w outbox.BatchWriter) error {
		tw := outbox.WithTraceSink(w, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
			events = append(events, ev)
		}))
		aborted, _, aErr := outbox.ApplyAbortPending(r, tw, dstPart, 1, outbox.Rejected(7), func(bw outbox.BatchWriter) error {
			return outbox.StageNoopIntent(r, bw, srcPart, 2, dst2, 99)
		})
		require.NoError(t, aErr)
		require.True(t, aborted)
		return nil
	}, 2))

	require.Len(t, events, 2)
	require.Equal(t, outbox.TraceStageIntent, events[0].Kind)
	require.Equal(t, outbox.TraceAbortPending, events[1].Kind)
}

func BenchmarkApplyResolutionO1WithBackloggedOtherDest(b *testing.B) {
	ctx := context.Background()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    b.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(b, err)
	defer func() { _ = pool.Close() }()

	const (
		srcPart       partition.PartitionID = 10
		backloggedDst partition.PartitionID = 999
		fastDst       partition.PartitionID = 20
	)
	srcH, err := pool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(b, err)
	defer func() { _ = srcH.Close() }()
	srcR := outbox.NewPebbleReader(srcH)

	// Populate 10,000 pending intents for a backlogged destination (dest 999).
	const backlogCount = 10_000
	var seq uint64
	for base := 0; base < backlogCount; base += 500 {
		require.NoError(b, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
			for range 500 {
				seq++
				if err := outbox.StageNoopIntent(ov, ov, srcPart, partition.PartitionSeq(seq), backloggedDst, seq); err != nil {
					return err
				}
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))
	}

	// Pre-stage b.N intents for fastDst so the benchmark measures pure ApplyResolution O(1) cost.
	startOp := seq + 1
	for i := 0; i < b.N; i += 500 {
		n := min(500, b.N-i)
		require.NoError(b, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
			for range n {
				seq++
				if err := outbox.StageNoopIntent(ov, ov, srcPart, partition.PartitionSeq(seq), fastDst, seq); err != nil {
					return err
				}
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		opID := partition.PartitionSeq(startOp + uint64(i))
		seq++
		if err := srcH.Apply(func(w *pebblepool.PartitionWriter) error {
			_, rErr := outbox.ApplyResolution(srcR, outbox.NewPebbleWriter(w), fastDst, opID, outbox.Accepted())
			return rErr
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq); err != nil {
			b.Fatal(err)
		}
	}
}

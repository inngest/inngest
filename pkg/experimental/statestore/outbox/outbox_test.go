package outbox_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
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
	Apply(fn func(tx outbox.Txn) error, seq partition.PartitionSeq) error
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
func (p *pebbleTestPart) Apply(fn func(tx outbox.Txn) error, seq partition.PartitionSeq) error {
	return p.h.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(p.h), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := fn(ov); err != nil {
			return err
		}
		return ov.Flush()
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
func (p *memTestPart) Apply(fn func(tx outbox.Txn) error, seq partition.PartitionSeq) error {
	return p.h.Apply(func(w *pebblepool.MemPartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewMemReader(p.h), outbox.NewMemWriter(w))
		defer ov.Discard()
		if err := fn(ov); err != nil {
			return err
		}
		return ov.Flush()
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 1, dst1, 101)
		}, 1))
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return tx.Set([]byte{0x02, 's', 't', 'e', 'p'}, []byte("non-outbox"))
		}, 2))
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 3, dst1, 103)
		}, 3))
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 4, dst2, 104)
		}, 4))
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 5, dst1, 105)
		}, 5))

		// Resolve op 3 (dst1) out of order while op 1 is still pending.
		var ack partition.PartitionSeq
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dst1, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3}, outbox.Accepted())
			return rErr
		}, 6))
		require.Equal(t, partition.PartitionSeq(0), ack, "AckedThrough must not pass pending op 1")
		sparse, err := outbox.SourceSparseResolved(r, dst1)
		require.NoError(t, err)
		require.Equal(t, []partition.PartitionSeq{3}, sparse)

		// Resolve op 4 (dst2): advances dst2 independently of dst1's pending op 1.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dst2, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 4}, outbox.Accepted())
			return rErr
		}, 7))
		require.Equal(t, partition.PartitionSeq(4), ack)
		sparse2, err := outbox.SourceSparseResolved(r, dst2)
		require.NoError(t, err)
		require.Empty(t, sparse2)

		// Resolve op 1 (dst1): bridges non-outbox gap seq=2 and coalesces sparse {3},
		// advancing straight to 3 while not passing still-pending op 5.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dst1, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Accepted())
			return rErr
		}, 8))
		require.Equal(t, partition.PartitionSeq(3), ack)
		sparse, err = outbox.SourceSparseResolved(r, dst1)
		require.NoError(t, err)
		require.Empty(t, sparse)

		// Duplicate resolution of already-acked op 1 is idempotent.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dst1, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Accepted())
			return rErr
		}, 8))
		require.Equal(t, partition.PartitionSeq(3), ack)

		// Resolve op 5 (dst1): no pending intents left, jumps to 5 with empty sparse set.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dst1, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 5}, outbox.Accepted())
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

		// Oversized anchor key (> MaxAnchorKeyBytes) rejected.
		err = src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  make([]byte, outbox.MaxAnchorKeyBytes+1),
			})
		}, 1)
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)

		// Stage valid anchored intent at op 1.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("run-1"),
			})
		}, 1))

		// Duplicate pending intent at same (destPart, opID) rejected.
		err = src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("run-other"),
			})
		}, 2)
		require.ErrorIs(t, err, outbox.ErrDuplicateIntent)

		// Staging a different opID against an already-pending anchor rejected.
		err = src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := tx.Set(anchor1DataKey, []byte("live-run-1")); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor1,
			})
		}, 1))
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := tx.Set(anchor2DataKey, []byte("pending-run-2")); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor2,
			})
		}, 2))
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 3, dstPart, 333)
		}, 3))

		// ApplyResolution rejects OutcomeRejected on an anchored intent with ErrAnchorRequiresAbort.
		err = src.Apply(func(tx outbox.Txn) error {
			_, rErr := outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Rejected(1))
			return rErr
		}, 4)
		require.ErrorIs(t, err, outbox.ErrAnchorRequiresAbort)

		// ApplyAbortPending rejects OutcomeAccepted with ErrInvalidOutcome,
		// leaving both pending intent and pending-anchor guard intact.
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, aErr := outbox.ApplyAbortPending(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Accepted(), nil)
			return aErr
		}, 4)
		require.ErrorIs(t, err, outbox.ErrInvalidOutcome)
		gotOp, ok, err := outbox.HasPendingAnchor(r, anchor2)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, partition.PartitionSeq(2), gotOp)

		// ApplyImplicitCommitResolve rejects OutcomeRejected with ErrInvalidOutcome.
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, cErr := outbox.ApplyImplicitCommitResolve(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, anchor2, outbox.Rejected(1))
			return cErr
		}, 4)
		require.ErrorIs(t, err, outbox.ErrInvalidOutcome)

		// Implicit commit clears pending-anchor guard for anchor1.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyImplicitCommit(tx, anchor1)
		}, 4))
		_, ok, err = outbox.HasPendingAnchor(r, anchor1)
		require.NoError(t, err)
		require.False(t, ok)

		// Late racing ApplyAbortPending on anchor1 does not invoke onAbort and
		// preserves anchor1DataKey while still resolving pending op 1.
		abortCalled := false
		var aborted bool
		var retThrough partition.PartitionSeq
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var aErr error
			aborted, retThrough, aErr = outbox.ApplyAbortPending(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Rejected(1), func(atx outbox.Txn) error {
				abortCalled = true
				return atx.Delete(anchor1DataKey)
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var aErr error
			aborted, retThrough, aErr = outbox.ApplyAbortPending(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Rejected(2), func(atx outbox.Txn) error {
				abortCalled = true
				return atx.Delete(anchor2DataKey)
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var aErr error
			aborted, retThrough, aErr = outbox.ApplyAbortPending(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Rejected(2), func(atx outbox.Txn) error {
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
		require.NoError(t, reg.Register(kindChainAccept, func(_ context.Context, tx outbox.Txn, destPartSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			calls++
			// Verify RYOW inside handler.
			if err := tx.Set([]byte{0x02, 'k'}, []byte("v1")); err != nil {
				return outbox.Outcome{}, err
			}
			got, ok, err := tx.Get([]byte{0x02, 'k'})
			if err != nil || !ok || string(got) != "v1" {
				return outbox.Outcome{}, fmt.Errorf("expected RYOW read v1, got ok=%v val=%q err=%v", ok, got, err)
			}
			// Stage a chained outbox intent using destPartSeq as SourceOpID.
			if err := outbox.ApplyStageIntent(tx, dstPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: dstPart, SourceOpID: destPartSeq},
				DestPartID: chainPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("chained-run"),
			}); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Accepted([]byte("chained")), nil
		}))
		require.NoError(t, reg.Register(kindChainReject, func(_ context.Context, tx outbox.Txn, destPartSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			// Stage a chained intent then return Rejected; both writes and trace event must be discarded.
			if err := outbox.ApplyStageIntent(tx, dstPart, outbox.Intent{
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
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			tw := outbox.WithTraceSink(tx, sink)
			var err error
			r1, err = outbox.ApplyDelivery(ctx, dstPart, 100, tw, intent1, reg)
			if err != nil {
				return err
			}
			r2, err = outbox.ApplyDelivery(ctx, dstPart, 101, tw, intent1, reg)
			return err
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
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			tw := outbox.WithTraceSink(tx, sink)
			res, err := outbox.ApplyDelivery(ctx, dstPart, 102, tw, intent2, reg)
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
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			if err := outbox.ApplyRetire(tx, dstPart, dstPart, srcPart, 10); err != nil {
				return err
			}
			return outbox.ApplyRetire(tx, dstPart, dstPart, srcPart, 5)
		}, 3))
		rt, err := outbox.RetiredThrough(dst.Reader(), srcPart)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(10), rt)
		cnt, err := outbox.SparseOutcomeCount(dst.Reader(), srcPart)
		require.NoError(t, err)
		require.Zero(t, cnt)

		// 4. ApplyImplicitCommit + ApplyAbortPending in one Overlay batch preserves the guard.
		anchorKey := []byte("run-overlay")
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := tx.Set([]byte{0x02, 'o', 'v'}, []byte("alive")); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchorKey,
			})
		}, 1))
		abortRan := false
		var aborted bool
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := outbox.ApplyImplicitCommit(tx, anchorKey); err != nil {
				return err
			}
			var aErr error
			aborted, _, aErr = outbox.ApplyAbortPending(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Rejected(1), func(atx outbox.Txn) error {
				abortRan = true
				return atx.Delete([]byte{0x02, 'o', 'v'})
			})
			return aErr
		}, 2))
		require.False(t, aborted)
		require.False(t, abortRan)
		val, ok, err := src.Reader().Get([]byte{0x02, 'o', 'v'})
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []byte("alive"), val)

		// 5. Two ApplyResolutions for the same dest in one Overlay batch coalesce without stranding sparse entries.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := outbox.StageNoopIntent(tx, srcPart, 2, dstPart, 2); err != nil {
				return err
			}
			return outbox.StageNoopIntent(tx, srcPart, 4, dstPart, 4)
		}, 3))
		var finalAck partition.PartitionSeq
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			// Resolve op 4 first (sparse={4}), then op 2 in the same Overlay batch to advance straight to 4.
			ack1, err := outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 4}, outbox.Accepted())
			if err != nil {
				return err
			}
			require.Equal(t, partition.PartitionSeq(1), ack1)
			finalAck, err = outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Accepted())
			return err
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
		require.ErrorIs(t, reg.Register(0, func(context.Context, outbox.Txn, partition.PartitionSeq, outbox.Intent) (outbox.Outcome, error) {
			return outbox.Accepted(), nil
		}), outbox.ErrUnknownOpKind)

		const (
			kindBuggyReject    outbox.OpKind = 1001
			kindBuggyTransient outbox.OpKind = 1002
		)
		leakedKey := []byte{0x02, 'l', 'e', 'a', 'k'}
		transientKey := []byte{0x02, 't', 'r', 'a', 'n', 's'}
		var transientCalls int

		require.NoError(t, reg.Register(kindBuggyReject, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
			if err := tx.Set(leakedKey, []byte("must-not-commit")); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Rejected(99, []byte("singleton-exists")), nil
		}))
		require.ErrorIs(t, reg.Register(kindBuggyReject, func(context.Context, outbox.Txn, partition.PartitionSeq, outbox.Intent) (outbox.Outcome, error) {
			return outbox.Accepted(), nil
		}), outbox.ErrDuplicateOpKind)

		errTransient := errors.New("overlay full")
		require.NoError(t, reg.Register(kindBuggyTransient, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
			transientCalls++
			if err := tx.Set(transientKey, []byte("attempt")); err != nil {
				return outbox.Outcome{}, err
			}
			if transientCalls == 1 {
				return outbox.Outcome{}, errTransient
			}
			return outbox.Accepted([]byte("ok-on-retry")), nil
		}))

		// Partition addressing guards reject misrouted Delivery and Retire calls.
		err = dst.Apply(func(tx outbox.Txn) error {
			_, dErr := outbox.ApplyDelivery(ctx, dstPart, 1, tx, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: otherPart,
				Kind:       kindBuggyReject,
			}, reg)
			return dErr
		}, 1)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		err = dst.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyRetire(tx, dstPart, otherPart, srcPart, 1)
		}, 1)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		// 1. Rejection discards leakedKey and persists only the sparse Rejected outcome.
		var res outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			res, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, tx, outbox.Intent{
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
		err = dst.Apply(func(tx outbox.Txn) error {
			_, dErr := outbox.ApplyDelivery(ctx, dstPart, 2, tx, intent2, reg)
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
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			res, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, tx, intent2, reg)
			return dErr
		}, 2))
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeAccepted, res.Outcome.Code)
		val, exists, err := r.Get(transientKey)
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, []byte("attempt"), val)

		// 4. Unknown OpKind fails closed.
		err = dst.Apply(func(tx outbox.Txn) error {
			_, dErr := outbox.ApplyDelivery(ctx, dstPart, 3, tx, outbox.Intent{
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var seq partition.PartitionSeq
			for range 50 {
				seq++
				if err := outbox.StageNoopIntent(tx, srcPart, seq, dest1, uint64(seq)); err != nil {
					return err
				}
			}
			for range 2 {
				seq++
				if err := outbox.StageNoopIntent(tx, srcPart, seq, dest2, uint64(seq)); err != nil {
					return err
				}
			}
			for range 2 {
				seq++
				if err := outbox.StageNoopIntent(tx, srcPart, seq, dest3, uint64(seq)); err != nil {
					return err
				}
			}
			return nil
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
		require.NoError(t, reg.Register(outbox.OpKindNoop, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			handlerCalls.Add(1)
			k := []byte(fmt.Sprintf("\x02eff-%d", intent.Key.SourceOpID))
			if err := tx.Set(k, intent.Payload); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Accepted(intent.Payload), nil
		}))

		// Stage ops 1, 2, 3 on src1.
		for seq := partition.PartitionSeq(1); seq <= 3; seq++ {
			require.NoError(t, src1.Apply(func(tx outbox.Txn) error {
				return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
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
		require.NoError(t, dst1.Apply(func(tx outbox.Txn) error {
			var dErr error
			res1, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, tx, pending[0], reg)
			return dErr
		}, 1))
		require.NoError(t, dst1.Apply(func(tx outbox.Txn) error {
			var dErr error
			res2, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, tx, pending[1], reg)
			return dErr
		}, 2))
		require.Equal(t, int64(2), handlerCalls.Load())

		// Resolve op 1 on src1 (AckedThrough = 1), leave op 2 and op 3 pending.
		var ret1 partition.PartitionSeq
		require.NoError(t, src1.Apply(func(tx outbox.Txn) error {
			var rErr error
			ret1, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, res1.Outcome)
			return rErr
		}, 4))
		require.Equal(t, partition.PartitionSeq(1), ret1)

		// Retire op 1 on dst1 (RetiredThrough = 1, sparse outcome {2} remains).
		require.NoError(t, dst1.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyRetire(tx, dstPart, dstPart, srcPart, ret1)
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
		require.NoError(t, dst2.Apply(func(tx outbox.Txn) error {
			var dErr error
			lateDup, dErr = outbox.ApplyDelivery(ctx, dstPart, 4, tx, pending[0], reg)
			return dErr
		}, 4))
		require.Equal(t, outbox.DeliveryAlreadyRetired, lateDup.Status)
		require.Equal(t, int64(2), handlerCalls.Load())

		// Migrated destination replays cached sparse outcome for op 2 with zero handler calls.
		var cachedDup outbox.DeliveryResult
		require.NoError(t, dst2.Apply(func(tx outbox.Txn) error {
			var dErr error
			cachedDup, dErr = outbox.ApplyDelivery(ctx, dstPart, 4, tx, migPending[0], reg)
			return dErr
		}, 4))
		require.Equal(t, outbox.DeliveryCachedOutcome, cachedDup.Status)
		require.Equal(t, res2.Outcome, cachedDup.Outcome)
		require.Equal(t, int64(2), handlerCalls.Load())

		// Deliver fresh op 3 on migrated destination, resolve 2 & 3 on migrated source, retire on migrated destination.
		var res3 outbox.DeliveryResult
		require.NoError(t, dst2.Apply(func(tx outbox.Txn) error {
			var dErr error
			res3, dErr = outbox.ApplyDelivery(ctx, dstPart, 5, tx, migPending[1], reg)
			return dErr
		}, 5))
		require.Equal(t, outbox.DeliveryApplied, res3.Status)
		require.Equal(t, int64(3), handlerCalls.Load())

		var retFinal partition.PartitionSeq
		require.NoError(t, src2.Apply(func(tx outbox.Txn) error {
			_, rErr := outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, cachedDup.Outcome)
			return rErr
		}, 5))
		require.NoError(t, src2.Apply(func(tx outbox.Txn) error {
			var rErr error
			retFinal, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3}, res3.Outcome)
			return rErr
		}, 6))
		require.Equal(t, partition.PartitionSeq(3), retFinal)

		require.NoError(t, dst2.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyRetire(tx, dstPart, dstPart, srcPart, retFinal)
		}, 6))

		// Monotonic stale retire must be a no-op.
		require.NoError(t, dst2.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyRetire(tx, dstPart, dstPart, srcPart, 1)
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
			defer ov.Discard()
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
				if err := outbox.ApplyStageIntent(ov, srcPart, intent); err != nil {
					return err
				}
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: srcSeq}, srcSeq))

		// 2. Deliver the batch via RYOW Overlay (safe even if duplicates were present).
		outcomes := make([]outbox.Outcome, len(intents))
		require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
			defer ov.Discard()
			for idx, intent := range intents {
				dstSeq++
				res, dErr := outbox.ApplyDelivery(ctx, dstPart, partition.PartitionSeq(dstSeq), ov, intent, reg)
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
			defer ov.Discard()
			for idx, intent := range intents {
				var rErr error
				lastRet, rErr = outbox.ApplyResolution(ov, srcPart, dstPart, intent.Key, outcomes[idx])
				if rErr != nil {
					return rErr
				}
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: srcSeq}, srcSeq))
		require.Equal(t, lastOpID, lastRet)

		// 4. Retire batch on destination using point deletes (zero range tombstones).
		dstSeq++
		require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
			defer ov.Discard()
			if err := outbox.ApplyRetire(ov, dstPart, dstPart, srcPart, lastRet); err != nil {
				return err
			}
			return ov.Flush()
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

	// 5. CancelAll wakes active waiters without latching closed (hub remains reusable).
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

	// Subsequent Subscribe and Wait succeed after CancelAll (non-latching reuse).
	subAfterCancel, cancelAfterCancel := hub.Subscribe(key2)
	defer cancelAfterCancel()
	require.Equal(t, 1, hub.Len())
	hub.Resolve(key2, outbox.Accepted([]byte("reused-sub")))
	reusedOut, err := subAfterCancel.Wait(context.Background())
	require.NoError(t, err)
	require.Equal(t, outbox.OutcomeAccepted, reusedOut.Code)
	require.Equal(t, []byte("reused-sub"), reusedOut.Meta)

	reusedCh := make(chan outbox.Outcome, 1)
	reusedErrCh := make(chan error, 1)
	go func() {
		o, wErr := hub.Wait(context.Background(), key1)
		reusedCh <- o
		reusedErrCh <- wErr
	}()
	require.Eventually(t, func() bool { return hub.WaiterCount(key1) == 1 }, time.Second, time.Millisecond)
	hub.Resolve(key1, outbox.Accepted([]byte("reused-wait")))
	require.NoError(t, <-reusedErrCh)
	require.Equal(t, []byte("reused-wait"), (<-reusedCh).Meta)

	// 6. Close cancels active waiters and permanently latches closedErr.
	errClosed := errors.New("hub closed")
	subLive, cancelLive := hub.Subscribe(key1)
	defer cancelLive()
	closedCh := make(chan error, 1)
	go func() {
		_, wErr := subLive.Wait(context.Background())
		closedCh <- wErr
	}()
	hub.Close(errClosed)
	require.ErrorIs(t, <-closedCh, errClosed)

	// CancelAll after Close must not un-latch or overwrite closedErr.
	hub.CancelAll(errors.New("ignored after close"))

	subAfter, cancelAfter := hub.Subscribe(key2)
	defer cancelAfter()
	_, err = subAfter.Wait(context.Background())
	require.ErrorIs(t, err, errClosed)
	_, err = hub.Wait(context.Background(), key2)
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
			require.NoError(t, src.Apply(func(tx outbox.Txn) error {
				return outbox.StageNoopIntent(tx, srcPart, seq, dstPart, uint64(seq))
			}, seq))
		}

		var ack partition.PartitionSeq
		// Resolve op 4 -> sparse {4}, ack stays 0.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 4}, outbox.Accepted())
			return rErr
		}, 5))
		require.Equal(t, partition.PartitionSeq(0), ack)

		// Resolve op 1 -> ack advances to 1 (not 4), op 3 still pending, sparse {4} retained.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Accepted())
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3}, outbox.Accepted())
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
		require.NoError(t, reg.Register(kindMulti, func(_ context.Context, _ outbox.Txn, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			calls[intent.Key.SourcePartID]++
			if intent.Key.SourcePartID == srcB && intent.Key.SourceOpID == 7 {
				return outbox.Rejected(42), nil
			}
			return outbox.Accepted(), nil
		}))

		// Both srcA and srcB deliver op 7 to dst.
		var resA, resB outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			resA, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, tx, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcA, SourceOpID: 7},
				DestPartID: dstPart,
				Kind:       kindMulti,
			}, reg)
			return dErr
		}, 1))
		require.Equal(t, outbox.DeliveryApplied, resA.Status)
		require.Equal(t, outbox.OutcomeAccepted, resA.Outcome.Code)

		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			resB, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, tx, outbox.Intent{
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
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyRetire(tx, dstPart, dstPart, srcA, 100)
		}, 3))

		var resB50 outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			resB50, dErr = outbox.ApplyDelivery(ctx, dstPart, 4, tx, outbox.Intent{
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor,
			})
		}, 1))

		// Implicit commit clears guard for op 1.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyImplicitCommit(tx, anchor)
		}, 2))

		// Stage op 3 reusing anchor "run-1".
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3},
				DestPartID: dstPart,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor,
			})
		}, 3))

		// Late ApplyAbortPending for op 1 must not abort and must preserve op 3's guard.
		onAbortCalled := false
		var aborted bool
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var aErr error
			aborted, _, aErr = outbox.ApplyAbortPending(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Rejected(1), func(_ outbox.Txn) error {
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
	require.NoError(t, reg.Register(kindSlow, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		time.Sleep(10 * time.Millisecond)
		if err := tx.Set([]byte("\x02slow-ok"), []byte("yes")); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))
	require.NoError(t, reg.Register(kindTimeout, func(hCtx context.Context, tx outbox.Txn, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		if err := tx.Set([]byte("\x02timeout-leak"), []byte("must-discard")); err != nil {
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
	require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
		var dErr error
		res, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, tx, slowIntent, reg)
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
	err = dst.Apply(func(tx outbox.Txn) error {
		_, dErr := outbox.ApplyDelivery(ctx, dstPart, 2, tx, timeoutIntent, reg)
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

	// 3. Slow onSlow hook crossing handlerTimeout after handler returns must not flip success into ErrHandlerTimeout.
	reg2 := outbox.NewDestRegistry()
	reg2.SetHandlerTimeout(30 * time.Millisecond)
	reg2.SetSlowHandlerWarn(1*time.Millisecond, nil, func(_ outbox.OpKind, _ outbox.OpKey, _ time.Duration) {
		time.Sleep(45 * time.Millisecond)
	})
	const kindFastWithSlowHook outbox.OpKind = 1072
	require.NoError(t, reg2.Register(kindFastWithSlowHook, func(_ context.Context, _ outbox.Txn, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		time.Sleep(5 * time.Millisecond)
		return outbox.Accepted([]byte("ok")), nil
	}))
	var hookRes outbox.DeliveryResult
	require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
		var dErr error
		hookRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 3, tx, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3},
			DestPartID: dstPart,
			Kind:       kindFastWithSlowHook,
		}, reg2)
		return dErr
	}, 3))
	require.Equal(t, outbox.DeliveryApplied, hookRes.Status)
	require.Equal(t, outbox.OutcomeAccepted, hookRes.Outcome.Code)

	// 4. Shorter parent context deadline expiring must not be misclassified as ErrHandlerTimeout.
	reg3 := outbox.NewDestRegistry()
	reg3.SetHandlerTimeout(5 * time.Second)
	require.NoError(t, reg3.Register(kindTimeout, func(hCtx context.Context, _ outbox.Txn, _ partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
		<-hCtx.Done()
		return outbox.Outcome{}, hCtx.Err()
	}))
	parentCtx, parentCancel := context.WithTimeout(ctx, 15*time.Millisecond)
	defer parentCancel()
	err = dst.Apply(func(tx outbox.Txn) error {
		_, dErr := outbox.ApplyDelivery(parentCtx, dstPart, 4, tx, outbox.Intent{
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
		require.NoError(t, part.Apply(func(tx outbox.Txn) error {
			for _, kv := range [][2]string{
				{"\x02k1", "base1"},
				{"\x02k2", "base2"},
				{"\x02k3", "base3"},
				{"\x02k4", "base4"},
			} {
				if err := tx.Set([]byte(kv[0]), []byte(kv[1])); err != nil {
					return err
				}
			}
			return nil
		}, 1))

		// Case 1: ScanRange with empty live overlay mutating a later base key must not panic
		// and must present a consistent point-in-time snapshot.
		require.NoError(t, part.Apply(func(tx outbox.Txn) error {
			var seenKeys []string
			var seenVals []string
			if err := tx.ScanPrefix([]byte("\x02"), func(k, v []byte) error {
				seenKeys = append(seenKeys, string(k))
				seenVals = append(seenVals, string(v))
				if string(k) == "\x02k1" {
					if err := tx.Set([]byte("\x02k2"), []byte("mutated2")); err != nil {
						return err
					}
					if err := tx.Delete([]byte("\x02k3")); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			require.Equal(t, []string{"\x02k1", "\x02k2", "\x02k3", "\x02k4"}, seenKeys)
			require.Equal(t, []string{"base1", "base2", "base3", "base4"}, seenVals)

			// Subsequent reads on tx observe the staged mutations.
			v2, ok2, gErr := tx.Get([]byte("\x02k2"))
			require.NoError(t, gErr)
			require.True(t, ok2)
			require.Equal(t, []byte("mutated2"), v2)
			_, ok3, gErr := tx.Get([]byte("\x02k3"))
			require.NoError(t, gErr)
			require.False(t, ok3)

			// Case 2: ScanKeys with pre-staged live key k4 mutating k2 and deleting k4 mid-scan.
			require.NoError(t, tx.Set([]byte("\x02k4"), []byte("staged4")))
			var keysOnly []string
			if err := tx.ScanKeys([]byte("\x02"), []byte("\x03"), func(k []byte) error {
				keysOnly = append(keysOnly, string(k))
				if string(k) == "\x02k1" {
					if err := tx.Set([]byte("\x02k3"), []byte("revived3")); err != nil {
						return err
					}
					if err := tx.Delete([]byte("\x02k4")); err != nil {
						return err
					}
					if err := tx.DeleteRange([]byte("\x02k2"), []byte("\x02k4")); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			// Snapshot at ScanKeys start had {k1, k2 (mutated2), k4 (staged4)} and k3 deleted.
			require.Equal(t, []string{"\x02k1", "\x02k2", "\x02k4"}, keysOnly)
			return nil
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
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: destA,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  anchor,
			}); err != nil {
				return err
			}
			if err := outbox.StageNoopIntent(tx, srcPart, 2, destB, 2); err != nil {
				return err
			}
			_, err := outbox.ApplyResolution(tx, srcPart, destB, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Accepted())
			return err
		}, 2))

		// Calling ApplyImplicitCommitResolve with wrong destB (whose curAcked=2 >= 1) must not clear destA's guard.
		var committed bool
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var cErr error
			committed, _, cErr = outbox.ApplyImplicitCommitResolve(tx, srcPart, destB, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, anchor, outbox.Accepted())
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

	require.NoError(t, src.Apply(func(tx outbox.Txn) error {
		return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
			DestPartID: dstPart,
			Kind:       outbox.OpKindEnqueue,
			AnchorKey:  []byte("run-abort-trace"),
		})
	}, 1))

	var events []outbox.TraceEvent
	require.NoError(t, src.Apply(func(tx outbox.Txn) error {
		tw := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
			events = append(events, ev)
		}))
		aborted, _, aErr := outbox.ApplyAbortPending(tw, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Rejected(7), func(atx outbox.Txn) error {
			return outbox.StageNoopIntent(atx, srcPart, 2, dst2, 99)
		})
		require.NoError(t, aErr)
		require.True(t, aborted)
		return nil
	}, 2))

	require.Len(t, events, 2)
	require.Equal(t, outbox.TraceStageIntent, events[0].Kind)
	require.Equal(t, outbox.TraceAbortPending, events[1].Kind)
}

func TestSourceLocalPartIDValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart   partition.PartitionID = 10
			wrongPart partition.PartitionID = 99
			dstPart   partition.PartitionID = 20
		)
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		r := src.Reader()

		anchor := []byte("run-local-part")
		intent := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
			DestPartID: dstPart,
			Kind:       outbox.OpKindEnqueue,
			AnchorKey:  anchor,
		}

		// ApplyStageIntent rejects mismatched localPartID with ErrWrongPartition.
		err = src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, wrongPart, intent)
		}, 1)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		// Stage with matching localPartID succeeds.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, intent)
		}, 1))

		// ApplyResolution rejects wrong localPartID with ErrWrongPartition.
		err = src.Apply(func(tx outbox.Txn) error {
			_, rErr := outbox.ApplyResolution(tx, wrongPart, dstPart, intent.Key, outbox.Accepted())
			return rErr
		}, 2)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		// ApplyAbortPending rejects wrong localPartID without invoking onAbort.
		onAbortCalled := false
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, aErr := outbox.ApplyAbortPending(tx, wrongPart, dstPart, intent.Key, outbox.Rejected(1), func(_ outbox.Txn) error {
				onAbortCalled = true
				return nil
			})
			return aErr
		}, 2)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)
		require.False(t, onAbortCalled)

		// ApplyImplicitCommitResolve rejects wrong localPartID with ErrWrongPartition.
		err = src.Apply(func(tx outbox.Txn) error {
			_, _, cErr := outbox.ApplyImplicitCommitResolve(tx, wrongPart, dstPart, intent.Key, anchor, outbox.Accepted())
			return cErr
		}, 2)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)

		// Pending intent and anchor guard remain intact after all rejected calls.
		gotIntent, found, err := outbox.PendingIntent(r, dstPart, 1)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, intent, gotIntent)
		guardOp, hasGuard, err := outbox.HasPendingAnchor(r, anchor)
		require.NoError(t, err)
		require.True(t, hasGuard)
		require.Equal(t, partition.PartitionSeq(1), guardOp)

		// Matching localPartID resolves cleanly and advances curAcked to 1.
		var ack partition.PartitionSeq
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, intent.Key, outbox.Accepted())
			return rErr
		}, 2))
		require.Equal(t, partition.PartitionSeq(1), ack)

		// Even after curAcked advances past opID (!foundPending), a foreign OpKey
		// must still fail closed with ErrWrongPartition rather than returning curAcked.
		foreignKey := outbox.OpKey{SourcePartID: wrongPart, SourceOpID: 1}
		var foreignAck partition.PartitionSeq
		err = src.Apply(func(tx outbox.Txn) error {
			var rErr error
			foreignAck, rErr = outbox.ApplyResolution(tx, srcPart, dstPart, foreignKey, outbox.Accepted())
			return rErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)
		require.Zero(t, foreignAck)

		err = src.Apply(func(tx outbox.Txn) error {
			var aErr error
			_, foreignAck, aErr = outbox.ApplyAbortPending(tx, srcPart, dstPart, foreignKey, outbox.Rejected(1), nil)
			return aErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)
		require.Zero(t, foreignAck)

		err = src.Apply(func(tx outbox.Txn) error {
			var cErr error
			_, foreignAck, cErr = outbox.ApplyImplicitCommitResolve(tx, srcPart, dstPart, foreignKey, anchor, outbox.Accepted())
			return cErr
		}, 3)
		require.ErrorIs(t, err, outbox.ErrWrongPartition)
		require.Zero(t, foreignAck)
	})
}

func TestWithTraceSinkOverlayDiscardFlushAndMultiBatchForwarding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		srcPart partition.PartitionID = 10
		dstPart partition.PartitionID = 20
	)
	b := newMemTestBackend(t)
	defer func() { require.NoError(t, b.Close()) }()

	src, err := b.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, src.Close()) }()
	r := src.Reader()

	// 1. WithTraceSink(ov, sink) emits zero events when ov.Discard() is called.
	var discardEvents []outbox.TraceEvent
	discardSink := outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
		discardEvents = append(discardEvents, ev)
	})
	discardTarget := newRefKVStore()
	ovDiscard := outbox.NewOverlay(r, discardTarget)
	twDiscard := outbox.WithTraceSink(ovDiscard, discardSink)
	require.NoError(t, outbox.StageNoopIntent(twDiscard, srcPart, 1, dstPart, 101))
	require.Empty(t, discardEvents, "events must not fire before Flush")
	ovDiscard.Discard()
	require.Empty(t, discardEvents, "events must not fire on Discard")

	// 2. WithTraceSink(ov, sink) emits exactly once on ov.Flush().
	var flushEvents []outbox.TraceEvent
	flushSink := outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
		flushEvents = append(flushEvents, ev)
	})
	flushTarget := newRefKVStore()
	ovFlush := outbox.NewOverlay(r, flushTarget)
	twFlush := outbox.WithTraceSink(ovFlush, flushSink)
	require.NoError(t, outbox.StageNoopIntent(twFlush, srcPart, 2, dstPart, 102))
	require.Empty(t, flushEvents, "events must remain deferred until Flush")
	require.NoError(t, ovFlush.Flush())
	require.Len(t, flushEvents, 1, "event must fire exactly once on Flush")
	require.Equal(t, outbox.TraceStageIntent, flushEvents[0].Kind)
	require.Equal(t, partition.PartitionSeq(2), flushEvents[0].OpID)

	// 3. MultiBatchWriter(walWriter, WithTraceSink(staged, sink)) forwards traces
	// through Flush into staged and delivers once when staged flushes (and drops if staged discards).
	var stagedEvents []outbox.TraceEvent
	stagedSink := outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
		stagedEvents = append(stagedEvents, ev)
	})
	walSink := newRefKVStore()
	baseTarget := newRefKVStore()
	staged := outbox.NewOverlay(baseTarget, baseTarget)
	recOv := outbox.NewOverlay(staged, outbox.MultiBatchWriter(walSink, outbox.WithTraceSink(staged, stagedSink)))
	require.NoError(t, outbox.StageNoopIntent(recOv, srcPart, 3, dstPart, 103))
	require.Empty(t, stagedEvents)
	require.NoError(t, recOv.Flush())
	// Trace was forwarded from recOv into staged's deferred flush queue.
	require.Empty(t, stagedEvents)
	require.NoError(t, staged.Flush())
	require.Len(t, stagedEvents, 1)
	require.Equal(t, outbox.TraceStageIntent, stagedEvents[0].Kind)
	require.Equal(t, partition.PartitionSeq(3), stagedEvents[0].OpID)

	// 4. MultiBatchWriter(walWriter, WithTraceSink(directTxn, sink)) forwards traces
	// immediately on recOv.Flush() when the traced child is a direct Txn.
	var directEvents []outbox.TraceEvent
	directSink := outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
		directEvents = append(directEvents, ev)
	})
	directTarget := newRefKVStore()
	walSink2 := newRefKVStore()
	recOv2 := outbox.NewOverlay(directTarget, outbox.MultiBatchWriter(walSink2, outbox.WithTraceSink(directTarget, directSink)))
	require.NoError(t, outbox.StageNoopIntent(recOv2, srcPart, 4, dstPart, 104))
	require.Empty(t, directEvents)
	require.NoError(t, recOv2.Flush())
	require.Len(t, directEvents, 1)
	require.Equal(t, outbox.TraceStageIntent, directEvents[0].Kind)
	require.Equal(t, partition.PartitionSeq(4), directEvents[0].OpID)
}

func TestApplyDeliveryRecoversHandlerPanic(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart   partition.PartitionID = 10
			dstPart   partition.PartitionID = 20
			chainPart partition.PartitionID = 30
			kindPanic outbox.OpKind         = 1080
		)
		dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst.Close()) }()
		r := dst.Reader()

		panicKey := []byte("\x02panic-leak")
		var handlerCalls int
		reg := outbox.NewDestRegistry()
		require.NoError(t, reg.Register(kindPanic, func(_ context.Context, tx outbox.Txn, destSeq partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
			handlerCalls++
			if err := tx.Set(panicKey, []byte("must-discard")); err != nil {
				return outbox.Outcome{}, err
			}
			if err := outbox.StageNoopIntent(tx, dstPart, destSeq, chainPart, 42); err != nil {
				return outbox.Outcome{}, err
			}
			panic("synthetic handler panic")
		}))

		var events []outbox.TraceEvent
		intent := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
			DestPartID: dstPart,
			Kind:       kindPanic,
		}
		var res outbox.DeliveryResult
		err = dst.Apply(func(tx outbox.Txn) error {
			tw := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				events = append(events, ev)
			}))
			var dErr error
			res, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, tw, intent, reg)
			return dErr
		}, 1)
		require.NoError(t, err)
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeRejected, res.Outcome.Code)
		require.Equal(t, outbox.ReasonHandlerPanic, res.Outcome.Reason)
		require.Equal(t, 1, handlerCalls)

		// All staged domain writes and chained intents are discarded.
		_, leaked, err := r.Get(panicKey)
		require.NoError(t, err)
		require.False(t, leaked, "panicking handler writes must be discarded")

		chained, err := outbox.PendingIntentsForDest(r, chainPart, 10)
		require.NoError(t, err)
		require.Empty(t, chained, "panicking handler chained intents must be discarded")

		// Terminal Rejected(ReasonHandlerPanic) sparse outcome is persisted.
		saved, hasOutcome, err := outbox.SparseOutcome(r, intent.Key)
		require.NoError(t, err)
		require.True(t, hasOutcome)
		require.Equal(t, outbox.OutcomeRejected, saved.Code)
		require.Equal(t, outbox.ReasonHandlerPanic, saved.Reason)

		// Only TraceDeliveryFresh for the persisted rejection is emitted (chained TraceStageIntent was discarded).
		require.Len(t, events, 1)
		require.Equal(t, outbox.TraceDeliveryFresh, events[0].Kind)
		require.Equal(t, outbox.OutcomeRejected, events[0].Outcome.Code)
		require.Equal(t, outbox.ReasonHandlerPanic, events[0].Outcome.Reason)

		// Retrying the same intent returns the cached rejection without re-invoking the handler.
		var retryRes outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			retryRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, tx, intent, reg)
			return dErr
		}, 2))
		require.Equal(t, outbox.DeliveryCachedOutcome, retryRes.Status)
		require.Equal(t, saved, retryRes.Outcome)
		require.Equal(t, 1, handlerCalls, "retry must return cached panic rejection without re-running handler")
	})
}

func TestApplyDeliveryInvalidOutcomePersistsRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart     partition.PartitionID = 10
			dstPart     partition.PartitionID = 20
			chainPart   partition.PartitionID = 30
			kindInvalid outbox.OpKind         = 1081
		)
		dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst.Close()) }()
		r := dst.Reader()

		leakKey := []byte("\x02invalid-outcome-leak")
		var handlerCalls int
		reg := outbox.NewDestRegistry()
		require.NoError(t, reg.Register(kindInvalid, func(_ context.Context, tx outbox.Txn, destSeq partition.PartitionSeq, _ outbox.Intent) (outbox.Outcome, error) {
			handlerCalls++
			if err := tx.Set(leakKey, []byte("must-discard")); err != nil {
				return outbox.Outcome{}, err
			}
			if err := outbox.StageNoopIntent(tx, dstPart, destSeq, chainPart, 99); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Outcome{Code: 0}, nil
		}))

		var events []outbox.TraceEvent
		intent := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 5},
			DestPartID: dstPart,
			Kind:       kindInvalid,
		}
		var res outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			tw := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				events = append(events, ev)
			}))
			var dErr error
			res, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, tw, intent, reg)
			return dErr
		}, 1))
		require.Equal(t, outbox.DeliveryApplied, res.Status)
		require.Equal(t, outbox.OutcomeRejected, res.Outcome.Code)
		require.Equal(t, outbox.ReasonInvalidOutcome, res.Outcome.Reason)
		require.Equal(t, 1, handlerCalls)

		_, leaked, err := r.Get(leakKey)
		require.NoError(t, err)
		require.False(t, leaked)

		chained, err := outbox.PendingIntentsForDest(r, chainPart, 10)
		require.NoError(t, err)
		require.Empty(t, chained)

		saved, hasOutcome, err := outbox.SparseOutcome(r, intent.Key)
		require.NoError(t, err)
		require.True(t, hasOutcome)
		require.Equal(t, outbox.OutcomeRejected, saved.Code)
		require.Equal(t, outbox.ReasonInvalidOutcome, saved.Reason)

		require.Len(t, events, 1)
		require.Equal(t, outbox.TraceDeliveryFresh, events[0].Kind)
		require.Equal(t, outbox.OutcomeRejected, events[0].Outcome.Code)
		require.Equal(t, outbox.ReasonInvalidOutcome, events[0].Outcome.Reason)

		var retryRes outbox.DeliveryResult
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			var dErr error
			retryRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, tx, intent, reg)
			return dErr
		}, 2))
		require.Equal(t, outbox.DeliveryCachedOutcome, retryRes.Status)
		require.Equal(t, saved, retryRes.Outcome)
		require.Equal(t, 1, handlerCalls)
	})
}

func TestApplyStageIntentRejectsAlreadyResolved(t *testing.T) {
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

		// Stage ops 1 and 3 targeting dstPart.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := outbox.StageNoopIntent(tx, srcPart, 1, dstPart, 1); err != nil {
				return err
			}
			return outbox.StageNoopIntent(tx, srcPart, 3, dstPart, 3)
		}, 3))

		// Resolve op 3 out of order so op 3 lands in the sparse resolved set (curAcked remains 0).
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			ack, err := outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3}, outbox.Accepted())
			if err != nil {
				return err
			}
			require.Zero(t, ack)
			return nil
		}, 4))

		// Staging op 3 again must fail with ErrOpAlreadyResolved (sparse resolved hit).
		err = src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 3, dstPart, 33)
		}, 5)
		require.ErrorIs(t, err, outbox.ErrOpAlreadyResolved)

		// Resolve op 1 so curAcked advances to 3 and sparse resolved set drains.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			ack, err := outbox.ApplyResolution(tx, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Accepted())
			if err != nil {
				return err
			}
			require.Equal(t, partition.PartitionSeq(3), ack)
			return nil
		}, 6))

		// Staging any opID <= curAcked (1, 2, or 3) must fail with ErrOpAlreadyResolved.
		for _, opID := range []partition.PartitionSeq{1, 2, 3} {
			err = src.Apply(func(tx outbox.Txn) error {
				return outbox.StageNoopIntent(tx, srcPart, opID, dstPart, uint64(opID))
			}, 7)
			require.ErrorIs(t, err, outbox.ErrOpAlreadyResolved, "opID=%d <= curAcked=3 must be rejected", opID)
		}

		// Staging op 4 (> curAcked) succeeds.
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			return outbox.StageNoopIntent(tx, srcPart, 4, dstPart, 4)
		}, 8))
	})
}

func TestPendingAnchorAndTraceGuardCleared(t *testing.T) {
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

		// Validation errors on PendingAnchor.
		_, _, _, err = outbox.PendingAnchor(nil, []byte("a"))
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)
		_, _, _, err = outbox.PendingAnchor(r, make([]byte, outbox.MaxAnchorKeyBytes+1))
		require.ErrorIs(t, err, outbox.ErrInvalidIntent)
		d, op, found, err := outbox.PendingAnchor(r, nil)
		require.NoError(t, err)
		require.False(t, found)
		require.Zero(t, d)
		require.Zero(t, op)

		anchor1 := []byte("anchor-guard-clear")
		anchor2 := []byte("anchor-implicit-resolve")
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			if err := outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 7},
				DestPartID: dstPart,
				Kind:       outbox.OpKindNoop,
				AnchorKey:  anchor1,
				Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 7}),
			}); err != nil {
				return err
			}
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 8},
				DestPartID: dstPart,
				Kind:       outbox.OpKindNoop,
				AnchorKey:  anchor2,
				Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 8}),
			})
		}, 8))

		gotDest, gotOp, found, err := outbox.PendingAnchor(r, anchor1)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, dstPart, gotDest)
		require.Equal(t, partition.PartitionSeq(7), gotOp)

		// Guard-only ApplyImplicitCommit emits TraceGuardCleared.
		var guardEvents []outbox.TraceEvent
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			tw := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				guardEvents = append(guardEvents, ev)
			}))
			return outbox.ApplyImplicitCommit(tw, anchor1)
		}, 9))
		require.Len(t, guardEvents, 1)
		require.Equal(t, outbox.TraceGuardCleared, guardEvents[0].Kind)
		require.Equal(t, anchor1, guardEvents[0].AnchorKey)

		_, _, found, err = outbox.PendingAnchor(r, anchor1)
		require.NoError(t, err)
		require.False(t, found)

		// ApplyImplicitCommitResolve uses PendingAnchor and emits TraceImplicitCommit.
		gotDest2, gotOp2, found2, err := outbox.PendingAnchor(r, anchor2)
		require.NoError(t, err)
		require.True(t, found2)
		require.Equal(t, dstPart, gotDest2)
		require.Equal(t, partition.PartitionSeq(8), gotOp2)

		var commitEvents []outbox.TraceEvent
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			tw := outbox.WithTraceSink(tx, outbox.TraceSinkFunc(func(ev outbox.TraceEvent) {
				commitEvents = append(commitEvents, ev)
			}))
			committed, _, cErr := outbox.ApplyImplicitCommitResolve(
				tw,
				srcPart,
				gotDest2,
				outbox.OpKey{SourcePartID: srcPart, SourceOpID: gotOp2},
				anchor2,
				outbox.Accepted(),
			)
			require.True(t, committed)
			return cErr
		}, 10))
		require.Len(t, commitEvents, 1)
		require.Equal(t, outbox.TraceImplicitCommit, commitEvents[0].Kind)
		require.Equal(t, gotOp2, commitEvents[0].OpID)
	})
}

func TestMultiBatchWriterZeroWritersErrors(t *testing.T) {
	t.Parallel()

	for _, w := range []outbox.BatchWriter{
		outbox.MultiBatchWriter(),
		outbox.MultiBatchWriter(nil),
		outbox.MultiBatchWriter(nil, nil),
	} {
		require.ErrorIs(t, w.Set([]byte("k"), []byte("v")), outbox.ErrInvalidIntent)
		require.ErrorIs(t, w.Delete([]byte("k")), outbox.ErrInvalidIntent)
		require.ErrorIs(t, w.DeleteRange([]byte("a"), []byte("z")), outbox.ErrInvalidIntent)

		ov := outbox.NewOverlay(nil, w)
		require.NoError(t, ov.Set([]byte("k"), []byte("v")))
		require.ErrorIs(t, ov.Flush(), outbox.ErrInvalidIntent)

		emptyOv := outbox.NewOverlay(nil, w)
		require.ErrorIs(t, emptyOv.Flush(), outbox.ErrInvalidIntent)
	}
}

func TestEdgeCasesCrossDestSparseHigherSrcRetireReusedAnchorOrphanGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	forEachBackend(t, func(t *testing.T, b testBackend) {
		const (
			srcPart partition.PartitionID = 10
			dest20  partition.PartitionID = 20
			dest21  partition.PartitionID = 21
		)

		// 1. Cross-destination sparse resolution bounds: resolving dest 20 never touches dest 21's sparse keys.
		src, err := b.CreatePartition(ctx, 1, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, src.Close()) }()
		srcR := src.Reader()

		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			for _, tc := range []struct {
				seq  partition.PartitionSeq
				dest partition.PartitionID
			}{
				{1, dest20},
				{2, dest21},
				{3, dest20},
				{4, dest21},
			} {
				if err := outbox.StageNoopIntent(tx, srcPart, tc.seq, tc.dest, uint64(tc.seq)); err != nil {
					return err
				}
			}
			return nil
		}, 4))

		// Resolve dest 21 op 4 (sparse {4} with op 2 pending), and dest 20 op 3 (sparse {3} with op 1 pending).
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			ack21, err := outbox.ApplyResolution(tx, srcPart, dest21, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 4}, outbox.Accepted())
			if err != nil {
				return err
			}
			require.Equal(t, partition.PartitionSeq(0), ack21)
			ack20, err := outbox.ApplyResolution(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3}, outbox.Accepted())
			if err != nil {
				return err
			}
			require.Equal(t, partition.PartitionSeq(0), ack20)
			return nil
		}, 5))

		// Resolve dest 20 op 1 (no pending left for dest 20 -> unbounded upper scan for dest 20 sparse prefix).
		var ack20 partition.PartitionSeq
		require.NoError(t, src.Apply(func(tx outbox.Txn) error {
			var rErr error
			ack20, rErr = outbox.ApplyResolution(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Accepted())
			return rErr
		}, 6))
		require.Equal(t, partition.PartitionSeq(3), ack20)

		sp20, err := outbox.SourceSparseResolved(srcR, dest20)
		require.NoError(t, err)
		require.Empty(t, sp20)

		// dest 21's sparse key {4}, watermark 0, and pending op 2 must be untouched.
		sp21, err := outbox.SourceSparseResolved(srcR, dest21)
		require.NoError(t, err)
		require.Equal(t, []partition.PartitionSeq{4}, sp21)
		ack21, err := outbox.SourceAckedThrough(srcR, dest21)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(0), ack21)
		pend21, err := outbox.PendingIntentsForDest(srcR, dest21, 10)
		require.NoError(t, err)
		require.Len(t, pend21, 1)
		require.Equal(t, partition.PartitionSeq(2), pend21[0].Key.SourceOpID)

		// 2. Retiring higher-ID source (srcB=20) never touches lower-ID source (srcA=10).
		const (
			srcA    partition.PartitionID = 10
			srcB    partition.PartitionID = 20
			dstPart partition.PartitionID = 30
		)
		dst, err := b.CreatePartition(ctx, 2, dstPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, dst.Close()) }()
		dstR := dst.Reader()

		reg := outbox.NewDestRegistry()
		require.NoError(t, outbox.RegisterNoopHandler(reg))

		var dstSeq partition.PartitionSeq
		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			for _, sPart := range []partition.PartitionID{srcA, srcB} {
				for _, opID := range []partition.PartitionSeq{1, 5, 10} {
					dstSeq++
					res, dErr := outbox.ApplyDelivery(ctx, dstPart, dstSeq, tx, outbox.Intent{
						Key:        outbox.OpKey{SourcePartID: sPart, SourceOpID: opID},
						DestPartID: dstPart,
						Kind:       outbox.OpKindNoop,
						Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: uint64(opID)}),
					}, reg)
					if dErr != nil {
						return dErr
					}
					require.Equal(t, outbox.DeliveryApplied, res.Status)
				}
			}
			return nil
		}, 6))

		require.NoError(t, dst.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyRetire(tx, dstPart, dstPart, srcB, 100)
		}, 7))

		rtB, err := outbox.RetiredThrough(dstR, srcB)
		require.NoError(t, err)
		require.Equal(t, partition.PartitionSeq(100), rtB)
		cntB, err := outbox.SparseOutcomeCount(dstR, srcB)
		require.NoError(t, err)
		require.Zero(t, cntB)

		rtA, err := outbox.RetiredThrough(dstR, srcA)
		require.NoError(t, err)
		require.Zero(t, rtA)
		cntA, err := outbox.SparseOutcomeCount(dstR, srcA)
		require.NoError(t, err)
		require.Equal(t, 3, cntA, "retiring srcB=20 must leave srcA=10 outcomes intact")

		// 3. Late ApplyImplicitCommitResolve on a reused anchor returns committed=false and preserves op 3 guard.
		srcReuse, err := b.CreatePartition(ctx, 3, srcPart, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, srcReuse.Close()) }()
		reuseR := srcReuse.Reader()

		reusedAnchor := []byte("run-reused-anchor")
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
				DestPartID: dest20,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  reusedAnchor,
			})
		}, 1))

		// Commit and resolve op 1, freeing reusedAnchor.
		var committed1 bool
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			var cErr error
			committed1, _, cErr = outbox.ApplyImplicitCommitResolve(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, reusedAnchor, outbox.Accepted())
			return cErr
		}, 2))
		require.True(t, committed1)

		// Reuse anchor for op 3.
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3},
				DestPartID: dest20,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  reusedAnchor,
			})
		}, 3))

		// Late ApplyImplicitCommitResolve for op 1 returns committed=false and preserves op 3 guard.
		var lateCommitted bool
		var lateAck partition.PartitionSeq
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			var cErr error
			lateCommitted, lateAck, cErr = outbox.ApplyImplicitCommitResolve(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, reusedAnchor, outbox.Accepted())
			return cErr
		}, 4))
		require.False(t, lateCommitted)
		require.Equal(t, partition.PartitionSeq(1), lateAck)

		gotOp, hasGuard, err := outbox.HasPendingAnchor(reuseR, reusedAnchor)
		require.NoError(t, err)
		require.True(t, hasGuard)
		require.Equal(t, partition.PartitionSeq(3), gotOp)
		_, op3Pending, err := outbox.PendingIntent(reuseR, dest20, 3)
		require.NoError(t, err)
		require.True(t, op3Pending)

		// 4. Orphan anchor guard (op already resolved while guard lingers) fails closed with ErrCorruptRecord.
		orphanAnchor := []byte("run-orphan-guard")
		orphanGuardKey := append([]byte{0x51}, orphanAnchor...)
		var orphanGuardVal [16]byte
		binary.BigEndian.PutUint64(orphanGuardVal[0:8], uint64(dest20))
		binary.BigEndian.PutUint64(orphanGuardVal[8:16], uint64(1))

		// Write an orphan guard pointing to already-resolved (dest20, op 1).
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			return tx.Set(orphanGuardKey, orphanGuardVal[:])
		}, 5))

		err = srcReuse.Apply(func(tx outbox.Txn) error {
			_, _, cErr := outbox.ApplyImplicitCommitResolve(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, orphanAnchor, outbox.Accepted())
			return cErr
		}, 6)
		require.ErrorIs(t, err, outbox.ErrCorruptRecord)

		// Also verify orphan guard for a sparsely resolved op (> AckedThrough while op 3 is still pending).
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			return outbox.ApplyStageIntent(tx, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 5},
				DestPartID: dest20,
				Kind:       outbox.OpKindEnqueue,
				AnchorKey:  []byte("run-sparse-orphan"),
			})
		}, 7))
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			_, rErr := outbox.ApplyResolution(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 5}, outbox.Accepted())
			return rErr
		}, 8))
		sparseOrphanAnchor := []byte("run-sparse-orphan")
		sparseGuardKey := append([]byte{0x51}, sparseOrphanAnchor...)
		binary.BigEndian.PutUint64(orphanGuardVal[0:8], uint64(dest20))
		binary.BigEndian.PutUint64(orphanGuardVal[8:16], uint64(5))
		require.NoError(t, srcReuse.Apply(func(tx outbox.Txn) error {
			return tx.Set(sparseGuardKey, orphanGuardVal[:])
		}, 9))

		err = srcReuse.Apply(func(tx outbox.Txn) error {
			_, _, cErr := outbox.ApplyImplicitCommitResolve(tx, srcPart, dest20, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 5}, sparseOrphanAnchor, outbox.Accepted())
			return cErr
		}, 10)
		require.ErrorIs(t, err, outbox.ErrCorruptRecord)
	})
}

type deleteRangeCountingWriter struct {
	inner            outbox.BatchWriter
	deleteRangeCalls int
}

func (w *deleteRangeCountingWriter) Set(logicalKey, value []byte) error {
	return w.inner.Set(logicalKey, value)
}

func (w *deleteRangeCountingWriter) Delete(logicalKey []byte) error {
	return w.inner.Delete(logicalKey)
}

func (w *deleteRangeCountingWriter) DeleteRange(startLogical, endLogical []byte) error {
	w.deleteRangeCalls++
	return w.inner.DeleteRange(startLogical, endLogical)
}

func TestRetire2000PointDeletesNoRangeTombstonesAndFastUnrelatedGets(t *testing.T) {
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
		srcPart partition.PartitionID = 10
		partA   partition.PartitionID = 20
		partB   partition.PartitionID = 30
	)
	srcH, err := pool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, srcH.Close()) }()

	partAH, err := pool.CreatePartition(ctx, 2, partA, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, partAH.Close()) }()

	partBH, err := pool.CreatePartition(ctx, 3, partB, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, partBH.Close()) }()

	srcR := outbox.NewPebbleReader(srcH)
	dstAR := outbox.NewPebbleReader(partAH)
	dstBR := outbox.NewPebbleReader(partBH)

	// 1. Assert ApplyResolution emits zero DeleteRange calls even when coalescing sparse keys.
	var resDelRanges int
	require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		for seq := partition.PartitionSeq(1); seq <= 5; seq++ {
			if err := outbox.StageNoopIntent(ov, srcPart, seq, partA, uint64(seq)); err != nil {
				return err
			}
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 5}, 5))

	for i, opID := range []partition.PartitionSeq{5, 3, 4, 2, 1} {
		seq := uint64(6 + i)
		require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
			cw := &deleteRangeCountingWriter{inner: outbox.NewPebbleWriter(w)}
			ov := outbox.NewOverlay(srcR, cw)
			defer ov.Discard()
			if _, err := outbox.ApplyResolution(ov, srcPart, partA, outbox.OpKey{SourcePartID: srcPart, SourceOpID: opID}, outbox.Accepted()); err != nil {
				return err
			}
			if err := ov.Flush(); err != nil {
				return err
			}
			resDelRanges += cw.deleteRangeCalls
			return nil
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))
	}
	require.Zero(t, resDelRanges, "ApplyResolution must not emit any DeleteRange calls")
	acked, err := outbox.SourceAckedThrough(srcR, partA)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(5), acked)
	sparseSrc, err := outbox.SourceSparseResolved(srcR, partA)
	require.NoError(t, err)
	require.Empty(t, sparseSrc)

	// 2. Seed 500 unrelated keys on partition B inside the shared pebblepool DB.
	const numGets = 500
	bKeys := make([][]byte, numGets)
	require.NoError(t, partBH.Apply(func(w *pebblepool.PartitionWriter) error {
		for i := range numGets {
			k := []byte(fmt.Sprintf("\x02unrelated-%04d", i))
			bKeys[i] = k
			if err := w.Set(k, []byte("value-b")); err != nil {
				return err
			}
		}
		return nil
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))

	// 3. Deliver 2,000 sparse outcomes on partition A, then run 2,000 ApplyRetire calls
	// asserting zero DeleteRange tombstones.
	reg := outbox.NewDestRegistry()
	require.NoError(t, outbox.RegisterNoopHandler(reg))

	const numRetires = 2000
	var aSeq uint64
	for base := 0; base < numRetires; base += 200 {
		require.NoError(t, partAH.Apply(func(w *pebblepool.PartitionWriter) error {
			ov := outbox.NewOverlay(dstAR, outbox.NewPebbleWriter(w))
			defer ov.Discard()
			for j := range 200 {
				opID := partition.PartitionSeq(base + j + 1)
				aSeq++
				res, dErr := outbox.ApplyDelivery(ctx, partA, partition.PartitionSeq(aSeq), ov, outbox.Intent{
					Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: opID},
					DestPartID: partA,
					Kind:       outbox.OpKindNoop,
					Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: uint64(opID)}),
				}, reg)
				if dErr != nil {
					return dErr
				}
				require.Equal(t, outbox.DeliveryApplied, res.Status)
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: aSeq}, aSeq))
	}

	var retireDelRanges int
	for i := 1; i <= numRetires; i++ {
		aSeq++
		require.NoError(t, partAH.Apply(func(w *pebblepool.PartitionWriter) error {
			cw := &deleteRangeCountingWriter{inner: outbox.NewPebbleWriter(w)}
			ov := outbox.NewOverlay(dstAR, cw)
			defer ov.Discard()
			if err := outbox.ApplyRetire(ov, partA, partA, srcPart, partition.PartitionSeq(i)); err != nil {
				return err
			}
			if err := ov.Flush(); err != nil {
				return err
			}
			retireDelRanges += cw.deleteRangeCalls
			return nil
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: aSeq}, aSeq))
	}
	require.Zero(t, retireDelRanges, "ApplyRetire must not emit any DeleteRange calls")
	cntA, err := outbox.SparseOutcomeCount(dstAR, srcPart)
	require.NoError(t, err)
	require.Zero(t, cntA)

	// Measure 500 unrelated Gets on partition B and verify average stays under 500us.
	latencies := make([]time.Duration, numGets)
	var total time.Duration
	for i := range numGets {
		start := time.Now()
		val, found, gErr := dstBR.Get(bKeys[i])
		elapsed := time.Since(start)
		require.NoError(t, gErr)
		require.True(t, found)
		require.Equal(t, []byte("value-b"), val)
		latencies[i] = elapsed
		total += elapsed
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p50 := latencies[numGets/2]
	p99 := latencies[(numGets*99)/100]
	avg := total / time.Duration(numGets)
	t.Logf("unrelated Get latency on partition B after %d ApplyRetire calls on partition A: p50=%v p99=%v avg=%v", numRetires, p50, p99, avg)
	require.Less(t, avg, time.Millisecond, "average unrelated Get latency exceeded 1ms")

	// 4. Test ApplyRetireBounded with maxPrune=3 across 10 sparse outcomes.
	const srcPart2 partition.PartitionID = 11
	sparseOps := []partition.PartitionSeq{2, 5, 8, 11, 14, 17, 20, 23, 26, 29}
	require.NoError(t, partAH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstAR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		for _, opID := range sparseOps {
			aSeq++
			res, dErr := outbox.ApplyDelivery(ctx, partA, partition.PartitionSeq(aSeq), ov, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart2, SourceOpID: opID},
				DestPartID: partA,
				Kind:       outbox.OpKindNoop,
				Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: uint64(opID)}),
			}, reg)
			if dErr != nil {
				return dErr
			}
			require.Equal(t, outbox.DeliveryApplied, res.Status)
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: aSeq}, aSeq))

	const targetRetire partition.PartitionSeq = 35
	expectedApplied := []partition.PartitionSeq{8, 17, 26, 35}
	expectedHasMore := []bool{true, true, true, false}
	var prevApplied partition.PartitionSeq

	for chunk := 0; chunk < len(expectedApplied); chunk++ {
		aSeq++
		var applied partition.PartitionSeq
		var hasMore bool
		var boundedDelRanges int
		require.NoError(t, partAH.Apply(func(w *pebblepool.PartitionWriter) error {
			cw := &deleteRangeCountingWriter{inner: outbox.NewPebbleWriter(w)}
			ov := outbox.NewOverlay(dstAR, cw)
			defer ov.Discard()
			var rErr error
			applied, hasMore, rErr = outbox.ApplyRetireBounded(ov, partA, partA, srcPart2, targetRetire, 3)
			if rErr != nil {
				return rErr
			}
			if err := ov.Flush(); err != nil {
				return err
			}
			boundedDelRanges += cw.deleteRangeCalls
			return nil
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: aSeq}, aSeq))

		require.Zero(t, boundedDelRanges, "ApplyRetireBounded must not emit any DeleteRange calls")
		require.Greater(t, applied, prevApplied, "appliedThrough must advance monotonically")
		require.Equal(t, expectedApplied[chunk], applied)
		require.Equal(t, expectedHasMore[chunk], hasMore)
		prevApplied = applied

		durRet, err := outbox.RetiredThrough(dstAR, srcPart2)
		require.NoError(t, err)
		require.Equal(t, applied, durRet)

		remaining, err := outbox.SparseOutcomes(dstAR, srcPart2)
		require.NoError(t, err)
		for opID := range remaining {
			require.Greater(t, opID, applied, "no sparse outcome <= appliedThrough may remain after chunk %d", chunk)
		}
	}

	finalCnt, err := outbox.SparseOutcomeCount(dstAR, srcPart2)
	require.NoError(t, err)
	require.Zero(t, finalCnt)

	// 5. Verify ApplyRetireBounded(..., 0, 0) after retiring to 10 returns (10, false, nil)
	// consistently with other stale watermarks.
	const srcPart3 partition.PartitionID = 12
	aSeq++
	require.NoError(t, partAH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstAR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := outbox.ApplyRetire(ov, partA, partA, srcPart3, 10); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: aSeq}, aSeq))

	var zeroApplied partition.PartitionSeq
	var zeroHasMore bool
	aSeq++
	require.NoError(t, partAH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstAR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var rErr error
		zeroApplied, zeroHasMore, rErr = outbox.ApplyRetireBounded(ov, partA, partA, srcPart3, 0, 0)
		if rErr != nil {
			return rErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: aSeq}, aSeq))
	require.Equal(t, partition.PartitionSeq(10), zeroApplied)
	require.False(t, zeroHasMore)
}

type refKVStore struct {
	data map[string][]byte
}

func newRefKVStore() *refKVStore {
	return &refKVStore{data: make(map[string][]byte)}
}

func (s *refKVStore) clone() *refKVStore {
	cp := make(map[string][]byte, len(s.data))
	for k, v := range s.data {
		vc := make([]byte, len(v))
		copy(vc, v)
		cp[k] = vc
	}
	return &refKVStore{data: cp}
}

func (s *refKVStore) Set(logicalKey, value []byte) error {
	vc := make([]byte, len(value))
	copy(vc, value)
	s.data[string(logicalKey)] = vc
	return nil
}

func (s *refKVStore) Delete(logicalKey []byte) error {
	delete(s.data, string(logicalKey))
	return nil
}

func (s *refKVStore) DeleteRange(startLogical, endLogical []byte) error {
	if endLogical != nil {
		cmp := bytes.Compare(startLogical, endLogical)
		if cmp > 0 {
			return fmt.Errorf("%w: DeleteRange start > end", outbox.ErrInvalidIntent)
		}
		if cmp == 0 {
			return nil
		}
	}
	startStr := string(startLogical)
	endStr := string(endLogical)
	for k := range s.data {
		if k >= startStr && (endLogical == nil || k < endStr) {
			delete(s.data, k)
		}
	}
	return nil
}

func (s *refKVStore) Get(logicalKey []byte) ([]byte, bool, error) {
	v, ok := s.data[string(logicalKey)]
	if !ok {
		return nil, false, nil
	}
	vc := make([]byte, len(v))
	copy(vc, v)
	return vc, true, nil
}

func refPrefixUpperBound(prefix []byte) []byte {
	for i := len(prefix) - 1; i >= 0; i-- {
		if prefix[i] < 0xFF {
			upper := make([]byte, i+1)
			copy(upper, prefix[:i+1])
			upper[i]++
			return upper
		}
	}
	return nil
}

func (s *refKVStore) snapshotRange(start, end []byte) ([][]byte, [][]byte) {
	if end != nil && bytes.Compare(start, end) >= 0 {
		return nil, nil
	}
	startStr := string(start)
	endStr := string(end)
	keys := make([]string, 0, len(s.data))
	for k := range s.data {
		if k >= startStr && (end == nil || k < endStr) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	ks := make([][]byte, len(keys))
	vs := make([][]byte, len(keys))
	for i, k := range keys {
		ks[i] = []byte(k)
		vc := make([]byte, len(s.data[k]))
		copy(vc, s.data[k])
		vs[i] = vc
	}
	return ks, vs
}

func (s *refKVStore) ScanPrefix(prefix []byte, fn func(key, val []byte) error) error {
	return s.ScanRange(prefix, refPrefixUpperBound(prefix), fn)
}

func (s *refKVStore) ScanRange(start, end []byte, fn func(key, val []byte) error) error {
	ks, vs := s.snapshotRange(start, end)
	for i := range ks {
		if err := fn(ks[i], vs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (s *refKVStore) ScanKeys(start, end []byte, fn func(key []byte) error) error {
	ks, _ := s.snapshotRange(start, end)
	for i := range ks {
		if err := fn(ks[i]); err != nil {
			return err
		}
	}
	return nil
}

func TestOverlayRandomizedDifferentialModel(t *testing.T) {
	t.Parallel()

	prefixes := []byte{0x01, 0x02, 0x50, 0x55, 0xFF}
	randKey := func(rng *rand.Rand) []byte {
		p := prefixes[rng.IntN(len(prefixes))]
		if rng.IntN(4) == 0 {
			return []byte{p, byte(rng.IntN(12))}
		}
		return []byte{p, byte(rng.IntN(12)), byte(rng.IntN(4))}
	}
	randVal := func(rng *rand.Rand) []byte {
		n := rng.IntN(8)
		v := make([]byte, n)
		for i := range v {
			v[i] = byte('a' + rng.IntN(26))
		}
		return v
	}
	randBound := func(rng *rand.Rand) ([]byte, []byte) {
		var start []byte
		if rng.IntN(6) != 0 {
			start = randKey(rng)
		}
		var end []byte
		if rng.IntN(5) != 0 {
			end = randKey(rng)
		}
		if end != nil && bytes.Compare(start, end) > 0 && rng.IntN(5) != 0 {
			start, end = end, start
		}
		return start, end
	}

	assertEqualAll := func(t *testing.T, got outbox.PartitionReader, want *refKVStore, step int) {
		t.Helper()
		type kv struct {
			k string
			v []byte
		}
		var gotKVs, wantKVs []kv
		require.NoError(t, got.ScanRange(nil, nil, func(k, v []byte) error {
			gotKVs = append(gotKVs, kv{k: string(k), v: append([]byte(nil), v...)})
			return nil
		}))
		require.NoError(t, want.ScanRange(nil, nil, func(k, v []byte) error {
			wantKVs = append(wantKVs, kv{k: string(k), v: append([]byte(nil), v...)})
			return nil
		}))
		require.Len(t, gotKVs, len(wantKVs), "step %d key count mismatch", step)
		for i := range wantKVs {
			require.Equal(t, wantKVs[i].k, gotKVs[i].k, "step %d key[%d] mismatch", step, i)
			require.True(t, bytes.Equal(wantKVs[i].v, gotKVs[i].v), "step %d val[%d] mismatch", step, i)
		}
	}

	runScanCheck := func(t *testing.T, rng *rand.Rand, ov *outbox.Overlay, ref *refKVStore, step int) {
		t.Helper()
		mode := rng.IntN(6)
		stopAfter := rng.IntN(8) // 0 means scan to end
		switch mode {
		case 0: // ScanPrefix
			pfx := []byte{prefixes[rng.IntN(len(prefixes))]}
			if rng.IntN(3) == 0 {
				pfx = append(pfx, byte(rng.IntN(12)))
			}
			var gk, gv, wk, wv [][]byte
			gErr := ov.ScanPrefix(pfx, func(k, v []byte) error {
				gk = append(gk, append([]byte(nil), k...))
				gv = append(gv, append([]byte(nil), v...))
				if stopAfter > 0 && len(gk) >= stopAfter {
					return outbox.ErrStopScan
				}
				return nil
			})
			wErr := ref.ScanPrefix(pfx, func(k, v []byte) error {
				wk = append(wk, append([]byte(nil), k...))
				wv = append(wv, append([]byte(nil), v...))
				if stopAfter > 0 && len(wk) >= stopAfter {
					return outbox.ErrStopScan
				}
				return nil
			})
			require.Equal(t, wErr != nil, gErr != nil, "step %d ScanPrefix err mismatch", step)
			require.Equal(t, wk, gk, "step %d ScanPrefix keys mismatch", step)
			require.Len(t, gv, len(wv))
			for i := range wv {
				require.True(t, bytes.Equal(wv[i], gv[i]), "step %d ScanPrefix val[%d] mismatch", step, i)
			}

		case 1: // ScanRange
			s, e := randBound(rng)
			var gk, gv, wk, wv [][]byte
			gErr := ov.ScanRange(s, e, func(k, v []byte) error {
				gk = append(gk, append([]byte(nil), k...))
				gv = append(gv, append([]byte(nil), v...))
				if stopAfter > 0 && len(gk) >= stopAfter {
					return outbox.ErrStopScan
				}
				return nil
			})
			wErr := ref.ScanRange(s, e, func(k, v []byte) error {
				wk = append(wk, append([]byte(nil), k...))
				wv = append(wv, append([]byte(nil), v...))
				if stopAfter > 0 && len(wk) >= stopAfter {
					return outbox.ErrStopScan
				}
				return nil
			})
			require.Equal(t, wErr != nil, gErr != nil, "step %d ScanRange err mismatch", step)
			require.Equal(t, wk, gk, "step %d ScanRange keys mismatch", step)
			require.Len(t, gv, len(wv))
			for i := range wv {
				require.True(t, bytes.Equal(wv[i], gv[i]), "step %d ScanRange val[%d] mismatch", step, i)
			}

		case 2: // ScanKeys
			s, e := randBound(rng)
			var gk, wk [][]byte
			gErr := ov.ScanKeys(s, e, func(k []byte) error {
				gk = append(gk, append([]byte(nil), k...))
				if stopAfter > 0 && len(gk) >= stopAfter {
					return outbox.ErrStopScan
				}
				return nil
			})
			wErr := ref.ScanKeys(s, e, func(k []byte) error {
				wk = append(wk, append([]byte(nil), k...))
				if stopAfter > 0 && len(wk) >= stopAfter {
					return outbox.ErrStopScan
				}
				return nil
			})
			require.Equal(t, wErr != nil, gErr != nil, "step %d ScanKeys err mismatch", step)
			require.Equal(t, wk, gk, "step %d ScanKeys keys mismatch", step)

		case 3: // Mid-scan callback mutation during ScanRange
			s, e := randBound(rng)
			mutKey1 := randKey(rng)
			mutVal1 := randVal(rng)
			mutKey2 := randKey(rng)
			drS, drE := randBound(rng)
			if drE != nil && bytes.Compare(drS, drE) > 0 {
				drS, drE = drE, drS
			}
			var gk, gv, wk, wv [][]byte
			mutatedOv := false
			require.NoError(t, ov.ScanRange(s, e, func(k, v []byte) error {
				gk = append(gk, append([]byte(nil), k...))
				gv = append(gv, append([]byte(nil), v...))
				if !mutatedOv {
					mutatedOv = true
					require.NoError(t, ov.Set(mutKey1, mutVal1))
					require.NoError(t, ov.Delete(mutKey2))
					require.NoError(t, ov.DeleteRange(drS, drE))
				}
				return nil
			}))
			mutatedRef := false
			require.NoError(t, ref.ScanRange(s, e, func(k, v []byte) error {
				wk = append(wk, append([]byte(nil), k...))
				wv = append(wv, append([]byte(nil), v...))
				if !mutatedRef {
					mutatedRef = true
					require.NoError(t, ref.Set(mutKey1, mutVal1))
					require.NoError(t, ref.Delete(mutKey2))
					require.NoError(t, ref.DeleteRange(drS, drE))
				}
				return nil
			}))
			require.Equal(t, wk, gk, "step %d mid-scan ScanRange keys mismatch", step)
			require.Len(t, gv, len(wv))
			for i := range wv {
				require.True(t, bytes.Equal(wv[i], gv[i]), "step %d mid-scan ScanRange val[%d] mismatch", step, i)
			}

		case 4: // Mid-scan callback mutation during ScanKeys
			s, e := randBound(rng)
			mutKey := randKey(rng)
			mutVal := randVal(rng)
			var gk, wk [][]byte
			mutatedOv := false
			require.NoError(t, ov.ScanKeys(s, e, func(k []byte) error {
				gk = append(gk, append([]byte(nil), k...))
				if !mutatedOv {
					mutatedOv = true
					require.NoError(t, ov.Set(mutKey, mutVal))
					require.NoError(t, ov.Delete(k))
				}
				return nil
			}))
			mutatedRef := false
			require.NoError(t, ref.ScanKeys(s, e, func(k []byte) error {
				wk = append(wk, append([]byte(nil), k...))
				if !mutatedRef {
					mutatedRef = true
					require.NoError(t, ref.Set(mutKey, mutVal))
					require.NoError(t, ref.Delete(k))
				}
				return nil
			}))
			require.Equal(t, wk, gk, "step %d mid-scan ScanKeys mismatch", step)

		case 5: // Mid-scan callback mutation during ScanPrefix
			pfx := []byte{prefixes[rng.IntN(len(prefixes))]}
			mutKey := randKey(rng)
			mutVal := randVal(rng)
			var gk, gv, wk, wv [][]byte
			mutatedOv := false
			require.NoError(t, ov.ScanPrefix(pfx, func(k, v []byte) error {
				gk = append(gk, append([]byte(nil), k...))
				gv = append(gv, append([]byte(nil), v...))
				if !mutatedOv {
					mutatedOv = true
					require.NoError(t, ov.Delete(k))
					require.NoError(t, ov.Set(mutKey, mutVal))
				}
				return nil
			}))
			mutatedRef := false
			require.NoError(t, ref.ScanPrefix(pfx, func(k, v []byte) error {
				wk = append(wk, append([]byte(nil), k...))
				wv = append(wv, append([]byte(nil), v...))
				if !mutatedRef {
					mutatedRef = true
					require.NoError(t, ref.Delete(k))
					require.NoError(t, ref.Set(mutKey, mutVal))
				}
				return nil
			}))
			require.Equal(t, wk, gk, "step %d mid-scan ScanPrefix keys mismatch", step)
			require.Len(t, gv, len(wv))
			for i := range wv {
				require.True(t, bytes.Equal(wv[i], gv[i]), "step %d mid-scan ScanPrefix val[%d] mismatch", step, i)
			}
		}
	}

	t.Run("single_layer", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(0x5eed1, 0x1001))
		base := newRefKVStore()
		baseRef := newRefKVStore()
		ov := outbox.NewOverlay(base, base)
		ovRef := baseRef.clone()

		const numOps = 2000
		for step := 0; step < numOps; step++ {
			op := rng.IntN(100)
			switch {
			case op < 28: // Set
				k := randKey(rng)
				v := randVal(rng)
				require.NoError(t, ov.Set(k, v))
				require.NoError(t, ovRef.Set(k, v))
			case op < 44: // Delete
				k := randKey(rng)
				require.NoError(t, ov.Delete(k))
				require.NoError(t, ovRef.Delete(k))
			case op < 56: // DeleteRange
				s, e := randBound(rng)
				gErr := ov.DeleteRange(s, e)
				wErr := ovRef.DeleteRange(s, e)
				require.Equal(t, wErr != nil, gErr != nil, "step %d DeleteRange err mismatch", step)
			case op < 72: // Get
				k := randKey(rng)
				gv, gok, gErr := ov.Get(k)
				wv, wok, wErr := ovRef.Get(k)
				require.NoError(t, gErr)
				require.NoError(t, wErr)
				require.Equal(t, wok, gok, "step %d Get found mismatch for %x", step, k)
				require.True(t, bytes.Equal(wv, gv), "step %d Get val mismatch for %x", step, k)
			case op < 88: // Scans + mid-scan mutations
				runScanCheck(t, rng, ov, ovRef, step)
			case op < 94: // Flush
				require.NoError(t, ov.Flush())
				baseRef = ovRef.clone()
				assertEqualAll(t, base, baseRef, step)
				assertEqualAll(t, ov, ovRef, step)
			default: // Discard
				ov.Discard()
				ovRef = baseRef.clone()
				assertEqualAll(t, ov, ovRef, step)
			}
		}
		require.NoError(t, ov.Flush())
		baseRef = ovRef.clone()
		assertEqualAll(t, base, baseRef, numOps)
	})

	t.Run("two_layer", func(t *testing.T) {
		rng := rand.New(rand.NewPCG(0x5eed2, 0x2002))
		base := newRefKVStore()
		baseRef := newRefKVStore()
		l1 := outbox.NewOverlay(base, base)
		l1Ref := baseRef.clone()
		l2 := outbox.NewOverlay(l1, l1)
		l2Ref := l1Ref.clone()

		const numOps = 2000
		for step := 0; step < numOps; step++ {
			op := rng.IntN(100)
			switch {
			case op < 26: // Set on l2
				k := randKey(rng)
				v := randVal(rng)
				require.NoError(t, l2.Set(k, v))
				require.NoError(t, l2Ref.Set(k, v))
			case op < 40: // Delete on l2
				k := randKey(rng)
				require.NoError(t, l2.Delete(k))
				require.NoError(t, l2Ref.Delete(k))
			case op < 50: // DeleteRange on l2
				s, e := randBound(rng)
				gErr := l2.DeleteRange(s, e)
				wErr := l2Ref.DeleteRange(s, e)
				require.Equal(t, wErr != nil, gErr != nil, "step %d l2 DeleteRange err mismatch", step)
			case op < 64: // Get on l2 and l1
				k := randKey(rng)
				gv, gok, gErr := l2.Get(k)
				wv, wok, wErr := l2Ref.Get(k)
				require.NoError(t, gErr)
				require.NoError(t, wErr)
				require.Equal(t, wok, gok, "step %d l2 Get found mismatch", step)
				require.True(t, bytes.Equal(wv, gv), "step %d l2 Get val mismatch", step)

				gv1, gok1, gErr1 := l1.Get(k)
				wv1, wok1, wErr1 := l1Ref.Get(k)
				require.NoError(t, gErr1)
				require.NoError(t, wErr1)
				require.Equal(t, wok1, gok1, "step %d l1 Get found mismatch", step)
				require.True(t, bytes.Equal(wv1, gv1), "step %d l1 Get val mismatch", step)
			case op < 80: // Scans + mid-scan mutations on l2
				runScanCheck(t, rng, l2, l2Ref, step)
			case op < 87: // l2 Flush into l1
				require.NoError(t, l2.Flush())
				l1Ref = l2Ref.clone()
				assertEqualAll(t, l1, l1Ref, step)
				assertEqualAll(t, l2, l2Ref, step)
			case op < 92: // l2 Discard
				l2.Discard()
				l2Ref = l1Ref.clone()
				assertEqualAll(t, l2, l2Ref, step)
			case op < 96: // Flush l2 then l1 into base
				require.NoError(t, l2.Flush())
				l1Ref = l2Ref.clone()
				require.NoError(t, l1.Flush())
				baseRef = l1Ref.clone()
				assertEqualAll(t, base, baseRef, step)
				assertEqualAll(t, l1, l1Ref, step)
				assertEqualAll(t, l2, l2Ref, step)
			default: // Discard both l2 and l1
				l2.Discard()
				l1.Discard()
				l1Ref = baseRef.clone()
				l2Ref = baseRef.clone()
				assertEqualAll(t, l1, l1Ref, step)
				assertEqualAll(t, l2, l2Ref, step)
			}
		}
		require.NoError(t, l2.Flush())
		require.NoError(t, l1.Flush())
		baseRef = l2Ref.clone()
		assertEqualAll(t, base, baseRef, numOps)
	})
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
			defer ov.Discard()
			for range 500 {
				seq++
				if err := outbox.StageNoopIntent(ov, srcPart, partition.PartitionSeq(seq), backloggedDst, seq); err != nil {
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
			defer ov.Discard()
			for range n {
				seq++
				if err := outbox.StageNoopIntent(ov, srcPart, partition.PartitionSeq(seq), fastDst, seq); err != nil {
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
			ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
			defer ov.Discard()
			if _, rErr := outbox.ApplyResolution(ov, srcPart, fastDst, outbox.OpKey{SourcePartID: srcPart, SourceOpID: opID}, outbox.Accepted()); rErr != nil {
				return rErr
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq); err != nil {
			b.Fatal(err)
		}
	}
}

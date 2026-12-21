package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/stretchr/testify/require"
)

type rawWriteOpKind uint8

const (
	rawWriteSet rawWriteOpKind = iota + 1
	rawWriteDel
	rawWriteDelRange
)

type rawWriteOp struct {
	kind rawWriteOpKind
	key  []byte
	end  []byte
	val  []byte
}

type recordingBatchWriter struct {
	inner outbox.BatchWriter
	log   *[]rawWriteOp
}

func (r *recordingBatchWriter) Set(logicalKey, value []byte) error {
	kc := append([]byte(nil), logicalKey...)
	vc := append([]byte(nil), value...)
	*r.log = append(*r.log, rawWriteOp{kind: rawWriteSet, key: kc, val: vc})
	if r.inner == nil {
		return nil
	}
	return r.inner.Set(logicalKey, value)
}

func (r *recordingBatchWriter) Delete(logicalKey []byte) error {
	kc := append([]byte(nil), logicalKey...)
	*r.log = append(*r.log, rawWriteOp{kind: rawWriteDel, key: kc})
	if r.inner == nil {
		return nil
	}
	return r.inner.Delete(logicalKey)
}

func (r *recordingBatchWriter) DeleteRange(startLogical, endLogical []byte) error {
	sc := append([]byte(nil), startLogical...)
	var ec []byte
	if endLogical != nil {
		ec = append([]byte(nil), endLogical...)
	}
	*r.log = append(*r.log, rawWriteOp{kind: rawWriteDelRange, key: sc, end: ec})
	if r.inner == nil {
		return nil
	}
	return r.inner.DeleteRange(startLogical, endLogical)
}

func replayRawOps(t *testing.T, h *pebblepool.PartitionHandle, ops []rawWriteOp, seq uint64) {
	t.Helper()
	require.NoError(t, h.Apply(func(w *pebblepool.PartitionWriter) error {
		for _, op := range ops {
			switch op.kind {
			case rawWriteSet:
				if err := w.Set(op.key, op.val); err != nil {
					return err
				}
			case rawWriteDel:
				if err := w.Delete(op.key); err != nil {
					return err
				}
			case rawWriteDelRange:
				if err := w.DeleteRange(op.key, op.end); err != nil {
					return err
				}
			}
		}
		return nil
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))
}

func dumpPartitionEntries(t *testing.T, h *pebblepool.PartitionHandle) []pebblepool.Entry {
	t.Helper()
	var entries []pebblepool.Entry
	_, err := pebblepool.ExportPartition(context.Background(), h, func(lk, val []byte) error {
		entries = append(entries, pebblepool.Entry{
			Key:   append([]byte(nil), lk...),
			Value: append([]byte(nil), val...),
		})
		return nil
	})
	require.NoError(t, err)
	return entries
}

// TestOutboxFollowerReplayDeterminism verifies that replaying only the low-level
// Set/Delete/DeleteRange mutations produced by a primary across stage,
// implicit-commit, deliver, abort, resolve, and retire produces byte-for-byte
// identical storage state on an independent follower pebblepool.DB.
func TestOutboxFollowerReplayDeterminism(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	primaryPool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, primaryPool.Close()) }()

	followerPool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, followerPool.Close()) }()

	const (
		srcPart partition.PartitionID = 10
		dstPart partition.PartitionID = 20
	)
	pSrc, err := primaryPool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, pSrc.Close()) }()
	pDst, err := primaryPool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, pDst.Close()) }()

	fSrc, err := followerPool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, fSrc.Close()) }()
	fDst, err := followerPool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, fDst.Close()) }()

	var srcOps []rawWriteOp
	var dstOps []rawWriteOp

	reg := outbox.NewDestRegistry()
	const kindDet outbox.OpKind = 1050
	require.NoError(t, reg.Register(kindDet, func(_ context.Context, tx outbox.Txn, destSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
		if intent.Key.SourceOpID == 2 {
			return outbox.Rejected(9, []byte("dup")), nil
		}
		if err := tx.Set([]byte(fmt.Sprintf("\x02dom-%d", intent.Key.SourceOpID)), []byte(fmt.Sprintf("seq-%d", destSeq))); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted([]byte("ok")), nil
	}))

	// Primary source batch 1: stage ops 1, 2, 3 through Overlay.
	srcR := outbox.NewPebbleReader(pSrc)
	require.NoError(t, pSrc.Apply(func(w *pebblepool.PartitionWriter) error {
		rec := &recordingBatchWriter{inner: outbox.NewPebbleWriter(w), log: &srcOps}
		ov := outbox.NewOverlay(srcR, rec)
		defer ov.Discard()
		for seq := partition.PartitionSeq(1); seq <= 3; seq++ {
			if err := ov.Set([]byte(fmt.Sprintf("\x02run-%d", seq)), []byte("pending")); err != nil {
				return err
			}
			if err := outbox.ApplyStageIntent(ov, srcPart, outbox.Intent{
				Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: seq},
				DestPartID: dstPart,
				Kind:       kindDet,
				AnchorKey:  []byte(fmt.Sprintf("run-%d", seq)),
			}); err != nil {
				return err
			}
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))

	// Primary destination batch 1: deliver ops 1 (accepted), 2 (rejected), 3 (accepted).
	pending, err := outbox.PendingIntentsForDest(srcR, dstPart, 10)
	require.NoError(t, err)
	require.Len(t, pending, 3)

	dstR := outbox.NewPebbleReader(pDst)
	var res [3]outbox.DeliveryResult
	require.NoError(t, pDst.Apply(func(w *pebblepool.PartitionWriter) error {
		rec := &recordingBatchWriter{inner: outbox.NewPebbleWriter(w), log: &dstOps}
		ov := outbox.NewOverlay(dstR, rec)
		defer ov.Discard()
		for i, intent := range pending {
			var dErr error
			res[i], dErr = outbox.ApplyDelivery(ctx, dstPart, partition.PartitionSeq(i+1), ov, intent, reg)
			if dErr != nil {
				return dErr
			}
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))

	// Primary source batch 2: implicit commit + resolve op 1, guarded abort op 2, resolve op 3.
	var retThrough partition.PartitionSeq
	require.NoError(t, pSrc.Apply(func(w *pebblepool.PartitionWriter) error {
		rec := &recordingBatchWriter{inner: outbox.NewPebbleWriter(w), log: &srcOps}
		ov := outbox.NewOverlay(srcR, rec)
		defer ov.Discard()
		committed, _, err := outbox.ApplyImplicitCommitResolve(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, []byte("run-1"), res[0].Outcome)
		if err != nil {
			return err
		}
		require.True(t, committed)
		if err := ov.Set([]byte("\x02run-1"), []byte("committed")); err != nil {
			return err
		}
		aborted, _, err := outbox.ApplyAbortPending(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, res[1].Outcome, func(tx outbox.Txn) error {
			return tx.Delete([]byte("\x02run-2"))
		})
		if err != nil {
			return err
		}
		require.True(t, aborted)
		retThrough, err = outbox.ApplyResolution(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 3}, res[2].Outcome)
		if err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 4))
	require.Equal(t, partition.PartitionSeq(3), retThrough)

	// Primary destination batch 2: retire through 3.
	require.NoError(t, pDst.Apply(func(w *pebblepool.PartitionWriter) error {
		rec := &recordingBatchWriter{inner: outbox.NewPebbleWriter(w), log: &dstOps}
		ov := outbox.NewOverlay(dstR, rec)
		defer ov.Discard()
		if err := outbox.ApplyRetire(ov, dstPart, dstPart, srcPart, retThrough); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 4))

	// Replay raw storage writes onto independent follower partitions.
	replayRawOps(t, fSrc, srcOps, 4)
	replayRawOps(t, fDst, dstOps, 4)

	// Assert byte-for-byte identical DB key/value state between primary and follower.
	require.Equal(t, dumpPartitionEntries(t, pSrc), dumpPartitionEntries(t, fSrc))
	require.Equal(t, dumpPartitionEntries(t, pDst), dumpPartitionEntries(t, fDst))
}

// TestOutboxPausedApplierOverlaySafety simulates a paused background applier
// (DeferEngineApply) where the base DB remains frozen while conflicting
// operations accumulate in Overlay.
func TestOutboxPausedApplierOverlaySafety(t *testing.T) {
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
		dstPart partition.PartitionID = 20
	)
	srcH, err := pool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, srcH.Close()) }()
	dstH, err := pool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, dstH.Close()) }()

	srcR := outbox.NewPebbleReader(srcH)
	dstR := outbox.NewPebbleReader(dstH)

	// Base state: stage anchored op 1 plus unanchored ops 2 and 4.
	require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := ov.Set([]byte("\x02anchor-1"), []byte("live")); err != nil {
			return err
		}
		if err := outbox.ApplyStageIntent(ov, srcPart, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
			DestPartID: dstPart,
			Kind:       outbox.OpKindNoop,
			AnchorKey:  []byte("anchor-1"),
			Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 1}),
		}); err != nil {
			return err
		}
		if err := outbox.StageNoopIntent(ov, srcPart, 2, dstPart, 2); err != nil {
			return err
		}
		if err := outbox.StageNoopIntent(ov, srcPart, 4, dstPart, 4); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 4))

	// Frozen-base destination Overlay: duplicate delivery + out-of-order retire (10 then 5).
	var handlerCalls int
	reg := outbox.NewDestRegistry()
	require.NoError(t, reg.Register(outbox.OpKindNoop, func(_ context.Context, _ outbox.Txn, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
		handlerCalls++
		return outbox.Accepted(intent.Payload), nil
	}))
	intent1 := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindNoop,
		Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 1}),
	}
	require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		r1, err := outbox.ApplyDelivery(ctx, dstPart, 1, ov, intent1, reg)
		if err != nil {
			return err
		}
		r2, err := outbox.ApplyDelivery(ctx, dstPart, 2, ov, intent1, reg)
		if err != nil {
			return err
		}
		require.Equal(t, outbox.DeliveryApplied, r1.Status)
		require.Equal(t, outbox.DeliveryCachedOutcome, r2.Status)

		if err := outbox.ApplyRetire(ov, dstPart, dstPart, srcPart, 10); err != nil {
			return err
		}
		if err := outbox.ApplyRetire(ov, dstPart, dstPart, srcPart, 5); err != nil {
			return err
		}

		// Base DB is still completely untouched prior to Flush.
		baseRet, err := outbox.RetiredThrough(dstR, srcPart)
		require.NoError(t, err)
		require.Zero(t, baseRet)

		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.Equal(t, 1, handlerCalls)
	rt, err := outbox.RetiredThrough(dstR, srcPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(10), rt)
	cnt, err := outbox.SparseOutcomeCount(dstR, srcPart)
	require.NoError(t, err)
	require.Zero(t, cnt)

	// Frozen-base source Overlay: ApplyImplicitCommit + ApplyAbortPending + two ApplyResolutions.
	abortInvoked := false
	require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := outbox.ApplyImplicitCommit(ov, []byte("anchor-1")); err != nil {
			return err
		}
		aborted, ack1, err := outbox.ApplyAbortPending(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Rejected(1), func(tx outbox.Txn) error {
			abortInvoked = true
			return tx.Delete([]byte("\x02anchor-1"))
		})
		if err != nil {
			return err
		}
		require.False(t, aborted)
		require.Equal(t, partition.PartitionSeq(1), ack1)

		ack2, err := outbox.ApplyResolution(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 4}, outbox.Accepted())
		if err != nil {
			return err
		}
		require.Equal(t, partition.PartitionSeq(1), ack2)

		ack3, err := outbox.ApplyResolution(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2}, outbox.Accepted())
		if err != nil {
			return err
		}
		require.Equal(t, partition.PartitionSeq(4), ack3)
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 5}, 5))

	require.False(t, abortInvoked)
	val, exists, err := srcR.Get([]byte("\x02anchor-1"))
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, []byte("live"), val)
	acked, err := outbox.SourceAckedThrough(srcR, dstPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(4), acked)
	sparse, err := outbox.SourceSparseResolved(srcR, dstPart)
	require.NoError(t, err)
	require.Empty(t, sparse)
}

// TestDeferEngineApplyTwoRecordsInDeferredWindow simulates DeferEngineApply=true
// with a persistent staging Overlay layered over committed Pebble and per-record
// atomic Overlays fanning out via MultiBatchWriter(walCollector, staged) while
// multiple WAL records execute before Pebble applies Record 1.
func TestDeferEngineApplyTwoRecordsInDeferredWindow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	primaryPool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, primaryPool.Close()) }()

	followerPool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:    t.TempDir(),
		Class:  pebblepool.ClassKV,
		NumDBs: 1,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, followerPool.Close()) }()

	const (
		srcPart partition.PartitionID = 10
		dstPart partition.PartitionID = 20
	)
	pSrc, err := primaryPool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, pSrc.Close()) }()
	pDst, err := primaryPool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, pDst.Close()) }()

	fSrc, err := followerPool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, fSrc.Close()) }()
	fDst, err := followerPool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, fDst.Close()) }()

	// Destination deferred staging window (4 separate WAL records before Pebble applies Record 1).
	var handlerCalls int
	reg := outbox.NewDestRegistry()
	require.NoError(t, reg.Register(outbox.OpKindNoop, func(_ context.Context, tx outbox.Txn, destSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
		handlerCalls++
		if err := tx.Set([]byte(fmt.Sprintf("\x02eff-%d", intent.Key.SourceOpID)), []byte(fmt.Sprintf("seq-%d", destSeq))); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(intent.Payload), nil
	}))

	dstBase := outbox.NewPebbleReader(pDst)
	dstStaged := outbox.NewOverlay(dstBase, nil)
	var dstWAL [][]rawWriteOp

	intent1 := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindNoop,
		Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 42}),
	}

	// Destination Record 1: fresh delivery of op 1.
	var dstRec1 []rawWriteOp
	rec1Ov := outbox.NewOverlay(dstStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &dstRec1}, dstStaged))
	res1, err := outbox.ApplyDelivery(ctx, dstPart, 1, rec1Ov, intent1, reg)
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryApplied, res1.Status)
	require.Equal(t, outbox.OutcomeAccepted, res1.Outcome.Code)
	require.NoError(t, rec1Ov.Flush())
	dstWAL = append(dstWAL, dstRec1)

	// Verify Pebble has not applied Record 1 yet.
	_, foundInPebble, err := outbox.SparseOutcome(dstBase, intent1.Key)
	require.NoError(t, err)
	require.False(t, foundInPebble)

	// Destination Record 2: duplicate delivery of op 1 before Record 1 hits Pebble.
	var dstRec2 []rawWriteOp
	rec2Ov := outbox.NewOverlay(dstStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &dstRec2}, dstStaged))
	res2, err := outbox.ApplyDelivery(ctx, dstPart, 2, rec2Ov, intent1, reg)
	require.NoError(t, err)
	require.Equal(t, outbox.DeliveryCachedOutcome, res2.Status)
	require.Equal(t, res1.Outcome, res2.Outcome)
	require.Equal(t, 1, handlerCalls, "duplicate delivery in deferred window must execute handler once")
	require.NoError(t, rec2Ov.Flush())
	dstWAL = append(dstWAL, dstRec2)

	// Destination Record 3: retire through 10.
	var dstRec3 []rawWriteOp
	rec3Ov := outbox.NewOverlay(dstStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &dstRec3}, dstStaged))
	require.NoError(t, outbox.ApplyRetire(rec3Ov, dstPart, dstPart, srcPart, 10))
	require.NoError(t, rec3Ov.Flush())
	dstWAL = append(dstWAL, dstRec3)

	// Destination Record 4: stale retire through 5 before Record 3 hits Pebble.
	var dstRec4 []rawWriteOp
	rec4Ov := outbox.NewOverlay(dstStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &dstRec4}, dstStaged))
	require.NoError(t, outbox.ApplyRetire(rec4Ov, dstPart, dstPart, srcPart, 5))
	require.NoError(t, rec4Ov.Flush())
	dstWAL = append(dstWAL, dstRec4)

	rtStaged, err := outbox.RetiredThrough(dstStaged, srcPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(10), rtStaged)
	cntStaged, err := outbox.SparseOutcomeCount(dstStaged, srcPart)
	require.NoError(t, err)
	require.Zero(t, cntStaged)
	rtBase, err := outbox.RetiredThrough(dstBase, srcPart)
	require.NoError(t, err)
	require.Zero(t, rtBase, "committed Pebble must still lag before WAL replay")

	// Source deferred staging window (4 separate WAL records before Pebble applies Record 1).
	srcBase := outbox.NewPebbleReader(pSrc)
	srcStaged := outbox.NewOverlay(srcBase, nil)
	var srcWAL [][]rawWriteOp

	anchorKey := []byte("anchor-deferred-1")
	anchorDataKey := []byte("\x02anchor-deferred-1")

	// Source Record 1: stage anchored op 1 alongside domain anchor key.
	var srcRec1 []rawWriteOp
	sRec1Ov := outbox.NewOverlay(srcStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &srcRec1}, srcStaged))
	require.NoError(t, sRec1Ov.Set(anchorDataKey, []byte("live")))
	require.NoError(t, outbox.ApplyStageIntent(sRec1Ov, srcPart, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindNoop,
		AnchorKey:  anchorKey,
		Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 1}),
	}))
	require.NoError(t, sRec1Ov.Flush())
	srcWAL = append(srcWAL, srcRec1)

	// Source Record 2a: duplicate op 1 rejected with ErrDuplicateIntent before Record 1 hits Pebble.
	var srcRec2a []rawWriteOp
	sRec2aOv := outbox.NewOverlay(srcStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &srcRec2a}, srcStaged))
	err = outbox.ApplyStageIntent(sRec2aOv, srcPart, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindNoop,
		AnchorKey:  []byte("other-anchor"),
		Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 1}),
	})
	require.ErrorIs(t, err, outbox.ErrDuplicateIntent)
	sRec2aOv.Discard()
	require.Empty(t, srcRec2a)

	// Source Record 2b: duplicate anchor rejected with ErrAnchorAlreadyPending before Record 1 hits Pebble.
	var srcRec2b []rawWriteOp
	sRec2bOv := outbox.NewOverlay(srcStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &srcRec2b}, srcStaged))
	err = outbox.ApplyStageIntent(sRec2bOv, srcPart, outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 2},
		DestPartID: dstPart,
		Kind:       outbox.OpKindNoop,
		AnchorKey:  anchorKey,
		Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 2}),
	})
	require.ErrorIs(t, err, outbox.ErrAnchorAlreadyPending)
	sRec2bOv.Discard()
	require.Empty(t, srcRec2b)

	// Source Record 3: ApplyImplicitCommit clears pending-anchor guard in deferred window.
	var srcRec3 []rawWriteOp
	sRec3Ov := outbox.NewOverlay(srcStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &srcRec3}, srcStaged))
	require.NoError(t, outbox.ApplyImplicitCommit(sRec3Ov, anchorKey))
	require.NoError(t, sRec3Ov.Flush())
	srcWAL = append(srcWAL, srcRec3)

	// Source Record 4: ApplyAbortPending sees guard cleared and does not abort.
	var srcRec4 []rawWriteOp
	sRec4Ov := outbox.NewOverlay(srcStaged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &srcRec4}, srcStaged))
	abortRan := false
	aborted, ack, err := outbox.ApplyAbortPending(sRec4Ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, outbox.Rejected(1), func(tx outbox.Txn) error {
		abortRan = true
		return tx.Delete(anchorDataKey)
	})
	require.NoError(t, err)
	require.False(t, aborted)
	require.False(t, abortRan)
	require.Equal(t, partition.PartitionSeq(1), ack)
	require.NoError(t, sRec4Ov.Flush())
	srcWAL = append(srcWAL, srcRec4)

	// Replay collected WAL records onto primary Pebble and independent follower Pebble pool.
	for i, ops := range dstWAL {
		seq := uint64(i + 1)
		replayRawOps(t, pDst, ops, seq)
		replayRawOps(t, fDst, ops, seq)
	}
	for i, ops := range srcWAL {
		seq := uint64(i + 1)
		replayRawOps(t, pSrc, ops, seq)
		replayRawOps(t, fSrc, ops, seq)
	}

	// Verify final primary Pebble state matches deferred expectations.
	rtFinal, err := outbox.RetiredThrough(dstBase, srcPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(10), rtFinal)
	cntFinal, err := outbox.SparseOutcomeCount(dstBase, srcPart)
	require.NoError(t, err)
	require.Zero(t, cntFinal)

	ackedFinal, err := outbox.SourceAckedThrough(srcBase, dstPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), ackedFinal)
	pendingFinal, err := outbox.PendingIntents(srcBase, 0)
	require.NoError(t, err)
	require.Empty(t, pendingFinal)
	anchorVal, exists, err := srcBase.Get(anchorDataKey)
	require.NoError(t, err)
	require.True(t, exists)
	require.Equal(t, []byte("live"), anchorVal)

	// Verify byte-for-byte identical entries on primary and independent follower.
	require.Equal(t, dumpPartitionEntries(t, pSrc), dumpPartitionEntries(t, fSrc))
	require.Equal(t, dumpPartitionEntries(t, pDst), dumpPartitionEntries(t, fDst))
}

// TestOutboxCrashBetweenStepsAndUnknownOutcomeRetry simulates hard power loss
// via vfs.MemFS.CrashClone(UnsyncedDataPercent: 0) between every outbox phase
// (stage, deliver with lost reply / unknown outcome retry, resolve, and retire).
func TestOutboxCrashBetweenStepsAndUnknownOutcomeRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		srcGroup uint32                = 1
		dstGroup uint32                = 2
		srcPart  partition.PartitionID = 10
		dstPart  partition.PartitionID = 20
		dbDir                          = "/outbox-crash"
	)

	openPool := func(fs vfs.FS) (*pebblepool.Pool, *pebble.Cache) {
		cache := pebble.NewCache(8 << 20)
		p, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                dbDir,
			FS:                 fs,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		return p, cache
	}

	crashAndReopen := func(fs *vfs.MemFS, p *pebblepool.Pool, cache *pebble.Cache, handles ...*pebblepool.PartitionHandle) (*vfs.MemFS, *pebblepool.Pool, *pebble.Cache, *pebblepool.PartitionHandle, *pebblepool.PartitionHandle) {
		for _, h := range handles {
			require.NoError(t, h.Close())
		}
		crashed := fs.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		require.NoError(t, p.Close())
		cache.Unref()

		p2, c2 := openPool(crashed)
		sH, err := p2.OpenPartition(srcGroup, srcPart)
		require.NoError(t, err)
		dH, err := p2.OpenPartition(dstGroup, dstPart)
		require.NoError(t, err)
		return crashed, p2, c2, sH, dH
	}

	var handlerCalls atomic.Int64
	reg := outbox.NewDestRegistry()
	require.NoError(t, reg.Register(outbox.OpKindNoop, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
		handlerCalls.Add(1)
		if err := tx.Set([]byte("\x02applied-1"), intent.Payload); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(intent.Payload), nil
	}))

	fs := vfs.NewCrashableMem()
	pool, cache := openPool(fs)
	srcH, err := pool.CreatePartition(ctx, srcGroup, srcPart, 1)
	require.NoError(t, err)
	dstH, err := pool.CreatePartition(ctx, dstGroup, dstPart, 1)
	require.NoError(t, err)

	// Step 1: Stage intent on source, flush, then crash and reopen.
	intent := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindNoop,
		AnchorKey:  []byte("run-crash-1"),
		Payload:    outbox.EncodeNoopPayload(outbox.NoopPayload{Tag: 777}),
	}
	require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(srcH), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := outbox.ApplyStageIntent(ov, srcPart, intent); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.NoError(t, pool.DBForGroup(srcGroup).FlushContext(ctx))

	fs, pool, cache, srcH, dstH = crashAndReopen(fs, pool, cache, srcH, dstH)

	// Pending intent and anchor guard survive crash.
	pending, err := outbox.PendingIntentsForDest(outbox.NewPebbleReader(srcH), dstPart, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, intent, pending[0])
	guardOp, hasGuard, err := outbox.HasPendingAnchor(outbox.NewPebbleReader(srcH), intent.AnchorKey)
	require.NoError(t, err)
	require.True(t, hasGuard)
	require.Equal(t, partition.PartitionSeq(1), guardOp)

	// Step 2: Deliver on destination, flush, then crash before reply reaches source
	// (simulating ErrMutationOutcomeUnknown).
	var firstRes outbox.DeliveryResult
	require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(dstH), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		firstRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 1, ov, pending[0], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.Equal(t, outbox.DeliveryApplied, firstRes.Status)
	require.Equal(t, int64(1), handlerCalls.Load())
	require.NoError(t, pool.DBForGroup(dstGroup).FlushContext(ctx))

	fs, pool, cache, srcH, dstH = crashAndReopen(fs, pool, cache, srcH, dstH)

	// Retry delivery after crash / unknown outcome: returns DeliveryCachedOutcome without re-running handler.
	var retryRes outbox.DeliveryResult
	require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(dstH), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		retryRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 2, ov, pending[0], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.Equal(t, outbox.DeliveryCachedOutcome, retryRes.Status)
	require.Equal(t, firstRes.Outcome, retryRes.Outcome)
	require.Equal(t, int64(1), handlerCalls.Load())

	// Step 3: Resolve on source, flush, then crash and reopen.
	var retThrough partition.PartitionSeq
	require.NoError(t, srcH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(srcH), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var rErr error
		retThrough, rErr = outbox.ApplyResolution(ov, srcPart, dstPart, outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1}, retryRes.Outcome)
		if rErr != nil {
			return rErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.Equal(t, partition.PartitionSeq(1), retThrough)
	require.NoError(t, pool.DBForGroup(srcGroup).FlushContext(ctx))

	fs, pool, cache, srcH, dstH = crashAndReopen(fs, pool, cache, srcH, dstH)

	acked, err := outbox.SourceAckedThrough(outbox.NewPebbleReader(srcH), dstPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), acked)
	pendingAfter, err := outbox.PendingIntents(outbox.NewPebbleReader(srcH), 10)
	require.NoError(t, err)
	require.Empty(t, pendingAfter)

	// Step 4: Retire on destination, flush, then crash and reopen.
	require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(dstH), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := outbox.ApplyRetire(ov, dstPart, dstPart, srcPart, acked); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.NoError(t, pool.DBForGroup(dstGroup).FlushContext(ctx))

	fs, pool, cache, srcH, dstH = crashAndReopen(fs, pool, cache, srcH, dstH)
	defer func() {
		require.NoError(t, srcH.Close())
		require.NoError(t, dstH.Close())
		require.NoError(t, pool.Close())
		cache.Unref()
		_ = fs
	}()

	// Delayed post-retire duplicate after crash returns DeliveryAlreadyRetired with zero handler calls.
	rt, err := outbox.RetiredThrough(outbox.NewPebbleReader(dstH), srcPart)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), rt)
	cnt, err := outbox.SparseOutcomeCount(outbox.NewPebbleReader(dstH), srcPart)
	require.NoError(t, err)
	require.Zero(t, cnt)

	var lateRes outbox.DeliveryResult
	require.NoError(t, dstH.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(outbox.NewPebbleReader(dstH), outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		lateRes, dErr = outbox.ApplyDelivery(ctx, dstPart, 3, ov, pending[0], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.Equal(t, outbox.DeliveryAlreadyRetired, lateRes.Status)
	require.Equal(t, int64(1), handlerCalls.Load())
}

type failingAfterNBatchWriter struct {
	failAt int
	calls  int
	err    error
}

func (w *failingAfterNBatchWriter) check() error {
	w.calls++
	if w.calls >= w.failAt {
		return w.err
	}
	return nil
}

func (w *failingAfterNBatchWriter) Set(_, _ []byte) error         { return w.check() }
func (w *failingAfterNBatchWriter) Delete(_ []byte) error         { return w.check() }
func (w *failingAfterNBatchWriter) DeleteRange(_, _ []byte) error { return w.check() }

// TestMultiBatchWriterFlushFailureDoesNotPoisonStagedOverlay verifies that when
// a fallible WAL writer fails mid-Flush in MultiBatchWriter(failingWAL, staged),
// none of the earlier writes leak into the persistent staging Overlay.
func TestMultiBatchWriterFlushFailureDoesNotPoisonStagedOverlay(t *testing.T) {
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
		dstPart partition.PartitionID = 20
	)
	srcH, err := pool.CreatePartition(ctx, 1, srcPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, srcH.Close()) }()

	srcBase := outbox.NewPebbleReader(srcH)
	staged := outbox.NewOverlay(srcBase, nil)

	errWALWriteFailed := errors.New("synthetic wal write failure on op 2")
	failingWAL := &failingAfterNBatchWriter{
		failAt: 2,
		err:    errWALWriteFailed,
	}

	anchor := []byte("run-atomic-flush")
	intent := outbox.Intent{
		Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 1},
		DestPartID: dstPart,
		Kind:       outbox.OpKindEnqueue,
		AnchorKey:  anchor,
		Payload:    []byte("payload"),
	}

	// Stage anchored intent (emits 2 writes: 0x50 pending intent and 0x51 anchor guard).
	recOv := outbox.NewOverlay(staged, outbox.MultiBatchWriter(failingWAL, staged))
	require.NoError(t, outbox.ApplyStageIntent(recOv, srcPart, intent))

	// Flush fails on the 2nd write to failingWAL and must not leak write #1 into staged.
	err = recOv.Flush()
	require.ErrorIs(t, err, errWALWriteFailed)
	recOv.Discard()

	pending, err := outbox.PendingIntents(staged, 0)
	require.NoError(t, err)
	require.Empty(t, pending, "failed WAL flush must not leak pending intent into staged overlay")

	_, hasGuard, err := outbox.HasPendingAnchor(staged, anchor)
	require.NoError(t, err)
	require.False(t, hasGuard, "failed WAL flush must not leak anchor guard into staged overlay")

	// A subsequent retry with a healthy WAL writer succeeds cleanly against unpoisoned staged overlay.
	var healthyOps []rawWriteOp
	retryOv := outbox.NewOverlay(staged, outbox.MultiBatchWriter(&recordingBatchWriter{log: &healthyOps}, staged))
	require.NoError(t, outbox.ApplyStageIntent(retryOv, srcPart, intent))
	require.NoError(t, retryOv.Flush())
	require.Len(t, healthyOps, 2)

	pendingAfter, err := outbox.PendingIntents(staged, 0)
	require.NoError(t, err)
	require.Len(t, pendingAfter, 1)
	require.Equal(t, intent, pendingAfter[0])
}

// TestStagingQueueTruncateOnWALFailureAndPopAppliedThrough verifies that:
//  1. When a staged WAL record fails to commit after Flushing into StagingQueue,
//     TruncateFrom(failedSeq) removes it (and any later pipelined records) so a
//     retry executes the destination handler cleanly instead of hitting a stale
//     cached outcome in the overlay.
//  2. Pushing 1,000 staged records and trimming with PopAppliedThrough drops
//     retained queue length back to 0 while keeping views accurate across
//     partial trims.
func TestStagingQueueTruncateOnWALFailureAndPopAppliedThrough(t *testing.T) {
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
		dstPart partition.PartitionID = 20
		kindOp  outbox.OpKind         = 1090
	)
	dstH, err := pool.CreatePartition(ctx, 2, dstPart, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, dstH.Close()) }()

	dstBase := outbox.NewPebbleReader(dstH)

	t.Run("wal_commit_failure_truncate_retry_executes_handler", func(t *testing.T) {
		var committedRuns int
		reg := outbox.NewDestRegistry()
		require.NoError(t, reg.Register(kindOp, func(_ context.Context, tx outbox.Txn, destSeq partition.PartitionSeq, intent outbox.Intent) (outbox.Outcome, error) {
			if err := tx.Set([]byte(fmt.Sprintf("\x02op-%d", intent.Key.SourceOpID)), []byte(fmt.Sprintf("seq-%d", destSeq))); err != nil {
				return outbox.Outcome{}, err
			}
			return outbox.Accepted([]byte(fmt.Sprintf("applied-%d", destSeq))), nil
		}))

		q := outbox.NewStagingQueue(dstBase)
		intent7 := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 7},
			DestPartID: dstPart,
			Kind:       kindOp,
			Payload:    []byte("p7"),
		}
		intent8 := outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPart, SourceOpID: 8},
			DestPartID: dstPart,
			Kind:       kindOp,
			Payload:    []byte("p8"),
		}

		// Record 1 delivers op 7 and flushes into WAL buffer + StagingQueue,
		// and a pipelined Record 2 delivers op 8 behind it.
		var walRec1 []rawWriteOp
		rec1 := q.BeginRecord(1, &recordingBatchWriter{log: &walRec1})
		res1, err := outbox.ApplyDelivery(ctx, dstPart, 1, rec1, intent7, reg)
		require.NoError(t, err)
		require.Equal(t, outbox.DeliveryApplied, res1.Status)
		require.NoError(t, rec1.Flush())
		require.Equal(t, 1, q.Len())

		var walRec2Pipelined []rawWriteOp
		rec2Pipe := q.BeginRecord(2, &recordingBatchWriter{log: &walRec2Pipelined})
		res2Pipe, err := outbox.ApplyDelivery(ctx, dstPart, 2, rec2Pipe, intent8, reg)
		require.NoError(t, err)
		require.Equal(t, outbox.DeliveryApplied, res2Pipe.Status)
		require.NoError(t, q.AppendStaged(2, rec2Pipe))
		require.Equal(t, 2, q.Len())

		// WAL commit fails for Record 1: discard Record 1 and pipelined Record 2.
		q.TruncateFrom(1)
		require.Equal(t, 0, q.Len())

		_, found7, err := outbox.SparseOutcome(q, intent7.Key)
		require.NoError(t, err)
		require.False(t, found7, "truncated op 7 sparse outcome must not remain visible")
		_, found8, err := outbox.SparseOutcome(q, intent8.Key)
		require.NoError(t, err)
		require.False(t, found8, "pipelined op 8 after failed Record 1 must also be discarded")

		// Retry op 7 in Record 2: handler must execute freshly (once in committed state, not zero times).
		var walRec2Retry []rawWriteOp
		recRetry := q.BeginRecord(2, &recordingBatchWriter{log: &walRec2Retry})
		resRetry, err := outbox.ApplyDelivery(ctx, dstPart, 2, recRetry, intent7, reg)
		require.NoError(t, err)
		require.Equal(t, outbox.DeliveryApplied, resRetry.Status, "retry after TruncateFrom must execute handler instead of returning cached outcome")
		require.Equal(t, outbox.OutcomeAccepted, resRetry.Outcome.Code)
		require.Equal(t, []byte("applied-2"), resRetry.Outcome.Meta)
		require.NoError(t, recRetry.Flush())
		require.Equal(t, 1, q.Len())

		// WAL commit for Record 2 succeeds; replay raw ops onto Pebble and trim queue.
		replayRawOps(t, dstH, walRec2Retry, 2)
		committedRuns++
		q.PopAppliedThrough(2)
		require.Equal(t, 0, q.Len())
		require.Equal(t, 1, committedRuns)

		// Domain mutation and sparse outcome from Record 2 are durably committed in Pebble.
		val, exists, err := dstBase.Get([]byte("\x02op-7"))
		require.NoError(t, err)
		require.True(t, exists)
		require.Equal(t, []byte("seq-2"), val)

		saved, found, err := outbox.SparseOutcome(dstBase, intent7.Key)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, resRetry.Outcome, saved)

		// Subsequent duplicate sees cached outcome without re-running handler.
		var walRec3 []rawWriteOp
		recDup := q.BeginRecord(3, &recordingBatchWriter{log: &walRec3})
		resDup, err := outbox.ApplyDelivery(ctx, dstPart, 3, recDup, intent7, reg)
		require.NoError(t, err)
		require.Equal(t, outbox.DeliveryCachedOutcome, resDup.Status)
		require.Equal(t, resRetry.Outcome, resDup.Outcome)
		recDup.Discard()
	})

	t.Run("pop_applied_through_1000_records_bounds_queue", func(t *testing.T) {
		h2, err := pool.CreatePartition(ctx, 3, 21, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, h2.Close()) }()

		base := outbox.NewPebbleReader(h2)
		q := outbox.NewStagingQueue(base)

		const totalRecords = 1000
		walLog := make([][]rawWriteOp, totalRecords)
		for i := 1; i <= totalRecords; i++ {
			seq := uint64(i)
			recOv := q.BeginRecord(seq, &recordingBatchWriter{log: &walLog[i-1]})
			k := []byte(fmt.Sprintf("\x02k-%04d", i))
			v := []byte(fmt.Sprintf("v-%04d", i))
			require.NoError(t, recOv.Set(k, v))
			require.NoError(t, recOv.Flush())
		}
		require.Equal(t, totalRecords, q.Len())

		// Partial apply of first 500 records to Pebble, then PopAppliedThrough(500).
		for i := 1; i <= 500; i++ {
			replayRawOps(t, h2, walLog[i-1], uint64(i))
		}
		q.PopAppliedThrough(500)
		require.Equal(t, 500, q.Len())

		// Both applied (<=500) and still-staged (>500) keys remain visible through q.
		v1, ok1, err := q.Get([]byte("\x02k-0001"))
		require.NoError(t, err)
		require.True(t, ok1)
		require.Equal(t, []byte("v-0001"), v1)

		v1000, ok1000, err := q.Get([]byte("\x02k-1000"))
		require.NoError(t, err)
		require.True(t, ok1000)
		require.Equal(t, []byte("v-1000"), v1000)

		// Apply remaining 500 records and pop through 1000 -> queue drops to 0.
		for i := 501; i <= totalRecords; i++ {
			replayRawOps(t, h2, walLog[i-1], uint64(i))
		}
		q.PopAppliedThrough(totalRecords)
		require.Equal(t, 0, q.Len())

		// Non-monotonic seq and zero seq fail cleanly without touching WAL writer.
		recZero := q.BeginRecord(0, &recordingBatchWriter{log: new([]rawWriteOp)})
		require.NoError(t, recZero.Set([]byte("\x02bad"), []byte("x")))
		require.ErrorIs(t, recZero.Flush(), outbox.ErrInvalidIntent)

		// TruncateFrom in the middle preserves earlier records; DiscardAll clears all.
		rA := q.BeginRecord(1001, nil)
		require.NoError(t, rA.Set([]byte("\x02keep"), []byte("1")))
		require.NoError(t, rA.Flush())
		rB := q.BeginRecord(1002, nil)
		require.NoError(t, rB.Set([]byte("\x02drop"), []byte("2")))
		require.NoError(t, rB.Flush())
		require.Equal(t, 2, q.Len())

		q.TruncateFrom(1002)
		require.Equal(t, 1, q.Len())
		vKeep, okKeep, err := q.Get([]byte("\x02keep"))
		require.NoError(t, err)
		require.True(t, okKeep)
		require.Equal(t, []byte("1"), vKeep)
		_, okDrop, err := q.Get([]byte("\x02drop"))
		require.NoError(t, err)
		require.False(t, okDrop)

		q.DiscardAll()
		require.Equal(t, 0, q.Len())
		_, okKeepAfter, err := q.Get([]byte("\x02keep"))
		require.NoError(t, err)
		require.False(t, okKeepAfter)
	})
}

package outbox_test

import (
	"context"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/outbox"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/stretchr/testify/require"
)

func TestNoopEndToEndOnRealPebblePool(t *testing.T) {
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
		srcGroupID uint32                = 1
		dstGroupID uint32                = 2
		srcPartID  partition.PartitionID = 10
		dstPartID  partition.PartitionID = 20
	)

	srcHandle, err := pool.CreatePartition(ctx, srcGroupID, srcPartID, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, srcHandle.Close()) }()

	dstHandle, err := pool.CreatePartition(ctx, dstGroupID, dstPartID, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, dstHandle.Close()) }()

	reg := outbox.NewDestRegistry()
	require.NoError(t, outbox.RegisterNoopHandler(reg))

	srcR := outbox.NewPebbleReader(srcHandle)
	dstR := outbox.NewPebbleReader(dstHandle)

	// 1. Source commits OpKindNoop at PartitionSeq = 1 alongside a domain key.
	require.NoError(t, srcHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := ov.Set([]byte{0x01, 'k'}, []byte("domain-val")); err != nil {
			return err
		}
		if err := outbox.StageNoopIntent(ov, srcPartID, 1, dstPartID, 0xCAFEBABE); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))

	// 2. Source commits a malformed OpKindNoop payload at PartitionSeq = 2 to
	// verify permanent rejection.
	require.NoError(t, srcHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := outbox.ApplyStageIntent(ov, srcPartID, outbox.Intent{
			Key:        outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 2},
			DestPartID: dstPartID,
			Kind:       outbox.OpKindNoop,
			Payload:    []byte("bad"),
		}); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))

	pending, err := outbox.PendingIntents(srcR, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.Equal(t, partition.PartitionSeq(1), pending[0].Key.SourceOpID)
	require.Equal(t, partition.PartitionSeq(2), pending[1].Key.SourceOpID)

	// 3. Deliver both intents to destination.
	var res1, res2 outbox.DeliveryResult
	require.NoError(t, dstHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		res1, dErr = outbox.ApplyDelivery(ctx, dstPartID, 1, ov, pending[0], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.Equal(t, outbox.DeliveryApplied, res1.Status)
	require.Equal(t, outbox.OutcomeAccepted, res1.Outcome.Code)
	gotPayload, err := outbox.DecodeNoopPayload(res1.Outcome.Meta)
	require.NoError(t, err)
	require.Equal(t, uint64(0xCAFEBABE), gotPayload.Tag)

	require.NoError(t, dstHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		res2, dErr = outbox.ApplyDelivery(ctx, dstPartID, 2, ov, pending[1], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.Equal(t, outbox.DeliveryApplied, res2.Status)
	require.Equal(t, outbox.OutcomeRejected, res2.Outcome.Code)
	require.Equal(t, outbox.ReasonBadNoopPayload, res2.Outcome.Reason)

	// Duplicate delivery before retirement returns cached outcome.
	var dupRes outbox.DeliveryResult
	require.NoError(t, dstHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		dupRes, dErr = outbox.ApplyDelivery(ctx, dstPartID, 3, ov, pending[0], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.Equal(t, outbox.DeliveryCachedOutcome, dupRes.Status)
	require.Equal(t, res1.Outcome, dupRes.Outcome)

	// 4. Resolve both intents on source.
	var retiredThrough partition.PartitionSeq
	require.NoError(t, srcHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var rErr error
		retiredThrough, rErr = outbox.ApplyResolution(ov, srcPartID, dstPartID, outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 1}, res1.Outcome)
		if rErr != nil {
			return rErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))
	require.Equal(t, partition.PartitionSeq(1), retiredThrough)

	require.NoError(t, srcHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(srcR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var rErr error
		retiredThrough, rErr = outbox.ApplyResolution(ov, srcPartID, dstPartID, outbox.OpKey{SourcePartID: srcPartID, SourceOpID: 2}, res2.Outcome)
		if rErr != nil {
			return rErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 4}, 4))
	require.Equal(t, partition.PartitionSeq(2), retiredThrough)

	pendingAfter, err := outbox.PendingIntents(srcR, 10)
	require.NoError(t, err)
	require.Empty(t, pendingAfter)

	// 5. Retire on destination and verify sparse outcomes are pruned to 0.
	require.NoError(t, dstHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		if err := outbox.ApplyRetire(ov, dstPartID, dstPartID, srcPartID, retiredThrough); err != nil {
			return err
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))

	cnt, err := outbox.SparseOutcomeCount(dstR, srcPartID)
	require.NoError(t, err)
	require.Zero(t, cnt)

	rt, err := outbox.RetiredThrough(dstR, srcPartID)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(2), rt)

	// 6. Delayed post-retire duplicate is suppressed in O(1) with DeliveryAlreadyRetired.
	var lateRes outbox.DeliveryResult
	require.NoError(t, dstHandle.Apply(func(w *pebblepool.PartitionWriter) error {
		ov := outbox.NewOverlay(dstR, outbox.NewPebbleWriter(w))
		defer ov.Discard()
		var dErr error
		lateRes, dErr = outbox.ApplyDelivery(ctx, dstPartID, 4, ov, pending[0], reg)
		if dErr != nil {
			return dErr
		}
		return ov.Flush()
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 3}, 3))
	require.Equal(t, outbox.DeliveryAlreadyRetired, lateRes.Status)
}

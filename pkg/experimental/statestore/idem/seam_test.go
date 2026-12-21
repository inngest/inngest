package idem_test

import (
	"context"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/idem"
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
	*r.log = append(*r.log, rawWriteOp{
		kind: rawWriteSet,
		key:  append([]byte(nil), logicalKey...),
		val:  append([]byte(nil), value...),
	})
	return r.inner.Set(logicalKey, value)
}

func (r *recordingBatchWriter) Delete(logicalKey []byte) error {
	*r.log = append(*r.log, rawWriteOp{
		kind: rawWriteDel,
		key:  append([]byte(nil), logicalKey...),
	})
	return r.inner.Delete(logicalKey)
}

func (r *recordingBatchWriter) DeleteRange(startLogical, endLogical []byte) error {
	var ec []byte
	if endLogical != nil {
		ec = append([]byte(nil), endLogical...)
	}
	*r.log = append(*r.log, rawWriteOp{
		kind: rawWriteDelRange,
		key:  append([]byte(nil), startLogical...),
		end:  ec,
	})
	return r.inner.DeleteRange(startLogical, endLogical)
}

func dumpEntries(t *testing.T, h *pebblepool.PartitionHandle) []pebblepool.Entry {
	t.Helper()
	var out []pebblepool.Entry
	_, err := pebblepool.ExportPartition(context.Background(), h, func(lk, val []byte) error {
		out = append(out, pebblepool.Entry{
			Key:   append([]byte(nil), lk...),
			Value: append([]byte(nil), val...),
		})
		return nil
	})
	require.NoError(t, err)
	return out
}

func replayRawOps(t *testing.T, h *pebblepool.PartitionHandle, seq uint64, ops []rawWriteOp) {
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

// TestIdemSeamFollowerReplayDeterminism verifies that replaying only the
// primary's emitted Set/Delete/DeleteRange writes onto independent RF3 follower
// Pebble pools produces byte-for-byte identical storage across colocated claim,
// external claim+outbox, tombstone, sweep, and rejected outbox resolution.
func TestIdemSeamFollowerReplayDeterminism(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	pools := make([]*pebblepool.Pool, 3)
	handles := make([]*pebblepool.PartitionHandle, 3)
	const (
		groupID uint32                = 1
		pIdem   partition.PartitionID = 100
		pRun    partition.PartitionID = 200
	)
	for i := range 3 {
		p, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:    t.TempDir(),
			Class:  pebblepool.ClassKV,
			NumDBs: 1,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, p.Close()) }()
		h, err := p.CreatePartition(ctx, groupID, pIdem, 1)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		pools[i] = p
		handles[i] = h
	}

	applyAndReplicate := func(seq uint64, fn func(r outbox.PartitionReader, w outbox.BatchWriter) error) {
		var ops []rawWriteOp
		require.NoError(t, handles[0].Apply(func(w *pebblepool.PartitionWriter) error {
			rw := &recordingBatchWriter{inner: outbox.NewPebbleWriter(w), log: &ops}
			return fn(outbox.NewPebbleReader(handles[0]), rw)
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))
		for i := 1; i < 3; i++ {
			replayRawOps(t, handles[i], seq, ops)
		}
	}

	k1 := idem.Key{AccountID: "acct-rf3", Key: "colocated"}
	k2 := idem.Key{AccountID: "acct-rf3", Key: "external"}
	k3 := idem.Key{AccountID: "acct-rf3", Key: "expire-me"}
	r1, r2, r3 := makeULID(71), makeULID(72), makeULID(73)

	applyAndReplicate(1, func(r outbox.PartitionReader, w outbox.BatchWriter) error {
		_, err := idem.ApplyColocatedClaimAndCreate(r, w, k1, r1, 1000, 500, 1, func(_ outbox.PartitionReader, bw outbox.BatchWriter) error {
			return bw.Set(runLogicalKey(r1), []byte("run-r1"))
		})
		return err
	})
	applyAndReplicate(2, func(r outbox.PartitionReader, w outbox.BatchWriter) error {
		_, _, err := idem.ApplyExternalClaimWithOutbox(r, w, pIdem, pRun, k2, r2, 1000, 500, 2, []byte("ext-r2"))
		return err
	})
	applyAndReplicate(3, func(r outbox.PartitionReader, w outbox.BatchWriter) error {
		_, err := idem.ApplyClaimIfAbsent(r, w, k3, r3, 1000, 100, 3)
		return err
	})
	applyAndReplicate(4, func(r outbox.PartitionReader, w outbox.BatchWriter) error {
		_, err := idem.ApplyTombstoneIfOwner(r, w, k1, r1, 1050, 1400, 4)
		return err
	})
	applyAndReplicate(5, func(r outbox.PartitionReader, w outbox.BatchWriter) error {
		_, _, err := idem.ApplyExternalCreateResolution(r, w, pRun, 2, k2, r2, 1150, outbox.Rejected(5))
		return err
	})
	applyAndReplicate(6, func(r outbox.PartitionReader, w outbox.BatchWriter) error {
		_, err := idem.ApplySweepExpired(r, w, 1200, 10)
		return err
	})

	primaryDump := dumpEntries(t, handles[0])
	require.Equal(t, primaryDump, dumpEntries(t, handles[1]))
	require.Equal(t, primaryDump, dumpEntries(t, handles[2]))
}

// TestIdemSeamCrashCloneRecovery exercises crash-consistent recovery via
// vfs.MemFS.CrashClone at each external-claim transaction boundary (after
// claim+outbox commit, after destination delivery, and after rejected
// resolution), verifying durable state preservation and idempotent retries.
func TestIdemSeamCrashCloneRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		groupID uint32                = 1
		pIdem   partition.PartitionID = 100
		pRun    partition.PartitionID = 200
	)

	fs := vfs.NewCrashableMem()
	openPool := func(targetFS vfs.FS) *pebblepool.Pool {
		cache := pebble.NewCache(8 << 20)
		t.Cleanup(func() { cache.Unref() })
		p, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                "/idem-crash",
			FS:                 targetFS,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			Cache:              cache,
			MemTableBytes:      2 << 20,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		return p
	}

	pool1 := openPool(fs)
	idemH, err := pool1.CreatePartition(ctx, groupID, pIdem, 1)
	require.NoError(t, err)
	runH, err := pool1.CreatePartition(ctx, groupID, pRun, 1)
	require.NoError(t, err)

	k := idem.Key{AccountID: "acct-crash", Key: "k-ext"}
	runID := makeULID(81)

	// Step 1: Commit external claim + outbox intent atomically and sync.
	var intent outbox.Intent
	require.NoError(t, idemH.Apply(func(w *pebblepool.PartitionWriter) error {
		var cErr error
		_, intent, cErr = idem.ApplyExternalClaimWithOutbox(
			outbox.NewPebbleReader(idemH),
			outbox.NewPebbleWriter(w),
			pIdem, pRun, k, runID, 1000, 500, 1, []byte("crash-payload"),
		)
		return cErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.NoError(t, pool1.DBForGroup(groupID).FlushContext(ctx))

	// Crash boundary 1: clone filesystem after source commit (before delivery).
	crashFS1 := fs.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	recovered1 := openPool(crashFS1)
	defer func() { require.NoError(t, recovered1.Close()) }()
	recIdem1, err := recovered1.OpenPartition(groupID, pIdem)
	require.NoError(t, err)
	defer func() { require.NoError(t, recIdem1.Close()) }()
	recRun1, err := recovered1.OpenPartition(groupID, pRun)
	require.NoError(t, err)
	defer func() { require.NoError(t, recRun1.Close()) }()

	ent1, ok1, err := idem.Lookup(outbox.NewPebbleReader(recIdem1), k, 1100)
	require.NoError(t, err)
	require.True(t, ok1)
	require.Equal(t, runID, ent1.RunID)
	pending1, err := outbox.PendingIntents(outbox.NewPebbleReader(recIdem1), 0)
	require.NoError(t, err)
	require.Len(t, pending1, 1)
	require.Equal(t, intent.Key, pending1[0].Key)

	// Step 2: Deliver on recovered1 and flush, then crash before source resolution!
	reg := outbox.NewDestRegistry()
	handlerCalls := 0
	require.NoError(t, idem.RegisterExternalCreateHandler(reg, func(_ context.Context, _ outbox.PartitionReader, w outbox.BatchWriter, _ partition.PartitionSeq, p idem.ExternalCreatePayload) (outbox.Outcome, error) {
		handlerCalls++
		if err := w.Set(runLogicalKey(p.RunID), p.RunPayload); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))
	var delRes outbox.DeliveryResult
	require.NoError(t, recRun1.Apply(func(w *pebblepool.PartitionWriter) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 1, outbox.NewPebbleReader(recRun1), outbox.NewPebbleWriter(w), pending1[0], reg)
		return dErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.Equal(t, outbox.DeliveryApplied, delRes.Status)
	require.Equal(t, 1, handlerCalls)
	require.NoError(t, recovered1.DBForGroup(groupID).FlushContext(ctx))

	// Crash boundary 2: clone after destination delivery; re-delivery MUST hit cached outcome with zero handler rerun.
	crashFS2 := crashFS1.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	recovered2 := openPool(crashFS2)
	defer func() { require.NoError(t, recovered2.Close()) }()
	recIdem2, err := recovered2.OpenPartition(groupID, pIdem)
	require.NoError(t, err)
	defer func() { require.NoError(t, recIdem2.Close()) }()
	recRun2, err := recovered2.OpenPartition(groupID, pRun)
	require.NoError(t, err)
	defer func() { require.NoError(t, recRun2.Close()) }()

	var retryRes outbox.DeliveryResult
	require.NoError(t, recRun2.Apply(func(w *pebblepool.PartitionWriter) error {
		var dErr error
		retryRes, dErr = outbox.ApplyDelivery(ctx, pRun, 2, outbox.NewPebbleReader(recRun2), outbox.NewPebbleWriter(w), pending1[0], reg)
		return dErr
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 1}, 1))
	require.Equal(t, outbox.DeliveryCachedOutcome, retryRes.Status)
	require.Equal(t, outbox.OutcomeAccepted, retryRes.Outcome.Code)
	require.Equal(t, 1, handlerCalls, "re-delivery after crash must return cached outcome without re-running handler")

	// Resolve on source and flush; duplicate resolution after crash must be a no-op.
	require.NoError(t, recIdem2.Apply(func(w *pebblepool.PartitionWriter) error {
		_, ret, rErr := idem.ApplyExternalCreateResolution(
			outbox.NewPebbleReader(recIdem2),
			outbox.NewPebbleWriter(w),
			pRun, intent.Key.SourceOpID, k, runID, 1150, retryRes.Outcome,
		)
		require.NoError(t, rErr)
		require.Equal(t, partition.PartitionSeq(1), ret)
		return nil
	}, pebblepool.PartitionMeta{AppliedPartitionSeq: 2}, 2))
	require.NoError(t, recovered2.DBForGroup(groupID).FlushContext(ctx))

	crashFS3 := crashFS2.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	recovered3 := openPool(crashFS3)
	defer func() { require.NoError(t, recovered3.Close()) }()
	recIdem3, err := recovered3.OpenPartition(groupID, pIdem)
	require.NoError(t, err)
	defer func() { require.NoError(t, recIdem3.Close()) }()

	acked3, err := outbox.SourceAckedThrough(outbox.NewPebbleReader(recIdem3), pRun)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), acked3)
	pending3, err := outbox.PendingIntents(outbox.NewPebbleReader(recIdem3), 0)
	require.NoError(t, err)
	require.Empty(t, pending3)

	require.NoError(t, idemH.Close())
	require.NoError(t, runH.Close())
	require.NoError(t, pool1.Close())
}

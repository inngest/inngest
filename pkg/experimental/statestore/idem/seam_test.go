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
	if r.inner == nil {
		return nil
	}
	return r.inner.Set(logicalKey, value)
}

func (r *recordingBatchWriter) Delete(logicalKey []byte) error {
	*r.log = append(*r.log, rawWriteOp{
		kind: rawWriteDel,
		key:  append([]byte(nil), logicalKey...),
	})
	if r.inner == nil {
		return nil
	}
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
	if r.inner == nil {
		return nil
	}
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

	applyAndReplicate := func(seq uint64, fn func(tx outbox.Txn) error) {
		var ops []rawWriteOp
		require.NoError(t, handles[0].Apply(func(w *pebblepool.PartitionWriter) error {
			rw := &recordingBatchWriter{inner: outbox.NewPebbleWriter(w), log: &ops}
			ov := outbox.NewOverlay(outbox.NewPebbleReader(handles[0]), rw)
			defer ov.Discard()
			if err := fn(ov); err != nil {
				return err
			}
			return ov.Flush()
		}, pebblepool.PartitionMeta{AppliedPartitionSeq: seq}, seq))
		for i := 1; i < 3; i++ {
			replayRawOps(t, handles[i], seq, ops)
		}
	}

	k1 := idem.Key{AccountID: "acct-rf3", Key: "colocated"}
	k2 := idem.Key{AccountID: "acct-rf3", Key: "external"}
	k3 := idem.Key{AccountID: "acct-rf3", Key: "expire-me"}
	r1, r2, r3 := makeULID(71), makeULID(72), makeULID(73)

	applyAndReplicate(1, func(tx outbox.Txn) error {
		_, err := idem.ApplyColocatedClaimAndCreate(tx, k1, r1, 1000, 500, 1, func(subTx outbox.Txn) error {
			return subTx.Set(runLogicalKey(r1), []byte("run-r1"))
		})
		return err
	})
	applyAndReplicate(2, func(tx outbox.Txn) error {
		_, _, err := idem.ApplyExternalClaimWithOutbox(tx, pIdem, pRun, k2, r2, 1000, 500, 2, []byte("ext-r2"))
		return err
	})
	applyAndReplicate(3, func(tx outbox.Txn) error {
		_, err := idem.ApplyClaimIfAbsent(tx, k3, r3, 1000, 100, 3)
		return err
	})
	applyAndReplicate(4, func(tx outbox.Txn) error {
		_, err := idem.ApplyTombstoneIfOwner(tx, k1, r1, 1050, 1400, 4)
		return err
	})
	applyAndReplicate(5, func(tx outbox.Txn) error {
		_, _, err := idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, outbox.OpKey{SourcePartID: pIdem, SourceOpID: 2}, k2, r2, 1150, outbox.Rejected(5),
		)
		return err
	})
	applyAndReplicate(6, func(tx outbox.Txn) error {
		_, err := idem.ApplySweepExpired(tx, 1200, 10)
		return err
	})

	primaryDump := dumpEntries(t, handles[0])
	require.Equal(t, primaryDump, dumpEntries(t, handles[1]))
	require.Equal(t, primaryDump, dumpEntries(t, handles[2]))
}

// TestIdemSeamDeferEngineApplyTwoRecords simulates DeferEngineApply=true with a
// persistent staging Overlay over committed Pebble and per-record overlays
// fanning out into a WAL record log and the persistent staging Overlay.
func TestIdemSeamDeferEngineApplyTwoRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const (
		groupID uint32                = 1
		pIdem   partition.PartitionID = 100
		pRun    partition.PartitionID = 200
	)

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

	primaryH, err := primaryPool.CreatePartition(ctx, groupID, pIdem, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, primaryH.Close()) }()

	followerH, err := followerPool.CreatePartition(ctx, groupID, pIdem, 1)
	require.NoError(t, err)
	defer func() { require.NoError(t, followerH.Close()) }()

	// Persistent cross-record staging Overlay over committed Pebble (unapplied).
	staged := outbox.NewOverlay(outbox.NewPebbleReader(primaryH), nil)
	defer staged.Discard()

	var walRecords [4][]rawWriteOp
	stageRecord := func(idx int, fn func(tx outbox.Txn) error) {
		walLog := &recordingBatchWriter{log: &walRecords[idx]}
		tx := outbox.NewOverlay(staged, outbox.MultiBatchWriter(walLog, staged))
		defer tx.Discard()
		require.NoError(t, fn(tx))
		require.NoError(t, tx.Flush())
	}

	k := idem.Key{AccountID: "acct-defer", Key: "k-defer-1"}
	r1 := makeULID(91)
	r2 := makeULID(92)

	// Record 1: stage external claim + outbox intent for r1 (not yet applied to Pebble).
	var res1 idem.ClaimResult
	var intent1 outbox.Intent
	stageRecord(0, func(tx outbox.Txn) error {
		var cErr error
		res1, intent1, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k, r1, 1000, 500, 1, []byte("payload-r1"),
		)
		return cErr
	})
	require.True(t, res1.Created)
	require.Equal(t, r1, res1.OwnerRunID)
	require.Equal(t, partition.PartitionSeq(1), intent1.Key.SourceOpID)
	require.Empty(t, dumpEntries(t, primaryH), "record 1 must not be applied to Pebble yet")

	// Record 2: competing claim for r2 inside the deferred window must observe r1 and stage zero second intent.
	var res2 idem.ClaimResult
	var intent2 outbox.Intent
	stageRecord(1, func(tx outbox.Txn) error {
		var cErr error
		res2, intent2, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k, r2, 1100, 500, 2, []byte("payload-r2"),
		)
		return cErr
	})
	require.False(t, res2.Created)
	require.Equal(t, r1, res2.OwnerRunID)
	require.Equal(t, outbox.Intent{}, intent2)
	require.Empty(t, walRecords[1], "duplicate claim hit must emit zero WAL mutations")

	pendingAfterRec2, err := outbox.PendingIntents(staged, 0)
	require.NoError(t, err)
	require.Len(t, pendingAfterRec2, 1, "deferred duplicate claim must not stage a second outbox intent")
	require.Equal(t, partition.PartitionSeq(1), pendingAfterRec2[0].Key.SourceOpID)

	// Record 3: rejected resolution releases k cleanly inside the deferred window.
	var released bool
	var retThrough partition.PartitionSeq
	stageRecord(2, func(tx outbox.Txn) error {
		var rErr error
		released, retThrough, rErr = idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, intent1.Key, k, r1, 1150, outbox.Rejected(1),
		)
		return rErr
	})
	require.True(t, released)
	require.Equal(t, partition.PartitionSeq(1), retThrough)
	_, foundAfterRel, err := idem.Lookup(staged, k, 1150)
	require.NoError(t, err)
	require.False(t, foundAfterRel)
	pendingAfterRec3, err := outbox.PendingIntents(staged, 0)
	require.NoError(t, err)
	require.Empty(t, pendingAfterRec3)

	// Record 4: re-claim k with r2 inside the same deferred window succeeds.
	var res4 idem.ClaimResult
	var intent4 outbox.Intent
	stageRecord(3, func(tx outbox.Txn) error {
		var cErr error
		res4, intent4, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k, r2, 1200, 500, 4, []byte("payload-r2"),
		)
		return cErr
	})
	require.True(t, res4.Created)
	require.Equal(t, r2, res4.OwnerRunID)
	require.Equal(t, partition.PartitionSeq(4), intent4.Key.SourceOpID)
	require.Empty(t, dumpEntries(t, primaryH), "Pebble must remain untouched until WAL replay")

	// Replay WAL records 1..4 onto primary Pebble and independent follower Pebble pool.
	for i, ops := range walRecords {
		seq := uint64(i + 1)
		replayRawOps(t, primaryH, seq, ops)
		replayRawOps(t, followerH, seq, ops)
	}

	primaryDump := dumpEntries(t, primaryH)
	followerDump := dumpEntries(t, followerH)
	require.NotEmpty(t, primaryDump)
	require.Equal(t, primaryDump, followerDump)

	// Confirm replayed committed state matches final staged state.
	ent, ok, err := idem.Lookup(outbox.NewPebbleReader(primaryH), k, 1250)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, idem.StatusActive, ent.Status)
	require.Equal(t, r2, ent.RunID)

	pendingCommitted, err := outbox.PendingIntents(outbox.NewPebbleReader(primaryH), 0)
	require.NoError(t, err)
	require.Len(t, pendingCommitted, 1)
	require.Equal(t, partition.PartitionSeq(4), pendingCommitted[0].Key.SourceOpID)

	ackedCommitted, err := outbox.SourceAckedThrough(outbox.NewPebbleReader(primaryH), pRun)
	require.NoError(t, err)
	require.Equal(t, partition.PartitionSeq(1), ackedCommitted)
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
	require.NoError(t, applyPebbleTxn(idemH, 1, func(tx outbox.Txn) error {
		var cErr error
		_, intent, cErr = idem.ApplyExternalClaimWithOutbox(
			tx, pIdem, pRun, k, runID, 1000, 500, 1, []byte("crash-payload"),
		)
		return cErr
	}))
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

	// Step 2: Deliver on recovered1 and flush, then crash before source resolution.
	reg := outbox.NewDestRegistry()
	handlerCalls := 0
	require.NoError(t, idem.RegisterExternalCreateHandler(reg, func(_ context.Context, tx outbox.Txn, _ partition.PartitionSeq, p idem.ExternalCreatePayload) (outbox.Outcome, error) {
		handlerCalls++
		if err := tx.Set(runLogicalKey(p.RunID), p.RunPayload); err != nil {
			return outbox.Outcome{}, err
		}
		return outbox.Accepted(), nil
	}))
	var delRes outbox.DeliveryResult
	require.NoError(t, applyPebbleTxn(recRun1, 1, func(tx outbox.Txn) error {
		var dErr error
		delRes, dErr = outbox.ApplyDelivery(ctx, pRun, 1, tx, pending1[0], reg)
		return dErr
	}))
	require.Equal(t, outbox.DeliveryApplied, delRes.Status)
	require.Equal(t, 1, handlerCalls)
	require.NoError(t, recovered1.DBForGroup(groupID).FlushContext(ctx))

	// Crash boundary 2: clone after destination delivery; re-delivery must hit cached outcome with zero handler rerun.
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
	require.NoError(t, applyPebbleTxn(recRun2, 1, func(tx outbox.Txn) error {
		var dErr error
		retryRes, dErr = outbox.ApplyDelivery(ctx, pRun, 2, tx, pending1[0], reg)
		return dErr
	}))
	require.Equal(t, outbox.DeliveryCachedOutcome, retryRes.Status)
	require.Equal(t, outbox.OutcomeAccepted, retryRes.Outcome.Code)
	require.Equal(t, 1, handlerCalls, "re-delivery after crash must return cached outcome without re-running handler")

	// Resolve on source and flush; duplicate resolution after crash must be a no-op.
	require.NoError(t, applyPebbleTxn(recIdem2, 2, func(tx outbox.Txn) error {
		_, ret, rErr := idem.ApplyExternalCreateResolution(
			tx, pIdem, pRun, intent.Key, k, runID, 1150, retryRes.Outcome,
		)
		require.NoError(t, rErr)
		require.Equal(t, partition.PartitionSeq(1), ret)
		return nil
	}))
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

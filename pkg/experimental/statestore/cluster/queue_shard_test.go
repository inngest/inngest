package cluster

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func queueTestPtr(acct, fn, key uint64) stqueue.PointerKey {
	var scope stqueue.ScopePath
	binary.LittleEndian.PutUint64(scope.L1[:8], acct)
	binary.LittleEndian.PutUint64(scope.L4[:8], fn)
	return stqueue.PointerKey{
		Scope:     scope,
		BucketVer: 1,
		BucketID:  1,
		KeyHash:   key,
	}
}

func queueTestGroupID(n uint64) [16]byte {
	var gid [16]byte
	binary.LittleEndian.PutUint64(gid[:8], n)
	gid[15] = 0x55
	return gid
}

func queueTestEnqueueRecord(
	shardID uint32,
	term, lsn, prevHash uint64,
	ptr stqueue.PointerKey,
	itemID string,
	gid [16]byte,
	atMS, nowMS int64,
	payload []byte,
) wal.Record {
	enc := queueengine.AppendMutations(nil, []queueengine.Mutation{{
		Op:         queueengine.OpEnqueue,
		Pointer:    ptr,
		ItemIDHash: stqueue.HashItemID([]byte(itemID)),
		ItemID:     []byte(itemID),
		GroupID:    gid,
		AtMS:       atMS,
		NowMS:      nowMS,
		Payload:    payload,
	}})
	return wal.Record{
		Type:       wal.RecQueueOp,
		ShardID:    shardID,
		Term:       term,
		LSN:        lsn,
		PrefixHash: wal.NextPrefixHash(prevHash, term, lsn, wal.RecQueueOp, enc),
		Payload:    enc,
	}
}

func openTestQueueShard(
	t *testing.T,
	clk *sim.SimClock,
	shardID uint32,
	seed uint64,
	usePebbleIdx bool,
	mutCfg func(*QueueShardConfig),
) (*QueueShard, *wal.WAL, *wal.NodeWALCoordinator) {
	t.Helper()

	walFS := sim.NewSimFS(sim.NewRand(seed*31 + 1))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)

	coldFS := sim.NewSimFS(sim.NewRand(seed*31 + 2))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)
	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 64 << 10,
		MaxStagingBytes:       256 << 10,
	})
	require.NoError(t, err)

	var coldIdx queueengine.ColdIndex
	if usePebbleIdx {
		pIdx, err := queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
			Dir:           fmt.Sprintf("/queue-idx-%d-%d", shardID, seed),
			FS:            vfs.NewMem(),
			MemTableBytes: 512 << 10,
		})
		require.NoError(t, err)
		coldIdx = pIdx
	} else {
		coldIdx = queueengine.NewMemColdIndex()
	}

	cfg := QueueShardConfig{
		ShardID:                 shardID,
		VShard:                  coldqueue.VShardID(shardID),
		Clock:                   clk,
		WALCoord:                wc,
		ColdStore:               coldStore,
		ColdIndex:               coldIdx,
		StartFenced:             true,
		CommitTracking:          false,
		DeferApply:              true,
		OverlayBytes:            2 << 20,
		MaxKHot:                 4,
		MinKHot:                 2,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       5000,
		PoisonOnFree:            true,
	}
	if mutCfg != nil {
		mutCfg(&cfg)
	}
	qs, err := OpenQueueShard(cfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = qs.Close()
		_ = wc.Close()
	})
	return qs, w, wc
}

type queueTestLocalSyncHook struct {
	localSyncCalls atomic.Int32
	onMutation     func(ctx context.Context, rec wal.Record, waitLocal func() error) error
}

func (h *queueTestLocalSyncHook) OnMutation(ctx context.Context, rec wal.Record) error {
	return h.onMutation(ctx, rec, func() error { return nil })
}

func (h *queueTestLocalSyncHook) OnMutationWithLocalSync(ctx context.Context, rec wal.Record, waitLocal func() error) error {
	h.localSyncCalls.Add(1)
	return h.onMutation(ctx, rec, waitLocal)
}

var _ engine.LocalSyncReplicationHook = (*queueTestLocalSyncHook)(nil)

func queueWaitUntil(t *testing.T, timeout time.Duration, step func(), cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		if step != nil {
			step()
		}
		time.Sleep(2 * time.Millisecond)
	}
	require.True(t, cond(), "timed out waiting: %s", msg)
}

// TestQueueShardReplicaLifecycle exercises a QueueShard mounted behind a
// single-node Replica actor: ShardKindQueue inference, primary promotion,
// Enqueue/Claim/Confirm/Ack via WithTable, WAL reclaim, Fence/Unfence/
// UnfenceFollower, AppendTermBarrier, TruncateUnappliedSuffix, TruncateWAL,
// and RebuildFromWAL.
func TestQueueShardReplicaLifecycle(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

	// ShardKindQueue is a valid known shard kind supporting String/ParseShardKind
	// and Replica wiring.
	parsed, err := ParseShardKind("queue")
	require.NoError(t, err)
	require.Equal(t, ShardKindQueue, parsed)
	require.Equal(t, "queue", ShardKindQueue.String())
	require.True(t, NewShardKindSet(ShardKindQueue).Valid())

	coord, tbl, shardID, primaryID, _ := prereqTwoNodeKVTable(t, clk)
	mt := NewMemTransport(clk)

	qs, w, wc := openTestQueueShard(t, clk, shardID, 9101, true, nil)
	require.Equal(t, shardID, qs.ShardID())
	require.True(t, qs.IsFenced())

	// FenceCh is closed while StartFenced is true.
	select {
	case <-qs.FenceCh():
	default:
		t.Fatalf("expected FenceCh closed while fenced")
	}

	addr := primaryID + ":9000"
	// Leave Kind unset to verify ReplicaConfig.withDefaults infers ShardKindQueue.
	rep, err := NewReplica(ReplicaConfig{
		ShardID:     shardID,
		NodeID:      primaryID,
		BootID:      "boot-" + primaryID,
		SelfAddr:    addr,
		Clock:       clk,
		WALCoord:    wc,
		Coordinator: coord,
		Transport:   mt.Client(addr),
		Store:       qs,
	})
	require.NoError(t, err)
	t.Cleanup(rep.Stop)

	require.Equal(t, ShardKindQueue, rep.Kind())

	// Promote single in-sync replica to ModePrimary.
	require.NoError(t, rep.ApplyTable(ctx, tbl))
	rep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())
	require.Equal(t, ModePrimary, rep.Mode())
	require.False(t, qs.IsFenced())

	// FenceCh is open after Unfence.
	select {
	case <-qs.FenceCh():
		t.Fatalf("expected FenceCh open after primary promotion")
	default:
	}

	ptr := queueTestPtr(1, 10, 100)
	gid := queueTestGroupID(1)
	now := clk.NowMS()

	// Full primary lifecycle through WithTable: Enqueue -> Claim -> Confirm -> Ack.
	var enqResp stqueue.EnqueueResp
	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		var opErr error
		enqResp, opErr = tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("job-1"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("payload-1"),
		})
		return opErr
	}))
	require.NotZero(t, enqResp.LSN)

	var claimed stqueue.ClaimBatchResp
	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		var opErr error
		claimed, opErr = tbl.ClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    4,
			Provisional: true,
			ClientID:    "worker-1",
		})
		return opErr
	}))
	require.Len(t, claimed.Items, 1)
	require.Equal(t, shardID, stqueue.ShardIDFromLeaseToken(claimed.Items[0].LeaseToken))

	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		return tbl.ConfirmLease(ctx, stqueue.ConfirmLeaseReq{
			ItemIDHash: claimed.Items[0].ItemIDHash,
			LeaseToken: claimed.Items[0].LeaseToken,
			LeaseTTLMS: 5000,
			ClientID:   "worker-1",
		})
	}))

	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		return tbl.AckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash: claimed.Items[0].ItemIDHash,
			LeaseToken: claimed.Items[0].LeaseToken,
			ClientID:   "worker-1",
		})
	}))

	// Enqueue one more item so state is non-empty for WAL reclaim.
	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("job-2"),
			GroupID: gid,
			AtMS:    now + 100,
			Payload: []byte("payload-2"),
		})
		return opErr
	}))

	// ReclaimWALContext and ReclaimWAL persist committed LSN, write a 0x13
	// checkpoint, and report the updated shard checkpoint to WALCoord.
	require.NoError(t, qs.ReclaimWALContext(ctx))
	require.NoError(t, qs.ReclaimWAL())
	_, err = wc.Reclaim(0)
	require.NoError(t, err)
	require.Greater(t, qs.PersistedCommitLSN(), uint64(0))
	require.Greater(t, qs.LastCheckpointLSN(), uint64(0))
	require.Greater(t, w.Checkpoint(shardID), uint64(0))

	// Stop the Replica actor so we can exercise low-level Fence, barrier,
	// UnfenceFollower, TruncateUnappliedSuffix, TruncateWAL, and RebuildFromWAL
	// directly on QueueShard without the actor racing our transitions.
	rep.Stop()

	fencedCh := qs.FenceCh()
	fTerm, fLSN, fHash, err := qs.Fence()
	require.NoError(t, err)
	require.True(t, qs.IsFenced())
	require.NotZero(t, fLSN)
	select {
	case <-fencedCh:
	default:
		t.Fatalf("Fence must close FenceCh")
	}

	// Primary write while fenced is rejected with engine.ErrFenced.
	err = qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("blocked-fenced"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("x"),
		})
		return opErr
	})
	require.ErrorIs(t, err, engine.ErrFenced)

	// AppendTermBarrier advances term and LSN.
	newTerm := fTerm + 1
	barrierLSN, err := qs.AppendTermBarrier(newTerm)
	require.NoError(t, err)
	require.Equal(t, fLSN+1, barrierLSN)
	require.Equal(t, newTerm, qs.Term())
	_, durAfterBarrier, _, hashAfterBarrier := qs.WALState()
	require.Equal(t, barrierLSN, durAfterBarrier)
	qs.SetCommittedLSN(barrierLSN)
	require.NoError(t, qs.FlushPendingReplicatedContext(ctx))

	// UnfenceFollower clears IsFenced while keeping primary writes blocked.
	qs.UnfenceFollower(newTerm)
	require.False(t, qs.IsFenced())
	err = qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("blocked-follower"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("x"),
		})
		return opErr
	})
	require.ErrorIs(t, err, engine.ErrFenced)

	// Append an uncommitted replicated record above committed barrierLSN, then
	// truncate it via TruncateUnappliedSuffix.
	uncommittedRec := queueTestEnqueueRecord(
		shardID, newTerm, barrierLSN+1, hashAfterBarrier,
		ptr, "uncommitted-1", gid, now, now, []byte("u1"),
	)
	require.NoError(t, qs.ApplyReplicatedWithCommit([]wal.Record{uncommittedRec}, barrierLSN))
	require.Equal(t, barrierLSN, qs.CommittedLSN())
	_, durUncommitted, _, _ := qs.WALState()
	require.Equal(t, barrierLSN+1, durUncommitted)

	require.NoError(t, qs.TruncateUnappliedSuffix(barrierLSN, newTerm, hashAfterBarrier))
	_, durAfterTrunc, _, hashAfterTrunc := qs.WALState()
	require.Equal(t, barrierLSN, durAfterTrunc)
	require.Equal(t, hashAfterBarrier, hashAfterTrunc)

	// Append another uncommitted record, fence, then exercise TruncateWAL +
	// RebuildFromWAL.
	uncommittedRec2 := queueTestEnqueueRecord(
		shardID, newTerm, barrierLSN+1, hashAfterBarrier,
		ptr, "uncommitted-2", gid, now, now, []byte("u2"),
	)
	require.NoError(t, qs.ApplyReplicatedWithCommit([]wal.Record{uncommittedRec2}, barrierLSN))
	_, _, _, err = qs.Fence()
	require.NoError(t, err)
	require.NoError(t, qs.TruncateWAL(newTerm, barrierLSN, hashAfterBarrier))
	require.NoError(t, qs.RebuildFromWAL(barrierLSN))

	// Unfence as primary in next term and verify writes succeed again.
	qs.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		qs.SetCommittedLSN(rec.LSN)
		return nil
	}))
	qs.SetReadCommitWaiter(nil)
	qs.Unfence(newTerm + 1)
	require.False(t, qs.IsFenced())
	require.Equal(t, newTerm+1, qs.Term())
	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("job-after-unfence"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("ok"),
		})
		return opErr
	}))
	_ = fHash
}

// TestQueueShardErrorMapping verifies all 5 sentinel error mappings between
// stqueue/coldqueue and cluster/engine, LocalSyncReplicationHook bridging, and
// that UnhealthyError() stays nil under transient ErrArenaFull.
func TestQueueShardErrorMapping(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const shardID uint32 = 21

	qs, _, _ := openTestQueueShard(t, clk, shardID, 9201, false, func(cfg *QueueShardConfig) {
		cfg.CommitTracking = true
		cfg.StartFenced = true
	})

	ptr := queueTestPtr(2, 20, 200)
	gid := queueTestGroupID(2)
	now := clk.NowMS()

	// 1. stqueue.ErrFenced -> engine.ErrFenced.
	err := qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("fenced-item"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("p"),
		})
		return opErr
	})
	require.ErrorIs(t, err, engine.ErrFenced)
	require.ErrorIs(t, err, stqueue.ErrFenced)

	// 2. stqueue.ErrMutationOutcomeUnknown -> engine.ErrMutationOutcomeUnknown
	//    (exercising LocalSyncReplicationHook adapter as well).
	boom := errors.New("quorum timeout")
	lsHook := &queueTestLocalSyncHook{
		onMutation: func(_ context.Context, _ wal.Record, waitLocal func() error) error {
			if err := waitLocal(); err != nil {
				return err
			}
			return fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, boom)
		},
	}
	qs.SetReplicationHook(lsHook)
	qs.Unfence(2)

	err = qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("unknown-item"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("p"),
		})
		return opErr
	})
	require.Equal(t, int32(1), lsHook.localSyncCalls.Load(), "LocalSyncReplicationHook must be bridged")
	require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, err, stqueue.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, err, boom)

	// Commit one record cleanly so committedLSN >= 1.
	qs.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		qs.SetCommittedLSN(rec.LSN)
		return nil
	}))
	var okResp stqueue.EnqueueResp
	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		var opErr error
		okResp, opErr = tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("committed-item"),
			GroupID: gid,
			AtMS:    now,
			Payload: []byte("p"),
		})
		return opErr
	}))
	require.GreaterOrEqual(t, okResp.LSN, uint64(1))
	require.NoError(t, qs.FlushPendingReplicatedContext(ctx))

	// 3. stqueue.ErrSuffixAlreadyApplied -> engine.ErrSuffixAlreadyApplied.
	_, _, _, err = qs.Fence()
	require.NoError(t, err)
	err = qs.TruncateUnappliedSuffix(0, 2, 0)
	require.ErrorIs(t, err, engine.ErrSuffixAlreadyApplied)
	require.ErrorIs(t, err, stqueue.ErrSuffixAlreadyApplied)

	// 4. stqueue.ErrNeedCatchup -> ErrNeedCatchup (and coldqueue.ErrNeedsCatchup -> ErrNeedCatchup).
	err = qs.RebuildFromWAL(0)
	require.ErrorIs(t, err, ErrNeedCatchup)
	require.ErrorIs(t, err, stqueue.ErrNeedCatchup)
	require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted)

	require.NoError(t, qs.WipeForInstall())
	require.True(t, qs.NeedsCatchup())
	_, _, _, _, err = qs.PinSnapshotWithHandle(0)
	require.ErrorIs(t, err, ErrNeedCatchup)
	qs.AbortSnapshotInstall()

	// 5. stqueue.ErrClosed -> engine.ErrEngineClosed.
	require.NoError(t, qs.Close())
	err = qs.WithTable(func(*queueengine.Table) error { return nil })
	require.ErrorIs(t, err, engine.ErrEngineClosed)
	require.ErrorIs(t, err, stqueue.ErrClosed)
	require.ErrorIs(t, qs.FlushWAL(), engine.ErrEngineClosed)
	require.ErrorIs(t, qs.ApplyReplicatedWithCommit(nil, 1), engine.ErrEngineClosed)
	require.ErrorIs(t, qs.ReclaimWALContext(ctx), engine.ErrEngineClosed)

	// 6. UnhealthyError() MUST remain nil on transient stqueue.ErrArenaFull.
	// the shard is a primary because a follower with no cold store allocates
	// above ArenaMaxBytes and never reports ErrArenaFull.
	w2, err := wal.Open(sim.NewSimFS(sim.NewRand(9299)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w2.Close() })

	arenaQS, err := OpenQueueShard(QueueShardConfig{
		ShardID:       22,
		VShard:        22,
		Clock:         clk,
		WAL:           w2,
		ColdStore:     nil, // no cold store so ErrArenaFull stays latched in Table.LastApplyError
		StartFenced:   true,
		DeferApply:    false,
		OverlayBytes:  1 << 20,
		ArenaMaxBytes: 8 << 10,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = arenaQS.Close() })
	arenaQS.Unfence(1)

	bigPayload := make([]byte, 2048)
	var prevHash uint64
	var sawArenaFull bool
	for lsn := uint64(1); lsn <= 20; lsn++ {
		rec := queueTestEnqueueRecord(22, 1, lsn, prevHash, ptr, fmt.Sprintf("arena-%02d", lsn), gid, now+int64(lsn), now, bigPayload)
		prevHash = rec.PrefixHash
		// With DeferApply=false, ApplyReplicatedWithCommit drives shard.Runtime.StepApplyUpTo
		// directly (no bypassing via Table().Apply).
		require.NoError(t, arenaQS.ApplyReplicatedWithCommit([]wal.Record{rec}, lsn))
		if errors.Is(arenaQS.LastApplyError(), stqueue.ErrArenaFull) {
			sawArenaFull = true
			break
		}
	}
	require.True(t, sawArenaFull, "expected tight arena to trigger ErrArenaFull through shard.Runtime")
	require.NoError(t, arenaQS.UnhealthyError(), "UnhealthyError() must return nil on transient ErrArenaFull")

	// 7. NeedPersistedCommit headroom spill driven THROUGH shard.Runtime (with a
	//    ColdStore) must recover without latching UnhealthyError().
	coldQS, _, _ := openTestQueueShard(t, clk, 23, 9298, false, func(cfg *QueueShardConfig) {
		cfg.StartFenced = true
		cfg.DeferApply = false
		cfg.OverlayBytes = 1 << 20
		cfg.ArenaMaxBytes = 12 << 10
		cfg.MaxKHot = 1
	})
	coldQS.UnfenceFollower(1)

	var coldPrevHash uint64
	for lsn := uint64(1); lsn <= 12; lsn++ {
		rec := queueTestEnqueueRecord(23, 1, lsn, coldPrevHash, ptr, fmt.Sprintf("need-persist-%02d", lsn), gid, now+int64(lsn), now, bigPayload)
		coldPrevHash = rec.PrefixHash
		require.NoError(t, coldQS.ApplyReplicatedWithCommit([]wal.Record{rec}, lsn))
	}
	require.NoError(t, coldQS.FlushPendingReplicatedContext(ctx))
	require.Equal(t, uint64(12), coldQS.AppliedLSN(), "NeedPersistedCommit headroom recovery through shard.Runtime must apply all records")
	require.Greater(t, coldQS.Shard().PersistedCommittedLSN(), uint64(0), "NeedPersistedCommit must persist commit watermark through shard.Runtime")
	require.NoError(t, coldQS.UnhealthyError(), "UnhealthyError() must remain nil after NeedPersistedCommit headroom recovery")
}

// TestQueueShardFollowerReplicaCatchupInstall verifies 2-family
// (SnapshotFamilyBlock + SnapshotFamilyAux) catchup install from a primary
// Replica to a follower Replica, exercising both PebbleColdIndex (vfs.NewMem())
// and MemColdIndex, and confirming hot items, cold items, and ColdIndex point
// lookups survive catchup install.
func TestQueueShardFollowerReplicaCatchupInstall(t *testing.T) {
	for _, tc := range []struct {
		name         string
		usePebbleIdx bool
		wantTag      string
	}{
		{
			name:         "PebbleColdIndex",
			usePebbleIdx: true,
			wantTag:      queueengine.SnapshotEngineTagColdIndex,
		},
		{
			name:         "MemColdIndex",
			usePebbleIdx: false,
			wantTag:      queueengine.SnapshotEngineTagODirectMemIdx,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			coord, tbl, shardID, primaryID, followerID := prereqTwoNodeKVTable(t, clk)
			mt := NewMemTransport(clk)

			tightHot := func(cfg *QueueShardConfig) {
				cfg.MaxKHot = 2
				cfg.MinKHot = 1
				cfg.OverlayBytes = 2 << 20
			}

			pQS, _, pWC := openTestQueueShard(t, clk, shardID, 9301, tc.usePebbleIdx, tightHot)
			fQS, _, fWC := openTestQueueShard(t, clk, shardID, 9302, tc.usePebbleIdx, tightHot)
			require.Equal(t, tc.wantTag, pQS.SnapshotEngineTag())
			require.Equal(t, tc.wantTag, fQS.SnapshotEngineTag())

			pAddr := primaryID + ":9000"
			fAddr := followerID + ":9000"

			pRep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				NodeID:            primaryID,
				BootID:            "boot-" + primaryID,
				SelfAddr:          pAddr,
				Clock:             clk,
				WALCoord:          pWC,
				Coordinator:       coord,
				Transport:         mt.Client(pAddr),
				Store:             pQS,
				CatchupChunkBytes: 16 << 10,
			})
			require.NoError(t, err)
			t.Cleanup(pRep.Stop)
			mt.Register(pAddr, pRep.HandleRPC)

			fRep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				NodeID:            followerID,
				BootID:            "boot-" + followerID,
				SelfAddr:          fAddr,
				Clock:             clk,
				WALCoord:          fWC,
				Coordinator:       coord,
				Transport:         mt.Client(fAddr),
				Store:             fQS,
				CatchupChunkBytes: 16 << 10,
			})
			require.NoError(t, err)
			t.Cleanup(fRep.Stop)
			mt.Register(fAddr, fRep.HandleRPC)

			require.Equal(t, ShardKindQueue, pRep.Kind())
			require.Equal(t, ShardKindQueue, fRep.Kind())

			require.NoError(t, fRep.ApplyTable(ctx, tbl))
			require.NoError(t, pRep.ApplyTable(ctx, tbl))
			pRep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())
			require.Equal(t, ModePrimary, pRep.Mode())

			ptr := queueTestPtr(3, 30, 300)
			gid := queueTestGroupID(3)
			now := clk.NowMS()
			payload := make([]byte, 512)
			for i := range payload {
				payload[i] = byte((i % 251) + 1)
			}

			// Enqueue enough items to populate both hot DRAM and cold storage
			// (plus ColdIndex entries).
			const totalItems = 18
			for i := 1; i <= totalItems; i++ {
				itemID := fmt.Sprintf("catchup-item-%03d", i)
				require.NoError(t, pQS.WithTable(func(tbl *queueengine.Table) error {
					_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
						Pointer: ptr,
						ItemID:  []byte(itemID),
						GroupID: gid,
						AtMS:    now + int64(i)*1000,
						Payload: payload,
					})
					return opErr
				}))
			}

			// Run a checkpoint + verify both Block and Aux files are present
			// via PinSnapshotWithHandle and legacy PinSnapshot fallback.
			_, pDur, _, _ := pQS.WALState()
			require.NoError(t, pQS.FlushForSnapshot(ctx, pDur, 0))
			pinID, snapLSN, files, unpin, err := pQS.PinSnapshotWithHandle(pDur)
			require.NoError(t, err)
			require.Equal(t, pDur, snapLSN)
			require.Equal(t, snapLSN, pQS.MinActiveSnapLSN())
			var blockCount, auxCount int
			for _, f := range files {
				switch f.Family {
				case SnapshotFamilyBlock:
					blockCount++
				case SnapshotFamilyAux:
					auxCount++
				}
				if f.Size > 0 {
					buf := make([]byte, min(f.Size, 64))
					n, rErr := pQS.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, 0, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						t.Fatalf("ReadSnapshotChunkForPin(%v, %s): %v", f.Family, f.Name, rErr)
					}
					require.Greater(t, n, 0)
				}
			}
			require.Greater(t, blockCount, 0, "expected block family files in queue snapshot")
			require.Greater(t, auxCount, 0, "expected aux family files in queue snapshot")
			unpin()
			require.Zero(t, pQS.MinActiveSnapLSN())

			// Run end-to-end 2-replica catchup through Replica.RunFullCatchup
			// (exercises FlushForSnapshot, PinSnapshotWithHandle,
			// ReadSnapshotChunkForPin, WipeForInstall, WriteSnapshotChunk,
			// FinalizeSnapshotFile, ResetFromSnapshot across both families!).
			catchupFS := sim.NewSimFS(sim.NewRand(9303))
			require.NoError(t, fRep.RunFullCatchup(ctx, pAddr, catchupFS))
			require.False(t, fQS.NeedsCatchup())
			require.GreaterOrEqual(t, fQS.AppliedLSN(), pDur)

			pStats := pQS.Table().Stats()
			fStats := fQS.Table().Stats()
			require.Equal(t, int64(totalItems), fStats.BacklogSize)
			require.Equal(t, pStats.BacklogSize, fStats.BacklogSize)
			require.Greater(t, fStats.HotItemCount, int64(0), "expected hot items after catchup install")
			require.Greater(t, fStats.ColdItemCount, int64(0), "expected cold items after catchup install")

			// Verify every single item (hot AND cold) is retrievable via GetItem
			// (exercising ColdIndex lookups for cold items!).
			for i := 1; i <= totalItems; i++ {
				itemID := fmt.Sprintf("catchup-item-%03d", i)
				hash := stqueue.HashItemID([]byte(itemID))
				var got stqueue.StoredItem
				require.NoError(t, fQS.WithTable(func(tbl *queueengine.Table) error {
					var gErr error
					got, gErr = tbl.GetItem(ctx, hash)
					return gErr
				}))
				require.Equal(t, []byte(itemID), got.ItemID)
				require.Equal(t, payload, got.Payload)
			}

			// Verify MaintainCold works cleanly on the installed follower.
			_, err = fQS.MaintainCold(ctx, clk.NowMS())
			require.NoError(t, err)
		})
	}
}

// TestQueueShardFollowerArenaFullRecoveryThroughFollower drives a cluster
// Follower + QueueShard under a tight arena limit and verifies that:
//   - Follower.HandleBatch keeps acking without tripping ApplyDiverged or
//     NeedsCatchup when DRAM apply hits transient ErrArenaFull;
//   - UnhealthyError() stays nil throughout;
//   - the background applier spills cold headroom and recovers;
//   - FlushPendingReplicatedContext converges cleanly so promotion succeeds.
func TestQueueShardFollowerArenaFullRecoveryThroughFollower(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	const shardID uint32 = 31

	qs, w, _ := openTestQueueShard(t, clk, shardID, 9401, true, func(cfg *QueueShardConfig) {
		cfg.StartFenced = true
		cfg.CommitTracking = true
		cfg.DeferApply = true
		cfg.OverlayBytes = 2 << 20
		cfg.ArenaMaxBytes = 16 << 10 // Tight arena to force transient ErrArenaFull.
		cfg.MaxKHot = 2
		cfg.MinKHot = 1
	})
	qs.UnfenceFollower(2)

	f := NewFollower(shardID, qs, clk)
	f.SetWAL(w)

	ptr := queueTestPtr(4, 40, 400)
	gid := queueTestGroupID(4)
	now := clk.NowMS()
	payload := make([]byte, 1024)
	for i := range payload {
		payload[i] = byte((i % 251) + 1)
	}

	const totalItems = 40
	var prevHash uint64
	for i := uint64(1); i <= totalItems; i++ {
		rec := queueTestEnqueueRecord(
			shardID, 2, i, prevHash,
			ptr, fmt.Sprintf("follower-arena-%03d", i), gid, now+int64(i)*10, now, payload,
		)
		ack := f.HandleBatch(ReplBatchMsg{
			ShardID:            shardID,
			Epoch:              1,
			Term:               2,
			PrevLSN:            i - 1,
			PrevPrefixHash:     prevHash,
			LeaderCommittedLSN: i,
			Records:            []wal.Record{rec},
		})
		require.True(t, ack.OK, "HandleBatch(lsn=%d) must ack cleanly under arena pressure, err=%s", i, ack.ErrMsg)
		require.False(t, ack.NeedCatchup, "HandleBatch(lsn=%d) must not trigger NeedCatchup", i)
		require.False(t, f.NeedsCatchup(), "Follower.NeedsCatchup must stay false")
		require.False(t, f.atomicApplyDiverged.Load(), "Follower.applyDiverged must stay false")
		require.NoError(t, qs.UnhealthyError(), "UnhealthyError must stay nil under arena pressure")
		prevHash = rec.PrefixHash
	}

	// Wait for the background applier to drain committed records (spilling to
	// cold storage as needed) and also verify FlushPendingReplicatedContext
	// converges cleanly for promotion.
	queueWaitUntil(t, 5*time.Second, func() {
		clk.Advance(10 * time.Millisecond)
	}, func() bool {
		return qs.AppliedLSN() == totalItems && qs.LastApplyError() == nil && !qs.HasPendingApply()
	}, fmt.Sprintf("applier recovery (applied=%d committed=%d err=%v)", qs.AppliedLSN(), qs.CommittedLSN(), qs.LastApplyError()))

	require.NoError(t, qs.FlushPendingReplicatedContext(ctx))
	require.NoError(t, qs.UnhealthyError())
	require.Equal(t, uint64(totalItems), qs.AppliedLSN())
	require.Equal(t, uint64(totalItems), qs.CommittedLSN())
	require.False(t, qs.HasPendingApply())

	stats := qs.Table().Stats()
	require.Equal(t, int64(totalItems), stats.BacklogSize)
	require.Greater(t, stats.ColdItemCount, int64(0), "expected items spilled to cold storage")

	// Simulate promotion: Unfence in term 3 and verify a primary write succeeds.
	qs.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		qs.SetCommittedLSN(rec.LSN)
		return nil
	}))
	qs.Unfence(3)
	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		_, opErr := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("post-promote-item"),
			GroupID: gid,
			AtMS:    now + 1000,
			Payload: []byte("promoted"),
		})
		return opErr
	}))
	require.Equal(t, int64(totalItems+1), qs.Table().Stats().BacklogSize)
}

func TestQueueShardResyncSerializationLegacyPinCloseAndFollowerClosedNoLatch(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	const shardID uint32 = 91

	walFS := sim.NewSimFS(sim.NewRand(9101))
	coldFS := sim.NewSimFS(sim.NewRand(9102))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	wc := wal.NewNodeWALCoordinator(w, clk)
	defer wc.Close()

	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	require.NoError(t, err)

	qs, err := OpenQueueShard(QueueShardConfig{
		ShardID:        shardID,
		Clock:          clk,
		WALCoord:       wc,
		WAL:            w,
		ColdStore:      cold,
		ColdIndex:      queueengine.NewMemColdIndex(),
		StartFenced:    true,
		CommitTracking: true,
		DeferApply:     true,
	})
	require.NoError(t, err)

	// 1. Rapid concurrent Fence/Unfence/UnfenceFollower flapping must never
	// leave ReadyHub stuck resyncing or spawn unbounded resync goroutines.
	var flapWG sync.WaitGroup
	for g := range 4 {
		flapWG.Add(1)
		go func(worker int) {
			defer flapWG.Done()
			for i := uint64(1); i <= 40; i++ {
				term := uint64(worker)*1000 + i*2
				qs.Unfence(term)
				if i%4 == 0 {
					qs.UnfenceFollower(term + 1)
				} else {
					_, _, _, _ = qs.Fence()
				}
			}
		}(g)
	}
	flapWG.Wait()

	// Settle unfenced and assert ReadyHub NEVER gets stuck resyncing.
	qs.Unfence(9999)
	queueWaitUntil(t, 3*time.Second, nil, func() bool {
		return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	}, "ReadyHub resync completion after concurrent Fence/Unfence flapping")

	// Settle fenced and assert ReadyHub clears resyncing immediately.
	_, _, _, fErr := qs.Fence()
	require.NoError(t, fErr)
	require.False(t, qs.ReadyHub().IsResyncing(), "ReadyHub must not be stuck resyncing after Fence")

	// Unfence once cleanly again before snapshot pin test, and commit one
	// barrier record so the pinned snapshot has non-zero LSN.
	qs.Unfence(10000)
	queueWaitUntil(t, 3*time.Second, nil, func() bool {
		return !qs.ReadyHub().IsResyncing()
	}, "ReadyHub resync completion after clean Unfence")
	barrierLSN, bErr := qs.AppendTermBarrier(10000)
	require.NoError(t, bErr)
	qs.SetCommittedLSN(barrierLSN)
	require.NoError(t, qs.FlushPendingReplicatedContext(ctx))

	// 2. PinSnapshotWithHandle without calling unpin; Close() MUST invoke
	// all remaining snapshot pin unpin callbacks.
	require.NoError(t, qs.FlushForSnapshot(ctx, barrierLSN, 0))
	_, _, _, _, pinErr := qs.PinSnapshotWithHandle(barrierLSN)
	require.NoError(t, pinErr)
	require.NotZero(t, qs.MinActiveSnapLSN())

	// 3. Follower.HandleBatch on a closed QueueShard must NOT latch
	// applyDiverged or needsCatchup on heartbeat/overlap ApplyReplicatedWithCommit(nil, commitLSN).
	f := NewFollower(shardID, qs, clk)
	f.mu.Lock()
	f.term = 100
	f.durableLSN = 5
	f.appliedLSN = 1
	f.mu.Unlock()

	require.NoError(t, qs.Close())
	require.Zero(t, qs.MinActiveSnapLSN(), "Close must invoke remaining snapshot unpin callbacks")

	hbAck := f.HandleBatch(ReplBatchMsg{
		ShardID:            shardID,
		Epoch:              1,
		Term:               100,
		PrevLSN:            5,
		LeaderCommittedLSN: 5,
	})
	require.False(t, hbAck.OK)
	require.False(t, hbAck.NeedCatchup, "closed store error on heartbeat must not set NeedCatchup")
	require.False(t, f.NeedsCatchup(), "closed store error must not latch Follower.needsCatchup")
	require.False(t, f.atomicApplyDiverged.Load(), "closed store error must not latch Follower.applyDiverged")
}

func TestQueueShardUnfenceClearsClaimReplayCache(t *testing.T) {
	clk := sys.NewRealClock()
	const shardID uint32 = 92

	walFS := sim.NewSimFS(sim.NewRand(9201))
	coldFS := sim.NewSimFS(sim.NewRand(9202))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()

	wc := wal.NewNodeWALCoordinator(w, clk)
	defer wc.Close()

	cold, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: false})
	require.NoError(t, err)

	qs, err := OpenQueueShard(QueueShardConfig{
		ShardID:        shardID,
		Clock:          clk,
		WALCoord:       wc,
		WAL:            w,
		ColdStore:      cold,
		ColdIndex:      queueengine.NewMemColdIndex(),
		StartFenced:    false,
		CommitTracking: true,
		DeferApply:     true,
	})
	require.NoError(t, err)
	defer func() { _ = qs.Close() }()

	nonce := queueengine.ClaimWorkNonceKey{
		OwnerID: testBytes16(0xA5),
		Seq:     77,
	}
	nowMS := clk.NowMS()
	staleResp := stqueue.ClaimWorkResp{
		Items: []stqueue.ClaimedItem{
			{
				ItemID:           []byte("stale-replayed-item"),
				ItemIDHash:       stqueue.HashItemID([]byte("stale-replayed-item")),
				LeaseToken:       (uint64(shardID) << 44) | 1,
				LeaseExpiresAtMS: nowMS + 60_000,
			},
		},
	}

	// Fence clears existing entries.
	qs.ClaimWorkReplay().Record(nonce, staleResp, nowMS+60_000, nowMS)
	require.Equal(t, 1, qs.ClaimWorkReplay().Len())
	_, _, _, err = qs.Fence()
	require.NoError(t, err)
	require.Equal(t, 0, qs.ClaimWorkReplay().Len())

	// Simulate an in-flight ClaimWork racing right after Fence() cleared the
	// cache and recording a stale entry while the shard is fenced.
	qs.ClaimWorkReplay().Record(nonce, staleResp, nowMS+60_000, nowMS)
	require.Equal(t, 1, qs.ClaimWorkReplay().Len())

	// Unfence for the next term MUST clear the replay cache before allowing
	// primary writes/ClaimWork so no stale entry survives into the new term.
	qs.Unfence(2)
	require.Equal(t, 0, qs.ClaimWorkReplay().Len(), "Unfence must clear claimReplay cache before new term begins")
	_, found := qs.ClaimWorkReplay().Lookup(nonce, nowMS)
	require.False(t, found, "stale replay entry must not survive Unfence into next term")

	queueWaitUntil(t, 3*time.Second, nil, func() bool {
		return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	}, "ReadyHub resync completion after Unfence")
}

// legacyTagQueueStore wraps a QueueShard without implementing
// SnapshotEngineTagAcceptor so Replica catchup exercises the exact equality
// check of an older v2 follower binary while spying on WipeForInstall calls.
type legacyTagQueueStore struct {
	shardStore
	snap      FileSnapshotStore
	tag       string
	wipeCalls atomic.Int32
}

func (s *legacyTagQueueStore) SnapshotEngineTag() string { return s.tag }
func (s *legacyTagQueueStore) NeedsCatchup() bool        { return s.snap.NeedsCatchup() }
func (s *legacyTagQueueStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	return s.snap.FlushForSnapshot(ctx, snapLSN, maxBytesPerSec)
}
func (s *legacyTagQueueStore) PinSnapshotWithHandle(minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	return s.snap.PinSnapshotWithHandle(minSnapLSN)
}
func (s *legacyTagQueueStore) ReadSnapshotChunkForPin(pinID uint64, family SnapshotFileFamily, name string, off int64, buf []byte) (int, error) {
	return s.snap.ReadSnapshotChunkForPin(pinID, family, name, off, buf)
}
func (s *legacyTagQueueStore) WipeForInstall() error {
	s.wipeCalls.Add(1)
	return s.snap.WipeForInstall()
}
func (s *legacyTagQueueStore) WriteSnapshotChunk(family SnapshotFileFamily, name string, off int64, data []byte) error {
	return s.snap.WriteSnapshotChunk(family, name, off, data)
}
func (s *legacyTagQueueStore) FinalizeSnapshotFile(family SnapshotFileFamily, name string, expectedChecksum uint32) error {
	return s.snap.FinalizeSnapshotFile(family, name, expectedChecksum)
}
func (s *legacyTagQueueStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return s.snap.ResetFromSnapshot(term, snapLSN, prefixHash)
}
func (s *legacyTagQueueStore) AbortSnapshotInstall() {
	s.snap.AbortSnapshotInstall()
}

// tagOverrideQueueStore wraps *QueueShard while overriding SnapshotEngineTag
// and tracking WipeForInstall calls (preserving SnapshotEngineTagAcceptor).
type tagOverrideQueueStore struct {
	*QueueShard
	tag       string
	wipeCalls atomic.Int32
}

func (s *tagOverrideQueueStore) SnapshotEngineTag() string {
	if s.tag != "" {
		return s.tag
	}
	return s.QueueShard.SnapshotEngineTag()
}

func (s *tagOverrideQueueStore) WipeForInstall() error {
	s.wipeCalls.Add(1)
	return s.QueueShard.WipeForInstall()
}

func TestQueueShardCatchupSnapshotEngineTagNegotiation(t *testing.T) {
	// Ensure legacyTagQueueStore does not implement SnapshotEngineTagAcceptor.
	var _ FileSnapshotStore = (*legacyTagQueueStore)(nil)
	if _, ok := any(&legacyTagQueueStore{}).(SnapshotEngineTagAcceptor); ok {
		t.Fatal("legacyTagQueueStore must not implement SnapshotEngineTagAcceptor")
	}

	setupPrimaryWithItems := func(
		t *testing.T,
		ctx context.Context,
		clk *sim.SimClock,
		coord Coordinator,
		tbl *Table,
		mt *MemTransport,
		shardID uint32,
		primaryID, pAddr string,
		seed uint64,
		usePebble bool,
		tagOverride string,
	) (*QueueShard, *Replica, []string) {
		t.Helper()
		pQS, _, pWC := openTestQueueShard(t, clk, shardID, seed, usePebble, func(cfg *QueueShardConfig) {
			cfg.MaxKHot = 2
			cfg.MinKHot = 1
			cfg.OverlayBytes = 2 << 20
		})
		var store shardStore = pQS
		if tagOverride != "" {
			store = &tagOverrideQueueStore{QueueShard: pQS, tag: tagOverride}
		}
		pRep, err := NewReplica(ReplicaConfig{
			ShardID:           shardID,
			Kind:              ShardKindQueue,
			NodeID:            primaryID,
			BootID:            "boot-" + primaryID,
			SelfAddr:          pAddr,
			Clock:             clk,
			WALCoord:          pWC,
			Coordinator:       coord,
			Transport:         mt.Client(pAddr),
			Store:             store,
			CatchupChunkBytes: 16 << 10,
		})
		require.NoError(t, err)
		t.Cleanup(pRep.Stop)
		mt.Register(pAddr, pRep.HandleRPC)

		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		pRep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())
		require.Equal(t, ModePrimary, pRep.Mode())

		ptr := queueTestPtr(7, 70, 700)
		gid := queueTestGroupID(7)
		now := clk.NowMS()
		payload := make([]byte, 256)
		for i := range payload {
			payload[i] = byte((i % 251) + 1)
		}
		itemIDs := make([]string, 0, 8)
		for i := 1; i <= 8; i++ {
			id := fmt.Sprintf("primary-item-%03d", i)
			itemIDs = append(itemIDs, id)
			require.NoError(t, pQS.WithTable(func(qTbl *queueengine.Table) error {
				_, opErr := qTbl.Enqueue(ctx, stqueue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(id),
					GroupID: gid,
					AtMS:    now + int64(i)*1000,
					Payload: payload,
				})
				return opErr
			}))
		}
		_, pDur, _, _ := pQS.WALState()
		require.NoError(t, pQS.FlushForSnapshot(ctx, pDur, 0))
		return pQS, pRep, itemIDs
	}

	t.Run("LegacyV2FollowerRejectsV3PrimaryBeforeWipe", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))
		coord, tbl, shardID, primaryID, followerID := prereqTwoNodeKVTable(t, clk)
		mt := NewMemTransport(clk)
		pAddr := primaryID + ":9000"
		fAddr := followerID + ":9000"

		pQS, _, _ := setupPrimaryWithItems(t, ctx, clk, coord, tbl, mt, shardID, primaryID, pAddr, 9601, true, "")
		require.Equal(t, queueengine.SnapshotEngineTagColdIndex, pQS.SnapshotEngineTag())

		// Open follower with a dedicated coldFS and seed local flushed data so
		// we verify local files and items remain completely untouched on refusal.
		walFS := sim.NewSimFS(sim.NewRand(96021))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		t.Cleanup(func() { _ = w.Close() })
		fWC := wal.NewNodeWALCoordinator(w, clk)
		t.Cleanup(func() { _ = fWC.Close() })

		coldFS := sim.NewSimFS(sim.NewRand(96022))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		coldStore, err := coldqueue.Open(coldqueue.Options{
			FS:                    coldFS,
			Clock:                 clk,
			SyncIO:                true,
			PromoteThresholdBytes: 64 << 10,
			MaxStagingBytes:       256 << 10,
		})
		require.NoError(t, err)
		idxFS := vfs.NewMem()
		pIdx, err := queueengine.OpenPebbleColdIndex(queueengine.PebbleColdIndexOptions{
			Dir:           "/legacy-v2-follower-idx",
			FS:            idxFS,
			MemTableBytes: 512 << 10,
		})
		require.NoError(t, err)

		fQS, err := OpenQueueShard(QueueShardConfig{
			ShardID:        shardID,
			VShard:         coldqueue.VShardID(shardID),
			Clock:          clk,
			WALCoord:       fWC,
			WAL:            w,
			ColdStore:      coldStore,
			ColdIndex:      pIdx,
			StartFenced:    false,
			CommitTracking: false,
			MaxKHot:        2,
			MinKHot:        1,
			OverlayBytes:   2 << 20,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = fQS.Close() })

		// Seed local items and flush them to cold files + PebbleColdIndex before catchup.
		localPtr := queueTestPtr(9, 90, 900)
		localGID := queueTestGroupID(9)
		localItemID := "local-follower-item-001"
		for i := 1; i <= 4; i++ {
			id := fmt.Sprintf("local-follower-item-%03d", i)
			require.NoError(t, fQS.WithTable(func(qTbl *queueengine.Table) error {
				_, opErr := qTbl.Enqueue(ctx, stqueue.EnqueueReq{
					Pointer: localPtr,
					ItemID:  []byte(id),
					GroupID: localGID,
					AtMS:    clk.NowMS() + int64(i)*1000,
					Payload: []byte("local-follower-payload"),
				})
				return opErr
			}))
		}
		_, fDur, _, _ := fQS.WALState()
		require.NoError(t, fQS.FlushForSnapshot(ctx, fDur, 0))
		coldFilesBefore, err := coldFS.List()
		require.NoError(t, err)
		require.NotEmpty(t, coldFilesBefore)

		for _, foreignTag := range []string{
			"coldqueue-odirect+pebbleidx/v2",
			"coldqueue-odirect+pebbleidx/v99",
		} {
			legacyStore := &legacyTagQueueStore{
				shardStore: fQS,
				snap:       fQS,
				tag:        foreignTag,
			}
			fRep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				Kind:              ShardKindQueue,
				NodeID:            followerID,
				BootID:            "boot-" + followerID,
				SelfAddr:          fAddr,
				Clock:             clk,
				WALCoord:          fWC,
				Coordinator:       coord,
				Transport:         mt.Client(fAddr),
				Store:             legacyStore,
				CatchupChunkBytes: 16 << 10,
			})
			require.NoError(t, err)
			mt.Register(fAddr, fRep.HandleRPC)
			require.NoError(t, fRep.ApplyTable(ctx, tbl))

			catchupFS := sim.NewSimFS(sim.NewRand(96023))
			err = fRep.RunFullCatchup(ctx, pAddr, catchupFS)
			require.ErrorIs(t, err, ErrSnapshotEngineMismatch)
			require.Zero(t, legacyStore.wipeCalls.Load(), "follower advertising %s must reject v1 snapshot before WipeForInstall", foreignTag)
			fRep.Stop()
		}

		// Local cold files and items must remain untouched.
		coldFilesAfter, err := coldFS.List()
		require.NoError(t, err)
		require.Equal(t, coldFilesBefore, coldFilesAfter)
		require.False(t, fQS.NeedsCatchup())
		var got stqueue.StoredItem
		require.NoError(t, fQS.WithTable(func(qTbl *queueengine.Table) error {
			var gErr error
			got, gErr = qTbl.GetItem(ctx, stqueue.HashItemID([]byte(localItemID)))
			return gErr
		}))
		require.Equal(t, []byte(localItemID), got.ItemID)
	})

	t.Run("V1FollowerAcceptsExactTagAndRejectsUnknownOrMismatchedBackendBeforeWipe", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))
		coord, tbl, shardID, primaryID, followerID := prereqTwoNodeKVTable(t, clk)
		mt := NewMemTransport(clk)
		pAddr := primaryID + ":9000"
		fAddr := followerID + ":9000"

		// Primary advertises exact v1 tag.
		_, _, itemIDs := setupPrimaryWithItems(
			t, ctx, clk, coord, tbl, mt, shardID, primaryID, pAddr, 9611, true, queueengine.SnapshotEngineTagColdIndex,
		)

		fQS, _, fWC := openTestQueueShard(t, clk, shardID, 9612, true, func(cfg *QueueShardConfig) {
			cfg.MaxKHot = 2
			cfg.MinKHot = 1
			cfg.OverlayBytes = 2 << 20
		})
		require.Equal(t, queueengine.SnapshotEngineTagColdIndex, fQS.SnapshotEngineTag())
		require.True(t, fQS.AcceptsSnapshotEngineTag(queueengine.SnapshotEngineTagColdIndex))
		require.False(t, fQS.AcceptsSnapshotEngineTag("coldqueue-odirect+pebbleidx/v2"))
		require.False(t, fQS.AcceptsSnapshotEngineTag("coldqueue-odirect+pebbleidx/v99"))
		require.False(t, fQS.AcceptsSnapshotEngineTag(queueengine.SnapshotEngineTagODirectMemIdx))

		fRep, err := NewReplica(ReplicaConfig{
			ShardID:           shardID,
			NodeID:            followerID,
			BootID:            "boot-" + followerID,
			SelfAddr:          fAddr,
			Clock:             clk,
			WALCoord:          fWC,
			Coordinator:       coord,
			Transport:         mt.Client(fAddr),
			Store:             fQS,
			CatchupChunkBytes: 16 << 10,
		})
		require.NoError(t, err)
		t.Cleanup(fRep.Stop)
		mt.Register(fAddr, fRep.HandleRPC)
		require.NoError(t, fRep.ApplyTable(ctx, tbl))

		catchupFS := sim.NewSimFS(sim.NewRand(9613))
		require.NoError(t, fRep.RunFullCatchup(ctx, pAddr, catchupFS))
		require.False(t, fQS.NeedsCatchup())
		require.Equal(t, int64(len(itemIDs)), fQS.Table().Stats().BacklogSize)

		// Incompatible tags (unknown versions and mismatched memidx) are rejected BEFORE WipeForInstall.
		for idx, badPrimaryTag := range []string{
			"coldqueue-odirect+pebbleidx/v2",
			"coldqueue-odirect+pebbleidx/v99",
			queueengine.SnapshotEngineTagODirectMemIdx,
		} {
			clkBad := sim.NewSimClock(time.Unix(1_766_300_000+int64(idx)*1000, 0))
			cBad, tblBad, sidBad, pIDBad, fIDBad := prereqTwoNodeKVTable(t, clkBad)
			mtBad := NewMemTransport(clkBad)
			pAddrBad := pIDBad + ":9000"
			fAddrBad := fIDBad + ":9000"

			setupPrimaryWithItems(t, ctx, clkBad, cBad, tblBad, mtBad, sidBad, pIDBad, pAddrBad, uint64(9620+idx*2), true, badPrimaryTag)

			fQSBad, _, fWCBad := openTestQueueShard(t, clkBad, sidBad, uint64(9621+idx*2), true, nil)
			spyFollower := &tagOverrideQueueStore{QueueShard: fQSBad}
			fRepBad, err := NewReplica(ReplicaConfig{
				ShardID:           sidBad,
				Kind:              ShardKindQueue,
				NodeID:            fIDBad,
				BootID:            "boot-" + fIDBad,
				SelfAddr:          fAddrBad,
				Clock:             clkBad,
				WALCoord:          fWCBad,
				Coordinator:       cBad,
				Transport:         mtBad.Client(fAddrBad),
				Store:             spyFollower,
				CatchupChunkBytes: 16 << 10,
			})
			require.NoError(t, err)
			t.Cleanup(fRepBad.Stop)
			mtBad.Register(fAddrBad, fRepBad.HandleRPC)
			require.NoError(t, fRepBad.ApplyTable(ctx, tblBad))

			err = fRepBad.RunFullCatchup(ctx, pAddrBad, sim.NewSimFS(sim.NewRand(uint64(9630+idx))))
			require.ErrorIs(t, err, ErrSnapshotEngineMismatch, "expected mismatch for primary tag %q", badPrimaryTag)
			require.Zero(t, spyFollower.wipeCalls.Load(), "incompatible primary tag %q must be rejected before WipeForInstall", badPrimaryTag)
		}
	})
}

// TestQueueShard_FullCatchupV5EvictedReadyAndShallow verifies end-to-end
// cluster snapshot catchup installing a real v5 0x13 checkpoint containing
// evicted ready pointers across both ShallowFIFO and ODirect cold tiers.
func TestQueueShard_FullCatchupV5EvictedReadyAndShallow(t *testing.T) {
	for _, tc := range []struct {
		name         string
		usePebbleIdx bool
	}{
		{name: "PebbleColdIndex", usePebbleIdx: true},
		{name: "MemColdIndex", usePebbleIdx: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_400_000, 0))
			coord, tbl, shardID, primaryID, followerID := prereqTwoNodeKVTable(t, clk)
			mt := NewMemTransport(clk)

			zeroHotCfg := func(cfg *QueueShardConfig) {
				cfg.MaxKHot = 2
				cfg.MinKHot = 0
				cfg.AllowZeroMinKHot = true
				cfg.MaxHotDRAMBytes = 4 << 10
				cfg.OverlayBytes = 2 << 20
			}

			pQS, _, pWC := openTestQueueShard(t, clk, shardID, 9701, tc.usePebbleIdx, zeroHotCfg)
			fQS, _, fWC := openTestQueueShard(t, clk, shardID, 9702, tc.usePebbleIdx, zeroHotCfg)

			pAddr := primaryID + ":9000"
			fAddr := followerID + ":9000"

			pRep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				NodeID:            primaryID,
				BootID:            "boot-" + primaryID,
				SelfAddr:          pAddr,
				Clock:             clk,
				WALCoord:          pWC,
				Coordinator:       coord,
				Transport:         mt.Client(pAddr),
				Store:             pQS,
				CatchupChunkBytes: 16 << 10,
			})
			require.NoError(t, err)
			t.Cleanup(pRep.Stop)
			mt.Register(pAddr, pRep.HandleRPC)

			fRep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				NodeID:            followerID,
				BootID:            "boot-" + followerID,
				SelfAddr:          fAddr,
				Clock:             clk,
				WALCoord:          fWC,
				Coordinator:       coord,
				Transport:         mt.Client(fAddr),
				Store:             fQS,
				CatchupChunkBytes: 16 << 10,
			})
			require.NoError(t, err)
			t.Cleanup(fRep.Stop)
			mt.Register(fAddr, fRep.HandleRPC)

			require.NoError(t, fRep.ApplyTable(ctx, tbl))
			require.NoError(t, pRep.ApplyTable(ctx, tbl))
			pRep.OnReportAck(clk.MonoNow(), 30*time.Second, clk.NowMS())
			require.Equal(t, ModePrimary, pRep.Mode())

			now := clk.NowMS()
			gid := queueTestGroupID(7)

			// Populate both small (ShallowFIFO) pointers and a large (ODirect) pointer.
			pShallow1 := queueTestPtr(7, 70, 701)
			pShallow2 := queueTestPtr(7, 70, 702)
			pODirect := queueTestPtr(7, 71, 703)
			smallPayload := []byte("shallow-v5-payload")
			largePayload := make([]byte, 20<<10) // exceeds DefaultShallowColdMaxBytes (16 KiB)
			for i := range largePayload {
				largePayload[i] = byte((i % 251) + 1)
			}

			type enqSpec struct {
				ptr     stqueue.PointerKey
				id      string
				atMS    int64
				payload []byte
			}
			specs := []enqSpec{
				{ptr: pShallow1, id: "v5-shallow-1a", atMS: now - 300, payload: smallPayload},
				{ptr: pShallow1, id: "v5-shallow-1b", atMS: now - 250, payload: smallPayload},
				{ptr: pShallow2, id: "v5-shallow-2a", atMS: now - 200, payload: smallPayload},
				{ptr: pODirect, id: "v5-odirect-1a", atMS: now - 100, payload: largePayload},
			}
			for _, sp := range specs {
				require.NoError(t, pQS.WithTable(func(t *queueengine.Table) error {
					_, opErr := t.Enqueue(ctx, stqueue.EnqueueReq{
						Pointer: sp.ptr,
						ItemID:  []byte(sp.id),
						GroupID: gid,
						AtMS:    sp.atMS,
						Payload: sp.payload,
					})
					return opErr
				}))
			}

			// Flush a real v5 0x13 checkpoint on primary: MinKHot=0 spills all pointers
			// to cold (both ShallowFIFO and ODirect) and evicts all 3 ready pointers!
			_, pDur, _, _ := pQS.WALState()
			require.NoError(t, pQS.FlushForSnapshot(ctx, pDur, 0))
			pStats := pQS.Table().Stats()
			require.Equal(t, int64(len(specs)), pStats.BacklogSize)
			require.Equal(t, int64(0), pStats.HotItemCount)
			require.Equal(t, int64(len(specs)), pStats.ColdItemCount)
			require.Equal(t, int64(3), pStats.ReadyPointerCount)
			require.True(t, pQS.Table().HasEvictedReadyPointers())

			// Run full 2-family snapshot catchup onto follower.
			catchupFS := sim.NewSimFS(sim.NewRand(9703))
			require.NoError(t, fRep.RunFullCatchup(ctx, pAddr, catchupFS))
			require.False(t, fQS.NeedsCatchup())
			require.GreaterOrEqual(t, fQS.AppliedLSN(), pDur)

			fStats := fQS.Table().Stats()
			require.Equal(t, pStats.BacklogSize, fStats.BacklogSize)
			require.Equal(t, pStats.HotItemCount, fStats.HotItemCount)
			require.Equal(t, pStats.ColdItemCount, fStats.ColdItemCount)
			require.Equal(t, pStats.ReadyPointerCount, fStats.ReadyPointerCount)
			require.True(t, fQS.Table().HasEvictedReadyPointers())

			fReady, err := fQS.Table().ReadyPointersErr()
			require.NoError(t, err)
			require.Len(t, fReady, 3)

			// Verify every single item (shallow + ODirect) is readable via GetItem on follower.
			for _, sp := range specs {
				hash := stqueue.HashItemID([]byte(sp.id))
				var got stqueue.StoredItem
				require.NoError(t, fQS.WithTable(func(t *queueengine.Table) error {
					var gErr error
					got, gErr = t.GetItem(ctx, hash)
					return gErr
				}))
				require.Equal(t, sp.id, string(got.ItemID))
				require.Equal(t, sp.payload, got.Payload)
			}
		})
	}
}

func TestQueueShard_ThreeNodeBoundedAllColdFailover(t *testing.T) {
	tc := newQueueSimTestCluster(t, queueSimClusterOpts{
		numNodes:                         3,
		numQueueShards:                   1,
		rf:                               2,
		useMemColdIdx:                    false,
		readyHubMaxEntries:               32,
		readyHubMaxEntriesPerScope:       4,
		readyHubOverflowProbeInterval:    8,
		readyHubRotationDispatchInterval: 4,
		tableOpts: func(_ string, _ uint32) queueengine.TableOptions {
			return queueengine.TableOptions{
				MaxKHot:          2,
				MinKHot:          0,
				AllowZeroMinKHot: true,
				ArenaMaxBytes:    512 << 10,
				MaxHotDRAMBytes:  4 << 10,
			}
		},
	})

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 1)
	shardID := tbl.QueueShardIDs[0]
	sr, ok := tbl.Shard(shardID)
	require.True(t, ok)
	oldPrimary := sr.Primary
	var followerID string
	for _, peer := range sr.InSync {
		if peer != oldPrimary {
			followerID = peer
			break
		}
	}
	require.NotEmpty(t, followerID)

	// Start controller on a non-primary node so primary crash triggers clean failover.
	ctrlNode := followerID
	for _, nid := range tc.nodeOrder {
		if nid != oldPrimary && nid != followerID {
			ctrlNode = nid
			break
		}
	}
	tc.startControllerOn(ctrlNode)

	pNode := tc.nodes[oldPrimary]
	pQS := pNode.QueueShard(shardID)
	require.NotNil(t, pQS)
	require.Equal(t, 32, pQS.ReadyHub().MaxEntries())
	require.Equal(t, 4, pQS.ReadyHub().MaxEntriesPerScope())

	// Enqueue 64 distinct scopes (exceeding MaxEntries=32) on the primary.
	now := tc.clk.NowMS()
	gid := queueTestGroupID(99)
	const totalPtrs = 64
	for i := 0; i < totalPtrs; i++ {
		ptr := queueTestPtr(1, uint64(i+1), uint64(i+1))
		require.NoError(t, pQS.WithTable(func(qt *queueengine.Table) error {
			_, err := qt.Enqueue(tc.ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("cluster-cold-%d", i)),
				GroupID: gid,
				AtMS:    now - 500 + int64(i*2),
				Payload: []byte("cluster-bounded"),
			})
			return err
		}))
		require.LessOrEqual(t, pQS.ReadyHub().Len(), 32)
	}

	// Wait for follower to replicate and apply all 64 enqueues, then checkpoint/evict on both.
	_, targetDur, _, _ := pQS.WALState()
	fQS := tc.nodes[followerID].QueueShard(shardID)
	require.NotNil(t, fQS)
	tc.waitUntil(10*time.Second, "follower catches up to primary enqueue LSN", func() bool {
		return fQS.AppliedLSN() >= targetDur
	})

	require.NoError(t, pQS.FlushForSnapshot(tc.ctx, targetDur, 0))
	require.NoError(t, fQS.FlushForSnapshot(tc.ctx, targetDur, 0))
	require.True(t, fQS.Table().HasEvictedReadyPointers(), "follower should have evicted ready pointers after MinKHot=0 checkpoint")

	// Crash old primary and wait for follower to promote and complete bounded ReadyHub resync.
	tc.stopNode(oldPrimary)

	var newPrimary string
	tc.waitUntil(15*time.Second, "new primary promoted and bounded ReadyHub resynced", func() bool {
		curTbl := tc.coord.Table()
		curSR, exists := curTbl.Shard(shardID)
		if !exists || curSR.Primary == "" || curSR.Primary == oldPrimary || curSR.MinCommittedTerm < curSR.Term {
			return false
		}
		n := tc.nodes[curSR.Primary]
		if n == nil {
			return false
		}
		qs := n.QueueShard(shardID)
		rep := n.Replica(shardID)
		if qs == nil || rep == nil || !rep.IsOpen() || qs.IsFenced() || qs.ReadyHub().IsResyncing() {
			return false
		}
		newPrimary = curSR.Primary
		return true
	})

	npNode := tc.nodes[newPrimary]
	npQS := npNode.QueueShard(shardID)
	require.Equal(t, 32, npQS.ReadyHub().MaxEntries())
	require.Equal(t, 4, npQS.ReadyHub().MaxEntriesPerScope())
	require.LessOrEqual(t, npQS.ReadyHub().Len(), 32)
	require.True(t, npQS.ReadyHub().IsOverflowed())
	require.NoError(t, npQS.ReadyHub().VerifyInvariants())

	// Public ReadyPointersErr on new primary MUST remain 100% complete (all 64 pointers).
	allReady, err := npQS.Table().ReadyPointersErr()
	require.NoError(t, err)
	require.Len(t, allReady, totalPtrs)

	// Drain 100% of all 64 pointers via RunClaimWork while ReadyHub stays <= 32 throughout!
	claimDeps := queueengine.ClaimWorkDeps{
		Clock:             tc.clk,
		Hub:               npQS.ReadyHub(),
		WithTable:         npQS.WithTable,
		FenceCh:           npQS.FenceCh(),
		CheckPrimaryWrite: npNode.Replica(shardID).CheckPrimaryWrite,
	}
	claimed := make(map[string]bool, totalPtrs)
	for len(claimed) < totalPtrs {
		require.LessOrEqual(t, npQS.ReadyHub().Len(), 32)
		resp, cErr := queueengine.RunClaimWork(tc.ctx, claimDeps, stqueue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{42},
		})
		require.NoError(t, cErr)
		require.Len(t, resp.Items, 1, "draining stalled on new primary at %d/%d", len(claimed), totalPtrs)
		claimed[string(resp.Items[0].ItemID)] = true
		require.NoError(t, npQS.WithTable(func(qt *queueengine.Table) error {
			return qt.AckLease(tc.ctx, stqueue.AckLeaseReq{
				ItemIDHash: resp.Items[0].ItemIDHash,
				LeaseToken: resp.Items[0].LeaseToken,
			})
		}))
	}
	require.Len(t, claimed, totalPtrs)
	require.NoError(t, npQS.ReadyHub().VerifyInvariants())
}

// TestQueueShardFenceFiresOnFencedAndClearsReadyHubAndReplayCache verifies B8:
// calling Fence() (including via the underlying shard.Runtime lifecycle path)
// fires LifecycleObserver.OnFenced, clears ReadyHub entries, priority resolver,
// and resync state, wakes parked ReadyHub waiters, and clears
// ClaimWorkReplayCache.
func TestQueueShardFenceFiresOnFencedAndClearsReadyHubAndReplayCache(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	qs, _, _ := openTestQueueShard(t, clk, 48, 9480, false, func(cfg *QueueShardConfig) {
		cfg.StartFenced = true
		cfg.CommitTracking = false
	})

	qs.Unfence(2)
	queueWaitUntil(t, 5*time.Second, nil, func() bool {
		return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	}, "initial primary ReadyHub resync")

	ptrBound, scopeBound := qs.ReadyHub().HasPriorityResolvers()
	require.True(t, ptrBound, "pointer priority resolver must be bound before Fence")
	require.True(t, scopeBound, "scope priority resolver must be bound before Fence")

	ptr := queueTestPtr(48, 1, 1)
	gid := queueTestGroupID(48)
	now := clk.NowMS()

	// Seed a custom priority resolver and enqueue an item 500ms in the future
	// (within the ReadyHub horizon so Len > 0, yet not due at now so
	// WaitForReady(lookahead=0) parks cleanly until OnFenced -> WakeAll()).
	qs.ReadyHub().SetPriorityResolver(func(stqueue.PointerKey) uint16 { return 42 })
	require.Equal(t, uint16(42), qs.ReadyHub().EffectivePriority(ptr))

	require.NoError(t, qs.WithTable(func(tbl *queueengine.Table) error {
		_, err := tbl.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("b8-job-1"),
			GroupID: gid,
			AtMS:    now + 500,
			Payload: []byte("b8-payload"),
		})
		return err
	}))
	require.Greater(t, qs.ReadyHub().Len(), 0, "ReadyHub must contain enqueued pointer before Fence")
	require.True(t, qs.ReadyHub().HasDueWork(now+500, 0))

	// Populate ClaimWorkReplayCache as well.
	nonce := queueengine.ClaimWorkNonceKey{OwnerID: [16]byte{48}, Seq: 1}
	qs.ClaimWorkReplay().Record(nonce, stqueue.ClaimWorkResp{
		Items: []stqueue.ClaimedItem{{ItemID: []byte("b8-job-1")}},
	}, now+60_000, now)
	require.Equal(t, 1, qs.ClaimWorkReplay().Len())

	// Park a waiter (no work is due at now with lookahead=0) so OnFenced ->
	// hub.WakeAll() wakes it.
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- qs.ReadyHub().WaitForReady(ctx, 0, now+30_000, 5*time.Second)
	}()
	queueWaitUntil(t, 2*time.Second, nil, func() bool {
		return qs.ReadyHub().WaiterCount() > 0
	}, "waiter parked on ReadyHub")

	// Invoke Fence via the underlying queueengine.Shard (which calls
	// shard.Runtime.Fence -> QueueShard.OnFenced) so the test proves OnFenced
	// itself clears ReadyHub AND ClaimWorkReplayCache (not merely a pre-call in
	// QueueShard.Fence).
	_, _, _, err := qs.Shard().Fence()
	require.NoError(t, err)
	require.True(t, qs.IsFenced())

	// Parked waiter must wake up promptly via OnFenced -> hub.WakeAll().
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ReadyHub waiter did not wake on Fence -> OnFenced")
	}

	require.Zero(t, qs.ReadyHub().Len(), "OnFenced must clear ReadyHub entries")
	require.False(t, qs.ReadyHub().HasDueWork(now+500, 0), "OnFenced must clear ReadyHub work")
	require.False(t, qs.ReadyHub().IsResyncing(), "OnFenced must clear ReadyHub resyncing flag")
	require.NotEqual(t, uint16(42), qs.ReadyHub().EffectivePriority(ptr), "OnFenced must clear ReadyHub priority resolver")
	ptrBound, scopeBound = qs.ReadyHub().HasPriorityResolvers()
	require.False(t, ptrBound, "OnFenced must clear pointer priority resolver")
	require.False(t, scopeBound, "OnFenced must clear scope priority resolver")
	require.Zero(t, qs.ClaimWorkReplay().Len(), "OnFenced must clear ClaimWorkReplayCache")
	_, found := qs.ClaimWorkReplay().Lookup(nonce, now)
	require.False(t, found)

	// Re-verify through QueueShard.Fence() directly as well.
	qs.Unfence(3)
	queueWaitUntil(t, 5*time.Second, nil, func() bool {
		return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	}, "second primary ReadyHub resync")
	ptrBound, scopeBound = qs.ReadyHub().HasPriorityResolvers()
	require.True(t, ptrBound, "pointer priority resolver must be re-bound after promotion resync")
	require.True(t, scopeBound, "scope priority resolver must be re-bound after promotion resync")
	require.Greater(t, qs.ReadyHub().Len(), 0, "resync on promotion must repopulate ReadyHub")
	qs.ClaimWorkReplay().Record(nonce, stqueue.ClaimWorkResp{
		Items: []stqueue.ClaimedItem{{ItemID: []byte("b8-job-1")}},
	}, now+60_000, now)
	require.Equal(t, 1, qs.ClaimWorkReplay().Len())

	_, _, _, err = qs.Fence()
	require.NoError(t, err)
	require.Zero(t, qs.ReadyHub().Len(), "QueueShard.Fence must clear ReadyHub")
	require.Zero(t, qs.ClaimWorkReplay().Len(), "QueueShard.Fence must clear ClaimWorkReplayCache")
	ptrBound, scopeBound = qs.ReadyHub().HasPriorityResolvers()
	require.False(t, ptrBound, "QueueShard.Fence must clear pointer priority resolver")
	require.False(t, scopeBound, "QueueShard.Fence must clear scope priority resolver")

	// Re-bind via Unfence and verify Close() clears both priority resolvers.
	qs.Unfence(4)
	queueWaitUntil(t, 5*time.Second, nil, func() bool {
		return !qs.IsFenced() && !qs.ReadyHub().IsResyncing()
	}, "third primary ReadyHub resync")
	ptrBound, scopeBound = qs.ReadyHub().HasPriorityResolvers()
	require.True(t, ptrBound)
	require.True(t, scopeBound)

	require.NoError(t, qs.Close())
	ptrBound, scopeBound = qs.ReadyHub().HasPriorityResolvers()
	require.False(t, ptrBound, "Close must clear pointer priority resolver")
	require.False(t, scopeBound, "Close must clear scope priority resolver")
}

func TestOpenQueueShardIncompleteInstallStaysFenced(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	qs, _, _ := openTestQueueShard(t, clk, 50, 9500, false, func(cfg *QueueShardConfig) {
		cfg.StartFenced = false
		require.NoError(t, cfg.ColdStore.WriteInstallMarker())
	})
	require.True(t, qs.NeedsCatchup())
	require.True(t, qs.IsFenced())
	ptrBound, scopeBound := qs.ReadyHub().HasPriorityResolvers()
	require.False(t, ptrBound)
	require.False(t, scopeBound)
}

func TestOpenQueueShardUnfencedBindsBothPriorityResolvers(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_766_500_000, 0))
	qs, _, _ := openTestQueueShard(t, clk, 49, 9490, false, func(cfg *QueueShardConfig) {
		cfg.StartFenced = false
		cfg.CommitTracking = false
	})
	ptrBound, scopeBound := qs.ReadyHub().HasPriorityResolvers()
	require.True(t, ptrBound, "unfenced OpenQueueShard must bind pointer priority resolver immediately")
	require.True(t, scopeBound, "unfenced OpenQueueShard must bind scope priority resolver immediately")
}

package cluster

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func TestNodeDirtySetPeriodicPassesSkipIdleShards(t *testing.T) {
	ctx := context.Background()
	const (
		numKV    = 64
		numQueue = 64
	)

	h := newScaleNode(t, scaleNodeConfig{
		numKV:    numKV,
		numQueue: numQueue,
		seed:     7701,
	})
	defer h.close()

	node := h.node
	clk := h.clk

	kvIDs := make([]uint32, 0, numKV)
	queueIDs := make([]uint32, 0, numQueue)
	node.mu.RLock()
	for sid, ms := range node.replicas {
		switch {
		case ms.kvGroup != nil:
			kvIDs = append(kvIDs, sid)
		case ms.queueGroup != nil:
			queueIDs = append(queueIDs, sid)
		}
	}
	node.mu.RUnlock()
	require.Len(t, kvIDs, numKV)
	require.Len(t, queueIDs, numQueue)

	cursors := make(map[uint32][]byte)
	initialized := make(map[uint32]bool)

	// Drain initial boot/unfence dirty marks until all background appliers and
	// per-pass dirty sets are completely idle. Use a synchronous loop (not
	// require.Eventually's background goroutine) so any failure surfaces the
	// real timeout diagnostic rather than racing with defer h.close() and
	// masking the error with "context canceled".
	drainIdle := func(timeout time.Duration, label string) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		iters := 0
		for {
			iters++
			require.NoError(t, node.PersistKVCommitsNow())
			_, err := node.ReclaimSharedWAL()
			require.NoError(t, err)
			node.sweepMountedKVShards(ctx, cursors, initialized)
			node.runQueueLeaderPass(ctx)
			node.runQueueMaintPass(ctx)

			var pendingKVReclaim, pendingKVApply, pendingQReclaim, pendingQApply []uint32
			for _, sid := range kvIDs {
				if node.KVShard(sid).HasPendingReclaim() {
					pendingKVReclaim = append(pendingKVReclaim, sid)
				}
				if node.KVShard(sid).HasPendingApply() {
					pendingKVApply = append(pendingKVApply, sid)
				}
			}
			for _, sid := range queueIDs {
				if node.QueueGroup(sid).HasPendingReclaim() {
					pendingQReclaim = append(pendingQReclaim, sid)
				}
				if node.QueueGroup(sid).HasPendingApply() {
					pendingQApply = append(pendingQApply, sid)
				}
			}
			if len(pendingKVReclaim) == 0 && len(pendingKVApply) == 0 &&
				len(pendingQReclaim) == 0 && len(pendingQApply) == 0 &&
				node.runtimeDirty.Len() == 0 &&
				node.commitDirty.Len() == 0 &&
				node.reclaimDirty.Len() == 0 &&
				node.sweepDirty.Len() == 0 &&
				node.queueLeaderDirty.Len() == 0 &&
				node.queueMaintDirty.Len() == 0 {
				return
			}
			if time.Now().After(deadline) {
				cIDs := node.commitDirty.TakeDirty(nil)
				rIDs := node.reclaimDirty.TakeDirty(nil)
				var sample string
				if len(cIDs) > 0 {
					sid := cIDs[0]
					w := node.walCoord.WAL()
					if kvs := node.KVShard(sid); kvs != nil {
						sample = fmt.Sprintf("kv(%d) wm=%+v unpers=%v walC=%d walP=%d pendA=%v pendR=%v",
							sid, kvs.Watermarks(), kvs.HasUnpersistedCommit(), w.CommittedLSN(sid), w.PersistedCommittedLSN(sid), kvs.HasPendingApply(), kvs.HasPendingReclaim())
					} else if qg := node.QueueGroup(sid); qg != nil {
						sample = fmt.Sprintf("q(%d) wm=%+v unpers=%v walC=%d walP=%d pendA=%v pendR=%v",
							sid, qg.Watermarks(), qg.HasUnpersistedCommit(), w.CommittedLSN(sid), w.PersistedCommittedLSN(sid), qg.HasPendingApply(), qg.HasPendingReclaim())
					}
				}
				t.Fatalf("%s timed out after %v (%d iters): pendingKVReclaim=%v pendingKVApply=%v pendingQReclaim=%v pendingQApply=%v dirty={rt:%d commit:%d reclaim:%d sweep:%d qLeader:%d qMaint:%d} sample=%s",
					label, timeout, iters,
					pendingKVReclaim, pendingKVApply, pendingQReclaim, pendingQApply,
					node.runtimeDirty.Len(), len(cIDs), len(rIDs),
					node.sweepDirty.Len(), node.queueLeaderDirty.Len(), node.queueMaintDirty.Len(), sample)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	drainIdle(30*time.Second, "initial boot drain")

	// Reset visit counters and verify an idle tick visits ZERO shards across all 5 passes!
	node.persistVisitedShards.Store(0)
	node.reclaimVisitedShards.Store(0)
	node.kvSweepVisitedShards.Store(0)
	node.queueLeaderVisitedShards.Store(0)
	node.queueMaintVisitedShards.Store(0)

	require.NoError(t, node.PersistKVCommitsNow())
	_, err := node.ReclaimSharedWAL()
	require.NoError(t, err)
	node.sweepMountedKVShards(ctx, cursors, initialized)
	node.runQueueLeaderPass(ctx)
	node.runQueueMaintPass(ctx)

	require.Zero(t, node.persistVisitedShards.Load(), "idle PersistKVCommitsNow must visit 0 shards")
	require.Zero(t, node.reclaimVisitedShards.Load(), "idle ReclaimSharedWAL must visit 0 shards")
	require.Zero(t, node.kvSweepVisitedShards.Load(), "idle kvSweepLoop pass must visit 0 shards")
	require.Zero(t, node.queueLeaderVisitedShards.Load(), "idle runQueueLeaderPass must visit 0 shards")
	require.Zero(t, node.queueMaintVisitedShards.Load(), "idle runQueueMaintPass must visit 0 shards")

	// Mutate ONLY 2 KV shards and 2 Queue shards out of 128 total shards (~3% active).
	activeKV := kvIDs[:2]
	activeQueue := queueIDs[:2]
	nowMS := clk.NowMS()

	for i, sid := range activeKV {
		var tenant [32]byte
		binary.BigEndian.PutUint64(tenant[:8], uint64(sid))
		k, err := kvstore.NewKey(tenant, kvstore.KindValue, "dirty", fmt.Sprintf("k-%d", i))
		require.NoError(t, err)
		_, err = node.KVShard(sid).Table().Set(ctx, kvstore.SetReq{
			Key:   k,
			Value: []byte("hello-dirty"),
			TTL:   time.Second,
		})
		require.NoError(t, err)
	}
	for i, sid := range activeQueue {
		qg := node.QueueGroup(sid)
		pid, ep := queueGroupPrimaryPart(t, qg)
		var scope stqueue.ScopePath
		scope.L1[0] = 1
		binary.BigEndian.PutUint64(scope.L4[:8], uint64(sid))
		ptr := stqueue.PointerKey{
			Scope:    scope,
			BucketID: uint64(sid),
			KeyHash:  uint64(sid),
		}
		var gid [16]byte
		binary.BigEndian.PutUint64(gid[8:], uint64(i+1))
		_, err := qg.Enqueue(ctx, pid, ep, stqueue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("item-%d", i)),
			AtMS:    nowMS + 120_000, // far future -> direct cold write
			Payload: []byte("payload"),
		})
		require.NoError(t, err)
	}

	// 1. PersistKVCommitsNow visits ONLY the 4 dirty shards (not the 124 idle shards).
	require.NoError(t, node.PersistKVCommitsNow())
	require.Equal(t, uint64(4), node.persistVisitedShards.Load(), "PersistKVCommitsNow must visit only the 4 dirty shards")

	// Wait for background appliers on the 2 KV shards to finish applying.
	applyDeadline := time.Now().Add(15 * time.Second)
	for node.KVShard(activeKV[0]).HasPendingApply() || node.KVShard(activeKV[1]).HasPendingApply() {
		if time.Now().After(applyDeadline) {
			t.Fatalf("timed out waiting for active KV shards %v to finish applying", activeKV)
		}
		time.Sleep(time.Millisecond)
	}

	// 2. ReclaimSharedWAL visits ONLY the 4 dirty shards (not the 124 idle shards).
	_, err = node.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Equal(t, uint64(4), node.reclaimVisitedShards.Load(), "ReclaimSharedWAL must visit only the 4 dirty shards")

	// After reclaim completes on those 4 shards (with no pending work), a second
	// ReclaimSharedWAL visits 0 shards!
	reclaimDeadline := time.Now().Add(15 * time.Second)
	for {
		_, rErr := node.ReclaimSharedWAL()
		require.NoError(t, rErr)
		pending := false
		for _, sid := range activeKV {
			if node.KVShard(sid).HasPendingReclaim() {
				pending = true
				break
			}
		}
		if !pending {
			for _, sid := range activeQueue {
				if node.QueueGroup(sid).HasPendingReclaim() {
					pending = true
					break
				}
			}
		}
		if !pending && node.runtimeDirty.Len() == 0 && node.reclaimDirty.Len() == 0 {
			break
		}
		if time.Now().After(reclaimDeadline) {
			t.Fatalf("timed out waiting for active shards to drain reclaim: pending=%v rtDirty=%d reclaimDirty=%d",
				pending, node.runtimeDirty.Len(), node.reclaimDirty.Len())
		}
		time.Sleep(5 * time.Millisecond)
	}
	node.reclaimVisitedShards.Store(0)
	_, err = node.ReclaimSharedWAL()
	require.NoError(t, err)
	require.Zero(t, node.reclaimVisitedShards.Load(), "subsequent ReclaimSharedWAL after clean flush must visit 0 shards")

	// 3. Advance clock past KV TTL and Queue cold schedule:
	//    - sweepMountedKVShards visits ONLY the 2 active KV shards and expires both keys!
	//    - runQueueLeaderPass visits ONLY the 2 active Queue shards and promotes both pointers into ReadyHub!
	//    - runQueueMaintPass visits ONLY the 2 active Queue shards!
	clk.Advance(125 * time.Second)
	beforeDeleted := node.kvMetrics.sweepKeysDeleted.Load()
	// Two passes cover a random initial sweep cursor wrap-around; only the 2
	// active KV shards are visited on each pass (4 total visits, never any idle shard).
	node.sweepMountedKVShards(ctx, cursors, initialized)
	node.sweepMountedKVShards(ctx, cursors, initialized)
	require.Equal(t, uint64(4), node.kvSweepVisitedShards.Load(), "two kvSweepLoop passes must visit only the 2 active KV shards each time")
	require.Equal(t, beforeDeleted+2, node.kvMetrics.sweepKeysDeleted.Load(), "kvSweepLoop must expire both TTL keys")

	node.runQueueLeaderPass(ctx)
	require.Equal(t, uint64(2), node.queueLeaderVisitedShards.Load(), "runQueueLeaderPass must visit only the 2 active Queue shards")
	for _, sid := range activeQueue {
		require.True(t, node.QueueGroup(sid).ReadyHub().HasDueWork(clk.NowMS(), 0), "active queue group %d must promote due cold pointer into ReadyHub", sid)
	}

	node.runQueueMaintPass(ctx)
	require.Equal(t, uint64(2), node.queueMaintVisitedShards.Load(), "runQueueMaintPass must visit only the 2 active Queue shards")
}

// transient lease lapse (replica.open = false -> true)
// across periodic ticks must NEVER starve KV TTL expiry or Queue L0 promotion,
// and OnPrimaryOpen + snapshot unpin / ReclaimWAL advancement must re-mark
// dirty sets so deferred work always runs once the primary re-opens.
func TestNodeDirtySetSurvivesTransientLeaseLapseAndReopen(t *testing.T) {
	ctx := context.Background()

	h := newScaleNode(t, scaleNodeConfig{
		numKV:    4,
		numQueue: 4,
		seed:     7702,
	})
	defer h.close()

	node := h.node
	clk := h.clk

	var kvSID, qSID uint32
	node.mu.RLock()
	for sid, ms := range node.replicas {
		if ms.kvGroup != nil && kvSID == 0 {
			kvSID = sid
		}
		if ms.queueGroup != nil && qSID == 0 {
			qSID = sid
		}
	}
	node.mu.RUnlock()
	require.NotZero(t, kvSID)
	require.NotZero(t, qSID)

	cursors := make(map[uint32][]byte)
	initialized := make(map[uint32]bool)

	// Drain initial boot dirty marks.
	require.Eventually(t, func() bool {
		require.NoError(t, node.PersistKVCommitsNow())
		_, err := node.ReclaimSharedWAL()
		require.NoError(t, err)
		node.sweepMountedKVShards(ctx, cursors, initialized)
		node.runQueueLeaderPass(ctx)
		node.runQueueMaintPass(ctx)
		return node.runtimeDirty.Len() == 0 &&
			node.sweepDirty.Len() == 0 &&
			node.queueLeaderDirty.Len() == 0 &&
			node.queueMaintDirty.Len() == 0
	}, 5*time.Second, 5*time.Millisecond)

	// Write a 1s-TTL KV key and a future Queue L0 item (+10s).
	var tenant [32]byte
	binary.BigEndian.PutUint64(tenant[:8], uint64(kvSID))
	k, err := kvstore.NewKey(tenant, kvstore.KindValue, "lapse", "ttl-key")
	require.NoError(t, err)
	_, err = node.KVShard(kvSID).Table().Set(ctx, kvstore.SetReq{
		Key:   k,
		Value: []byte("will-expire"),
		TTL:   time.Second,
	})
	require.NoError(t, err)

	nowMS := clk.NowMS()
	qg := node.QueueGroup(qSID)
	qPID, qEpoch := queueGroupPrimaryPart(t, qg)
	var scope stqueue.ScopePath
	scope.L1[0] = 1
	binary.BigEndian.PutUint64(scope.L4[:8], uint64(qSID))
	ptr := stqueue.PointerKey{
		Scope:    scope,
		BucketID: uint64(qSID),
		KeyHash:  uint64(qSID),
	}
	var gid [16]byte
	binary.BigEndian.PutUint64(gid[8:], 99)
	_, err = qg.Enqueue(ctx, qPID, qEpoch, stqueue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("lapse-cold-item"),
		AtMS:    nowMS + 120_000, // direct-to-cold (> DefaultDirectColdLeadMS)
		Payload: []byte("payload"),
	})
	require.NoError(t, err)

	require.NoError(t, node.PersistKVCommitsNow())
	require.Eventually(t, func() bool {
		return !node.KVShard(kvSID).HasPendingApply() && !qg.HasPendingApply()
	}, 5*time.Second, time.Millisecond)

	// Remove ptr from ReadyHub so discovery after the clock advances relies on
	// runQueueLeaderPass -> PromoteDueColdPointers.
	qg.ReadyHub().OnPointerEmpty(ptr)
	require.False(t, qg.ReadyHub().HasDueWork(clk.NowMS(), 0))

	node.mu.RLock()
	kvRep := node.replicas[kvSID].replica
	qRep := node.replicas[qSID].replica
	node.mu.RUnlock()

	// Simulate transient lease lapse (replica.open = false) while periodic ticks run!
	kvRep.open.Store(false)
	qRep.open.Store(false)

	clk.Advance(125 * time.Second)
	beforeDeleted := node.kvMetrics.sweepKeysDeleted.Load()

	// Run multiple ticks while closed: passes must skip execution yet keep both
	// shards dirty (zero starvation).
	for range 3 {
		node.sweepMountedKVShards(ctx, cursors, initialized)
		node.runQueueLeaderPass(ctx)
	}
	require.Equal(t, beforeDeleted, node.kvMetrics.sweepKeysDeleted.Load(), "closed KV primary must not sweep")
	require.False(t, qg.ReadyHub().HasDueWork(clk.NowMS(), 0), "closed Queue primary must not promote cold pointer")

	// Assert BEFORE clearing that closed-primary ticks kept BOTH shards dirty
	// (so dropping the re-mark in node_kv.go or node_queue.go fails this test!).
	keptSweep := node.sweepDirty.TakeDirty(nil)
	keptLeader := node.queueLeaderDirty.TakeDirty(nil)
	require.Contains(t, keptSweep, kvSID, "closed KV primary with sweepable data must remain in sweepDirty across ticks")
	require.Contains(t, keptLeader, qSID, "closed Queue primary with leader work must remain in queueLeaderDirty across ticks")

	// Also verify OnPrimaryOpen re-marks even if dirty sets were cleared while closed.
	monoNow := clk.MonoNow()
	kvRep.OnReportAckTagged(kvRep.CurrentTerm(), 0, monoNow, 10*time.Second, clk.NowMS())
	qRep.OnReportAckTagged(qRep.CurrentTerm(), 0, monoNow, 10*time.Second, clk.NowMS())
	require.True(t, kvRep.IsOpen())
	require.True(t, qRep.IsOpen())

	// Periodic ticks after lease renewal MUST expire the KV TTL key and promote
	// the Queue cold item without any new client write!
	node.sweepMountedKVShards(ctx, cursors, initialized)
	node.sweepMountedKVShards(ctx, cursors, initialized)
	require.Equal(t, beforeDeleted+1, node.kvMetrics.sweepKeysDeleted.Load(), "KV TTL key must expire after transient lease lapse")

	node.runQueueLeaderPass(ctx)
	require.NoError(t, node.PersistKVCommitsNow())
	require.Eventually(t, func() bool {
		return !qg.HasPendingApply()
	}, 2*time.Second, time.Millisecond)
	require.True(t, qg.ReadyHub().HasDueWork(clk.NowMS(), 0), "Queue cold pointer must promote after transient lease lapse")

	// verify snapshot pin unpin marks runtimeDirty -> fans out to queueMaintDirty.
	node.runtimeDirty.TakeDirty(nil)
	node.queueMaintDirty.TakeDirty(nil)
	unpin := qg.Runtime().PinWAL(1)
	unpin()
	node.fanoutRuntimeDirty()
	maintIDs := node.queueMaintDirty.TakeDirty(nil)
	require.Contains(t, maintIDs, qSID, "snapshot unpin must mark queueMaintDirty via runtimeDirty")
}

// runQueueLeaderPass must re-mark queueLeaderDirty when
// a shard still has future (not-yet-due) leader work so a subsequent tick after
// the clock advances promotes the item even with zero new client writes.
func TestNodeQueueLeaderPassRemarkPromotesFutureDueItem(t *testing.T) {
	ctx := context.Background()
	h := newScaleNode(t, scaleNodeConfig{
		numKV:    0,
		numQueue: 2,
		seed:     7703,
	})
	defer h.close()

	node := h.node
	clk := h.clk

	var qSID uint32
	node.mu.RLock()
	for sid, ms := range node.replicas {
		if ms.queueGroup != nil {
			qSID = sid
			break
		}
	}
	node.mu.RUnlock()
	require.NotZero(t, qSID)

	// Drain initial boot dirty marks.
	require.Eventually(t, func() bool {
		require.NoError(t, node.PersistKVCommitsNow())
		_, err := node.ReclaimSharedWAL()
		require.NoError(t, err)
		node.runQueueLeaderPass(ctx)
		node.runQueueMaintPass(ctx)
		return node.runtimeDirty.Len() == 0 && node.queueLeaderDirty.Len() == 0
	}, 5*time.Second, 5*time.Millisecond)

	// Enqueue one future cold item due at nowMS + 120s.
	nowMS := clk.NowMS()
	qg := node.QueueGroup(qSID)
	qPID, qEpoch := queueGroupPrimaryPart(t, qg)
	var scope stqueue.ScopePath
	scope.L1[0] = 1
	binary.BigEndian.PutUint64(scope.L4[:8], uint64(qSID))
	ptr := stqueue.PointerKey{
		Scope:    scope,
		BucketID: uint64(qSID),
		KeyHash:  uint64(qSID),
	}
	var gid [16]byte
	binary.BigEndian.PutUint64(gid[8:], 77)
	_, err := qg.Enqueue(ctx, qPID, qEpoch, stqueue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("future-cold-item"),
		AtMS:    nowMS + 120_000,
		Payload: []byte("payload"),
	})
	require.NoError(t, err)
	require.NoError(t, node.PersistKVCommitsNow())
	require.Eventually(t, func() bool {
		return !qg.HasPendingApply()
	}, 5*time.Second, time.Millisecond)

	// Tick 1 BEFORE the item is due: runQueueLeaderPass consumes queueLeaderDirty,
	// finds nothing due yet, and MUST re-mark qSID because ColdCount == 1.
	clk.Advance(time.Second)
	node.runQueueLeaderPass(ctx)
	require.False(t, qg.ReadyHub().HasDueWork(clk.NowMS(), 0), "item must not promote early")

	// Tick 2 AFTER the item becomes due, with ZERO new writes: must visit qSID
	// (thanks to the end-of-pass re-mark) and promote the due cold pointer!
	node.queueLeaderVisitedShards.Store(0)
	clk.Advance(125 * time.Second)
	node.runQueueLeaderPass(ctx)
	require.Equal(t, uint64(1), node.queueLeaderVisitedShards.Load(), "tick 2 must revisit shard re-marked by tick 1")
	require.True(t, qg.ReadyHub().HasDueWork(clk.NowMS(), 0), "future due cold item must promote on tick 2 without new writes")
}

// TestNodeBufferedCommitDoesNotLosePersistenceWakeup verifies that when a
// buffered RF>=2 primary KV shard advances C via quorum BEFORE its local WAL
// fsync catches up (C > D), a persistence pass firing while D < C keeps the
// shard in commitDirty so that once WAL durability catches up (D == C), the
// next pass records C in WAL, persists wal.ckpt, and applies the record even
// when the shard receives no further writes.
func TestNodeBufferedCommitDoesNotLosePersistenceWakeup(t *testing.T) {
	ctx := context.Background()
	h := newScaleNode(t, scaleNodeConfig{
		numKV: 1,
		seed:  7705,
	})
	defer h.close()

	node := h.node
	var sid uint32
	node.mu.RLock()
	for id, ms := range node.replicas {
		if ms.kvGroup != nil {
			sid = id
			break
		}
	}
	node.mu.RUnlock()
	require.NotZero(t, sid)
	kvs := node.KVShard(sid)
	require.NotNil(t, kvs)

	// Drain initial boot/unfence state until completely clean.
	require.Eventually(t, func() bool {
		require.NoError(t, node.PersistKVCommitsNow())
		return !kvs.HasPendingApply() && node.commitDirty.Len() == 0 && node.runtimeDirty.Len() == 0
	}, 5*time.Second, 5*time.Millisecond)

	// Enable buffered WAL (WALDelay > 0, !IsAutoSync) with a mock ReplicationHook
	// so isBufferedPrimaryWAL() == true and Stage uses forceSync=false.
	w := node.walCoord.WAL()
	require.NotNil(t, w)
	w.SetWALDelay(50 * time.Millisecond)
	node.walCoord.SetShardAutoSync(sid, false)
	defer func() {
		w.SetWALDelay(0)
		node.walCoord.SetShardAutoSync(sid, true)
	}()

	kvs.SetReplicationHook(&bufferedQuorumMockHook{
		onCommit: func(lsn uint64) {
			kvs.SetCommittedLSN(lsn)
		},
	})
	defer kvs.SetReplicationHook(nil)

	baseLSN := kvs.CommittedLSN()
	k := kvTestKey(t, kvstore.KindValue, "buffered-wakeup", "k1")
	_, err := kvs.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v1")})
	require.NoError(t, err)

	targetLSN := baseLSN + 1
	require.Equal(t, targetLSN, kvs.CommittedLSN(), "quorum commit must advance C to %d", targetLSN)
	require.Less(t, kvs.DurableLSN(), targetLSN, "local WAL must still be buffered (D < C)")
	require.Less(t, w.PersistedCommittedLSN(sid), targetLSN, "wal.ckpt must not persist above D")

	// Simulate kvCommitPersistLoop running BEFORE the local WAL flush catches up.
	// The shard must stay dirty in commitDirty because C > P even though WAL's
	// capped CommittedLSN equals PersistedCommittedLSN.
	require.NoError(t, node.PersistKVCommitsNow())
	require.Less(t, kvs.DurableLSN(), targetLSN, "WAL still buffered after pre-flush pass")

	// Now let local WAL durability catch up with NO further writes on the shard.
	require.NoError(t, w.Flush())
	require.Equal(t, targetLSN, kvs.DurableLSN())

	// Next persistence pass MUST visit the shard, push C into WAL, persist
	// wal.ckpt (P == targetLSN), and wake apply so EngineAppliedLSN catches up.
	node.persistVisitedShards.Store(0)
	require.NoError(t, node.PersistKVCommitsNow())
	require.GreaterOrEqual(t, node.persistVisitedShards.Load(), uint64(1), "buffered shard must remain in commitDirty until P catches up to C")
	require.Equal(t, targetLSN, w.PersistedCommittedLSN(sid), "PersistKVCommitsNow must persist C once WAL catches up")

	require.Eventually(t, func() bool {
		return kvs.EngineAppliedLSN() >= targetLSN
	}, 2*time.Second, 5*time.Millisecond, "KV engine must apply buffered committed write without any additional writes")

	// Once caught up and drained, an idle pass visits 0 shards again.
	require.Eventually(t, func() bool {
		require.NoError(t, node.PersistKVCommitsNow())
		return node.commitDirty.Len() == 0 && node.runtimeDirty.Len() == 0
	}, 2*time.Second, 5*time.Millisecond)
	node.persistVisitedShards.Store(0)
	require.NoError(t, node.PersistKVCommitsNow())
	require.Zero(t, node.persistVisitedShards.Load(), "clean shard must visit 0 shards on idle pass")
}

type bufferedQuorumMockHook struct {
	onCommit func(lsn uint64)
}

func (h *bufferedQuorumMockHook) OnMutation(_ context.Context, rec wal.Record) error {
	h.onCommit(rec.LSN)
	return nil
}

func (h *bufferedQuorumMockHook) OnMutationWithLocalSync(_ context.Context, rec wal.Record, waitLocal func() error) error {
	if waitLocal != nil {
		if err := waitLocal(); err != nil {
			return err
		}
	}
	h.onCommit(rec.LSN)
	return nil
}

// TestNodeDirtyPassesKVTraceControlRecordAndHaltedStripeIsolation verifies:
//  1. A control record alone (AppendTermBarrier) on an empty KV shard does NOT
//     flip HasSweepableData or trigger repeated sweeps.
//  2. PersistKVCommitsNow still emits KV.PersistCommit trace events through
//     KVShard.OnCommitPersisted (with no concrete type assertions in node_kv.go).
//  3. A halted WAL stripe is skipped and does not prevent healthy stripes from
//     persisting commits or leave idle visits spinning.
func TestNodeDirtyPassesKVTraceControlRecordAndHaltedStripeIsolation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))

	var (
		traceMu      sync.Mutex
		persistTrace []uint64
	)
	walFS := sim.NewSimFS(sim.NewRand(7721))
	n, err := NewNode(NodeConfig{
		NodeID:         "dirty-iso",
		Addr:           "dirty-iso:9000",
		Clock:          clk,
		WALFS:          walFS,
		WALStripes:     2,
		WALDelay:       time.Hour,
		KVUseMemEngine: true,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Hour,
		TraceSink: func(ev TraceEvent) {
			if ev.Action == "KV.PersistCommit" {
				traceMu.Lock()
				if len(ev.Params) > 0 {
					if lsn, ok := ev.Params[0].(uint64); ok {
						persistTrace = append(persistTrace, lsn)
					}
				}
				traceMu.Unlock()
			}
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	// Find two shard IDs landing on distinct WAL stripes.
	var s0, s1 uint32
	for sid := uint32(1); sid < 64 && (s0 == 0 || s1 == 0); sid++ {
		if n.walLayout.Stripe(sid) == 0 && s0 == 0 {
			s0 = sid
		} else if n.walLayout.Stripe(sid) == 1 && s1 == 0 {
			s1 = sid
		}
	}
	require.NotZero(t, s0)
	require.NotZero(t, s1)

	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = memPool.Close() })

	openKV := func(sid uint32) *KVGroup {
		sh, openErr := OpenKVGroup(KVGroupConfig{
			GroupID:          sid,
			NodeID:           n.cfg.NodeID,
			TraceSink:        n.cfg.TraceSink,
			Clock:            clk,
			WALCoord:         n.WALCoordinatorForShard(sid),
			WAL:              n.shardWAL(sid),
			DirtySet:         &n.runtimeDirty,
			MemDB:            memPool.DBForGroup(sid),
			DeferEngineApply: true,
		})
		require.NoError(t, openErr)
		n.mu.Lock()
		n.replicas[sid] = &mountedShard{shardID: sid, kvGroup: sh, store: sh}
		n.mu.Unlock()
		t.Cleanup(func() {
			n.mu.Lock()
			delete(n.replicas, sid)
			n.mu.Unlock()
			_ = sh.Close()
		})
		return sh
	}

	kv0 := openKV(s0)
	kv1 := openKV(s1)

	// 1. Control record alone must NOT mark KV shard as having sweepable data.
	require.False(t, kv0.HasSweepableData())
	_, err = kv0.AppendTermBarrier(2)
	require.NoError(t, err)
	require.False(t, kv0.HasSweepableData(), "term barrier alone must not trigger KV TTL sweeps")

	// 2. Non-TTL write leaves HasSweepableData false; TTL write flips it true, and PersistKVCommitsNow emits KV.PersistCommit.
	kNoTTL := kvTestKey(t, kvstore.KindValue, "iso", "k-nottl")
	_, err = kv0.Table().Set(ctx, kvstore.SetReq{Key: kNoTTL, Value: []byte("v-nottl")})
	require.NoError(t, err)
	require.False(t, kv0.HasSweepableData(), "non-TTL write must not trigger KV TTL sweeps")

	k0 := kvTestKey(t, kvstore.KindValue, "iso", "k0")
	_, err = kv0.Table().Set(ctx, kvstore.SetReq{Key: k0, Value: []byte("v0"), TTL: time.Hour})
	require.NoError(t, err)
	require.True(t, kv0.HasSweepableData())

	require.NoError(t, n.PersistKVCommitsNow())
	traceMu.Lock()
	gotTrace := append([]uint64(nil), persistTrace...)
	traceMu.Unlock()
	require.NotEmpty(t, gotTrace, "PersistKVCommitsNow must emit KV.PersistCommit via KVShard.OnCommitPersisted")

	// Wait for kv0 apply to drain, then synchronize with the background applier
	// so any trailing markDirty() emitted after advanceAppliedLSN is drained
	// deterministically before asserting 0 idle visits.
	require.Eventually(t, func() bool {
		require.NoError(t, n.PersistKVCommitsNow())
		return !kv0.HasPendingApply()
	}, 5*time.Second, 5*time.Millisecond)
	kv0.rt.PauseAndDrainApply()
	kv0.rt.ResumeApply()
	require.NoError(t, n.PersistKVCommitsNow())
	require.Zero(t, n.commitDirty.Len())
	require.Zero(t, n.runtimeDirty.Len())

	n.persistVisitedShards.Store(0)
	require.NoError(t, n.PersistKVCommitsNow())
	require.Zero(t, n.persistVisitedShards.Load(), "idle shards must receive 0 visits")

	// 3. Halt stripe 0 while writing to kv1 on stripe 1: PersistKVCommitsNow must
	// persist stripe 1 cleanly and drop halted stripe 0 from commitDirty.
	walFS.InjectWriteError(sim.ErrInjectedIO, 100)
	w0 := n.shardWAL(s0)
	_ = w0.PersistCommittedLSN(s0, kv0.CommittedLSN()+1) // forces write error -> halts stripe 0
	// If PersistCommittedLSN didn't write (LSN already persisted or no-op), force a halt via Append + Flush.
	if !w0.Halted() {
		_, _ = kv0.AppendTermBarrier(3)
	}
	walFS.ClearFaults()
	if !w0.Halted() {
		// Ensure stripe 0 is truly halted via injected write fault on PersistCommittedAll.
		n.commitDirty.MarkDirty(s0)
		walFS.InjectWriteError(sim.ErrInjectedIO, 10)
		_, _ = kv0.AppendTermBarrier(4)
		walFS.ClearFaults()
	}
	require.True(t, w0.Halted(), "precondition: stripe 0 WAL must be halted")

	k1 := kvTestKey(t, kvstore.KindValue, "iso", "k1")
	_, err = kv1.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
	require.NoError(t, err)
	n.commitDirty.MarkDirty(s0)
	n.commitDirty.MarkDirty(s1)

	require.NoError(t, n.PersistKVCommitsNow())
	require.Equal(t, kv1.CommittedLSN(), n.shardWAL(s1).PersistedCommittedLSN(s1), "healthy stripe 1 must persist commits despite halted stripe 0")
	// Halted stripe 0 must not be re-marked in commitDirty.
	require.Eventually(t, func() bool {
		require.NoError(t, n.PersistKVCommitsNow())
		return !kv1.HasPendingApply()
	}, 5*time.Second, 5*time.Millisecond)
	kv1.rt.PauseAndDrainApply()
	kv1.rt.ResumeApply()
	require.NoError(t, n.PersistKVCommitsNow())
	require.Zero(t, n.commitDirty.Len())
}

// TestNodeDirtyPassesQueueClaimReplayExpiryOnIdleShard verifies that inserting
// an entry into an idle QueueGroup's ClaimWorkReplayCache marks runtimeDirty
// via the empty-to-non-empty callback so runQueueLeaderPass visits the shard
// and prunes the expired replay entry, then returns to 0 idle visits.
func TestNodeDirtyPassesQueueClaimReplayExpiryOnIdleShard(t *testing.T) {
	ctx := context.Background()
	h := newScaleNode(t, scaleNodeConfig{
		numQueue: 1,
		seed:     7721,
	})
	defer h.close()

	n := h.node
	clk := h.clk

	var qid uint32
	n.mu.RLock()
	for sid, ms := range n.replicas {
		if ms.queueGroup != nil {
			qid = sid
			break
		}
	}
	n.mu.RUnlock()
	require.NotZero(t, qid)
	qg := n.QueueGroup(qid)
	require.NotNil(t, qg)
	cr := qg.ClaimWorkReplay()
	require.NotNil(t, cr)

	// Drain initial dirty state (including reclaimDirty) so the shard starts
	// completely idle and walReclaimLoop does not fire during clk.Advance.
	require.Eventually(t, func() bool {
		require.NoError(t, n.PersistKVCommitsNow())
		_, rErr := n.ReclaimSharedWAL()
		require.NoError(t, rErr)
		n.runQueueLeaderPass(ctx)
		n.runQueueMaintPass(ctx)
		return !qg.HasLeaderWork() && !qg.HasPendingReclaim() &&
			n.runtimeDirty.Len() == 0 && n.queueLeaderDirty.Len() == 0 && n.reclaimDirty.Len() == 0
	}, 5*time.Second, 5*time.Millisecond)

	n.queueLeaderVisitedShards.Store(0)
	n.runQueueLeaderPass(ctx)
	require.Zero(t, n.queueLeaderVisitedShards.Load(), "idle shard must receive 0 leader visits")

	// Insert a replay entry via RecordIfGen after the last dirty mark.
	nowMS := clk.NowMS()
	key := queueengine.ClaimWorkNonceKey{OwnerID: [16]byte{7}, Seq: 1}
	resp := stqueue.ClaimWorkResp{
		Items: []stqueue.ClaimedItem{{ItemID: []byte("replayed-1")}},
	}
	require.True(t, cr.RecordIfGen(cr.Gen(), key, resp, nowMS+2_000, nowMS))
	require.Equal(t, 1, cr.Len())
	require.Positive(t, n.runtimeDirty.Len(), "empty-to-non-empty replay insert must mark runtimeDirty")
	require.True(t, qg.HasLeaderWork())

	// Advance clock past replay expiry and run leader pass: shard must be
	// visited and the expired replay entry pruned automatically.
	clk.Advance(5 * time.Second)
	n.queueLeaderVisitedShards.Store(0)
	n.runQueueLeaderPass(ctx)
	require.Equal(t, uint64(1), n.queueLeaderVisitedShards.Load(), "runQueueLeaderPass must visit shard to expire replay cache")
	require.Equal(t, 0, cr.Len(), "expired replay entry must be pruned")
	require.False(t, qg.HasLeaderWork(), "shard must return to idle once replay entry expires")

	// Subsequent pass visits 0 shards.
	n.queueLeaderVisitedShards.Store(0)
	n.runQueueLeaderPass(ctx)
	require.Zero(t, n.queueLeaderVisitedShards.Load(), "idle shard must return to 0 leader visits after replay expiry")
}

// TestNodeDirtyPassesUnhealthyQueueShardStopsSpinning verifies that if a queue
// group latches UnhealthyError() while already present in queueLeaderDirty or
// queueMaintDirty, runQueueLeaderPass and runQueueMaintPass short-circuit it
// without executing work or re-marking it dirty.
func TestNodeDirtyPassesUnhealthyQueueShardStopsSpinning(t *testing.T) {
	ctx := context.Background()
	h := newScaleNode(t, scaleNodeConfig{
		numQueue: 1,
		seed:     7722,
	})
	defer h.close()

	n := h.node
	var qid uint32
	n.mu.RLock()
	for sid, ms := range n.replicas {
		if ms.queueGroup != nil {
			qid = sid
			break
		}
	}
	n.mu.RUnlock()
	require.NotZero(t, qid)
	qg := n.QueueGroup(qid)
	require.NotNil(t, qg)

	// Mark the shard dirty in both leader and maintenance dirty sets, then
	// latch a fatal storage error (simulating a shard becoming unhealthy while
	// already queued in the dirty sets).
	n.queueLeaderDirty.MarkDirty(qid)
	n.queueMaintDirty.MarkDirty(qid)
	qg.Runtime().RecordReadError(syscall.EIO)
	require.Error(t, qg.UnhealthyError())
	require.False(t, qg.HasLeaderWork())
	require.False(t, qg.HasMaintenanceWork())

	n.queueLeaderVisitedShards.Store(0)
	n.queueMaintVisitedShards.Store(0)
	n.runQueueLeaderPass(ctx)
	n.runQueueMaintPass(ctx)

	require.Zero(t, n.queueLeaderVisitedShards.Load(), "unhealthy shard must be skipped by runQueueLeaderPass")
	require.Zero(t, n.queueMaintVisitedShards.Load(), "unhealthy shard must be skipped by runQueueMaintPass")
	require.Zero(t, n.queueLeaderDirty.Len(), "unhealthy shard must NOT be re-marked in queueLeaderDirty")
	require.Zero(t, n.queueMaintDirty.Len(), "unhealthy shard must NOT be re-marked in queueMaintDirty")
}

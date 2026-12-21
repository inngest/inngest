package cluster

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type stripeCheckpointFS struct {
	sys.FileStore
	failNext atomic.Bool
	blocked  chan struct{}
	release  chan struct{}
}

func (s *stripeCheckpointFS) Rename(oldName, newName string) error {
	if strings.HasSuffix(newName, "wal.ckpt") && s.failNext.CompareAndSwap(true, false) {
		close(s.blocked)
		<-s.release
		return errors.New("injected checkpoint rename failure")
	}
	return s.FileStore.Rename(oldName, newName)
}

func TestNodeWALStripeCheckpointIsolation(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := &stripeCheckpointFS{
		FileStore: sim.NewSimFS(sim.NewRand(9302)),
		blocked:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	n, err := NewNode(NodeConfig{NodeID: "n1", Clock: clk, WALFS: fs, WALStripes: 2, KeyTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = memPool.Close() })

	var shards []deferredApplyShard
	for _, sid := range []uint32{1, 2} {
		require.NoError(t, n.walLayout.Bind(sid))
		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID:          sid,
			Clock:            clk,
			WALCoord:         n.WALCoordinatorForShard(sid),
			MemDB:            memPool.DBForGroup(sid),
			DeferEngineApply: true,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = kv.Close() })
		key := kvTestKey(t, kvstore.KindValue, "ns", "stripe")
		_, err = kv.Table().Set(t.Context(), kvstore.SetReq{Key: key, Value: []byte("v")})
		require.NoError(t, err)
		require.Equal(t, uint64(1), kv.CommittedLSN())
		require.Zero(t, n.shardWAL(sid).PersistedCommittedLSN(sid))
		shards = append(shards, kv)
	}
	require.NotSame(t, n.shardWAL(1), n.shardWAL(2))

	// one wal.ckpt rename stalls.  the other stripe must apply its
	// committed record before the stalled rename returns an error.
	fs.failNext.Store(true)
	done := make(chan error, 1)
	release := sync.OnceFunc(func() { close(fs.release) })
	go func() {
		defer close(done)
		done <- n.persistDeferredCommits(shards)
	}()
	defer func() {
		release()
		<-done
	}()
	select {
	case <-fs.blocked:
	case <-time.After(5 * time.Second):
		t.Fatal("no checkpoint rename")
	}
	require.Eventually(t, func() bool {
		return shards[0].(*KVGroup).EngineAppliedLSN()+shards[1].(*KVGroup).EngineAppliedLSN() == 1
	}, 5*time.Second, time.Millisecond)
	release()
	require.ErrorContains(t, <-done, "injected checkpoint rename failure")
	require.NotEqual(t, n.shardWAL(1).Halted(), n.shardWAL(2).Halted())
	require.Equal(t, uint64(2), n.KVMetrics().PersistCalls)
	require.Equal(t, uint64(1), n.KVMetrics().PersistErrors)
	for _, sh := range shards {
		kv := sh.(*KVGroup)
		sid := sh.ShardID()
		w := n.shardWAL(sid)
		if w.Halted() {
			require.Zero(t, w.PersistedCommittedLSN(sid))
			require.Zero(t, kv.EngineAppliedLSN())
			continue
		}
		require.Equal(t, uint64(1), w.PersistedCommittedLSN(sid))
		key := kvTestKey(t, kvstore.KindValue, "ns", "healthy")
		_, err := kv.Table().Set(t.Context(), kvstore.SetReq{Key: key, Value: []byte("v2")})
		require.NoError(t, err)
		require.NoError(t, n.persistDeferredCommits([]deferredApplyShard{kv}))
		require.Equal(t, uint64(2), w.PersistedCommittedLSN(sid))
	}
}

func TestNodeWALStripeReclaimAndRestart(t *testing.T) {
	h := newStuckWALNodeWithStripes(t, 9303, false, 4)
	n := h.node
	n.cfg.WALKeepReplayBytes = 0
	coords := n.WALCoordinators()
	require.Len(t, coords, 4)
	ids := h.shardIDs()
	owners := make(map[uint32]int)
	for _, sid := range ids {
		coord := n.WALCoordinatorForShard(sid)
		require.Same(t, coord, n.Replica(sid).cfg.WALCoord)
		for i, c := range coords {
			_, ok := c.EffectiveSafeLSN(sid)
			require.Equal(t, c == coord, ok, "shard %d registration on stripe %d", sid, i)
			if c == coord {
				owners[sid] = i
			}
		}
	}

	for range 2 {
		require.NoError(t, h.writeRound(0, true))
		h.applyKV(0)
		for _, c := range coords {
			require.NoError(t, c.WAL().SealActiveSegment())
		}
	}
	committed := make(map[uint32]uint64)
	for _, sid := range ids {
		committed[sid] = h.mounted(sid).mountedStore().CommittedLSN()
		require.Greater(t, committed[sid], uint64(1))
		for i, c := range coords {
			w := c.WAL()
			if i == owners[sid] {
				require.Equal(t, committed[sid], w.ShardDurableLSN(sid))
				require.Equal(t, committed[sid], w.PersistedCommittedLSN(sid))
			} else {
				require.Zero(t, w.ShardDurableLSN(sid))
				require.Zero(t, w.PersistedCommittedLSN(sid))
			}
		}
	}
	require.Eventually(t, func() bool {
		if _, err := n.ReclaimSharedWAL(); err != nil {
			return false
		}
		for _, c := range coords {
			if c.WAL().Stats().ReclaimedSegments == 0 {
				return false
			}
		}
		return true
	}, 3*time.Second, 10*time.Millisecond, "each stripe must reclaim its own sealed segments")

	// the final records have no checkpoint.  recovery must replay the
	// surviving segment on the stripe that owns each shard.
	require.NoError(t, h.writeRound(0, false))
	h.applyKV(0)
	for _, sid := range ids {
		last := h.mounted(sid).mountedStore().CommittedLSN()
		require.Greater(t, last, committed[sid])
		require.Equal(t, last, n.shardWAL(sid).PersistedCommittedLSN(sid))
		committed[sid] = last
	}
	h.crashAndReopen(0)
	for _, sid := range ids {
		c := h.node.WALCoordinatorForShard(sid)
		require.Same(t, h.node.WALCoordinators()[owners[sid]], c)
		require.Same(t, h.node.Replica(sid).cfg.WALCoord, c)
		require.Equal(t, committed[sid], h.mounted(sid).mountedStore().CommittedLSN())
	}
	h.requireData(h, ids)
}

func TestNodeWALStripeBudgets(t *testing.T) {
	for _, k := range []int{1, 4, 16} {
		cfg := NodeConfig{
			NodeID: "budget", Clock: sim.NewSimClock(time.Unix(1700000000, 0)),
			WALFS: sim.NewSimFS(sim.NewRand(730)), WALStripes: k, KeyTTL: time.Hour,
			WALKeepReplayBytes: 16 << 20, WALSoftWatermarkBytes: 64 << 20, WALMaxPendingBytes: 1 << 20,
		}
		n, err := NewNode(cfg)
		require.NoError(t, err)
		require.Equal(t, cfg.WALKeepReplayBytes, n.stripeReplayBytes()*int64(k))
		require.Equal(t, cfg.WALSoftWatermarkBytes, n.stripeCheckpointBudget()*int64(k))
		for _, c := range n.WALCoordinators() {
			require.Equal(t, cfg.WALMaxPendingBytes, c.MaxWALPendingBytes())
			require.Same(t, n.WALCoordinator().DrainLimiter(), c.DrainLimiter())
		}
		n.cfg.WALSoftWatermarkBytes = -1
		require.Zero(t, n.stripeCheckpointBudget())
		require.NoError(t, n.Close())
	}
}

func TestNodeWALInvalidStripes(t *testing.T) {
	for _, k := range []int{-1, 2, MaxWALStripes + 1} {
		_, err := NewNode(NodeConfig{NodeID: "volatile", InMemory: true, WALStripes: k, KeyTTL: time.Hour})
		require.ErrorContains(t, err, "WAL stripe")
	}
}

func TestNodeWALStripeTraceProgress(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	n, err := NewNode(NodeConfig{NodeID: "n1", Clock: clk, WALFS: sim.NewSimFS(sim.NewRand(9345)), WALStripes: 2, KeyTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = memPool.Close() })

	var got []uint32
	var shards []deferredApplyShard
	for _, sid := range []uint32{1, 4} {
		require.NoError(t, n.walLayout.Bind(sid))
		kv, err := OpenKVGroup(KVGroupConfig{GroupID: sid, Clock: clk, WALCoord: n.WALCoordinatorForShard(sid), MemDB: memPool.DBForGroup(sid), DeferEngineApply: true, TraceSink: func(ev TraceEvent) {
			if ev.Action == "KV.PersistCommit" {
				got = append(got, sid)
			}
		}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = kv.Close() })
		shards = append(shards, kv)
	}
	require.Same(t, n.shardWAL(1), n.shardWAL(4))
	for i, sid := range []uint32{1, 4} {
		key := kvTestKey(t, kvstore.KindValue, "ns", "stripe")
		_, err := shards[i].(*KVGroup).Table().Set(t.Context(), kvstore.SetReq{Key: key, Value: []byte("v")})
		require.NoError(t, err)
		got = nil
		require.NoError(t, n.persistDeferredCommits(shards))
		require.Equal(t, []uint32{sid}, got)
	}
}

type stripeFailRenameFS struct {
	sys.FileStore
	prefix string
	fail   atomic.Bool
}

func (s *stripeFailRenameFS) Rename(oldName, newName string) error {
	if s.fail.Load() && strings.HasPrefix(newName, s.prefix) {
		return errors.New("injected stripe rename error")
	}
	return s.FileStore.Rename(oldName, newName)
}

func TestNodeWALStripeHaltedIsolation(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	fs := &stripeFailRenameFS{
		FileStore: sim.NewSimFS(sim.NewRand(9401)),
		prefix:    "wal-striped-01-",
	}
	n, err := NewNode(NodeConfig{
		NodeID:          "n1",
		Clock:           clk,
		WALFS:           fs,
		WALStripes:      2,
		WALSegmentBytes: 4096,
		KeyTTL:          time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	require.NoError(t, n.walLayout.Bind(1))
	require.NoError(t, n.walLayout.Bind(2))
	require.NotSame(t, n.shardWAL(1), n.shardWAL(2))

	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	t.Cleanup(func() { _ = memPool.Close() })

	kv1, err := OpenKVGroup(KVGroupConfig{
		GroupID:          1,
		Clock:            clk,
		WALCoord:         n.WALCoordinatorForShard(1),
		MemDB:            memPool.DBForGroup(1),
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kv1.Close() })

	kv2, err := OpenKVGroup(KVGroupConfig{
		GroupID:          2,
		Clock:            clk,
		WALCoord:         n.WALCoordinatorForShard(2),
		MemDB:            memPool.DBForGroup(2),
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kv2.Close() })

	// Write incompressible data on stripe 1 (shard 2) until it exceeds the fast-reclaim threshold.
	rng := sim.NewRand(9402)
	bigVal := make([]byte, 2048)
	for i := 0; n.shardWAL(2).Stats().SealedSegments == 0 || n.shardWAL(2).Stats().CurrentDiskBytes < n.walFastReclaimThresholdBytes(); i++ {
		for off := 0; off < len(bigVal); off += 8 {
			v := rng.Uint64()
			bigVal[off] = byte(v)
			bigVal[off+1] = byte(v >> 8)
			bigVal[off+2] = byte(v >> 16)
			bigVal[off+3] = byte(v >> 24)
			bigVal[off+4] = byte(v >> 32)
			bigVal[off+5] = byte(v >> 40)
			bigVal[off+6] = byte(v >> 48)
			bigVal[off+7] = byte(v >> 56)
		}
		key := kvTestKey(t, kvstore.KindValue, "ns", string(rune('a'+(i%26)))+string(rune('0'+(i/26))))
		_, err := kv2.Table().Set(t.Context(), kvstore.SetReq{Key: key, Value: bigVal})
		require.NoError(t, err)
	}
	require.True(t, n.walAboveFastReclaimThreshold(), "stripe 1 must cross fast-reclaim threshold before halt")

	// Force stripe 1 to halt on its next wal.ckpt rename while keeping stripe 0 healthy.
	fs.fail.Store(true)
	require.Error(t, n.persistDeferredCommits([]deferredApplyShard{kv2}))
	require.True(t, n.shardWAL(2).Halted())
	require.False(t, n.shardWAL(1).Halted())

	// P1-1: halted stripe 1 must not keep commitDirty armed, trigger blocking-apply
	// checks, or cause further persist errors when healthy stripe 0 writes & persists.
	require.False(t, n.hasUnpersistedCommit([]deferredApplyShard{kv2}))
	require.False(t, n.hasUnpersistedCommitBlockingApply([]deferredApplyShard{kv2}))
	n.remarkDirtyDeferredApplyShards([]deferredApplyShard{kv2}, nil)
	require.Empty(t, n.commitDirty.TakeDirty(nil))

	errBefore := n.kvMetrics.persistErrors.Load()
	key1 := kvTestKey(t, kvstore.KindValue, "ns", "healthy")
	_, err = kv1.Table().Set(t.Context(), kvstore.SetReq{Key: key1, Value: []byte("ok")})
	require.NoError(t, err)
	require.NoError(t, n.persistDeferredCommits([]deferredApplyShard{kv1, kv2}))
	require.Equal(t, errBefore, n.kvMetrics.persistErrors.Load())
	require.Equal(t, kv1.CommittedLSN(), n.shardWAL(1).PersistedCommittedLSN(1))

	// P1-2: halted stripe 1's sealed segments must not arm fast reclaim or fail
	// healthy reclaim passes.
	require.False(t, n.walAboveFastReclaimThreshold())
	reclaimErrsBefore := n.walReclaimErrors.Load()
	_, err = n.reclaimWALShards([]*mountedShard{
		{shardID: 1, kvGroup: kv1},
		{shardID: 2, kvGroup: kv2},
	}, true)
	require.NoError(t, err)
	require.Equal(t, reclaimErrsBefore, n.walReclaimErrors.Load())
	_, err = n.reclaimSharedWALFast()
	require.NoError(t, err)
	require.Equal(t, reclaimErrsBefore, n.walReclaimErrors.Load())
}

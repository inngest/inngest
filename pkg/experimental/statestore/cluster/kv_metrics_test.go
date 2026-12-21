package cluster

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/stretchr/testify/require"
)

func TestKVCommitWaitMetrics(t *testing.T) {
	n := &Node{}
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicator(ReplicatorConfig{shardKind: ShardKindKV, metrics: &n.metrics, BaseLSN: 1})
		defer r.Stop()
		require.NoError(t, r.WaitCommitted(t.Context(), 1))
		require.Zero(t, n.metrics.kvCommitWaits.Load())

		done := make(chan error, 1)
		go func() { done <- r.WaitCommitted(t.Context(), 3) }()
		for _, lsn := range []uint64{1, 2, 3} {
			synctest.Wait()
			time.Sleep(time.Millisecond)
			r.committedLSN.Store(lsn)
			r.broadcastCommitWaiters()
		}
		require.NoError(t, <-done)
		bucket, _ := slices.BinarySearch(metrics.StatestoreLatencyBoundaries, 3000)
		require.Equal(t, int64(1), n.metrics.kvCommitWaitDur.Count(bucket))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, r.WaitCommitted(ctx, 4), context.Canceled)
	})

	const prefix = "inngest_statestore_kv_commit_"
	waits, _ := clusterMetricValue(t, prefix+"waits_total", nil)
	samples, _ := clusterHistCount(t, prefix+"wait_duration", nil)
	before := map[string]int64{}
	for _, result := range []string{"unchanged", "partial", "committed"} {
		before[result], _ = clusterMetricValue(t, prefix+"wakeups_total", map[string]string{"result": result})
	}
	n.FlushMetrics(t.Context(), true)
	n.FlushMetrics(t.Context(), true)
	got, _ := clusterMetricValue(t, prefix+"waits_total", nil)
	require.Equal(t, waits+2, got)
	count, _ := clusterHistCount(t, prefix+"wait_duration", nil)
	require.Equal(t, samples+2, count)
	for result, base := range before {
		got, _ := clusterMetricValue(t, prefix+"wakeups_total", map[string]string{"result": result})
		require.Equal(t, base+1, got, result)
	}
}

// TestReplicatorWaitCommittedLSNTargetedAndFlushIsolated verifies that
// FlushPeers wakeups (local durability / partial peer acks) never wake
// WaitCommitted callers, and commit advances wake only waiters with lsn <= adv.
func TestReplicatorWaitCommittedLSNTargetedAndFlushIsolated(t *testing.T) {
	n := &Node{}
	synctest.Test(t, func(t *testing.T) {
		r := NewReplicator(ReplicatorConfig{shardKind: ShardKindKV, metrics: &n.metrics, BaseLSN: 1})
		defer r.Stop()

		done2 := make(chan error, 1)
		done3 := make(chan error, 1)
		done5 := make(chan error, 1)
		go func() { done2 <- r.WaitCommitted(t.Context(), 2) }()
		go func() { done3 <- r.WaitCommitted(t.Context(), 3) }()
		go func() { done5 <- r.WaitCommitted(t.Context(), 5) }()
		synctest.Wait()
		require.Equal(t, int32(3), r.commitWaiterCount.Load())

		// Flush-only wakeup (e.g. localAdvanced or faster follower ack) must not
		// wake any WaitCommitted waiter.
		r.mu.Lock()
		flushCh := r.takeFlushWaitChLocked()
		wokenFlush := r.detachFlushWaitChLocked()
		r.mu.Unlock()
		closeIfNonNil(wokenFlush)
		select {
		case <-flushCh:
		default:
			t.Fatal("flushWaitCh was not closed")
		}
		synctest.Wait()
		require.Equal(t, int32(3), r.commitWaiterCount.Load())

		// Commit LSN 2: only waiter for 2 wakes; waiters for 3 and 5 stay parked.
		r.committedLSN.Store(2)
		r.notifyCommitWaiters(2)
		synctest.Wait()
		require.NoError(t, <-done2)
		require.Equal(t, int32(2), r.commitWaiterCount.Load())
		select {
		case err := <-done3:
			t.Fatalf("waiter for LSN 3 woke early: %v", err)
		default:
		}

		// Commit LSN 3: waiter for 3 wakes; waiter for 5 stays parked.
		r.committedLSN.Store(3)
		r.notifyCommitWaiters(3)
		synctest.Wait()
		require.NoError(t, <-done3)
		require.Equal(t, int32(1), r.commitWaiterCount.Load())

		// Stop wakes remaining waiter with ErrNotPrimary.
		r.Stop()
		synctest.Wait()
		require.ErrorIs(t, <-done5, ErrNotPrimary)
		require.Zero(t, r.commitWaiterCount.Load())
	})

	// Zero unchanged or partial wakeups occurred for the 2 committed waits.
	require.Zero(t, n.metrics.kvCommitWakes[kvCommitWakeUnchanged].Load())
	require.Zero(t, n.metrics.kvCommitWakes[kvCommitWakePartial].Load())
	require.Equal(t, int64(2), n.metrics.kvCommitWakes[kvCommitWakeCommitted].Load())
}

// TestReplicatorRF1ShrinkWakesBufferedWaiterAfterPartialAdvance verifies that
// shrinking RF>=2 -> RF=1 wakes a WaitCommitted caller waiting on a buffered
// write above localDurableLSN even when recomputeCommittedLocked advances
// committedLSN partway to localDurableLSN.
func TestReplicatorRF1ShrinkWakesBufferedWaiterAfterPartialAdvance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fs := sim.NewSimFS(sim.NewRand(9101))
		w, err := wal.Open(fs, wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()

		const shardID uint32 = 1
		// LSN 1 and 2 are durable; LSN 3 is staged/buffered only.
		for range 2 {
			sa, err := w.AppendStagedSync(wal.Record{Type: wal.RecUpdateMeta, ShardID: shardID, Term: 1, Payload: []byte("d")}, true)
			require.NoError(t, err)
			require.NoError(t, w.WaitDurable(sa))
		}
		_, err = w.AppendStagedSync(wal.Record{Type: wal.RecUpdateMeta, ShardID: shardID, Term: 1, Payload: []byte("b")}, false)
		require.NoError(t, err)
		require.Equal(t, uint64(2), w.ShardDurableLSN(shardID))

		r := NewReplicator(ReplicatorConfig{
			ShardID:  shardID,
			NodeID:   "n1",
			Term:     1,
			Epoch:    1,
			BaseLSN:  1,
			WAL:      w,
			Replicas: []string{"n1", "n2"},
			InSync:   []string{"n1", "n2"},
		})
		defer r.Stop()

		// Simulate committedLSN=1, localDurableLSN=2, headLSN=3 while waiting on n2.
		r.mu.Lock()
		r.localDurableLSN = 2
		r.localStagedLSN = 3
		r.headLSN = 3
		flushCh := r.takeFlushWaitChLocked()
		r.mu.Unlock()

		done3 := make(chan error, 1)
		go func() { done3 <- r.WaitCommitted(t.Context(), 3) }()
		synctest.Wait()
		require.Equal(t, int32(1), r.commitWaiterCount.Load())

		// Shrink RF=2 -> RF=1: recomputeCommittedLocked advances committedLSN
		// from 1 -> 2 (partial), and must still wake the waiter on LSN 3 so it
		// flushes the primary WAL and commits LSN 3.
		r.UpdateMembers(2, 1, []string{"n1"}, []string{"n1"}, nil)
		synctest.Wait()

		select {
		case <-flushCh:
		default:
			t.Fatal("UpdateMembers did not wake flushWaitCh")
		}
		require.NoError(t, <-done3)
		require.Equal(t, uint64(3), r.CommittedLSN())
	})
}

// sstBlockFS wraps a vfs.FS and blocks .sst file creation while enabled so
// tests can deterministically induce a real Pebble memtable write stall.
type sstBlockFS struct {
	vfs.FS
	mu       sync.Mutex
	blocking bool
	release  chan struct{}
}

func newSSTBlockFS() *sstBlockFS {
	return &sstBlockFS{FS: vfs.NewMem()}
}

func (f *sstBlockFS) SetBlocking(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if on {
		if !f.blocking {
			f.blocking = true
			f.release = make(chan struct{})
		}
		return
	}
	if f.blocking {
		f.blocking = false
		close(f.release)
		f.release = nil
	}
}

func (f *sstBlockFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") {
		f.mu.Lock()
		ch := f.release
		f.mu.Unlock()
		if ch != nil {
			<-ch
		}
	}
	return f.FS.Create(name, category)
}

// triggerRealPebbleWriteStall writes into kv while sstFS blocks .sst flush
// creation until db observes WriteStallActive > 0, calls onActiveStall while
// the stall is live, then releases the flush so the stalled write completes
// and records real MemTableStallCount / MemTableStallUS / WriteStallCount.
func triggerRealPebbleWriteStall(
	t *testing.T,
	ctx context.Context,
	sstFS *sstBlockFS,
	db *pebblepool.DB,
	kv *KVGroup,
	onActiveStall func(),
) {
	t.Helper()
	tbl := kv.Table()
	require.NotNil(t, tbl)

	sstFS.SetBlocking(true)
	defer sstFS.SetBlocking(false)

	var stopWriters atomic.Bool
	errCh := make(chan error, 1)
	go func() {
		payload := bytes.Repeat([]byte("S"), 8<<10)
		var tenant [32]byte
		tenant[0] = byte(kv.ShardID())
		for i := 0; i < 128 && !stopWriters.Load(); i++ {
			k, err := kvstore.NewKey(tenant, kvstore.KindValue, "stall", fmt.Sprintf("k-%04d", i))
			if err != nil {
				errCh <- err
				return
			}
			if _, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: payload}); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	require.Eventually(t, func() bool {
		return db.HealthStats().WriteStallActive > 0
	}, 5*time.Second, time.Millisecond, "expected real Pebble write stall to become active")

	// Hold the stall briefly so MemTableStallUS is strictly > 0 after truncation to microseconds.
	time.Sleep(2 * time.Millisecond)
	if onActiveStall != nil {
		onActiveStall()
	}

	stopWriters.Store(true)
	sstFS.SetBlocking(false)
	require.NoError(t, <-errCh)
	require.Eventually(t, func() bool {
		return db.HealthStats().WriteStallActive == 0
	}, 5*time.Second, time.Millisecond)
}

func TestKVPebbleStallMetrics(t *testing.T) {
	t.Run("synthetic_healthStatsFn_hook_on_memdb", func(t *testing.T) {
		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, nil)
		require.NoError(t, err)
		defer func() { _ = memPool.Close() }()
		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID: 1,
			MemDB:   memPool.DBForGroup(1),
			healthStatsFn: func() kvpebble.PebbleHealthStats {
				return kvpebble.PebbleHealthStats{
					MemTableStalledBatches: 3, MemTableStallUS: 1250,
					L0StalledBatches: 1, L0StallUS: 300,
				}
			},
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, kv.Close()) }()
		n := &Node{replicas: map[uint32]*mountedShard{1: {shardID: 1, kind: ShardKindKV, kvGroup: kv}}}
		sd, ok := n.ShardDebug(1)
		require.True(t, ok)
		require.Equal(t, uint64(1250), sd.KVPebbleMemStallUS)
		require.Equal(t, uint64(300), sd.KVPebbleL0StallUS)

		read := func(reason string) [2]int64 {
			tags := map[string]string{"reason": reason}
			batches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", tags)
			us, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", tags)
			return [2]int64{batches, us}
		}
		mem, l0 := read("memtable"), read("l0")
		n.FlushMetrics(t.Context(), true)
		n.FlushMetrics(t.Context(), true)
		require.Equal(t, [2]int64{mem[0] + 3, mem[1] + 1250}, read("memtable"))
		require.Equal(t, [2]int64{l0[0] + 1, l0[1] + 300}, read("l0"))
	})

	t.Run("synthetic_healthStatsFn_hook_on_pebbledb", func(t *testing.T) {
		pfs := vfs.NewMem()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                "/hook-pebble-kvpool",
			FS:                 pfs,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			MemTableBytes:      64 << 10,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()

		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID:  1,
			PebbleDB: pool.DBForGroup(1),
			PebbleFS: pfs,
			healthStatsFn: func() kvpebble.PebbleHealthStats {
				return kvpebble.PebbleHealthStats{
					WriteStallsActive:      2,
					WriteStallCount:        5,
					MemTableStalledBatches: 4,
					MemTableStallUS:        2100,
					L0StalledBatches:       2,
					L0StallUS:              750,
				}
			},
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, kv.Close()) }()

		n := &Node{replicas: map[uint32]*mountedShard{1: {shardID: 1, kind: ShardKindKV, kvGroup: kv}}}
		read := func(reason string) [2]int64 {
			tags := map[string]string{"reason": reason}
			batches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", tags)
			us, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", tags)
			return [2]int64{batches, us}
		}
		baseStalls, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
		mem, l0 := read("memtable"), read("l0")

		n.FlushMetrics(t.Context(), true)
		n.FlushMetrics(t.Context(), true)

		gotActive, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_active", nil)
		gotStalls, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
		require.Equal(t, int64(2), gotActive)
		require.Equal(t, baseStalls+5, gotStalls)
		require.Equal(t, [2]int64{mem[0] + 4, mem[1] + 2100}, read("memtable"))
		require.Equal(t, [2]int64{l0[0] + 2, l0[1] + 750}, read("l0"))
	})

	t.Run("real_pebblepool_stall_end_to_end", func(t *testing.T) {
		ctx := t.Context()
		sstFS := newSSTBlockFS()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:                "/real-stall-kvpool",
			FS:                 sstFS,
			Class:              pebblepool.ClassKV,
			NumDBs:             1,
			MemTableBytes:      64 << 10,
			DisableAutoReclaim: true,
		})
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()

		db := pool.DBForGroup(1)
		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID:  1,
			PebbleDB: db,
			PebbleFS: sstFS,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, kv.Close()) }()

		n := &Node{
			kvPool:   pool,
			replicas: map[uint32]*mountedShard{1: {shardID: 1, kind: ShardKindKV, kvGroup: kv}},
		}

		// Prime delta baseline before inducing the stall.
		n.FlushMetrics(ctx, true)
		baseWriteStalls, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
		baseMemBatches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", map[string]string{"reason": "memtable"})
		baseMemUS, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", map[string]string{"reason": "memtable"})

		var sawActiveInFlush bool
		triggerRealPebbleWriteStall(t, ctx, sstFS, db, kv, func() {
			hs := kv.HealthStats()
			require.GreaterOrEqual(t, hs.Pebble.WriteStallsActive, int32(1))
			sd, ok := n.ShardDebug(1)
			require.True(t, ok)
			require.GreaterOrEqual(t, sd.KVPebbleWriteStallsActive, int32(1))

			n.FlushMetrics(ctx, true)
			active, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_active", nil)
			require.Equal(t, int64(hs.Pebble.WriteStallsActive), active)
			sawActiveInFlush = true
		})
		require.True(t, sawActiveInFlush)

		// Verify real pebblepool.DB -> KVGroup.HealthStats() mapping.
		dbStats := db.HealthStats()
		require.GreaterOrEqual(t, dbStats.WriteStallCount, uint64(1))
		require.GreaterOrEqual(t, dbStats.MemTableStallCount, uint64(1))
		require.Greater(t, dbStats.MemTableStallUS, uint64(0))

		kvStats := kv.HealthStats().Pebble
		require.Equal(t, dbStats.WriteStallCount, kvStats.WriteStallCount)
		require.Equal(t, dbStats.MemTableStallCount, kvStats.MemTableStalledBatches)
		require.Equal(t, dbStats.MemTableStallUS, kvStats.MemTableStallUS)
		require.Equal(t, dbStats.L0StallCount, kvStats.L0StalledBatches)
		require.Equal(t, dbStats.L0StallUS, kvStats.L0StallUS)

		// FlushMetrics twice: first captures remaining deltas, second emits zero delta.
		n.FlushMetrics(ctx, true)
		n.FlushMetrics(ctx, true)

		gotWriteStalls, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
		gotMemBatches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", map[string]string{"reason": "memtable"})
		gotMemUS, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", map[string]string{"reason": "memtable"})
		gotActive, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_active", nil)

		require.Equal(t, baseWriteStalls+int64(dbStats.WriteStallCount), gotWriteStalls)
		require.Equal(t, baseMemBatches+int64(dbStats.MemTableStallCount), gotMemBatches)
		require.Equal(t, baseMemUS+int64(dbStats.MemTableStallUS), gotMemUS)
		require.Equal(t, int64(0), gotActive)
	})
}

// TestKVPebbleMetricsDeduplicatedAndNoReaddOnRemount verifies P2-2:
//  1. Multiple KVGroups sharing ONE *pebblepool.DB report compaction stats and
//     active write stalls 1x (not Nx) in both FlushMetrics and Node.Status().
//  2. Mounting an additional KVGroup or unmounting and remounting KVGroups on
//     that same *pebblepool.DB never re-adds lifetime stall/error counters.
func TestKVPebbleMetricsDeduplicatedAndNoReaddOnRemount(t *testing.T) {
	ctx := t.Context()
	sstFS := newSSTBlockFS()
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:                "/dedup-kvpool",
		FS:                 sstFS,
		Class:              pebblepool.ClassKV,
		NumDBs:             1,
		MemTableBytes:      64 << 10,
		DisableAutoReclaim: true,
	})
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	db := pool.DBForGroup(1)
	openGroup := func(gid uint32) *KVGroup {
		t.Helper()
		require.Same(t, db, pool.DBForGroup(gid))
		g, openErr := OpenKVGroup(KVGroupConfig{
			GroupID:  gid,
			PebbleDB: db,
			PebbleFS: sstFS,
		})
		require.NoError(t, openErr)
		return g
	}

	g1 := openGroup(1)
	defer func() { _ = g1.Close() }()
	g2 := openGroup(2)
	defer func() { _ = g2.Close() }()
	g3 := openGroup(3)
	defer func() { _ = g3.Close() }()

	n := &Node{
		kvPool: pool,
		replicas: map[uint32]*mountedShard{
			1: {shardID: 1, kind: ShardKindKV, kvGroup: g1},
			2: {shardID: 2, kind: ShardKindKV, kvGroup: g2},
			3: {shardID: 3, kind: ShardKindKV, kvGroup: g3},
		},
	}

	// Prime baseline metrics.
	n.FlushMetrics(ctx, true)
	baseWriteStalls, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
	baseMemBatches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", map[string]string{"reason": "memtable"})
	baseMemUS, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", map[string]string{"reason": "memtable"})

	// Induce a real write stall while 3 KVGroups share the same *pebblepool.DB.
	var checkedActiveGauge bool
	triggerRealPebbleWriteStall(t, ctx, sstFS, db, g1, func() {
		expectedActive := int64(db.HealthStats().WriteStallActive)
		require.Equal(t, int64(1), expectedActive)
		n.FlushMetrics(ctx, true)
		gotActive, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_active", nil)
		require.Equal(t, expectedActive, gotActive, "WriteStallsActive must be reported 1x across 3 KVGroups sharing one DB, not 3x")
		checkedActiveGauge = true
	})
	require.True(t, checkedActiveGauge)

	// Wait for any compaction triggered by the write-stall burst to settle, then
	// flush a fresh single L0 SST (< L0CompactionThreshold=4 so Pebble won't
	// compact it away) to verify compaction gauge 1x deduplication cleanly.
	require.Eventually(t, func() bool {
		return db.CompactionStats().NumInProgress == 0
	}, 5*time.Second, time.Millisecond)
	var l0Tenant [32]byte
	l0Tenant[0] = 0x55
	l0Key, err := kvstore.NewKey(l0Tenant, kvstore.KindValue, "l0", "dedup-check")
	require.NoError(t, err)
	_, err = g1.Table().Set(ctx, kvstore.SetReq{Key: l0Key, Value: bytes.Repeat([]byte("L"), 16<<10)})
	require.NoError(t, err)
	require.NoError(t, db.FlushContext(ctx))

	// Check 1x stall counter deltas across 3 shared KVGroups.
	dbStats := db.HealthStats()
	require.GreaterOrEqual(t, dbStats.WriteStallCount, uint64(1))
	require.GreaterOrEqual(t, dbStats.MemTableStallCount, uint64(1))
	require.Greater(t, dbStats.MemTableStallUS, uint64(0))

	n.FlushMetrics(ctx, true)
	n.FlushMetrics(ctx, true)

	gotWriteStalls, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
	gotMemBatches, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", map[string]string{"reason": "memtable"})
	gotMemUS, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", map[string]string{"reason": "memtable"})
	require.Equal(t, baseWriteStalls+int64(dbStats.WriteStallCount), gotWriteStalls, "write_stalls_total must be 1x, not 3x")
	require.Equal(t, baseMemBatches+int64(dbStats.MemTableStallCount), gotMemBatches, "stalled_batches_total must be 1x, not 3x")
	require.Equal(t, baseMemUS+int64(dbStats.MemTableStallUS), gotMemUS, "stall_duration_total must be 1x, not 3x")

	// Check 1x compaction stats in both FlushMetrics and Node.Status().
	csBefore := db.CompactionStats()
	require.Greater(t, csBefore.L0Files, int64(0), "expected flushed L0 files in shared DB")
	require.Greater(t, csBefore.L0Bytes, int64(0), "expected flushed L0 bytes in shared DB")

	n.FlushMetrics(ctx, true)
	gotL0Files, _ := clusterMetricValue(t, "inngest_statestore_pebble_l0_files", map[string]string{"shard_kind": "kv"})
	gotL0Bytes, _ := clusterMetricValue(t, "inngest_statestore_pebble_l0_bytes", map[string]string{"shard_kind": "kv"})
	gotDebt, _ := clusterMetricValue(t, "inngest_statestore_pebble_compaction_debt_bytes", map[string]string{"shard_kind": "kv"})
	st := n.Status()
	csAfter := db.CompactionStats()

	// Compaction stats must match 1x DB (never 3x).
	require.LessOrEqual(t, gotL0Files, max(csBefore.L0Files, csAfter.L0Files))
	require.GreaterOrEqual(t, gotL0Files, min(csBefore.L0Files, csAfter.L0Files))
	require.LessOrEqual(t, gotL0Bytes, max(csBefore.L0Bytes, csAfter.L0Bytes))
	require.GreaterOrEqual(t, gotL0Bytes, min(csBefore.L0Bytes, csAfter.L0Bytes))
	require.LessOrEqual(t, gotDebt, int64(max(csBefore.EstimatedDebtBytes, csAfter.EstimatedDebtBytes)))
	require.LessOrEqual(t, st.PebbleL0Files, max(csBefore.L0Files, csAfter.L0Files))
	require.GreaterOrEqual(t, st.PebbleL0Files, min(csBefore.L0Files, csAfter.L0Files))
	require.LessOrEqual(t, st.PebbleCompactionDebtBytes, max(csBefore.EstimatedDebtBytes, csAfter.EstimatedDebtBytes))

	// Snapshot lifetime counters before mount/unmount/remount churn.
	snapCounters := func() [3]int64 {
		ws, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_write_stalls_total", nil)
		mb, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stalled_batches_total", map[string]string{"reason": "memtable"})
		mu, _ := clusterMetricValue(t, "inngest_statestore_kv_pebble_stall_duration_total", map[string]string{"reason": "memtable"})
		return [3]int64{ws, mb, mu}
	}
	beforeChurn := snapCounters()

	// (a) Mount a 4th KVGroup onto the already-live *pebblepool.DB -> 0 delta!
	g4 := openGroup(4)
	defer func() { _ = g4.Close() }()
	n.mu.Lock()
	n.replicas[4] = &mountedShard{shardID: 4, kind: ShardKindKV, kvGroup: g4}
	n.mu.Unlock()
	n.FlushMetrics(ctx, true)
	require.Equal(t, beforeChurn, snapCounters(), "mounting a new KVGroup on an existing DB must not re-add lifetime counters")

	// (b) Unmount g2 and g4, flush, then remount a new group on shardID=2 -> 0 delta!
	n.mu.Lock()
	delete(n.replicas, 2)
	delete(n.replicas, 4)
	n.mu.Unlock()
	n.FlushMetrics(ctx, true)
	g2b := openGroup(2)
	defer func() { _ = g2b.Close() }()
	n.mu.Lock()
	n.replicas[2] = &mountedShard{shardID: 2, kind: ShardKindKV, kvGroup: g2b}
	n.mu.Unlock()
	n.FlushMetrics(ctx, true)
	require.Equal(t, beforeChurn, snapCounters(), "unmounting and remounting a KVGroup must not re-add lifetime counters")

	// (c) Unmount ALL KVGroups while n.kvPool stays open, flush, then mount a fresh
	// group on the same *pebblepool.DB -> 0 delta!
	n.mu.Lock()
	clear(n.replicas)
	n.mu.Unlock()
	n.FlushMetrics(ctx, true)
	g5 := openGroup(5)
	defer func() { _ = g5.Close() }()
	n.mu.Lock()
	n.replicas[5] = &mountedShard{shardID: 5, kind: ShardKindKV, kvGroup: g5}
	n.mu.Unlock()
	n.FlushMetrics(ctx, true)
	require.Equal(t, beforeChurn, snapCounters(), "remounting after unmounting all KVGroups while kvPool is open must not re-add lifetime counters")

	// (d) When kvPool == nil (external DB), unmounting the last group prunes
	// prevKVPebbleHealth cleanly so closed/detached DBs are not retained forever.
	nExt := &Node{replicas: map[uint32]*mountedShard{1: {shardID: 1, kind: ShardKindKV, kvGroup: g1}}}
	nExt.FlushMetrics(ctx, true)
	nExt.metrics.flushMu.Lock()
	require.Len(t, nExt.metrics.prevKVPebbleHealth, 1)
	nExt.metrics.flushMu.Unlock()
	nExt.mu.Lock()
	delete(nExt.replicas, 1)
	nExt.mu.Unlock()
	nExt.FlushMetrics(ctx, true)
	nExt.metrics.flushMu.Lock()
	require.Empty(t, nExt.metrics.prevKVPebbleHealth, "external DB without kvPool must be pruned after unmount")
	nExt.metrics.flushMu.Unlock()

	// (e) After closeKVPool sets kvPoolClosed, racing FlushMetrics must not
	// re-insert closed *pebblepool.DB pointers into prevKVPebbleHealth.
	require.NoError(t, n.closeKVPool())
	n.metrics.flushMu.Lock()
	require.True(t, n.metrics.kvPoolClosed)
	require.Nil(t, n.metrics.prevKVPebbleHealth)
	n.metrics.flushMu.Unlock()
	n.FlushMetrics(ctx, true)
	n.metrics.flushMu.Lock()
	require.Nil(t, n.metrics.prevKVPebbleHealth, "FlushMetrics after closeKVPool must not re-insert closed DB pointers")
	n.metrics.flushMu.Unlock()
}

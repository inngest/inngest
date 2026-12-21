package cluster

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// metricsClockAdvancingFS wraps a sys.FileStore so each Fdatasync advances clk
// by delayNS, enabling deterministic verification of WAL fsync gauges.
type metricsClockAdvancingFS struct {
	sys.FileStore
	clk     *sim.SimClock
	delayNS atomic.Int64
}

func (c *metricsClockAdvancingFS) Open(name string) (sys.File, error) {
	f, err := c.FileStore.Open(name)
	if err != nil {
		return nil, err
	}
	return &metricsClockAdvancingFile{File: f, parent: c}, nil
}

type metricsClockAdvancingFile struct {
	sys.File
	parent *metricsClockAdvancingFS
}

func (f *metricsClockAdvancingFile) Fdatasync() error {
	if err := f.File.Fdatasync(); err != nil {
		return err
	}
	if d := time.Duration(f.parent.delayNS.Load()); d > 0 {
		f.parent.clk.Advance(d)
	}
	return nil
}

func TestMetricsOverloadDiskFullLabel(t *testing.T) {
	require.Equal(t, rejOverloadDiskFull, overloadRejectionReason(shard.OverloadDiskFull))
	require.Equal(t, "disk_full", overloadReasonLabel(shard.OverloadDiskFull))
	require.Equal(t, "disk_full", rejectionReasonNames[rejOverloadDiskFull])

	status, rej, isRej := classifyRPCError(&shard.OverloadError{
		Reason: shard.OverloadDiskFull,
		Detail: "node disk headroom below reserve",
	})
	require.Equal(t, statusOverlayFull, status)
	require.Equal(t, rejOverloadDiskFull, rej)
	require.True(t, isRej)

	// Verify recordClientRPC + FlushMetrics exports reason="disk_full" without mislabeling.
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	n, err := NewNode(NodeConfig{
		NodeID:         "n-diskfull-label",
		Addr:           "n-diskfull-label:9000",
		Clock:          clk,
		WALFS:          sim.NewSimFS(sim.NewRand(7301)),
		ShardFSFactory: makeQueueSimShardFSFactory(7300),
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	beforeRej, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "kv",
		"reason":     "disk_full",
	})

	n.metrics.recordClientRPC(opKVSet, shardKindIdxKV, &shard.OverloadError{Reason: shard.OverloadDiskFull}, 100, 0, 64)
	n.FlushMetrics(context.Background(), true)

	afterRej, ok := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{
		"shard_kind": "kv",
		"reason":     "disk_full",
	})
	require.True(t, ok)
	require.Equal(t, int64(1), afterRej-beforeRej)
}

func TestMetricsWALAdmissionAndDiskFull(t *testing.T) {
	testMetricsWALAdmission(t, 1)
}

func TestMetricsStripedWALAdmissionAndDiskFull(t *testing.T) {
	testMetricsWALAdmission(t, 4)
}

func testMetricsWALAdmission(t *testing.T, stripes int) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_001_000, 0))
	walFS := &metricsClockAdvancingFS{
		FileStore: sim.NewSimFS(sim.NewRand(7311)),
		clk:       clk,
	}
	const initBWLimit int64 = 16 << 20

	n, err := NewNode(NodeConfig{
		NodeID:                      "n-admission-wal",
		Addr:                        "n-admission-wal:9000",
		Clock:                       clk,
		WALFS:                       walFS,
		WALStripes:                  stripes,
		WALDelay:                    10 * time.Second,
		DiskRejectUsedPct:           90,
		ShardFSFactory:              makeQueueSimShardFSFactory(7310),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		IdemPebbleCacheBytes:        64 << 20,
		IdemPebbleFS:                vfs.NewMem(),
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        8 << 20,
		KVMemTableBytes:             1 << 20,
		KVPebbleFS:                  vfs.NewMem(),
		QueueColdIndexMemTableBytes: 1 << 20,
		QueuePebbleFS:               vfs.NewMem(),
		CatchupBandwidthBytesPerSec: initBWLimit,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	// Mount all 4 shard kinds: Run, Idem, KV, Queue.
	rows := []ShardRow{
		{ShardID: 1, Kind: ShardKindRun},
		{ShardID: 2, Kind: ShardKindIdem},
		{ShardID: 3, Kind: ShardKindKV},
		{ShardID: 4, Kind: ShardKindQueue},
	}
	_, mountErrs, _ := n.mountShardsParallel(rows)
	for _, row := range rows {
		require.NoError(t, mountErrs[row.ShardID], "mount shard %d (%s)", row.ShardID, row.Kind)
	}

	// Verify all 4 runtimes are reachable via mountedShardRuntime.
	n.mu.RLock()
	rts := make([]*shard.Runtime, 0, len(rows))
	for _, row := range rows {
		rt := mountedShardRuntime(n.replicas[row.ShardID])
		require.NotNil(t, rt, "expected runtime for shard %d (%s)", row.ShardID, row.Kind)
		rts = append(rts, rt)
	}
	n.mu.RUnlock()

	// Window 1: perform two synced WAL flushes with distinct deterministic fsync
	// latencies (3500 us, then 600 us) so wal_fsync_last_us == 600 and
	// windowed wal_fsync_max_us == 3500.
	// write directly to an unmounted shard.  a write to a mounted shard
	// advances its WAL past its runtime and fences it before admission.
	const pendingShard = 101
	require.NoError(t, n.walLayout.Bind(pendingShard))
	w := n.shardWAL(pendingShard)
	require.NotNil(t, w)
	walFS.delayNS.Store(3500 * int64(time.Microsecond))
	_, err = w.Append(wal.Record{ShardID: pendingShard, Term: 1, LSN: 1, Type: wal.RecCreateRun, Payload: []byte("init-1")})
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	walFS.delayNS.Store(600 * int64(time.Microsecond))
	_, err = w.Append(wal.Record{ShardID: pendingShard, Term: 1, LSN: 2, Type: wal.RecSaveStep, Payload: []byte("init-2")})
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	// Append a buffered record without flushing so wal_pending_bytes > 0.
	pendingPayload := bytes.Repeat([]byte("p"), 2048)
	_, err = w.Append(wal.Record{ShardID: pendingShard, Term: 1, LSN: 3, Type: wal.RecSaveStep, Payload: pendingPayload})
	require.NoError(t, err)
	wantPending := int64(w.Stats().PendingBytes)
	require.Greater(t, wantPending, int64(0))

	// Snapshot initial window metrics & counter baselines before tripping disk_full.
	n.FlushMetrics(ctx, true)
	baseDiskFullRej, _ := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "disk_full"})
	baseWALPendingRej, _ := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "wal_pending"})

	// Verify initial disk_full == 0 for both volumes (start of 0 -> 1 -> 0 transition), wal_pending_bytes > 0,
	// exact non-zero window-1 fsync gauges, and arena_over_limit_bytes for run & queue.
	for _, vol := range []string{"wal", "data"} {
		gotDiskFullInit, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": vol})
		require.True(t, ok, "expected inngest_statestore_disk_full{volume=%s}", vol)
		require.Equal(t, int64(0), gotDiskFullInit, "volume=%s", vol)
	}
	require.False(t, n.DiskFull())
	require.False(t, n.WALHalted())

	gotPendingInit, ok := clusterGaugeValue(t, "inngest_statestore_wal_pending_bytes", nil)
	require.True(t, ok)
	require.Equal(t, wantPending, gotPendingInit)

	gotFsyncLastWin1, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_last_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(600), gotFsyncLastWin1)

	gotFsyncMaxWin1, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_max_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(3500), gotFsyncMaxWin1)
	require.Greater(t, gotFsyncMaxWin1, gotFsyncLastWin1)

	for _, kind := range []string{"run", "queue"} {
		v, ok := clusterGaugeValue(t, "inngest_statestore_arena_over_limit_bytes", map[string]string{"kind": kind})
		require.True(t, ok, "expected inngest_statestore_arena_over_limit_bytes for kind=%s", kind)
		require.GreaterOrEqual(t, v, int64(0))
	}
	require.GreaterOrEqual(t, n.Status().ArenaOverLimitBytes, int64(0))

	// 1. Trip disk_full on the node WAL coordinator and trigger 1 rejection on each of the 4 shard kinds.
	// No WAL fsync occurs during this window, so wal_fsync_max_us must drop to 0 on this tick!
	n.walCoord.UpdateDiskSpace(5<<20, 100<<20) // 95% used -> diskFull=true
	for _, rt := range rts {
		require.NoError(t, rt.Unfence(1))
		_, stageErr := rt.Stage([]byte("disk-full-test"))
		var oe *shard.OverloadError
		require.ErrorAs(t, stageErr, &oe)
		require.Equal(t, shard.OverloadDiskFull, oe.Reason)
	}

	stFull := n.Status()
	require.True(t, stFull.DiskFull, "Node.Status().DiskFull must reflect tripped disk-full latch")
	require.True(t, stFull.WALDiskFull, "Node.Status().WALDiskFull must reflect tripped WAL volume")
	require.False(t, stFull.DataDiskFull, "Node.Status().DataDiskFull must remain false when only WAL tripped")
	require.True(t, n.DiskFull(), "Node.DiskFull() must reflect tripped disk-full latch")

	n.FlushMetrics(ctx, true)

	gotPending, ok := clusterGaugeValue(t, "inngest_statestore_wal_pending_bytes", nil)
	require.True(t, ok)
	require.Equal(t, wantPending, gotPending)

	gotFsyncLastIdle, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_last_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(600), gotFsyncLastIdle)

	gotFsyncMaxIdle, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_max_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), gotFsyncMaxIdle, "wal_fsync_max_us must drop to 0 on an idle reporting window (not lifetime peak)")

	gotDiskFullWAL, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotDiskFullWAL)
	gotDiskFullData, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "data"})
	require.True(t, ok)
	require.Equal(t, int64(0), gotDiskFullData)

	gotBWLimit, ok := clusterGaugeValue(t, "inngest_statestore_catchup_bandwidth_limit_bytes_per_sec", nil)
	require.True(t, ok)
	require.Equal(t, initBWLimit, gotBWLimit)

	gotDiskFullRej, ok := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "disk_full"})
	require.True(t, ok)
	require.Equal(t, int64(len(rows)), gotDiskFullRej-baseDiskFullRej, "expected 1 disk_full rejection from each of the 4 shard kinds")

	// Second FlushMetrics without new rejections must not double-count.
	n.FlushMetrics(ctx, true)
	gotDiskFullRej2, _ := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "disk_full"})
	require.Equal(t, gotDiskFullRej, gotDiskFullRej2)

	// 2. Recover disk_full, set tight WAL pending cap, and trigger 1 wal_pending rejection on all 4 shard kinds.
	n.walCoord.UpdateDiskSpace(90<<20, 100<<20) // 10% used -> diskFull=false
	n.walCoord.SetMaxWALPendingBytes(1)
	for _, rt := range rts {
		_, stageErr := rt.Stage([]byte("wal-pending-test"))
		var oe *shard.OverloadError
		require.ErrorAs(t, stageErr, &oe)
		require.Equal(t, shard.OverloadWALPending, oe.Reason)
	}

	// Update catchup limiter rate dynamically and confirm gauge tracks it.
	const updatedBWLimit int64 = 32 << 20
	n.catchupLimiter.SetRate(updatedBWLimit)

	require.False(t, n.Status().DiskFull)
	require.False(t, n.DiskFull())
	n.FlushMetrics(ctx, true)

	gotDiskFullAfter, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(0), gotDiskFullAfter)

	gotWALPendingRej, ok := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "wal_pending"})
	require.True(t, ok)
	require.Equal(t, int64(len(rows)), gotWALPendingRej-baseWALPendingRej, "expected 1 wal_pending rejection from each of the 4 shard kinds")

	gotBWLimitUpdated, ok := clusterGaugeValue(t, "inngest_statestore_catchup_bandwidth_limit_bytes_per_sec", nil)
	require.True(t, ok)
	require.Equal(t, updatedBWLimit, gotBWLimitUpdated)

	// Window 2: flush WAL with a smaller fsync duration (400 us) -> pending bytes
	// returns to 0 and wal_fsync_max_us reflects the new window's peak (400 us < 3500 us).
	walFS.delayNS.Store(400 * int64(time.Microsecond))
	require.NoError(t, w.Flush())
	n.FlushMetrics(ctx, true)
	gotPendingZero, ok := clusterGaugeValue(t, "inngest_statestore_wal_pending_bytes", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), gotPendingZero)

	gotFsyncLastWin2, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_last_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(400), gotFsyncLastWin2)

	gotFsyncMaxWin2, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_max_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(400), gotFsyncMaxWin2)

	// Next idle reporting tick resets wal_fsync_max_us to 0 again.
	n.FlushMetrics(ctx, true)
	gotFsyncMaxWin2Idle, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_max_us", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), gotFsyncMaxWin2Idle)

	// Shutdown flush must zero live gauges cleanly.
	n.FlushMetrics(ctx, false)
	for _, name := range []string{
		"inngest_statestore_wal_pending_bytes",
		"inngest_statestore_wal_fsync_last_us",
		"inngest_statestore_wal_fsync_max_us",
		"inngest_statestore_catchup_bandwidth_limit_bytes_per_sec",
	} {
		v, ok := clusterGaugeValue(t, name, nil)
		require.True(t, ok, "expected gauge %s to be emitted on shutdown flush", name)
		require.Equal(t, int64(0), v, "expected gauge %s == 0 on shutdown flush", name)
	}
	for _, vol := range []string{"wal", "data"} {
		for _, name := range []string{
			"inngest_statestore_disk_free_bytes",
			"inngest_statestore_disk_total_bytes",
			"inngest_statestore_disk_full",
		} {
			v, ok := clusterGaugeValue(t, name, map[string]string{"volume": vol})
			require.True(t, ok, "expected %s{volume=%s} on shutdown flush", name, vol)
			require.Equal(t, int64(0), v, "expected %s{volume=%s} == 0 on shutdown flush", name, vol)
		}
	}
	for _, kind := range []string{"run", "queue"} {
		v, ok := clusterGaugeValue(t, "inngest_statestore_arena_over_limit_bytes", map[string]string{"kind": kind})
		require.True(t, ok, "expected arena_over_limit_bytes{%s} on shutdown flush", kind)
		require.Equal(t, int64(0), v, "expected arena_over_limit_bytes{%s} == 0 on shutdown flush", kind)
	}

	assertLowCardinalityTags(t)
}

func TestMetricsPebbleCompactionAcrossKVIdemQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_002_000, 0))

	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-admission-pebble", Addr: "n-admission-pebble:9000", AZ: "az-a", BootID: "boot-pebble"},
		},
		RF:             1,
		NumRunShards:   1,
		NumIdemShards:  1,
		NumKVShards:    1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)

	n, err := NewNode(NodeConfig{
		PebbleMaxConcurrentCompactions: 2,

		NodeID:                      "n-admission-pebble",
		Addr:                        "n-admission-pebble:9000",
		BootID:                      "boot-pebble",
		Clock:                       clk,
		Coordinator:                 coord,
		Transport:                   mt.Client("n-admission-pebble:9000"),
		WALFS:                       sim.NewSimFS(sim.NewRand(7321)),
		ShardFSFactory:              makeQueueSimShardFSFactory(7320),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		IdemPebbleCacheBytes:        64 << 20,
		IdemPebbleFS:                vfs.NewMem(),
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        8 << 20,
		KVMemTableBytes:             1 << 20,
		KVPebbleFS:                  vfs.NewMem(),
		QueueColdIndexMemTableBytes: 1 << 20,
		QueuePebbleFS:               vfs.NewMem(),
	})
	require.NoError(t, err)
	mt.Register("n-admission-pebble:9000", n.HandleRPC)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = n.Close()
		}
	})

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	checkScheduler := func(limit, registered int64) {
		t.Helper()
		for suffix, want := range map[string]int64{
			"limit":          limit,
			"registered_dbs": registered,
			"slots_in_use":   0,
			"waiting_dbs":    0,
		} {
			value, ok := clusterGaugeValue(t, "inngest_statestore_pebble_compaction_"+suffix, nil)
			require.True(t, ok, suffix)
			require.Equal(t, want, value, suffix)
		}
	}
	n.FlushMetrics(ctx, true)
	// 1 Idem DB + DefaultKVNumDBs (4) KV pool DBs + 1 Queue ColdIndex DB = 6.
	checkScheduler(2, 2+int64(pebblepool.DefaultKVNumDBs))

	// Grant primary leases to all mounted RF=1 replicas so writes commit immediately.
	n.mu.RLock()
	kvSID := tbl.KVShardIDs[0]
	idemSID := tbl.IdemShardIDs[0]
	qSID := tbl.QueueShardIDs[0]
	kvMS := n.replicas[kvSID]
	idemMS := n.replicas[idemSID]
	qMS := n.replicas[qSID]
	for _, ms := range n.replicas {
		if ms.replica != nil {
			sent := ms.replica.OnReportSent()
			ms.replica.OnReportAck(sent, 30*time.Second, clk.NowMS())
		}
	}
	n.mu.RUnlock()

	require.NotNil(t, kvMS)
	require.NotNil(t, idemMS)
	require.NotNil(t, qMS)
	kvShard := kvMS.kvGroup
	idemShard := idemMS.idem
	qShard := qMS.queue
	require.NotNil(t, kvShard)
	require.NotNil(t, idemShard)
	require.NotNil(t, qShard)

	// 1. Seed KV Pebble with multiple flushed batches so L0 SSTables exist.
	for batch := range 3 {
		for i := range 20 {
			_, setErr := kvShard.Table().Set(ctx, kvstore.SetReq{
				Key:   makeTestTenantKey(kvstore.KindValue, "tenant-pebble", "ns-pebble", fmt.Sprintf("k-%d-%03d", batch, i)),
				Value: bytes.Repeat([]byte("v"), 512),
				TTL:   time.Hour,
			})
			require.NoError(t, setErr)
		}
		require.NoError(t, n.walCoord.WAL().Flush())
		_, dur, _, _ := kvShard.WALState()
		require.NoError(t, kvShard.FlushForSnapshot(ctx, dur, 0))
	}

	// 2. Seed Idem Pebble with multiple flushed batches so L0 SSTables exist.
	for batch := range 3 {
		for i := range 20 {
			_, _, claimErr := idemShard.Claim(ctx, "acct-pebble", fmt.Sprintf("idem-key-%d-%03d", batch, i), ulid.Make(), time.Hour)
			require.NoError(t, claimErr)
		}
		require.NoError(t, n.walCoord.WAL().Flush())
		_, dur, _, _ := idemShard.WALState()
		require.NoError(t, idemShard.FileSnapshotStore().FlushForSnapshot(ctx, dur, 0))
	}

	// 3. Seed Queue PebbleColdIndex with flushed L0 SSTables.
	pIdx, ok := qShard.shard.Table().ColdIndex().(*queueengine.PebbleColdIndex)
	require.True(t, ok, "expected mounted QueueShard to use *queueengine.PebbleColdIndex")
	nowMS := clk.NowMS()
	gid := ulid.MustNew(uint64(nowMS), nil)
	ptrHash := queue.PointerHash{0x12, 0x34, 0x56, 0x78}
	// one flush leaves a file in L0.  multiple overlapping files can
	// compact before the metrics scrape reads them.
	{
		const epoch = uint64(1)
		entries := make([]queueengine.ColdIndexEntry, 0, 20)
		for i := range 20 {
			id := []byte(fmt.Sprintf("q-pebble-e%d-i%03d", epoch, i))
			entries = append(entries, queueengine.ColdIndexEntry{
				ItemIDHash:  queue.HashItemID(id),
				GroupID:     gid,
				PointerHash: ptrHash,
				AtMS:        nowMS + int64(epoch*100+uint64(i)),
				EnqueueLSN:  epoch*100 + uint64(i) + 1,
				MutLSN:      epoch*100 + uint64(i) + 1,
				ColdLoc:     coldqueue.ColdLocHint{BlockID: uint32(epoch), BlockEpoch: epoch, Valid: true},
				SpillEpoch:  epoch,
				ItemID:      id,
			})
		}
		require.NoError(t, pIdx.PutBatch(epoch, entries))
		require.NoError(t, pIdx.Flush(ctx))
	}

	// Direct stats sanity check across all 3 Pebble stores.
	kvCS, ok := kvPebbleCompactionStats(kvShard)
	require.True(t, ok)
	idemCS, ok := idemPebbleCompactionStats(idemShard)
	require.True(t, ok)
	qCS, ok := queuePebbleCompactionStats(qShard)
	require.True(t, ok)

	// Verify all 3 Pebble stores produced non-empty L0 state.
	require.Greater(t, kvCS.l0Files, int64(0), "expected KV Pebble L0 files > 0 after 3 flushes")
	require.Greater(t, idemCS.l0Files, int64(0), "expected Idem Pebble L0 files > 0 after 3 flushes")
	require.Greater(t, qCS.l0Files, int64(0), "expected Queue PebbleColdIndex L0 files > 0 after flush")
	require.Greater(t, kvCS.l0Bytes, int64(0), "expected KV Pebble L0 bytes > 0 after 3 flushes")
	require.Greater(t, idemCS.l0Bytes, int64(0), "expected Idem Pebble L0 bytes > 0 after 3 flushes")
	require.Greater(t, qCS.l0Bytes, int64(0), "expected Queue PebbleColdIndex L0 bytes > 0 after flush")

	// FlushMetrics and unconditionally assert non-zero L0 files, L0 bytes, and
	// L0 sublevels on the exported gauges for every Pebble store (kv, idem, queue).
	n.FlushMetrics(ctx, true)
	for _, kind := range []string{"kv", "idem", "queue"} {
		tags := map[string]string{"shard_kind": kind}

		debt, ok := clusterGaugeValue(t, "inngest_statestore_pebble_compaction_debt_bytes", tags)
		require.True(t, ok, "missing debt gauge for %s", kind)
		require.GreaterOrEqual(t, debt, int64(0))

		inProg, ok := clusterGaugeValue(t, "inngest_statestore_pebble_compaction_in_progress_bytes", tags)
		require.True(t, ok, "missing in_progress gauge for %s", kind)
		require.GreaterOrEqual(t, inProg, int64(0))

		l0Files, ok := clusterGaugeValue(t, "inngest_statestore_pebble_l0_files", tags)
		require.True(t, ok, "missing l0_files gauge for %s", kind)
		require.Greater(t, l0Files, int64(0), "expected exported pebble_l0_files > 0 for %s", kind)

		l0Sub, ok := clusterGaugeValue(t, "inngest_statestore_pebble_l0_sublevels_max", tags)
		require.True(t, ok, "missing l0_sublevels_max gauge for %s", kind)
		require.GreaterOrEqual(t, l0Sub, int64(1), "expected exported pebble_l0_sublevels_max >= 1 for %s", kind)

		l0Bytes, ok := clusterGaugeValue(t, "inngest_statestore_pebble_l0_bytes", tags)
		require.True(t, ok, "missing l0_bytes gauge for %s", kind)
		require.Greater(t, l0Bytes, int64(0), "expected exported pebble_l0_bytes > 0 for %s", kind)
	}

	st := n.Status()
	require.Greater(t, st.PebbleL0Files, int64(0), "expected Node.Status().PebbleL0Files > 0")

	require.Equal(t, 2, st.PebbleCompactionLimit)
	require.Equal(t, 2+pebblepool.DefaultKVNumDBs, st.PebbleCompactionRegisteredDBs)
	n.FlushMetrics(ctx, false)
	checkScheduler(0, 0)
	for _, kind := range []string{"kv", "idem", "queue"} {
		tags := map[string]string{"shard_kind": kind}
		for _, metricName := range []string{
			"inngest_statestore_pebble_compaction_debt_bytes",
			"inngest_statestore_pebble_compaction_in_progress_bytes",
			"inngest_statestore_pebble_l0_files",
			"inngest_statestore_pebble_l0_sublevels_max",
			"inngest_statestore_pebble_l0_bytes",
		} {
			v, ok := clusterGaugeValue(t, metricName, tags)
			require.True(t, ok, "expected %s{%s} on shutdown flush", metricName, kind)
			require.Equal(t, int64(0), v, "expected %s{%s} == 0 on shutdown flush", metricName, kind)
		}
	}

	// Exercise concurrent stats collection + FlushMetrics + Status racing with Close() under -race.
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range 100 {
				_, _ = kvPebbleCompactionStats(kvShard)
				_, _ = idemPebbleCompactionStats(idemShard)
				_, _ = queuePebbleCompactionStats(qShard)
				_ = n.Status()
				n.FlushMetrics(ctx, true)
			}
		}()
	}
	close(start)
	require.NoError(t, n.Close())
	closed = true
	wg.Wait()

	// After Close(), all helpers must safely return zero values without panicking.
	afterKV, _ := kvPebbleCompactionStats(kvShard)
	require.Equal(t, pebbleCompactionStats{}, afterKV)
	afterIdem, okIdem := idemPebbleCompactionStats(idemShard)
	require.False(t, okIdem)
	require.Equal(t, pebbleCompactionStats{}, afterIdem)
	afterQueue, _ := queuePebbleCompactionStats(qShard)
	require.Equal(t, pebbleCompactionStats{}, afterQueue)
}

// metricsChunkSnapStore wraps an IdemStore with a deterministic multi-chunk file
// snapshot and optional read hook so tests can assert per-chunk TX/RX streaming
// counters mid-transfer (before RunFullCatchup finishes).
type metricsChunkSnapStore struct {
	*IdemStore
	fileData  []byte
	onRead    func(callNum int, off int64)
	readCount atomic.Int32

	mu       sync.Mutex
	pinned   []byte
	incoming []byte
}

var _ FileSnapshotStore = (*metricsChunkSnapStore)(nil)

func (s *metricsChunkSnapStore) SnapshotEngineTag() string { return "admission-chunk-test/1" }

func (s *metricsChunkSnapStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s.SetCommittedLSN(snapLSN)
	return ctx.Err()
}

func (s *metricsChunkSnapStore) PinSnapshotWithHandle(snapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	s.mu.Lock()
	s.pinned = bytes.Clone(s.fileData)
	s.mu.Unlock()
	files := []SnapshotFile{{
		Family: SnapshotFamilyBlock,
		Name:   "chunked.bin",
		Size:   int64(len(s.fileData)),
	}}
	unpin := func() {
		s.mu.Lock()
		s.pinned = nil
		s.mu.Unlock()
	}
	return 1, snapLSN, files, unpin, nil
}

func (s *metricsChunkSnapStore) ReadSnapshotChunkForPin(_ uint64, _ SnapshotFileFamily, _ string, off int64, buf []byte) (int, error) {
	call := int(s.readCount.Add(1))
	if s.onRead != nil {
		s.onRead(call, off)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if int(off) >= len(s.pinned) {
		return 0, nil
	}
	return copy(buf, s.pinned[off:]), nil
}

func (s *metricsChunkSnapStore) WipeForInstall() error {
	s.mu.Lock()
	s.incoming = make([]byte, len(s.fileData))
	s.mu.Unlock()
	return nil
}

func (s *metricsChunkSnapStore) WriteSnapshotChunk(_ SnapshotFileFamily, _ string, off int64, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if int(off)+len(data) > len(s.incoming) {
		grown := make([]byte, int(off)+len(data))
		copy(grown, s.incoming)
		s.incoming = grown
	}
	copy(s.incoming[off:], data)
	return nil
}

func (s *metricsChunkSnapStore) FinalizeSnapshotFile(_ SnapshotFileFamily, _ string, _ uint32) error {
	return nil
}

func (s *metricsChunkSnapStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return s.Restore(nil, term, snapLSN, prefixHash)
}

func (s *metricsChunkSnapStore) AbortSnapshotInstall() {}

func TestMetricsCatchupStreamBandwidthPerChunk(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_003_000, 0))
	const (
		chunkSize int = 4 << 10  // 4 KiB per chunk
		totalSize int = 20 << 10 // 5 chunks total
	)

	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-primary-bw", Addr: "n-primary-bw:9000", AZ: "az-a", BootID: "boot-p"},
			{ID: "n-follower-bw", Addr: "n-follower-bw:9000", AZ: "az-b", BootID: "boot-f"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	require.NoError(t, err)
	shardID := tbl.IdemShardIDs[0]
	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	primaryID := row.Primary
	followerID := row.Replicas[1]
	if followerID == primaryID {
		followerID = row.Replicas[0]
	}
	primaryAddr := primaryID + ":9000"
	followerAddr := followerID + ":9000"

	// Shrink ISR so primary writes commit without waiting on follower.
	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: primaryID,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)

	// Create two Nodes to provide nodeMetrics, Status, WALCoord, and CatchupLimiter.
	pNode, err := NewNode(NodeConfig{
		NodeID:                      primaryID,
		Addr:                        primaryAddr,
		Clock:                       clk,
		WALFS:                       sim.NewSimFS(sim.NewRand(7331)),
		ShardFSFactory:              makeQueueSimShardFSFactory(7330),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		CatchupBandwidthBytesPerSec: 8 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pNode.Close() })

	fNode, err := NewNode(NodeConfig{
		NodeID:                      followerID,
		Addr:                        followerAddr,
		Clock:                       clk,
		WALFS:                       sim.NewSimFS(sim.NewRand(7341)),
		ShardFSFactory:              makeQueueSimShardFSFactory(7340),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		CatchupBandwidthBytesPerSec: 8 << 20,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fNode.Close() })

	pIdem, err := NewIdemStore(IdemStoreConfig{
		ShardID:        shardID,
		Clock:          clk,
		WALCoord:       pNode.walCoord,
		SnapFS:         sim.NewSimFS(sim.NewRand(7332)),
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = pIdem.Close() })

	fIdem, err := NewIdemStore(IdemStoreConfig{
		ShardID:        shardID,
		Clock:          clk,
		WALCoord:       fNode.walCoord,
		SnapFS:         sim.NewSimFS(sim.NewRand(7342)),
		DefaultTTL:     24 * time.Hour,
		CommitTracking: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = fIdem.Close() })

	fileData := bytes.Repeat([]byte("chunk-bw-data-01"), totalSize/16)

	var (
		midObserved atomic.Bool
		midTX       atomic.Uint64
		midRX       atomic.Uint64
		midMetricTX atomic.Int64
		midMetricRX atomic.Int64
	)

	baseTXMetric, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
	baseRXMetric, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})

	pSnap := &metricsChunkSnapStore{
		IdemStore: pIdem,
		fileData:  fileData,
		onRead: func(callNum int, _ int64) {
			// On chunk #2, chunk #1 has ALREADY been sent by primary AND received+written
			// by follower, while chunks #2..#5 have NOT been transferred yet!
			if callNum == 2 {
				midTX.Store(pNode.Status().CatchupStreamTXBytes)
				midRX.Store(fNode.Status().CatchupStreamRXBytes)
				pNode.FlushMetrics(ctx, true)
				fNode.FlushMetrics(ctx, true)
				txVal, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
				rxVal, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})
				midMetricTX.Store(txVal - baseTXMetric)
				midMetricRX.Store(rxVal - baseRXMetric)
				midObserved.Store(true)
			}
		},
	}
	fSnap := &metricsChunkSnapStore{
		IdemStore: fIdem,
		fileData:  fileData,
	}

	mt := NewMemTransport(clk)
	pRep, err := NewReplica(ReplicaConfig{
		ShardID:        shardID,
		Kind:           ShardKindIdem,
		NodeID:         primaryID,
		BootID:         row.PrimaryBootID,
		SelfAddr:       primaryAddr,
		Clock:          clk,
		WALCoord:       pNode.walCoord,
		Coordinator:    coord,
		Transport:      mt.Client(primaryAddr),
		Store:          pSnap,
		CatchupLimiter: pNode.catchupLimiter,
		metrics:        &pNode.metrics,
	})
	require.NoError(t, err)
	mt.Register(primaryAddr, pRep.HandleRPC)
	t.Cleanup(pRep.Stop)

	followerBootID := "boot-f"
	if nr, ok := tbl.Node(followerID); ok && nr.BootID != "" {
		followerBootID = nr.BootID
	}
	fRep, err := NewReplica(ReplicaConfig{
		ShardID:           shardID,
		Kind:              ShardKindIdem,
		NodeID:            followerID,
		BootID:            followerBootID,
		SelfAddr:          followerAddr,
		Clock:             clk,
		WALCoord:          fNode.walCoord,
		Coordinator:       coord,
		Transport:         mt.Client(followerAddr),
		Store:             fSnap,
		CatchupChunkBytes: chunkSize,
		CatchupLimiter:    fNode.catchupLimiter,
		metrics:           &fNode.metrics,
	})
	require.NoError(t, err)
	mt.Register(followerAddr, fRep.HandleRPC)
	t.Cleanup(fRep.Stop)

	require.NoError(t, fRep.ApplyTable(ctx, tbl))
	require.NoError(t, pRep.ApplyTable(ctx, tbl))
	sent := pRep.OnReportSent()
	pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())

	// Seed one committed claim on primary so snapLSN > 0.
	_, _, err = pIdem.Claim(ctx, "acct-bw", "seed-key", ulid.Make(), time.Hour)
	require.NoError(t, err)
	require.NoError(t, pNode.walCoord.WAL().Flush())
	_, dur, _, _ := pIdem.WALState()
	pIdem.SetCommittedLSN(dur)

	// Run full snapshot catchup (5 sequential chunks of 4 KiB).
	catchupFS := sim.NewSimFS(sim.NewRand(7360))
	require.NoError(t, fRep.RunFullCatchup(ctx, primaryAddr, catchupFS))

	// Verify mid-transfer observation proved per-chunk streaming (before completion!).
	require.True(t, midObserved.Load(), "expected chunk #2 read hook to observe mid-transfer counters")
	require.Equal(t, uint64(chunkSize), midTX.Load(), "primary TX must equal 1 chunk mid-transfer")
	require.Equal(t, uint64(chunkSize), midRX.Load(), "follower RX must equal 1 chunk mid-transfer")
	require.Equal(t, int64(chunkSize), midMetricTX.Load(), "OTel TX stream metric must advance per chunk before completion")
	require.Equal(t, int64(chunkSize), midMetricRX.Load(), "OTel RX stream metric must advance per chunk before completion")

	// Verify final cumulative NodeStatus and OTel deltas match full transfer.
	require.Equal(t, uint64(totalSize), pNode.Status().CatchupStreamTXBytes)
	require.Equal(t, uint64(totalSize), fNode.Status().CatchupStreamRXBytes)

	pNode.FlushMetrics(ctx, true)
	fNode.FlushMetrics(ctx, true)

	finalTX, ok := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
	require.True(t, ok)
	require.Equal(t, int64(totalSize), finalTX-baseTXMetric)

	finalRX, ok := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})
	require.True(t, ok)
	require.Equal(t, int64(totalSize), finalRX-baseRXMetric)

	// Subsequent FlushMetrics without new chunks must not double-count.
	pNode.FlushMetrics(ctx, true)
	fNode.FlushMetrics(ctx, true)
	finalTX2, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
	finalRX2, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})
	require.Equal(t, finalTX, finalTX2)
	require.Equal(t, finalRX, finalRX2)
}

func TestDiskSpaceConsistencyBetweenStatusAndMetrics(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_004_000, 0))

	// Configure a Node with a real DataDir (on the host volume) plus an active
	// WAL coordinator disk-space tracker. Do not call Start() so the background
	// probe loop does not overwrite our simulated split-WAL-volume snapshot.
	n, err := NewNode(NodeConfig{
		NodeID:            "n-admission-disk-consistency",
		Addr:              "n-admission-disk-consistency:9000",
		DataDir:           t.TempDir(),
		Clock:             clk,
		WALFS:             sim.NewSimFS(sim.NewRand(7351)),
		DiskRejectUsedPct: 90,
		KeyTTL:            time.Hour,
		ClaimTTL:          time.Hour,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	// Before WAL disk-space snapshot is populated (total == 0), both Status()
	// and FlushMetrics() fall back to DataDir's filesystem stats for the data volume.
	stFallback := n.Status()
	require.Greater(t, stFallback.DiskTotalBytes, uint64(0))
	require.Greater(t, stFallback.DataDiskTotalBytes, uint64(0))
	require.Equal(t, uint64(0), stFallback.WALDiskTotalBytes)
	require.False(t, stFallback.DiskFull)

	n.FlushMetrics(ctx, true)
	gotTotalFallback, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "data"})
	require.True(t, ok)
	require.Greater(t, gotTotalFallback, int64(0))
	gotWALTotalInit, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(0), gotWALTotalInit)

	// Simulate a split WAL volume that is 95% full (5 MiB free / 100 MiB total),
	// distinct from DataDir's host filesystem. Status() reports combined + per-volume
	// snapshots, and FlushMetrics() reports volume="wal" tripped while volume="data" stays healthy.
	const (
		walFree  uint64 = 5 << 20
		walTotal uint64 = 100 << 20
	)
	n.walCoord.UpdateDiskSpace(walFree, walTotal)

	st := n.Status()
	require.True(t, st.DiskFull)
	require.Equal(t, walFree, st.DiskFreeBytes)
	require.Equal(t, walTotal, st.DiskTotalBytes)
	require.Equal(t, walFree, st.WALDiskFreeBytes)
	require.Equal(t, walTotal, st.WALDiskTotalBytes)
	require.True(t, st.WALDiskFull)
	require.False(t, st.DataDiskFull)
	require.Greater(t, st.DataDiskTotalBytes, uint64(0))

	n.FlushMetrics(ctx, true)
	gotFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(walFree), gotFree)

	gotTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(walTotal), gotTotal)

	gotDiskFull, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotDiskFull)

	gotDataDiskFullInit, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "data"})
	require.True(t, ok)
	require.Equal(t, int64(0), gotDataDiskFullInit)

	// Now recover the WAL volume (90 MiB free / 100 MiB total) while tripping
	// the separate DataDir volume (10 MiB free / 200 MiB total -> 95% used).
	// Status() surfaces the more-constrained DataDir in combined fields plus both
	// independent per-volume snapshots, and FlushMetrics() emits each volume independently.
	const (
		dataFree  uint64 = 10 << 20
		dataTotal uint64 = 200 << 20
	)
	n.walCoord.UpdateDiskSpace(90<<20, 100<<20)
	n.walCoord.UpdateDataDiskSpace(dataFree, dataTotal)

	stData := n.Status()
	require.True(t, stData.DiskFull)
	require.Equal(t, dataFree, stData.DiskFreeBytes)
	require.Equal(t, dataTotal, stData.DiskTotalBytes)
	require.Equal(t, uint64(90<<20), stData.WALDiskFreeBytes)
	require.Equal(t, uint64(100<<20), stData.WALDiskTotalBytes)
	require.False(t, stData.WALDiskFull)
	require.Equal(t, dataFree, stData.DataDiskFreeBytes)
	require.Equal(t, dataTotal, stData.DataDiskTotalBytes)
	require.True(t, stData.DataDiskFull)

	n.FlushMetrics(ctx, true)
	gotWALFreeRec, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(90<<20), gotWALFreeRec)
	gotWALFullRec, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "wal"})
	require.True(t, ok)
	require.Equal(t, int64(0), gotWALFullRec)

	gotDataFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "data"})
	require.True(t, ok)
	require.Equal(t, int64(dataFree), gotDataFree)

	gotDataTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "data"})
	require.True(t, ok)
	require.Equal(t, int64(dataTotal), gotDataTotal)

	gotDataDiskFull, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "data"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotDataDiskFull)
}

func TestDiskSpaceIndependentWALSubdirProbing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_004_500, 0))

	t.Run("refreshDiskSpace probes DataDir independently when WALDir is unset", func(t *testing.T) {
		dataDir := t.TempDir()
		// the WAL volume has a fixed size, so the result does not depend on
		// the free space of the disk that runs the test.
		walFS := sim.NewSimFS(sim.NewRand(1))
		walFS.SetCapacityLimit(1 << 30)
		n, err := NewNode(NodeConfig{
			NodeID:            "n-split-mount-refresh",
			Addr:              "n-split-mount-refresh:9000",
			DataDir:           dataDir,
			WALFS:             walFS,
			Clock:             clk,
			DiskRejectUsedPct: 90,
			KeyTTL:            time.Hour,
			ClaimTTL:          time.Hour,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		// Simulate <DataDir> being on a nearly full mount (95% used) while
		// the WAL is on a separate healthy mount.
		const (
			dataFree  uint64 = 5 << 20
			dataTotal uint64 = 100 << 20
		)
		var probedPaths []string
		n.diskSpaceProbe = func(dir string) (uint64, uint64) {
			probedPaths = append(probedPaths, dir)
			if dir == dataDir {
				return dataFree, dataTotal
			}
			return 0, 0
		}

		n.refreshDiskSpace()
		require.Contains(t, probedPaths, dataDir, "refreshDiskSpace must probe DataDir instead of copying <DataDir>/wal stats")

		st := n.Status()
		require.True(t, st.DiskFull)
		require.True(t, st.DataDiskFull)
		require.False(t, st.WALDiskFull)
		require.Equal(t, dataFree, st.DataDiskFreeBytes)
		require.Equal(t, dataTotal, st.DataDiskTotalBytes)
		require.Greater(t, st.WALDiskTotalBytes, uint64(0))
		require.NotEqual(t, dataTotal, st.WALDiskTotalBytes)

		n.FlushMetrics(ctx, true)
		gotDataFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(dataFree), gotDataFree)
		gotDataTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(dataTotal), gotDataTotal)
		gotDataFull, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(1), gotDataFull)
		gotWALFull, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(0), gotWALFull)
	})

	t.Run("Status and FlushMetrics fallback probe DataDir/wal independently", func(t *testing.T) {
		dataDir := t.TempDir()
		walSubdir := filepath.Join(dataDir, "wal")

		// Disk admission disabled -> walCoord has no cached disk snapshot (!walDiskKnown && !dataDiskKnown).
		n, err := NewNode(NodeConfig{
			NodeID:   "n-split-mount-fallback",
			Addr:     "n-split-mount-fallback:9000",
			DataDir:  dataDir,
			Clock:    clk,
			KeyTTL:   time.Hour,
			ClaimTTL: time.Hour,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		const (
			walFree   uint64 = 11 << 20
			walTotal  uint64 = 50 << 20
			dataFree  uint64 = 70 << 20
			dataTotal uint64 = 200 << 20
		)
		walSubdirOK := true
		n.diskSpaceProbe = func(dir string) (uint64, uint64) {
			switch dir {
			case walSubdir:
				if walSubdirOK {
					return walFree, walTotal
				}
				return 0, 0
			case dataDir:
				return dataFree, dataTotal
			default:
				return 0, 0
			}
		}

		// When <DataDir>/wal probe succeeds, WAL and Data report independent values.
		st := n.Status()
		require.Equal(t, walFree, st.WALDiskFreeBytes)
		require.Equal(t, walTotal, st.WALDiskTotalBytes)
		require.Equal(t, dataFree, st.DataDiskFreeBytes)
		require.Equal(t, dataTotal, st.DataDiskTotalBytes)

		n.FlushMetrics(ctx, true)
		gotWALFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(walFree), gotWALFree)
		gotWALTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(walTotal), gotWALTotal)
		gotDataFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(dataFree), gotDataFree)
		gotDataTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(dataTotal), gotDataTotal)

		// When <DataDir>/wal returns total == 0, WAL falls back to DataDir.
		walSubdirOK = false
		stFallback := n.Status()
		require.Equal(t, dataFree, stFallback.WALDiskFreeBytes)
		require.Equal(t, dataTotal, stFallback.WALDiskTotalBytes)

		n.FlushMetrics(ctx, true)
		gotWALFallbackFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(dataFree), gotWALFallbackFree)
		gotWALFallbackTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(dataTotal), gotWALFallbackTotal)
	})

	t.Run("Status and FlushMetrics fallback probe explicit WALDir", func(t *testing.T) {
		dataDir := t.TempDir()
		walDir := t.TempDir()

		n, err := NewNode(NodeConfig{
			NodeID:   "n-explicit-waldir-fallback",
			Addr:     "n-explicit-waldir-fallback:9000",
			DataDir:  dataDir,
			WALDir:   walDir,
			Clock:    clk,
			KeyTTL:   time.Hour,
			ClaimTTL: time.Hour,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = n.Close() })

		const (
			walFree   uint64 = 15 << 20
			walTotal  uint64 = 60 << 20
			dataFree  uint64 = 80 << 20
			dataTotal uint64 = 240 << 20
		)
		n.diskSpaceProbe = func(dir string) (uint64, uint64) {
			switch dir {
			case walDir:
				return walFree, walTotal
			case dataDir:
				return dataFree, dataTotal
			default:
				return 0, 0
			}
		}

		st := n.Status()
		require.Equal(t, walFree, st.WALDiskFreeBytes)
		require.Equal(t, walTotal, st.WALDiskTotalBytes)
		require.Equal(t, dataFree, st.DataDiskFreeBytes)
		require.Equal(t, dataTotal, st.DataDiskTotalBytes)

		n.FlushMetrics(ctx, true)
		gotWALFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(walFree), gotWALFree)
		gotWALTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "wal"})
		require.True(t, ok)
		require.Equal(t, int64(walTotal), gotWALTotal)
		gotDataFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(dataFree), gotDataFree)
		gotDataTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", map[string]string{"volume": "data"})
		require.True(t, ok)
		require.Equal(t, int64(dataTotal), gotDataTotal)
	})
}

func TestMetricsCatchupTXEqualsRXDeltaAndSnapshotLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_005_000, 0))
	const bwLimit int64 = 12 << 20

	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-p-eq", Addr: "n-p-eq:9000", AZ: "az-a", BootID: "boot-p-eq"},
			{ID: "n-f-eq", Addr: "n-f-eq:9000", AZ: "az-b", BootID: "boot-f-eq"},
		},
		RF:          2,
		NumKVShards: 1,
	})
	require.NoError(t, err)

	shardID := tbl.KVShardIDs[0]
	row, ok := tbl.Shard(shardID)
	require.True(t, ok)
	primaryID := row.Primary
	followerID := row.Replicas[1]
	if followerID == primaryID {
		followerID = row.Replicas[0]
	}
	primaryAddr := primaryID + ":9000"
	followerAddr := followerID + ":9000"

	makeNode := func(id, addr, boot string, seed uint64) *Node {
		n, nerr := NewNode(NodeConfig{
			NodeID:                      id,
			Addr:                        addr,
			BootID:                      boot,
			Clock:                       clk,
			Coordinator:                 coord,
			Transport:                   mt.Client(addr),
			WALFS:                       sim.NewSimFS(sim.NewRand(seed)),
			ShardFSFactory:              makeQueueSimShardFSFactory(seed + 10),
			KeyTTL:                      time.Hour,
			ClaimTTL:                    time.Hour,
			KVCacheBytes:                32 << 20,
			KVMinBlockCacheBytes:        8 << 20,
			KVMemTableBytes:             1 << 20,
			KVPebbleFS:                  vfs.NewMem(),
			CatchupBandwidthBytesPerSec: bwLimit,
		})
		require.NoError(t, nerr)
		t.Cleanup(func() { _ = n.Close() })
		return n
	}

	pBoot := "boot-p-eq"
	fBoot := "boot-f-eq"
	if nr, ok := tbl.Node(primaryID); ok && nr.BootID != "" {
		pBoot = nr.BootID
	}
	if nr, ok := tbl.Node(followerID); ok && nr.BootID != "" {
		fBoot = nr.BootID
	}
	var (
		gotDeltaMode       atomic.Bool
		dropReplToFollower atomic.Bool
		chunkCalls         atomic.Int64
		liveBatches        atomic.Int64
		onFirstChunk       atomic.Pointer[func()]
	)

	// Create and register the follower before the primary so the primary's
	// initial Term-1 barrier replication on NewNode succeeds immediately.
	fNode := makeNode(followerID, followerAddr, fBoot, 7451)
	mt.Register(followerAddr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgReplBatch && dropReplToFollower.Load() {
			return 0, nil, fmt.Errorf("test: live replication paused during delta catch-up")
		}
		if msgID == MsgCatchupLiveBatch {
			liveBatches.Add(1)
		}
		return fNode.HandleRPC(rpcCtx, msgID, payload)
	})

	pNode := makeNode(primaryID, primaryAddr, pBoot, 7401)
	mt.Register(primaryAddr, func(rpcCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgCatchupBlockChunkReq || msgID == MsgCatchupAuxChunkReq {
			if chunkCalls.Add(1) == 1 {
				if fnPtr := onFirstChunk.Swap(nil); fnPtr != nil && *fnPtr != nil {
					(*fnPtr)()
				}
			}
		}
		respID, respPayload, rerr := pNode.HandleRPC(rpcCtx, msgID, payload)
		if rerr == nil && respID == MsgCatchupStartResp {
			if sr, derr := DecodeCatchupStartResp(respPayload); derr == nil && sr.OK {
				gotDeltaMode.Store(sr.DeltaMode)
			}
		}
		return respID, respPayload, rerr
	})

	require.NoError(t, fNode.ReconcileTable(ctx, tbl))
	require.NoError(t, pNode.ReconcileTable(ctx, tbl))

	pNode.mu.RLock()
	pRep := pNode.replicas[shardID].replica
	pNode.mu.RUnlock()
	require.NotNil(t, pRep)

	fNode.mu.RLock()
	fRep := fNode.replicas[shardID].replica
	fNode.mu.RUnlock()
	require.NotNil(t, fRep)

	grantLease := func() {
		sent := pRep.OnReportSent()
		pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())
	}
	grantLease()
	require.Eventually(t, func() bool {
		grantLease()
		return pRep.Mode() == ModePrimary && pRep.IsOpen()
	}, 5*time.Second, 5*time.Millisecond, "primary replica did not open")

	client, err := NewClient(ClientConfig{
		Transport:    mt.Client("client-admission-eq"),
		Coordinator:  coord,
		MaxRetries:   4,
		RetryBackoff: time.Millisecond,
	})
	require.NoError(t, err)

	writeKV := func(name string, size int) {
		_, serr := client.KVSet(ctx, kvstore.SetReq{
			Key:   makeTestTenantKey(kvstore.KindValue, "tenant-eq", "ns-eq", name),
			Value: bytes.Repeat([]byte("x"), size),
			TTL:   time.Hour,
		})
		require.NoError(t, serr)
	}

	// Verify configured bandwidth limit gauge is exported accurately.
	pNode.FlushMetrics(ctx, true)
	gotBW, ok := clusterGaugeValue(t, "inngest_statestore_catchup_bandwidth_limit_bytes_per_sec", nil)
	require.True(t, ok)
	require.Equal(t, bwLimit, gotBW)

	// Seed 2 replicated writes while RF=2 is in sync so both replicas share a common WAL prefix.
	writeKV("seed-1", 256)
	writeKV("seed-2", 512)
	_, pDurSeed, _, _ := pNode.replicas[shardID].kvGroup.WALState()
	require.Eventually(t, func() bool {
		clk.Advance(25 * time.Millisecond)
		grantLease()
		return fRep.BuildReport().DurableLSN >= pDurSeed
	}, 5*time.Second, 5*time.Millisecond, "follower did not persist seeded writes")

	// --- Part A: Delta catch-up ---
	tbl = coord.Table()
	row, ok = tbl.Shard(shardID)
	require.True(t, ok)
	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: primaryID,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)
	require.NoError(t, pNode.ReconcileTable(ctx, tbl))
	require.NoError(t, fNode.reconcileTable(ctx, tbl, false))
	grantLease()

	// Pause live replication to follower while writing 5 solo commits on primary
	// and while initiating Part A delta catch-up so the primary's peer sender
	// cannot race ahead and close the gap before HandleCatchupStart runs.
	dropReplToFollower.Store(true)
	for i := range 5 {
		writeKV(fmt.Sprintf("delta-%d", i), 300+i*111)
	}

	pNode.FlushMetrics(ctx, true)
	fNode.FlushMetrics(ctx, true)
	baseTX, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
	baseRX, _ := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})

	gotDeltaMode.Store(false)
	require.NoError(t, fRep.RunCatchup(ctx, primaryAddr, sim.NewSimFS(sim.NewRand(7491))))
	dropReplToFollower.Store(false)
	require.True(t, gotDeltaMode.Load(), "expected RunCatchup to take DeltaMode path")

	pNode.FlushMetrics(ctx, true)
	fNode.FlushMetrics(ctx, true)
	afterDeltaTX, ok := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
	require.True(t, ok)
	afterDeltaRX, ok := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})
	require.True(t, ok)

	deltaTX := afterDeltaTX - baseTX
	deltaRX := afterDeltaRX - baseRX
	require.Greater(t, deltaTX, int64(0), "expected delta catch-up TX bytes > 0")
	require.Greater(t, deltaRX, int64(0), "expected delta catch-up RX bytes > 0")
	require.Equal(t, deltaTX, deltaRX, "delta catch-up TX and RX bytes must match byte-for-byte")
	require.Equal(t, pNode.Status().CatchupStreamTXBytes, fNode.Status().CatchupStreamRXBytes)

	// --- Part B: Full Snapshot + Live Stream catch-up ---
	// Wait for Part A's delta catch-up to promote follower back into InSync before shrinking again.
	require.Eventually(t, func() bool {
		clk.Advance(25 * time.Millisecond)
		grantLease()
		sr, ok := coord.Table().Shard(shardID)
		return ok && slices.Contains(sr.InSync, followerID)
	}, 5*time.Second, 5*time.Millisecond, "follower did not rejoin InSync after delta catch-up")

	tbl = coord.Table()
	row, ok = tbl.Shard(shardID)
	require.True(t, ok)
	tbl, err = coord.Propose(ctx, Command{
		Type:           CmdShrinkInSync,
		ShardID:        shardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: primaryID,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	require.NoError(t, err)
	require.NoError(t, pNode.ReconcileTable(ctx, tbl))
	require.NoError(t, fNode.reconcileTable(ctx, tbl, false))
	grantLease()

	// Seed substantial data before full snapshot while follower is partitioned
	// so multiple snapshot chunks transfer.
	mt.Partition(primaryAddr, followerAddr)
	for i := range 8 {
		writeKV(fmt.Sprintf("snap-%d", i), 2048)
	}
	mt.Heal(primaryAddr, followerAddr)

	// Inject primary writes during snapshot chunk transfer so runCatchupLiveStream
	// streams live batches concurrently with snapshot file copy.
	liveWriteDone := make(chan struct{})
	triggerLive := func() {
		go func() {
			defer close(liveWriteDone)
			for i := range 4 {
				writeKV(fmt.Sprintf("live-%d", i), 400+i*137)
			}
		}()
		<-liveWriteDone
	}
	onFirstChunk.Store(&triggerLive)
	chunkCalls.Store(0)
	liveBatches.Store(0)

	require.NoError(t, fRep.RunFullCatchup(ctx, primaryAddr, sim.NewSimFS(sim.NewRand(7492))))
	require.Greater(t, chunkCalls.Load(), int64(0), "expected snapshot chunk RPCs during full catch-up")
	require.Greater(t, liveBatches.Load(), int64(0), "expected live stream batches during full catch-up")

	pNode.FlushMetrics(ctx, true)
	fNode.FlushMetrics(ctx, true)
	afterFullTX, ok := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "tx"})
	require.True(t, ok)
	afterFullRX, ok := clusterMetricValue(t, "inngest_statestore_catchup_stream_bytes_total", map[string]string{"direction": "rx"})
	require.True(t, ok)

	fullTX := afterFullTX - afterDeltaTX
	fullRX := afterFullRX - afterDeltaRX
	require.Greater(t, fullTX, int64(0), "expected snapshot+live catch-up TX bytes > 0")
	require.Greater(t, fullRX, int64(0), "expected snapshot+live catch-up RX bytes > 0")
	require.Equal(t, fullTX, fullRX, "snapshot+live catch-up TX and RX bytes must match byte-for-byte")
	require.Equal(t, pNode.Status().CatchupStreamTXBytes, fNode.Status().CatchupStreamRXBytes)
}

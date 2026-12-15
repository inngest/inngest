package cluster

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func TestStage7MetricsOverloadDiskFullLabel(t *testing.T) {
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

func TestStage7MetricsWALAdmissionAndDiskFull(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_001_000, 0))
	const initBWLimit int64 = 16 << 20

	n, err := NewNode(NodeConfig{
		NodeID:                      "n-stage7-wal",
		Addr:                        "n-stage7-wal:9000",
		Clock:                       clk,
		WALFS:                       sim.NewSimFS(sim.NewRand(7311)),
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

	// Do an initial synced WAL write so fsync stats are populated.
	w := n.walCoord.WAL()
	require.NotNil(t, w)
	_, err = w.Append(wal.Record{ShardID: 1, Term: 1, LSN: 1, Type: wal.RecCreateRun, Payload: []byte("init")})
	require.NoError(t, err)
	require.NoError(t, w.Flush())

	// Append a buffered record without flushing so wal_pending_bytes > 0.
	pendingPayload := bytes.Repeat([]byte("p"), 2048)
	_, err = w.Append(wal.Record{ShardID: 1, Term: 1, LSN: 2, Type: wal.RecSaveStep, Payload: pendingPayload})
	require.NoError(t, err)
	wantPending := int64(w.Stats().PendingBytes)
	require.Greater(t, wantPending, int64(0))

	// Snapshot counter baselines before triggering admission rejections.
	n.FlushMetrics(ctx, true)
	baseDiskFullRej, _ := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "disk_full"})
	baseWALPendingRej, _ := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "wal_pending"})

	// 1. Trip disk_full on the node WAL coordinator and trigger 1 rejection on each of the 4 shard kinds.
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

	n.FlushMetrics(ctx, true)

	gotPending, ok := clusterGaugeValue(t, "inngest_statestore_wal_pending_bytes", nil)
	require.True(t, ok)
	require.Equal(t, wantPending, gotPending)

	gotFsyncLast, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_last_us", nil)
	require.True(t, ok)
	require.GreaterOrEqual(t, gotFsyncLast, int64(0))

	gotFsyncMax, ok := clusterGaugeValue(t, "inngest_statestore_wal_fsync_max_us", nil)
	require.True(t, ok)
	require.GreaterOrEqual(t, gotFsyncMax, gotFsyncLast)

	gotDiskFull, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", nil)
	require.True(t, ok)
	require.Equal(t, int64(1), gotDiskFull)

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
	n.FlushMetrics(ctx, true)

	gotDiskFullAfter, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), gotDiskFullAfter)

	gotWALPendingRej, ok := clusterMetricValue(t, "inngest_statestore_write_admission_rejected_total", map[string]string{"reason": "wal_pending"})
	require.True(t, ok)
	require.Equal(t, int64(len(rows)), gotWALPendingRej-baseWALPendingRej, "expected 1 wal_pending rejection from each of the 4 shard kinds")

	gotBWLimitUpdated, ok := clusterGaugeValue(t, "inngest_statestore_catchup_bandwidth_limit_bytes_per_sec", nil)
	require.True(t, ok)
	require.Equal(t, updatedBWLimit, gotBWLimitUpdated)

	// Flush WAL -> pending bytes returns to 0.
	require.NoError(t, w.Flush())
	n.FlushMetrics(ctx, true)
	gotPendingZero, ok := clusterGaugeValue(t, "inngest_statestore_wal_pending_bytes", nil)
	require.True(t, ok)
	require.Equal(t, int64(0), gotPendingZero)

	// Shutdown flush must zero live gauges cleanly.
	n.FlushMetrics(ctx, false)
	for _, name := range []string{
		"inngest_statestore_wal_pending_bytes",
		"inngest_statestore_wal_fsync_last_us",
		"inngest_statestore_wal_fsync_max_us",
		"inngest_statestore_disk_full",
		"inngest_statestore_catchup_bandwidth_limit_bytes_per_sec",
	} {
		v, ok := clusterGaugeValue(t, name, nil)
		require.True(t, ok, "expected gauge %s to be emitted on shutdown flush", name)
		require.Equal(t, int64(0), v, "expected gauge %s == 0 on shutdown flush", name)
	}

	assertLowCardinalityTags(t)
}

func TestStage7MetricsPebbleCompactionAcrossKVIdemQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	clk := sim.NewSimClock(time.Unix(1_767_002_000, 0))

	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-stage7-pebble", Addr: "n-stage7-pebble:9000", AZ: "az-a", BootID: "boot-pebble"},
		},
		RF:             1,
		NumRunShards:   1,
		NumIdemShards:  1,
		NumKVShards:    1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)

	n, err := NewNode(NodeConfig{
		NodeID:                      "n-stage7-pebble",
		Addr:                        "n-stage7-pebble:9000",
		BootID:                      "boot-pebble",
		Clock:                       clk,
		Coordinator:                 coord,
		Transport:                   mt.Client("n-stage7-pebble:9000"),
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
	mt.Register("n-stage7-pebble:9000", n.HandleRPC)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = n.Close()
		}
	})

	require.NoError(t, n.ReconcileTable(ctx, tbl))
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
	kvShard := kvMS.kv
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
	for epoch := uint64(1); epoch <= 3; epoch++ {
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

	// FlushMetrics and verify all 5 gauges for each of kv, idem, queue.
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
		require.GreaterOrEqual(t, l0Files, int64(0))

		l0Sub, ok := clusterGaugeValue(t, "inngest_statestore_pebble_l0_sublevels_max", tags)
		require.True(t, ok, "missing l0_sublevels_max gauge for %s", kind)
		require.GreaterOrEqual(t, l0Sub, int64(0))

		l0Bytes, ok := clusterGaugeValue(t, "inngest_statestore_pebble_l0_bytes", tags)
		require.True(t, ok, "missing l0_bytes gauge for %s", kind)
		require.GreaterOrEqual(t, l0Bytes, int64(0))
		if l0Files > 0 {
			require.Greater(t, l0Bytes, int64(0), "expected positive l0_bytes when l0_files > 0 for %s", kind)
			require.GreaterOrEqual(t, l0Sub, int64(1), "expected l0_sublevels_max >= 1 when l0_files > 0 for %s", kind)
		}
	}

	// Verify all 3 Pebble stores produced non-empty L0 state and Node.Status aggregates them.
	require.Greater(t, kvCS.l0Files, int64(0), "expected KV Pebble L0 files > 0 after 3 flushes")
	require.Greater(t, idemCS.l0Files, int64(0), "expected Idem Pebble L0 files > 0 after 3 flushes")
	require.Greater(t, qCS.l0Files, int64(0), "expected Queue PebbleColdIndex L0 files > 0 after 3 flushes")
	st := n.Status()
	require.Greater(t, st.PebbleL0Files, int64(0), "expected Node.Status().PebbleL0Files > 0")

	// Shutdown flush must zero all 15 Pebble compaction gauges cleanly.
	n.FlushMetrics(ctx, false)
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

// stage7ChunkSnapStore wraps an IdemStore with a deterministic multi-chunk file
// snapshot and optional read hook so tests can assert per-chunk TX/RX streaming
// counters mid-transfer (before RunFullCatchup finishes).
type stage7ChunkSnapStore struct {
	*IdemStore
	fileData  []byte
	onRead    func(callNum int, off int64)
	readCount atomic.Int32

	mu       sync.Mutex
	pinned   []byte
	incoming []byte
}

var _ FileSnapshotStore = (*stage7ChunkSnapStore)(nil)

func (s *stage7ChunkSnapStore) SnapshotEngineTag() string { return "stage7-chunk-test/1" }

func (s *stage7ChunkSnapStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, _ int64) error {
	s.SetCommittedLSN(snapLSN)
	return ctx.Err()
}

func (s *stage7ChunkSnapStore) PinSnapshotWithHandle(snapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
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

func (s *stage7ChunkSnapStore) ReadSnapshotChunkForPin(_ uint64, _ SnapshotFileFamily, _ string, off int64, buf []byte) (int, error) {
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

func (s *stage7ChunkSnapStore) WipeForInstall() error {
	s.mu.Lock()
	s.incoming = make([]byte, len(s.fileData))
	s.mu.Unlock()
	return nil
}

func (s *stage7ChunkSnapStore) WriteSnapshotChunk(_ SnapshotFileFamily, _ string, off int64, data []byte) error {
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

func (s *stage7ChunkSnapStore) FinalizeSnapshotFile(_ SnapshotFileFamily, _ string, _ uint32) error {
	return nil
}

func (s *stage7ChunkSnapStore) ResetFromSnapshot(term, snapLSN, prefixHash uint64) error {
	return s.Restore(nil, term, snapLSN, prefixHash)
}

func (s *stage7ChunkSnapStore) AbortSnapshotInstall() {}

func TestStage7MetricsCatchupStreamBandwidthPerChunk(t *testing.T) {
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

	pSnap := &stage7ChunkSnapStore{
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
	fSnap := &stage7ChunkSnapStore{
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

func TestStage7DiskSpaceConsistencyBetweenStatusAndMetrics(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_004_000, 0))

	// Configure a Node with a real DataDir (on the host volume) plus an active
	// WAL coordinator disk-space tracker. Do not call Start() so the background
	// probe loop does not overwrite our simulated split-WAL-volume snapshot.
	n, err := NewNode(NodeConfig{
		NodeID:            "n-stage7-disk-consistency",
		Addr:              "n-stage7-disk-consistency:9000",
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
	// and FlushMetrics() fall back to DataDir's filesystem stats.
	stFallback := n.Status()
	require.Greater(t, stFallback.DiskTotalBytes, uint64(0))
	require.False(t, stFallback.DiskFull)

	n.FlushMetrics(ctx, true)
	gotTotalFallback, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", nil)
	require.True(t, ok)
	require.Greater(t, gotTotalFallback, int64(0))

	// Simulate a split WAL volume that is 95% full (5 MiB free / 100 MiB total),
	// distinct from DataDir's host filesystem. Both Status() and FlushMetrics()
	// must report the WAL coordinator's snapshot consistently with disk_full=1.
	const (
		walFree  uint64 = 5 << 20
		walTotal uint64 = 100 << 20
	)
	n.walCoord.UpdateDiskSpace(walFree, walTotal)

	st := n.Status()
	require.True(t, st.DiskFull)
	require.Equal(t, walFree, st.DiskFreeBytes)
	require.Equal(t, walTotal, st.DiskTotalBytes)

	n.FlushMetrics(ctx, true)
	gotFree, ok := clusterGaugeValue(t, "inngest_statestore_disk_free_bytes", nil)
	require.True(t, ok)
	require.Equal(t, int64(walFree), gotFree)

	gotTotal, ok := clusterGaugeValue(t, "inngest_statestore_disk_total_bytes", nil)
	require.True(t, ok)
	require.Equal(t, int64(walTotal), gotTotal)

	gotDiskFull, ok := clusterGaugeValue(t, "inngest_statestore_disk_full", nil)
	require.True(t, ok)
	require.Equal(t, int64(1), gotDiskFull)
}

package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestNeedsCatchupKVAndIdemDoNotPinSharedWAL verifies
//   - A fenced healthy shard with A == C moves its WAL floor to C+1.  a durable
//     record above its commit point keeps the floor there and pins the
//     segments from that record on.
//   - A shard explicitly latched needsCatchup releases its shared WAL floor via
//     walCoord.ForgetShard on ReclaimWAL so sealed WAL segments shared with
//     healthy shards reclaim cleanly.
//   - Completing snapshot catchup (ResetFromSnapshot / Restore) cleanly
//     re-registers the shard with walCoord so subsequent WAL writes are
//     protected again.
func TestNeedsCatchupKVAndIdemDoNotPinSharedWAL(t *testing.T) {
	t.Run("kv_shard", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(1))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = memPool.Close() }()

		kv1, err := OpenKVGroup(KVGroupConfig{
			GroupID:  1,
			Clock:    clk,
			WALCoord: coord,
			WAL:      w,
			MemDB:    memPool.DBForGroup(1),
		})
		require.NoError(t, err)
		defer func() { _ = kv1.Close() }()

		kv2, err := OpenKVGroup(KVGroupConfig{
			GroupID:  2,
			Clock:    clk,
			WALCoord: coord,
			WAL:      w,
			MemDB:    memPool.DBForGroup(2),
		})
		require.NoError(t, err)
		defer func() { _ = kv2.Close() }()

		// Write enough incompressible data across both shards to rotate multiple sealed WAL segments.
		val := make([]byte, 512)
		for idx := range val {
			val[idx] = byte((idx*31 + 17) ^ (idx >> 2))
		}
		for i := range 25 {
			val[0] = byte(i)
			k1 := kvstore.Key{Kind: kvstore.KindValue}
			k1.NSLen = uint8(copy(k1.NS[:], "ns"))
			k1.NameLen = uint8(copy(k1.Name[:], fmt.Sprintf("s1-%03d", i)))
			require.NoError(t, kv1.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: val})
				return setErr
			}))

			k2 := kvstore.Key{Kind: kvstore.KindValue}
			k2.NSLen = uint8(copy(k2.NS[:], "ns"))
			k2.NameLen = uint8(copy(k2.Name[:], fmt.Sprintf("s2-%03d", i)))
			require.NoError(t, kv2.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: val})
				return setErr
			}))
		}
		require.NoError(t, w.Flush())
		require.Greater(t, w.Stats().SealedSegments, 1, "expected multiple sealed WAL segments")

		// 1. Healthy shard 2 that is merely fenced (NOT needsCatchup) MUST NOT be forgotten.
		// it receives a record whose commit never arrives.  a fenced shard
		// with A == C moves its WAL floor to C+1, which is that record, so
		// the segments from the record on stay.
		kv2.SetFenced(true)
		pending := appendUncommittedRecord(t, w, kv2, 2)
		require.Equal(t, kv2.CommittedLSN()+1, pending)
		for i := range 25 {
			val[0] = byte(i)
			k1 := kvstore.Key{Kind: kvstore.KindValue}
			k1.NSLen = uint8(copy(k1.NS[:], "ns"))
			k1.NameLen = uint8(copy(k1.Name[:], fmt.Sprintf("s1-after-%03d", i)))
			require.NoError(t, kv1.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: val})
				return setErr
			}))
		}
		require.NoError(t, w.Flush())
		require.NoError(t, kv1.ReclaimWAL())
		require.NoError(t, kv2.ReclaimWAL())
		require.False(t, w.IsShardForgotten(2), "merely fenced healthy kv shard must not be forgotten")
		safe, reg := coord.EffectiveSafeLSN(2)
		require.True(t, reg, "merely fenced healthy kv shard must remain registered")
		require.Equal(t, pending, safe, "fenced kv shard must move its WAL floor to the record above its commit point")

		// the segments before the record go.  the segment with the record and
		// every later segment stay.
		_, err = coord.Reclaim(0)
		require.NoError(t, err)
		segsBefore := w.Stats().SealedSegments
		require.Greater(t, segsBefore, 1, "fenced kv shard must keep the segments from its record on")
		reclaimedWhileFenced, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, reclaimedWhileFenced, "fenced healthy shard without needsCatchup must keep shared segments pinned")
		require.Equal(t, segsBefore, w.Stats().SealedSegments)

		// 2. Latch needsCatchup on shard 2 via WipeForInstall -> ReclaimWAL must release its WAL floor.
		require.NoError(t, kv2.WipeForInstall())
		require.True(t, kv2.NeedsCatchup())

		require.NoError(t, kv1.ReclaimWAL())
		require.NoError(t, kv2.ReclaimWAL())
		require.True(t, w.IsShardForgotten(2), "needsCatchup kv shard must be forgotten on ReclaimWAL")

		reclaimedAfterCatchup, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Greater(t, reclaimedAfterCatchup, 0, "sealed WAL segments must reclaim once needsCatchup shard releases floor")
		require.Less(t, w.Stats().SealedSegments, segsBefore)

		// 3. Completing ResetFromSnapshot must cleanly re-register shard 2.
		// Copy a fresh snapshot from shard 1 into shard 2.
		pinID, snapLSN, files, unpin, err := kv1.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		buf := make([]byte, 4096)
		for _, f := range files {
			var off int64
			for {
				n, rErr := kv1.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
				if n > 0 {
					require.NoError(t, kv2.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if rErr != nil {
					break
				}
				if n == 0 {
					break
				}
			}
			require.NoError(t, kv2.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
		unpin()

		require.NoError(t, kv2.ResetFromSnapshot(2, snapLSN, 0x1234))
		require.False(t, kv2.NeedsCatchup())
		require.False(t, w.IsShardForgotten(2), "ResetFromSnapshot must un-forget shard 2 in WAL")
		_, regAfter := coord.EffectiveSafeLSN(2)
		require.True(t, regAfter, "ResetFromSnapshot must re-register shard 2 with walCoord")

		// Subsequent writes + reclaim work normally on the recovered shard.
		kv2.Unfence(2)
		kAfter := kvstore.Key{Kind: kvstore.KindValue}
		kAfter.NSLen = uint8(copy(kAfter.NS[:], "ns"))
		kAfter.NameLen = uint8(copy(kAfter.Name[:], "after-reset"))
		require.NoError(t, kv2.WithTable(func(tbl *kvengine.Table) error {
			_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: kAfter, Value: []byte("recovered")})
			return setErr
		}))
		require.NoError(t, kv2.ReclaimWAL())
		safeLSN, regStill := coord.EffectiveSafeLSN(2)
		require.True(t, regStill)
		require.Greater(t, safeLSN, snapLSN)
	})

	t.Run("idem_pebble_shard", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(1))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		idem1, err := NewIdemStore(IdemStoreConfig{
			ShardID:    10,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			DefaultTTL: time.Hour,
			PebbleDir:  filepath.Join(t.TempDir(), "idem-10"),
		})
		require.NoError(t, err)
		defer func() { _ = idem1.Close() }()

		idem2, err := NewIdemStore(IdemStoreConfig{
			ShardID:    11,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			DefaultTTL: time.Hour,
			PebbleDir:  filepath.Join(t.TempDir(), "idem-11"),
		})
		require.NoError(t, err)
		defer func() { _ = idem2.Close() }()

		for i := range 80 {
			_, _, err := idem1.Claim(ctx, "acct-1", fmt.Sprintf("k1-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
			require.NoError(t, err)
			_, _, err = idem2.Claim(ctx, "acct-2", fmt.Sprintf("k2-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(1000+i), nil), time.Hour)
			require.NoError(t, err)
		}
		require.NoError(t, w.Flush())
		require.Greater(t, w.Stats().SealedSegments, 1)

		// 1. Merely fenced healthy shard 11 must NOT be forgotten.
		// it receives a record whose commit never arrives.  a fenced shard
		// with A == C moves its WAL floor to C+1, which is that record, so
		// the segments from the record on stay.
		_, _, _, err = idem2.Fence()
		require.NoError(t, err)
		pending := appendUncommittedRecord(t, w, idem2, 11)
		require.Equal(t, idem2.CommittedLSN()+1, pending)
		for i := range 80 {
			_, _, err := idem1.Claim(ctx, "acct-1", fmt.Sprintf("k1-after-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(2000+i), nil), time.Hour)
			require.NoError(t, err)
		}
		require.NoError(t, w.Flush())
		require.NoError(t, idem1.ReclaimWAL())
		require.NoError(t, idem2.ReclaimWAL())
		require.False(t, w.IsShardForgotten(11), "merely fenced healthy idem shard must not be forgotten")
		safe, registered := coord.EffectiveSafeLSN(11)
		require.True(t, registered)
		require.Equal(t, pending, safe, "fenced idem shard must move its WAL floor to the record above its commit point")

		// the segments before the record go.  the segment with the record and
		// every later segment stay.
		_, err = coord.Reclaim(0)
		require.NoError(t, err)
		segsBefore := w.Stats().SealedSegments
		require.Greater(t, segsBefore, 1, "fenced idem shard must keep the segments from its record on")
		reclaimedFenced, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, reclaimedFenced)

		// 2. Latch needsCatchup on shard 11 via Pebble file-snapshot WipeForInstall.
		fSnap := idemPebbleFileSnap{s: idem2}
		require.NoError(t, fSnap.WipeForInstall())
		require.True(t, idem2.NeedsCatchup())

		require.NoError(t, idem1.ReclaimWAL())
		require.NoError(t, idem2.ReclaimWAL())
		require.True(t, w.IsShardForgotten(11), "needsCatchup idem shard must be forgotten on ReclaimWAL")

		reclaimedAfter, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Greater(t, reclaimedAfter, 0)
		require.Less(t, w.Stats().SealedSegments, segsBefore)

		// 3. Complete Pebble chunked ResetFromSnapshot -> must re-register shard 11!
		srcSnap := idemPebbleFileSnap{s: idem1}
		pinID, snapLSN, files, unpin, err := srcSnap.PinSnapshotWithHandle(0)
		require.NoError(t, err)
		buf := make([]byte, 4096)
		for _, f := range files {
			var off int64
			for {
				n, rErr := srcSnap.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
				if n > 0 {
					require.NoError(t, fSnap.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if rErr != nil || n == 0 {
					break
				}
			}
			require.NoError(t, fSnap.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
		unpin()

		_, dur1, _, hash1 := idem1.WALState()
		_, snapHash1, err := idem1.resolveWALMetaAtLSN(snapLSN, dur1, idem1.Term(), hash1)
		require.NoError(t, err)
		require.NoError(t, fSnap.ResetFromSnapshot(2, snapLSN, snapHash1))
		require.False(t, idem2.NeedsCatchup())
		require.False(t, w.IsShardForgotten(11), "idem ResetFromSnapshot must clear forgotten marker")
		_, reg := coord.EffectiveSafeLSN(11)
		require.True(t, reg, "idem ResetFromSnapshot must re-register shard with walCoord")
	})

	t.Run("idem_memory_shard_restore", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(1))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		snapFS1 := sim.NewSimFS(sim.NewRand(2))
		snapFS2 := sim.NewSimFS(sim.NewRand(3))
		idem1, err := NewIdemStore(IdemStoreConfig{
			ShardID:    20,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			SnapFS:     snapFS1,
			DefaultTTL: time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = idem1.Close() }()

		idem2, err := NewIdemStore(IdemStoreConfig{
			ShardID:    21,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			SnapFS:     snapFS2,
			DefaultTTL: time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = idem2.Close() }()

		for i := range 80 {
			_, _, err := idem1.Claim(ctx, "acct", fmt.Sprintf("m1-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
			require.NoError(t, err)
			_, _, err = idem2.Claim(ctx, "acct", fmt.Sprintf("m2-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(1000+i), nil), time.Hour)
			require.NoError(t, err)
		}
		require.NoError(t, w.Flush())
		segsBefore := w.Stats().SealedSegments
		require.Greater(t, segsBefore, 1)

		// Latch needsCatchup on memory-backed idem2 via install marker + RebuildFromWALAll.
		require.NoError(t, engine.WriteInstallMarker(snapFS2))
		require.NoError(t, idem2.RebuildFromWALAll())
		require.True(t, idem2.NeedsCatchup())

		require.NoError(t, idem1.ReclaimWAL())
		require.NoError(t, idem2.ReclaimWAL())
		require.True(t, w.IsShardForgotten(21))

		reclaimed, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Greater(t, reclaimed, 0)

		// Restore clears needsCatchup and re-registers shard 21.
		require.NoError(t, idem2.Restore(nil, 2, 100, 0x9999))
		require.False(t, idem2.NeedsCatchup())
		require.False(t, w.IsShardForgotten(21))
		_, reg := coord.EffectiveSafeLSN(21)
		require.True(t, reg)
	})
}

// TestIdemSweepExpiredIsBoundedPerPass verifies
//   - Inserting 10,000 expired keys into Pebble-backed IdemStore and calling
//     SweepExpired processes <= defaultIdemSweepBatchLimit keys per pass and
//     resumes cleanly across subsequent passes until all 10,000 are drained.
//   - SweepExpiredContext honors context cancellation immediately.
//   - Hard overlay cap rejects foreground Claim with ErrIdemOverlayFull /
//     statestore.ErrLimitExceeded.
func TestIdemSweepExpiredIsBoundedPerPass(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               30,
		Clock:                 clk,
		DefaultTTL:            24 * time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "bounded-sweep"),
		PebbleCacheBytes:      32 << 20,
		PebbleMemTableBytes:   4 << 20,
		PebbleOverlayMaxItems: 8192,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	const totalExpired = 10_000
	for i := range totalExpired {
		_, st, claimErr := s.Claim(ctx, "acct", fmt.Sprintf("exp-%05d", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
		require.NoError(t, claimErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.PersistCommitted())
	require.Zero(t, s.overlayCount.Load())

	// Expire all 10,000 keys.
	clk.Advance(2 * time.Hour)

	// Canceled context must return immediately without sweeping.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	nCanceled, cErr := s.SweepExpiredContext(canceledCtx)
	require.ErrorIs(t, cErr, context.Canceled)
	require.Equal(t, 0, nCanceled)

	// Drain in bounded passes.
	var (
		totalRemoved int
		passes       int
		firstPass    int
	)
	for {
		start := time.Now()
		n, sErr := s.SweepExpiredContext(ctx)
		elapsed := time.Since(start)
		require.NoError(t, sErr)
		require.LessOrEqual(t, n, defaultIdemSweepBatchLimit, "single SweepExpired pass exceeded batch limit")
		require.Less(t, elapsed, 2*time.Second, "single bounded SweepExpired pass took too long")
		if n == 0 {
			break
		}
		if passes == 0 {
			firstPass = n
		}
		passes++
		totalRemoved += n
		if passes > 50 {
			t.Fatalf("too many sweep passes (%d) to drain %d keys (removed=%d)", passes, totalExpired, totalRemoved)
		}
	}

	require.Greater(t, firstPass, 0)
	require.LessOrEqual(t, firstPass, defaultIdemSweepBatchLimit)
	require.GreaterOrEqual(t, passes, 5, "10,000 keys with batch limit 2048 must require multiple bounded passes")
	require.Equal(t, totalExpired, totalRemoved, "subsequent passes must cleanly drain all expired keys")

	// Spot-check keys are gone.
	for _, idx := range []int{0, 2047, 2048, 5000, 9999} {
		_, st := s.Lookup("acct", fmt.Sprintf("exp-%05d", idx))
		require.Equal(t, IdemClaimNotFound, st)
	}

	// Verify foreground Claim hard overlay cap backpressure.
	sCap, err := NewIdemStore(IdemStoreConfig{
		ShardID:                   31,
		Clock:                     clk,
		DefaultTTL:                time.Hour,
		PebbleDir:                 filepath.Join(t.TempDir(), "hard-cap"),
		PebbleOverlayMaxItems:     8,
		PebbleHardOverlayMaxItems: 8,
	})
	require.NoError(t, err)
	defer func() { _ = sCap.Close() }()
	// Keep background auto-flush above the hard cap so the test deterministically
	// exercises foreground ErrIdemOverlayFull backpressure without racing flushes.
	sCap.SetOverlayLimitsForTest(1000, 8)

	for i := range 8 {
		_, st, claimErr := sCap.Claim(ctx, "acct", fmt.Sprintf("cap-%d", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
		require.NoError(t, claimErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.Equal(t, int64(8), sCap.HealthStats().OverlayItems)

	_, _, err = sCap.Claim(ctx, "acct", "cap-overflow", ulid.MustNew(999, nil), time.Hour)
	require.ErrorIs(t, err, ErrIdemOverlayFull)
	require.ErrorIs(t, err, statestore.ErrLimitExceeded)

	// Persisting drains overlay and restores foreground Claim capacity.
	require.NoError(t, sCap.PersistCommitted())
	require.Zero(t, sCap.HealthStats().OverlayItems)
	_, st, err := sCap.Claim(ctx, "acct", "cap-overflow", ulid.MustNew(999, nil), time.Hour)
	require.NoError(t, err)
	require.Equal(t, IdemClaimCreated, st)
}

// slowSSTFlushVFS wraps a Pebble vfs.FS and stalls SST file creation while
// armed, tracking concurrent and total Pebble memtable flushes.
type slowSSTFlushVFS struct {
	vfs.FS
	stall        atomic.Bool
	stallFirst   atomic.Bool
	blockCh      chan struct{}
	flushStarted chan struct{}
	startOnce    sync.Once
	active       atomic.Int32
	maxActive    atomic.Int32
	totalFlushes atomic.Int32
}

func (f *slowSSTFlushVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") && (f.stall.Load() || f.stallFirst.Load()) {
		cur := f.active.Add(1)
		for {
			prev := f.maxActive.Load()
			if cur <= prev || f.maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		callNum := f.totalFlushes.Add(1)
		defer f.active.Add(-1)
		if f.stall.Load() || (f.stallFirst.Load() && callNum == 1) {
			f.startOnce.Do(func() { close(f.flushStarted) })
			<-f.blockCh
		}
	}
	return f.FS.Create(name, category)
}

// TestKVReclaimWALContextDoesNotLeakGoroutinesOnTimeout verifies
// 5 consecutive short-timeout ReclaimWALContext calls against a pebblepool DB
// whose FlushContext blocks must share a single in-flight async flush goroutine
// instead of spawning and leaking a new goroutine on every timeout.
func TestKVReclaimWALContextDoesNotLeakGoroutinesOnTimeout(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	walFS := sim.NewSimFS(sim.NewRand(5))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	coord := wal.NewNodeWALCoordinator(w, clk)

	slowFS := &slowSSTFlushVFS{
		FS:           vfs.NewMem(),
		blockCh:      make(chan struct{}),
		flushStarted: make(chan struct{}),
	}
	var unblockOnce sync.Once
	unblock := func() { unblockOnce.Do(func() { close(slowFS.blockCh) }) }

	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           "kvpool",
		FS:            slowFS,
		Class:         pebblepool.ClassKV,
		NumDBs:        1,
		MemTableBytes: 256 << 10,
		Clock:         clk,
	})
	require.NoError(t, err)
	defer func() {
		unblock()
		_ = pool.Close()
	}()

	kv, err := OpenKVGroup(KVGroupConfig{
		GroupID:     40,
		Clock:       clk,
		WALCoord:    coord,
		WAL:         w,
		PebbleDB:    pool.DBForGroup(40),
		PebbleFS:    slowFS,
		SnapshotDir: "kvsnap",
	})
	require.NoError(t, err)
	defer func() {
		unblock()
		_ = kv.Close()
	}()

	k := kvstore.Key{Kind: kvstore.KindValue}
	k.NSLen = uint8(copy(k.NS[:], "ns"))
	k.NameLen = uint8(copy(k.Name[:], "k1"))
	require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
		_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v1")})
		return setErr
	}))

	slowFS.stall.Store(true)
	baseGoroutines := runtime.NumGoroutine()

	for i := range 5 {
		tCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		rErr := kv.ReclaimWALContext(tCtx)
		cancel()
		require.ErrorIs(t, rErr, context.DeadlineExceeded, "call %d should time out while flush is blocked", i)
	}

	<-slowFS.flushStarted
	require.Equal(t, int32(1), slowFS.totalFlushes.Load(), "repeated timeouts must reuse the single in-flight Flush goroutine")
	require.Equal(t, int32(1), slowFS.maxActive.Load(), "at most 1 Flush goroutine may run concurrently")
	require.LessOrEqual(t, runtime.NumGoroutine()-baseGoroutines, 4, "goroutine count must remain bounded across repeated timeouts")

	// Unblock flush and confirm subsequent ReclaimWALContext succeeds cleanly.
	slowFS.stall.Store(false)
	unblock()
	require.NoError(t, kv.ReclaimWALContext(ctx))
	require.Equal(t, int32(0), slowFS.active.Load())
}

// failingApplyEngine wraps kvengine.Engine and injects a configurable Apply error.
type failingApplyEngine struct {
	kvengine.Engine
	mu       sync.Mutex
	applyErr error
}

func (e *failingApplyEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	e.mu.Lock()
	err := e.applyErr
	e.mu.Unlock()
	if err != nil {
		return err
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *failingApplyEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	e.mu.Lock()
	err := e.applyErr
	e.mu.Unlock()
	if err != nil {
		return err
	}
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
	}
	return e.Engine.Apply(muts, groupLSN)
}

func (e *failingApplyEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.AppliedPartitionSeq()
	}
	return 0
}

type failFlushMetaFS struct {
	sys.FileStore
	err error
}

func (f *failFlushMetaFS) Open(name string) (sys.File, error) {
	if name == kvGroupMemSnapTmpName && f.err != nil {
		return nil, f.err
	}
	return f.FileStore.Open(name)
}

// TestKVAndIdemHealthStatsAndWarnLogging verifies:
//   - KVGroup.HealthStats() reports apply, flush, and Pebble errors and emits
//     rate-limited slog.Warn logs when runApplyWorker / ReclaimWALContext fail.
//   - IdemStore.HealthStats() reports overlay items, persist errors, and Pebble
//     EventListener errors/write stalls and emits slog.Warn / slog.Error logs.
//   - Client KV retry jitter preserves SimClock determinism and adds variance
//     under RealClock.
func TestKVAndIdemHealthStatsAndWarnLogging(t *testing.T) {
	var logMu sync.Mutex
	var logBuf bytes.Buffer
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&lockedWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{
		Level: slog.LevelWarn,
	})))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	readLogs := func() string {
		logMu.Lock()
		defer logMu.Unlock()
		return logBuf.String()
	}

	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	// --- Part A: KVGroup.HealthStats() + apply/flush warn logging ---
	walFS := sim.NewSimFS(sim.NewRand(5))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	coord := wal.NewNodeWALCoordinator(w, clk)

	memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = memPool.Close() }()

	injectedPebble := kvpebble.PebbleHealthStats{
		CompactionErrors:  2,
		FlushErrors:       1,
		OtherBgErrors:     3,
		WriteStallCount:   4,
		WriteStallsActive: 1,
		LastBgErr:         "injected pebble bg err",
	}
	kv, err := OpenKVGroup(KVGroupConfig{
		GroupID:          50,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		MemDB:            memPool.DBForGroup(50),
		MetaFS:           &failFlushMetaFS{FileStore: sim.NewSimFS(sim.NewRand(51)), err: errors.New("injected kv flush io error")},
		DeferEngineApply: true,
		wrapEngine: func(inner kvengine.Engine) kvengine.Engine {
			return &failingApplyEngine{
				Engine:   inner,
				applyErr: fmt.Errorf("injected kv apply disk fault: %w", kvstore.ErrOverlayFull),
			}
		},
		healthStatsFn: func() kvpebble.PebbleHealthStats {
			return injectedPebble
		},
	})
	require.NoError(t, err)
	defer func() { _ = kv.Close() }()

	k := kvstore.Key{Kind: kvstore.KindValue}
	k.NSLen = uint8(copy(k.NS[:], "ns"))
	k.NameLen = uint8(copy(k.Name[:], "obs-key"))
	require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
		_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("val")})
		return setErr
	}))
	require.NoError(t, w.PersistCommittedAll())
	kv.NotifyPersistedCommit()

	// Wait for runApplyWorker to observe the apply error and log slog.Warn.
	require.Eventually(t, func() bool {
		return kv.HealthStats().ApplyErrors >= 1
	}, 2*time.Second, 5*time.Millisecond)

	// Trigger a flush error via ReclaimWALContext.
	require.ErrorContains(t, kv.ReclaimWALContext(ctx), "injected kv flush io error")

	kvStats := kv.HealthStats()
	require.GreaterOrEqual(t, kvStats.ApplyErrors, uint64(1))
	require.Contains(t, kvStats.LastApplyErr, "injected kv apply disk fault")
	require.Equal(t, uint64(1), kvStats.FlushErrors)
	require.Contains(t, kvStats.LastFlushErr, "injected kv flush io error")
	require.Equal(t, uint64(2), kvStats.Pebble.CompactionErrors)
	require.Equal(t, uint64(1), kvStats.Pebble.FlushErrors)
	require.Equal(t, uint64(3), kvStats.Pebble.OtherBgErrors)
	require.Equal(t, uint64(4), kvStats.Pebble.WriteStallCount)
	require.Equal(t, int32(1), kvStats.Pebble.WriteStallsActive)
	require.Equal(t, "injected pebble bg err", kvStats.Pebble.LastBgErr)

	logs := readLogs()
	require.Contains(t, logs, "cluster: kvgroup apply persisted failed")
	require.Contains(t, logs, "injected kv apply disk fault")
	require.Contains(t, logs, "cluster: kvgroup flush failed")
	require.Contains(t, logs, "injected kv flush io error")

	// --- Part B: IdemStore.HealthStats() + persist & Pebble EventListener logging ---
	idemWALFS := sim.NewSimFS(sim.NewRand(4))
	idemWAL, err := wal.Open(idemWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	idemCoord := wal.NewNodeWALCoordinator(idemWAL, clk)

	idem, err := NewIdemStore(IdemStoreConfig{
		ShardID:               51,
		Clock:                 clk,
		WALCoord:              idemCoord,
		WAL:                   idemWAL,
		DefaultTTL:            time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "idem-obs"),
		PebbleOverlayMaxItems: 1000,
	})
	require.NoError(t, err)
	defer func() { _ = idem.Close() }()

	_, _, err = idem.Claim(ctx, "acct", "k1", ulid.MustNew(1, nil), time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(1), idem.HealthStats().OverlayItems)

	// Inject a real persistCommitted error by closing the underlying WAL so
	// PersistCommittedLSN fails inside persistCommitted.
	require.NoError(t, idemWAL.Close())
	require.Error(t, idem.PersistCommitted())

	// Exercise Pebble EventListener callbacks (including categorized dedup).
	compErr := errors.New("injected idem compaction io error")
	flushErr := errors.New("injected idem flush io error")
	bgErr := errors.New("injected idem other bg error")
	idem.pebble.onCompactionEnd(pebble.CompactionInfo{JobID: 1, Err: compErr})
	idem.pebble.onBackgroundError(compErr) // deduplicated against CompactionEnd
	idem.pebble.onFlushEnd(pebble.FlushInfo{JobID: 2, Err: flushErr})
	idem.pebble.onBackgroundError(flushErr) // deduplicated against FlushEnd
	idem.pebble.onBackgroundError(bgErr)
	idem.pebble.onWriteStallBegin(pebble.WriteStallBeginInfo{Reason: "L0 file count limit"})
	require.Equal(t, int32(1), idem.HealthStats().WriteStallsActive)
	idem.pebble.onWriteStallEnd()

	idemStats := idem.HealthStats()
	require.Equal(t, int64(1), idemStats.OverlayItems)
	require.Equal(t, uint64(1), idemStats.PersistErrors)
	require.NotEmpty(t, idemStats.LastPersistErr)
	require.Equal(t, uint64(1), idemStats.CompactionErrors)
	require.Equal(t, uint64(1), idemStats.FlushErrors)
	require.Equal(t, uint64(1), idemStats.OtherBgErrors)
	require.Equal(t, uint64(1), idemStats.WriteStallCount)
	require.Equal(t, int32(0), idemStats.WriteStallsActive)
	require.Equal(t, bgErr.Error(), idemStats.LastBgErr)

	logs = readLogs()
	require.Contains(t, logs, "cluster: idem overlay persist failed")
	require.Contains(t, logs, "cluster: idem pebble compaction error")
	require.Contains(t, logs, "cluster: idem pebble flush error")
	require.Contains(t, logs, "cluster: idem pebble background error")
	require.Contains(t, logs, "cluster: idem pebble write stall begin")

	// --- Part C: KV client retry jitter & sweep throughput defaults ---
	require.Equal(t, 2048, DefaultKVSweepBatchLimit)
	require.Equal(t, 64, DefaultKVMaxConcurrentBulkReadsPerShard)
	require.Equal(t, 20*time.Millisecond, jitteredKVRetryBackoff(clk, 20*time.Millisecond),
		"SimClock retry backoff must remain deterministic")

	realClk := sys.NewRealClock()
	seen := make(map[time.Duration]struct{})
	for range 32 {
		d := jitteredKVRetryBackoff(realClk, 20*time.Millisecond)
		require.GreaterOrEqual(t, d, 10*time.Millisecond)
		require.Less(t, d, 20*time.Millisecond)
		seen[d] = struct{}{}
	}
	require.Greater(t, len(seen), 1, "RealClock retry backoff should jitter across [backoff/2, backoff)")

	// --- Part D: Adaptive multi-pass KV sweep drains > batchLimit expired keys per tick ---
	sweepWALFS := sim.NewSimFS(sim.NewRand(6))
	sweepWAL, err := wal.Open(sweepWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = sweepWAL.Close() }()
	sweepCoord := wal.NewNodeWALCoordinator(sweepWAL, clk)

	sweepPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = sweepPool.Close() }()

	kvSweep, err := OpenKVGroup(KVGroupConfig{
		GroupID:        60,
		Clock:          clk,
		WALCoord:       sweepCoord,
		WAL:            sweepWAL,
		MemDB:          sweepPool.DBForGroup(60),
		CommitTracking: true,
		StartFenced:    true,
	})
	require.NoError(t, err)
	defer func() { _ = kvSweep.Close() }()

	repSweep, err := NewReplica(ReplicaConfig{
		NodeID:  "n1",
		ShardID: 60,
		Clock:   clk,
		Store:   kvSweep,
	})
	require.NoError(t, err)
	defer repSweep.Stop()

	sweepTbl := NewTable()
	sweepTbl.Version = 1
	sweepTbl.Shards[60] = ShardRow{
		ShardID:          60,
		Kind:             ShardKindKV,
		Primary:          "n1",
		Replicas:         []string{"n1"},
		InSync:           []string{"n1"},
		Term:             1,
		MinCommittedTerm: 0,
		Epoch:            1,
	}
	sweepTbl.KVShardIDs = []uint32{60}
	require.NoError(t, repSweep.ApplyTable(ctx, sweepTbl))
	repSweep.OnReportAckTagged(1, 1, clk.MonoNow(), 10*time.Second, clk.NowMS())
	require.True(t, repSweep.IsOpen())

	// Insert 150 short-TTL keys, then advance clock past TTL and run ONE
	// sweepMountedKVShards tick with KVSweepBatchLimit=50; adaptive multi-pass
	// (up to 4 passes) should sweep more than a single 50-key batch in 1 tick.
	for i := range 150 {
		sk := kvstore.Key{Kind: kvstore.KindValue}
		sk.NSLen = uint8(copy(sk.NS[:], "sw"))
		sk.NameLen = uint8(copy(sk.Name[:], fmt.Sprintf("k-%04d", i)))
		require.NoError(t, kvSweep.WithTable(func(tbl *kvengine.Table) error {
			_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: sk, Value: []byte("x"), TTL: time.Minute})
			return setErr
		}))
	}
	clk.Advance(2 * time.Minute)
	// Renew primary lease after advancing SimClock past TTL.
	repSweep.OnReportAckTagged(1, 1, clk.MonoNow(), 10*time.Second, clk.NowMS())
	require.True(t, repSweep.IsOpen())

	sweepNode := &Node{
		cfg:   NodeConfig{NodeID: "n1", BootID: "b1", KVSweepBatchLimit: 50},
		clock: clk,
		replicas: map[uint32]*mountedShard{
			60: {shardID: 60, kind: ShardKindKV, kvGroup: kvSweep, replica: repSweep},
		},
	}
	// Start from cursor nil (start of keyspace) so all 150 expired keys lie ahead
	// deterministically within the single tick.
	sweepNode.sweepMountedKVShards(ctx, map[uint32][]byte{60: nil}, map[uint32]bool{60: true})
	sm := sweepNode.KVMetrics()
	require.Greater(t, sm.SweepPasses, uint64(1), "adaptive sweep must run multiple bounded passes on a large batch of expired keys")
	require.LessOrEqual(t, sm.SweepPasses, uint64(maxAdaptiveSweepPasses))
	require.Greater(t, sm.SweepKeysDeleted, uint64(50), "adaptive sweep must delete > 1 batchLimit in one tick")
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type failMarkerFileStore struct {
	sys.FileStore
	failWrite atomic.Bool
}

func (f *failMarkerFileStore) Open(name string) (sys.File, error) {
	if f.failWrite.Load() && name == installmarker.FileName {
		return nil, errors.New("injected kv install marker write error")
	}
	return f.FileStore.Open(name)
}

type failMarkerVFS struct {
	vfs.FS
	failCreate atomic.Bool
}

func (f *failMarkerVFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.failCreate.Load() && strings.HasSuffix(name, "install.inprogress") {
		return nil, errors.New("injected idem install marker create error")
	}
	return f.FS.Create(name, category)
}

// TestKVIdemNeedsCatchupNeverForgetsWALWithoutDurableInstallMarker is a
// regression test for snapshot installation across KVShard and IdemStore.
//
//   - Neither KVShard nor IdemStore may call walCoord.ForgetShard while
//     needsCatchup is set unless a durable install.inprogress marker exists on
//     disk (writing one first if missing, and keeping WAL pinned if persisting
//     the marker fails or no durable marker store exists).
func TestKVIdemNeedsCatchupNeverForgetsWALWithoutDurableInstallMarker(t *testing.T) {
	t.Run("kv_shard_marker_write_failure_keeps_wal_pinned", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(201))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		memPool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		defer func() { _ = memPool.Close() }()

		kv1, err := OpenKVGroup(KVGroupConfig{
			GroupID:  1,
			Clock:    clk,
			WALCoord: coord,
			WAL:      w,
			MemDB:    memPool.DBForGroup(1),
		})
		require.NoError(t, err)
		defer func() { _ = kv1.Close() }()

		metaFS2 := &failMarkerFileStore{FileStore: sim.NewSimFS(sim.NewRand(204))}
		kv2, err := OpenKVGroup(KVGroupConfig{
			GroupID:  2,
			Clock:    clk,
			WALCoord: coord,
			WAL:      w,
			MemDB:    memPool.DBForGroup(2),
			MetaFS:   metaFS2,
		})
		require.NoError(t, err)
		defer func() { _ = kv2.Close() }()

		val := make([]byte, 512)
		for idx := range val {
			val[idx] = byte((idx*37 + 11) ^ (idx >> 1))
		}
		for i := range 20 {
			val[0] = byte(i)
			k1 := kvstore.Key{Kind: kvstore.KindValue}
			k1.NSLen = uint8(copy(k1.NS[:], "ns"))
			k1.NameLen = uint8(copy(k1.Name[:], fmt.Sprintf("k1-%03d", i)))
			require.NoError(t, kv1.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: val})
				return setErr
			}))
			k2 := kvstore.Key{Kind: kvstore.KindValue}
			k2.NSLen = uint8(copy(k2.NS[:], "ns"))
			k2.NameLen = uint8(copy(k2.Name[:], fmt.Sprintf("k2-%03d", i)))
			require.NoError(t, kv2.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: val})
				return setErr
			}))
		}
		require.NoError(t, w.Flush())
		require.Greater(t, w.Stats().SealedSegments, 1)

		// Arm marker write failure and force RebuildFromWAL(0) rollback refusal:
		// needsCatchup latches in memory, WriteInstallMarker fails, and ReclaimWAL
		// MUST keep WAL pinned (never ForgetShard without durable marker).
		metaFS2.failWrite.Store(true)
		err = kv2.RebuildFromWAL(0)
		require.ErrorIs(t, err, ErrNeedCatchup)
		require.True(t, kv2.NeedsCatchup())
		hasMarker, mErr := kv2.HasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, hasMarker)

		require.NoError(t, kv1.ReclaimWAL())
		require.NoError(t, kv2.ReclaimWAL())
		require.False(t, w.IsShardForgotten(2), "kv shard must NOT be forgotten when install marker write fails")
		_, reg := coord.EffectiveSafeLSN(2)
		require.True(t, reg)
		reclaimedWhileFailed, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, reclaimedWhileFailed, "shared WAL must remain pinned while install marker cannot be written")

		// Disarm marker write failure: next ReclaimWAL writes durable marker and forgets shard 2.
		metaFS2.failWrite.Store(false)
		require.NoError(t, kv2.ReclaimWAL())
		hasMarker, mErr = kv2.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, hasMarker, "releaseWALForNeedsCatchup must persist missing install marker before ForgetShard")
		require.True(t, w.IsShardForgotten(2))
		reclaimedAfter, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Greater(t, reclaimedAfter, 0)
	})

	t.Run("idem_pebble_marker_write_failure_keeps_wal_pinned", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(202))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		idem1, err := NewIdemStore(IdemStoreConfig{
			ShardID:    10,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			DefaultTTL: time.Hour,
			PebbleDir:  filepath.Join(t.TempDir(), "idem-10"),
		})
		require.NoError(t, err)
		defer func() { _ = idem1.Close() }()

		failFS := &failMarkerVFS{FS: vfs.Default}
		idem2, err := NewIdemStore(IdemStoreConfig{
			ShardID:    11,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			DefaultTTL: time.Hour,
			PebbleDir:  filepath.Join(t.TempDir(), "idem-11"),
			PebbleFS:   failFS,
		})
		require.NoError(t, err)
		defer func() { _ = idem2.Close() }()

		for i := range 80 {
			_, _, err := idem1.Claim(ctx, "acct-1", fmt.Sprintf("p1-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
			require.NoError(t, err)
			_, _, err = idem2.Claim(ctx, "acct-2", fmt.Sprintf("p2-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(1000+i), nil), time.Hour)
			require.NoError(t, err)
		}
		require.NoError(t, w.Flush())
		require.NoError(t, idem2.PersistCommitted())
		require.Greater(t, w.Stats().SealedSegments, 1)

		// Arm marker write failure and force rollback refusal on Pebble IdemStore.
		failFS.failCreate.Store(true)
		err = idem2.RebuildFromWAL(0)
		require.ErrorIs(t, err, ErrNeedCatchup)
		require.True(t, idem2.NeedsCatchup())
		hasMarker, mErr := idem2.pebble.hasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, hasMarker)

		require.NoError(t, idem1.ReclaimWAL())
		require.NoError(t, idem2.ReclaimWAL())
		require.False(t, w.IsShardForgotten(11), "pebble idem shard must NOT be forgotten when install marker write fails")
		reclaimedWhileFailed, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, reclaimedWhileFailed)

		// Disarm marker write failure -> ReclaimWAL writes durable marker and forgets shard 11.
		failFS.failCreate.Store(false)
		require.NoError(t, idem2.ReclaimWAL())
		hasMarker, mErr = idem2.pebble.hasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, hasMarker)
		require.True(t, w.IsShardForgotten(11))
		reclaimedAfter, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Greater(t, reclaimedAfter, 0)
	})

	t.Run("idem_pure_memory_without_snapfs_keeps_wal_pinned", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(203))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		idemMem, err := NewIdemStore(IdemStoreConfig{
			ShardID:    25,
			Clock:      clk,
			WALCoord:   coord,
			WAL:        w,
			DefaultTTL: time.Hour,
		})
		require.NoError(t, err)
		defer func() { _ = idemMem.Close() }()

		for i := range 60 {
			_, _, err := idemMem.Claim(ctx, "acct", fmt.Sprintf("mem-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
			require.NoError(t, err)
		}
		require.NoError(t, w.Flush())
		require.Greater(t, w.Stats().SealedSegments, 0)

		// Pure in-memory IdemStore has neither Pebble nor SnapFS to store a durable
		// install marker; it MUST keep WAL pinned even if needsCatchup is latched.
		require.ErrorIs(t, idemMem.RebuildFromWAL(0), ErrNeedCatchup)
		require.True(t, idemMem.NeedsCatchup())
		require.NoError(t, idemMem.ReclaimWAL())
		require.False(t, w.IsShardForgotten(25), "pure in-memory IdemStore without durable marker store must never ForgetShard")
		reclaimed, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Equal(t, 0, reclaimed)
	})
}

// TestIdemPebbleResetFromSnapshotReregistersWALAndSurvivesImmediateReclaim
// checks that restoring a snapshot registers the shard with the WAL again.
//
//   - Put a Pebble-backed IdemStore into needsCatchup and trigger WAL reclaim
//     so it gets ForgetSharded.
//   - Complete full Pebble snapshot catchup (ResetFromSnapshot via idem-pebble/1)
//     which MUST call ensureWALRegistered() BEFORE AppendShardReset and
//     ResetShardCheckpoint.
//   - Immediately trigger shared NodeWALCoordinator.Reclaim(0) with NO
//     post-snapshot live writes, verify the segment containing RecShardReset is
//     NOT reclaimed, and verify a crash-restart recovers cleanly with
//     NeedsCatchup() == false and all snapshot keys intact.
func TestIdemPebbleResetFromSnapshotReregistersWALAndSurvivesImmediateReclaim(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(301))

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)

	dir1 := filepath.Join(t.TempDir(), "idem-src")
	dir2 := filepath.Join(t.TempDir(), "idem-dst")

	idem1, err := NewIdemStore(IdemStoreConfig{
		ShardID:    10,
		Clock:      clk,
		WALCoord:   coord,
		WAL:        w,
		DefaultTTL: time.Hour,
		PebbleDir:  dir1,
	})
	require.NoError(t, err)

	idem2, err := NewIdemStore(IdemStoreConfig{
		ShardID:    11,
		Clock:      clk,
		WALCoord:   coord,
		WAL:        w,
		DefaultTTL: time.Hour,
		PebbleDir:  dir2,
	})
	require.NoError(t, err)

	expected := make(map[string]ulid.ULID, 80)
	for i := range 80 {
		key1 := fmt.Sprintf("src-%04d-padding-for-wal-rotation", i)
		runID := ulid.MustNew(uint64(i+1), nil)
		expected[key1] = runID
		_, _, err := idem1.Claim(ctx, "acct-1", key1, runID, time.Hour)
		require.NoError(t, err)
		_, _, err = idem2.Claim(ctx, "acct-2", fmt.Sprintf("dst-%04d-padding-for-wal-rotation", i), ulid.MustNew(uint64(1000+i), nil), time.Hour)
		require.NoError(t, err)
	}
	require.NoError(t, w.Flush())
	require.Greater(t, w.Stats().SealedSegments, 1)

	// 1. Put idem2 into needsCatchup and trigger WAL reclaim so shard 11 is ForgetSharded.
	dstSnap := idemPebbleFileSnap{s: idem2}
	require.Equal(t, IdemPebbleSnapshotEngineTag, dstSnap.SnapshotEngineTag())
	require.NoError(t, dstSnap.WipeForInstall())
	require.True(t, idem2.NeedsCatchup())

	require.NoError(t, idem1.ReclaimWAL())
	require.NoError(t, idem2.ReclaimWAL())
	require.True(t, w.IsShardForgotten(11), "needsCatchup shard 11 must be ForgetSharded on ReclaimWAL")
	_, regWhileForgotten := coord.EffectiveSafeLSN(11)
	require.False(t, regWhileForgotten)

	reclaimedOld, err := coord.Reclaim(0)
	require.NoError(t, err)
	require.Greater(t, reclaimedOld, 0)

	// 2. Run full Pebble chunked snapshot catchup via idem-pebble/1.
	srcSnap := idemPebbleFileSnap{s: idem1}
	pinID, snapLSN, files, unpin, err := srcSnap.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	require.Greater(t, snapLSN, uint64(0))
	buf := make([]byte, 4096)
	for _, f := range files {
		var off int64
		for {
			n, rErr := srcSnap.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
			if n > 0 {
				require.NoError(t, dstSnap.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
				off += int64(n)
			}
			if rErr != nil || n == 0 {
				break
			}
		}
		require.NoError(t, dstSnap.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	unpin()

	const snapTerm = uint64(2)
	_, dur1, _, hash1 := idem1.WALState()
	_, snapHash, err := idem1.resolveWALMetaAtLSN(snapLSN, dur1, idem1.Term(), hash1)
	require.NoError(t, err)
	require.NotZero(t, snapHash)
	require.NoError(t, dstSnap.ResetFromSnapshot(snapTerm, snapLSN, snapHash))
	require.False(t, idem2.NeedsCatchup())
	require.False(t, w.IsShardForgotten(11), "ResetFromSnapshot must clear forgotten marker")
	safeLSN, regAfter := coord.EffectiveSafeLSN(11)
	require.True(t, regAfter, "ResetFromSnapshot must re-register shard 11 with walCoord")
	require.Equal(t, snapLSN+1, safeLSN)

	// 3. Immediately trigger shared NodeWALCoordinator.Reclaim(0) with NO post-snapshot
	// live writes: the segment containing RecShardReset MUST NOT be reclaimed,
	// wal.ckpt MUST persist shard 11's checkpoint (proving shard 11 is registered
	// and not forgotten in NodeWALCoordinator), and RecShardReset MUST remain intact.
	reclaimedNow, err := coord.Reclaim(0)
	require.NoError(t, err)
	require.Equal(t, 0, reclaimedNow, "segment containing RecShardReset must NOT be reclaimed")
	require.Equal(t, snapLSN+1, w.Checkpoint(11), "re-registered shard 11 must have its checkpoint persisted in wal.ckpt on Reclaim")
	rst, hasRst := w.ShardResetAnchor(11)
	require.True(t, hasRst, "RecShardReset anchor must be retained immediately after ResetFromSnapshot and Reclaim")
	require.Equal(t, snapLSN, rst.LSN)
	require.Equal(t, snapTerm, rst.Term)
	require.Equal(t, snapHash, rst.PrefixHash)

	// 4. Crash-restart: close stores & WAL, reopen from durable walFS + PebbleDir,
	// and verify clean recovery with NeedsCatchup() == false and all snapshot keys intact.
	require.NoError(t, idem1.Close())
	require.NoError(t, idem2.Close())
	require.NoError(t, coord.Close())

	w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithSegmentBytes(4<<10))
	require.NoError(t, err)
	defer func() { _ = w2.Close() }()
	coord2 := wal.NewNodeWALCoordinator(w2, clk)

	require.False(t, w2.IsShardForgotten(11), "reopened WAL must not mark recovered shard 11 forgotten")
	walSt, ok := w2.ShardState(11)
	require.True(t, ok)
	require.Equal(t, snapLSN, walSt.DurableLSN)
	require.Equal(t, snapTerm, walSt.LastTerm)
	require.Equal(t, snapHash, walSt.PrefixHash)

	idem2Restart, err := NewIdemStore(IdemStoreConfig{
		ShardID:    11,
		Clock:      clk,
		WALCoord:   coord2,
		WAL:        w2,
		DefaultTTL: time.Hour,
		PebbleDir:  dir2,
	})
	require.NoError(t, err)
	defer func() { _ = idem2Restart.Close() }()

	require.False(t, idem2Restart.NeedsCatchup(), "crash-restart after ResetFromSnapshot + immediate Reclaim must recover with needsCatchup == false")
	require.Equal(t, snapLSN, idem2Restart.AppliedLSN())
	require.Equal(t, snapLSN, idem2Restart.DurableLSN())
	for k, wantRunID := range expected {
		gotRunID, st := idem2Restart.Lookup("acct-1", k)
		require.Equal(t, IdemClaimExists, st, "snapshot key %s must survive crash-restart", k)
		require.Equal(t, wantRunID, gotRunID)
	}
}

// TestKVShardFallbackFlushCloseSafetyAndFlushForSnapshotLSN checks how close,
// install, and snapshot operations wait for a running flush.
//
//   - Pool.Close() and WipeForInstall() MUST wait for any in-flight async
//     Flush() goroutine to exit BEFORE closing/wiping the backing DB.
//   - FlushForSnapshot MUST verify the returned flushedLSN >= snapLSN and run
//     one more flush pass if an already-in-flight flush completed at an earlier
//     LSN.
func TestKVShardFallbackFlushCloseSafetyAndFlushForSnapshotLSN(t *testing.T) {
	t.Run("WipeForInstallAndCloseWaitForInFlightFallbackFlush", func(t *testing.T) {
		for _, mode := range []string{"wipe", "close"} {
			t.Run(mode, func(t *testing.T) {
				ctx := context.Background()
				clk := sys.NewRealClock()
				walFS := sim.NewSimFS(sim.NewRand(401))
				w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
				require.NoError(t, err)
				defer func() { _ = w.Close() }()
				coord := wal.NewNodeWALCoordinator(w, clk)

				slowFS := &slowSSTFlushVFS{
					FS:           vfs.NewMem(),
					blockCh:      make(chan struct{}),
					flushStarted: make(chan struct{}),
				}
				var unblockOnce sync.Once
				unblock := func() { unblockOnce.Do(func() { close(slowFS.blockCh) }) }
				defer unblock()

				pool, err := pebblepool.Open(pebblepool.PoolConfig{
					Dir:           "kvpool",
					FS:            slowFS,
					Class:         pebblepool.ClassKV,
					NumDBs:        1,
					MemTableBytes: 256 << 10,
					Clock:         clk,
				})
				require.NoError(t, err)

				kv, err := OpenKVGroup(KVGroupConfig{
					GroupID:     41,
					Clock:       clk,
					WALCoord:    coord,
					WAL:         w,
					PebbleDB:    pool.DBForGroup(41),
					PebbleFS:    slowFS,
					SnapshotDir: "kvsnap",
				})
				require.NoError(t, err)

				k := kvstore.Key{Kind: kvstore.KindValue}
				k.NSLen = uint8(copy(k.NS[:], "ns"))
				k.NameLen = uint8(copy(k.Name[:], "k1"))
				require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
					_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v1")})
					return setErr
				}))

				// Start async Pebble Flush() via short-timeout ReclaimWALContext.
				slowFS.stallFirst.Store(true)
				tCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
				rErr := kv.ReclaimWALContext(tCtx)
				cancel()
				require.ErrorIs(t, rErr, context.DeadlineExceeded)
				<-slowFS.flushStarted
				require.Equal(t, int32(1), slowFS.active.Load())

				done := make(chan error, 1)
				go func() {
					if mode == "wipe" {
						done <- kv.WipeForInstall()
					} else {
						if cErr := kv.Close(); cErr != nil {
							done <- cErr
							return
						}
						done <- pool.Close()
					}
				}()

				// Must remain blocked until the in-flight Flush() exits.
				select {
				case err := <-done:
					t.Fatalf("%s returned early while async Flush() was still running (err=%v, flushActive=%d)", mode, err, slowFS.active.Load())
				case <-time.After(30 * time.Millisecond):
				}

				unblock()
				require.NoError(t, <-done)
				require.Equal(t, int32(0), slowFS.active.Load())
				if mode == "wipe" {
					require.NoError(t, kv.Close())
					require.NoError(t, pool.Close())
				}
			})
		}
	})

	t.Run("FlushForSnapshotRunsSecondPassWhenInFlightFlushLagsSnapLSN", func(t *testing.T) {
		ctx := context.Background()
		clk := sys.NewRealClock()
		walFS := sim.NewSimFS(sim.NewRand(402))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer func() { _ = w.Close() }()
		coord := wal.NewNodeWALCoordinator(w, clk)

		rawFS := vfs.NewCrashableMem()
		slowFS := &slowSSTFlushVFS{
			FS:           rawFS,
			blockCh:      make(chan struct{}),
			flushStarted: make(chan struct{}),
		}
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(slowFS.blockCh) }) }
		defer unblock()

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            slowFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		defer func() { _ = pool.Close() }()

		kv, err := OpenKVGroup(KVGroupConfig{
			GroupID:     42,
			Clock:       clk,
			WALCoord:    coord,
			WAL:         w,
			PebbleDB:    pool.DBForGroup(42),
			PebbleFS:    slowFS,
			SnapshotDir: "kvsnap",
		})
		require.NoError(t, err)
		defer func() { _ = kv.Close() }()

		setKey := func(name, val string) {
			k := kvstore.Key{Kind: kvstore.KindValue}
			k.NSLen = uint8(copy(k.NS[:], "ns"))
			k.NameLen = uint8(copy(k.Name[:], name))
			require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte(val)})
				return setErr
			}))
		}

		// Write LSN 1 and start an async Pebble flush that captures LSN 1 then blocks.
		setKey("k1", "v1")
		lsn1 := kv.AppliedLSN()
		require.Equal(t, uint64(1), lsn1)

		slowFS.stallFirst.Store(true)
		tCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		rErr := kv.ReclaimWALContext(tCtx)
		cancel()
		require.ErrorIs(t, rErr, context.DeadlineExceeded)
		<-slowFS.flushStarted

		// Commit LSN 2 while the first flush is still in flight at LSN 1.
		setKey("k2", "v2")
		lsn2 := kv.AppliedLSN()
		require.Greater(t, lsn2, lsn1)

		flushDone := make(chan error, 1)
		go func() {
			flushDone <- kv.FlushForSnapshot(ctx, lsn2, 0)
		}()

		// Give FlushForSnapshot a moment to join the in-flight flush, then release it.
		time.Sleep(20 * time.Millisecond)
		unblock()

		require.NoError(t, <-flushDone)
		require.Equal(t, int32(2), slowFS.totalFlushes.Load(), "FlushForSnapshot must run a second flush pass when the joined in-flight flush returned flushedLSN < snapLSN")

		// Verify LSN 2 actually reached durable Pebble SST state (survives power-loss CrashClone).
		crashedFS := rawFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
		checkPool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            crashedFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		defer func() { _ = checkPool.Close() }()
		gm, ok, err := checkPool.DBForGroup(42).ReadGroupMeta(42)
		require.NoError(t, err)
		require.True(t, ok)
		require.GreaterOrEqual(t, gm.AppliedGroupLSN, lsn2)
	})
}

// TestIdemPebbleSweepExpiredApplyErrorRecordsHealthAndCount checks a failed
// p.db.Apply(batch, pebble.NoSync) in sweepPebbleExpired.  removed excludes
// the failed batch.  p.recordPersistErr records the error in HealthStats
// and the caller receives the error.
func TestIdemPebbleSweepExpiredApplyErrorRecordsHealthAndCount(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	s, err := NewIdemStore(IdemStoreConfig{
		ShardID:               70,
		Clock:                 clk,
		DefaultTTL:            time.Hour,
		PebbleDir:             filepath.Join(t.TempDir(), "sweep-apply-err"),
		PebbleOverlayMaxItems: 1000,
	})
	require.NoError(t, err)
	defer func() { _ = s.Close() }()

	for i := range 10 {
		_, st, claimErr := s.Claim(ctx, "acct", fmt.Sprintf("exp-err-%02d", i), ulid.MustNew(uint64(i+1), nil), time.Hour)
		require.NoError(t, claimErr)
		require.Equal(t, IdemClaimCreated, st)
	}
	require.NoError(t, s.PersistCommitted())
	require.Zero(t, s.HealthStats().OverlayItems)

	// Expire all 10 keys.
	clk.Advance(2 * time.Hour)

	// Reopen the underlying Pebble DB in ReadOnly mode so expiry-index iteration
	// and primary Get succeed while db.Apply(batch, pebble.NoSync) fails with
	// pebble.ErrReadOnly.
	p := s.pebble
	p.writeMu.Lock()
	require.NoError(t, p.closeDBLocked())
	roDB, err := pebble.Open(p.dir, &pebble.Options{
		FS:       p.fs,
		ReadOnly: true,
	})
	require.NoError(t, err)
	p.dbMu.Lock()
	p.db = roDB
	p.dbMu.Unlock()
	p.writeMu.Unlock()

	removed, err := s.SweepExpiredContext(ctx)
	require.Error(t, err, "sweepPebbleExpired must return db.Apply error")
	require.ErrorIs(t, err, pebble.ErrReadOnly)
	require.Equal(t, 0, removed, "removed count must not include failed Pebble delete batch")

	stats := s.HealthStats()
	require.Equal(t, uint64(1), stats.PersistErrors, "sweepPebbleExpired Apply error must call recordPersistErr")
	require.NotEmpty(t, stats.LastPersistErr)
}

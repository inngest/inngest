package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/kvstore/kvpebble"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestNeedsCatchupKVAndIdemDoNotPinSharedWAL verifies P0-3:
//   - A merely fenced healthy shard keeps its WAL floor pinned.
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

		kv1, err := OpenKVShard(KVShardConfig{
			ShardID:  1,
			Clock:    clk,
			WALCoord: coord,
			WAL:      w,
			Backend:  NewMemKVSnapshotter(nil),
		})
		require.NoError(t, err)
		defer func() { _ = kv1.Close() }()

		kv2, err := OpenKVShard(KVShardConfig{
			ShardID:  2,
			Clock:    clk,
			WALCoord: coord,
			WAL:      w,
			Backend:  NewMemKVSnapshotter(nil),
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
			require.NoError(t, kv1.WithTable(func(tbl *kvstore.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: val})
				return setErr
			}))

			k2 := kvstore.Key{Kind: kvstore.KindValue}
			k2.NSLen = uint8(copy(k2.NS[:], "ns"))
			k2.NameLen = uint8(copy(k2.Name[:], fmt.Sprintf("s2-%03d", i)))
			require.NoError(t, kv2.WithTable(func(tbl *kvstore.Table) error {
				_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: val})
				return setErr
			}))
		}
		require.NoError(t, w.Flush())
		require.Greater(t, w.Stats().SealedSegments, 1, "expected multiple sealed WAL segments")

		// 1. Healthy shard 2 that is merely fenced (NOT needsCatchup) MUST NOT be forgotten.
		kv2.SetFenced(true)
		require.NoError(t, kv1.ReclaimWAL())
		require.NoError(t, kv2.ReclaimWAL())
		require.False(t, w.IsShardForgotten(2), "merely fenced healthy kv shard must not be forgotten")
		_, reg := coord.EffectiveSafeLSN(2)
		require.True(t, reg, "merely fenced healthy kv shard must remain registered")

		segsBefore := w.Stats().SealedSegments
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
		snapLSN, files, unpin, err := kv1.PinSnapshot(0)
		require.NoError(t, err)
		buf := make([]byte, 4096)
		for _, f := range files {
			var off int64
			for {
				n, rErr := kv1.ReadSnapshotChunk(f.Family, f.Name, off, buf)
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
			require.NoError(t, kv2.FinalizeSnapshotFile(f.Family, f.Name))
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
		require.NoError(t, kv2.WithTable(func(tbl *kvstore.Table) error {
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
		_, _, _, err = idem2.Fence()
		require.NoError(t, err)
		require.NoError(t, idem1.ReclaimWAL())
		require.NoError(t, idem2.ReclaimWAL())
		require.False(t, w.IsShardForgotten(11), "merely fenced healthy idem shard must not be forgotten")

		segsBefore := w.Stats().SealedSegments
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
		snapLSN, files, unpin, err := srcSnap.PinSnapshot(0)
		require.NoError(t, err)
		buf := make([]byte, 4096)
		for _, f := range files {
			var off int64
			for {
				n, rErr := srcSnap.ReadSnapshotChunk(f.Family, f.Name, off, buf)
				if n > 0 {
					require.NoError(t, fSnap.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if rErr != nil || n == 0 {
					break
				}
			}
			require.NoError(t, fSnap.FinalizeSnapshotFile(f.Family, f.Name))
		}
		unpin()

		require.NoError(t, fSnap.ResetFromSnapshot(2, snapLSN, 0x5678))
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

// TestIdemSweepExpiredIsBoundedPerPass verifies P1-3:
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
		PebbleOverlayMaxItems:     1000,
		PebbleHardOverlayMaxItems: 8,
	})
	require.NoError(t, err)
	defer func() { _ = sCap.Close() }()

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

// slowFlushOnlyEngine wraps kvstore.MemEngine without implementing
// flushContextEngine so KVShard.flushEngineContext takes the async Flush() path.
type slowFlushOnlyEngine struct {
	*kvstore.MemEngine
	blockCh      chan struct{}
	flushStarted chan struct{}
	startOnce    sync.Once
	active       atomic.Int32
	maxActive    atomic.Int32
	totalFlushes atomic.Int32
}

func (e *slowFlushOnlyEngine) Flush() (uint64, error) {
	cur := e.active.Add(1)
	for {
		prev := e.maxActive.Load()
		if cur <= prev || e.maxActive.CompareAndSwap(prev, cur) {
			break
		}
	}
	e.totalFlushes.Add(1)
	e.startOnce.Do(func() { close(e.flushStarted) })
	defer e.active.Add(-1)
	<-e.blockCh
	return e.MemEngine.Flush()
}

type slowFlushBackend struct {
	KVSnapshotEngine
	eng kvstore.Engine
}

func (b *slowFlushBackend) Open() (kvstore.Engine, error) {
	return b.eng, nil
}

// TestKVReclaimWALContextDoesNotLeakGoroutinesOnTimeout verifies P2-3:
// 5 consecutive short-timeout ReclaimWALContext calls against an engine whose
// Flush() blocks must share a single in-flight async flush goroutine instead of
// spawning and leaking a new goroutine on every timeout.
func TestKVReclaimWALContextDoesNotLeakGoroutinesOnTimeout(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	walFS := sim.NewSimFS(sim.NewRand(5))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	coord := wal.NewNodeWALCoordinator(w, clk)

	slowEng := &slowFlushOnlyEngine{
		MemEngine:    kvstore.NewMemEngine(),
		blockCh:      make(chan struct{}),
		flushStarted: make(chan struct{}),
	}
	kv, err := OpenKVShard(KVShardConfig{
		ShardID:  40,
		Clock:    clk,
		WALCoord: coord,
		WAL:      w,
		Backend:  &slowFlushBackend{KVSnapshotEngine: NewMemKVSnapshotter(nil), eng: slowEng},
	})
	require.NoError(t, err)
	defer func() {
		select {
		case <-slowEng.blockCh:
		default:
			close(slowEng.blockCh)
		}
		_ = kv.Close()
	}()

	k := kvstore.Key{Kind: kvstore.KindValue}
	k.NSLen = uint8(copy(k.NS[:], "ns"))
	k.NameLen = uint8(copy(k.Name[:], "k1"))
	require.NoError(t, kv.WithTable(func(tbl *kvstore.Table) error {
		_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v1")})
		return setErr
	}))

	baseGoroutines := runtime.NumGoroutine()

	for i := range 5 {
		tCtx, cancel := context.WithTimeout(ctx, 15*time.Millisecond)
		rErr := kv.ReclaimWALContext(tCtx)
		cancel()
		require.ErrorIs(t, rErr, context.DeadlineExceeded, "call %d should time out while flush is blocked", i)
	}

	<-slowEng.flushStarted
	require.Equal(t, int32(1), slowEng.totalFlushes.Load(), "repeated timeouts must reuse the single in-flight Flush goroutine")
	require.Equal(t, int32(1), slowEng.maxActive.Load(), "at most 1 Flush goroutine may run concurrently")
	require.LessOrEqual(t, runtime.NumGoroutine()-baseGoroutines, 4, "goroutine count must remain bounded across repeated timeouts")

	// Unblock flush and confirm subsequent ReclaimWALContext succeeds cleanly.
	close(slowEng.blockCh)
	require.NoError(t, kv.ReclaimWALContext(ctx))
	require.Equal(t, int32(0), slowEng.active.Load())
}

// failingApplyFlushEngine wraps MemEngine and injects configurable Apply, Flush,
// and PebbleHealthStats values for HealthStats observability testing.
type failingApplyFlushEngine struct {
	*kvstore.MemEngine
	mu       sync.Mutex
	applyErr error
	flushErr error
	pebble   kvpebble.PebbleHealthStats
}

func (e *failingApplyFlushEngine) Apply(muts []kvstore.Mutation, lsn uint64) error {
	e.mu.Lock()
	err := e.applyErr
	e.mu.Unlock()
	if err != nil {
		return err
	}
	return e.MemEngine.Apply(muts, lsn)
}

func (e *failingApplyFlushEngine) Flush() (uint64, error) {
	e.mu.Lock()
	err := e.flushErr
	e.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return e.MemEngine.Flush()
}

func (e *failingApplyFlushEngine) HealthStats() kvpebble.PebbleHealthStats {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pebble
}

// TestKVAndIdemHealthStatsAndWarnLogging verifies:
//   - KVShard.HealthStats() reports apply, flush, and Pebble errors and emits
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

	// --- Part A: KVShard.HealthStats() + apply/flush warn logging ---
	walFS := sim.NewSimFS(sim.NewRand(5))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	coord := wal.NewNodeWALCoordinator(w, clk)

	eng := &failingApplyFlushEngine{
		MemEngine: kvstore.NewMemEngine(),
		applyErr:  errors.New("injected kv apply disk fault"),
		flushErr:  errors.New("injected kv flush io error"),
		pebble: kvpebble.PebbleHealthStats{
			CompactionErrors:  2,
			FlushErrors:       1,
			OtherBgErrors:     3,
			WriteStallCount:   4,
			WriteStallsActive: 1,
			LastBgErr:         "injected pebble bg err",
		},
	}
	kv, err := OpenKVShard(KVShardConfig{
		ShardID:          50,
		Clock:            clk,
		WALCoord:         coord,
		WAL:              w,
		Backend:          &slowFlushBackend{KVSnapshotEngine: NewMemKVSnapshotter(nil), eng: eng},
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	defer func() { _ = kv.Close() }()

	k := kvstore.Key{Kind: kvstore.KindValue}
	k.NSLen = uint8(copy(k.NS[:], "ns"))
	k.NameLen = uint8(copy(k.Name[:], "obs-key"))
	require.NoError(t, kv.WithTable(func(tbl *kvstore.Table) error {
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
	require.Contains(t, logs, "cluster: kv apply persisted failed")
	require.Contains(t, logs, "injected kv apply disk fault")
	require.Contains(t, logs, "cluster: kv flush failed")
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

	kvSweep, err := OpenKVShard(KVShardConfig{
		ShardID:        60,
		Clock:          clk,
		WALCoord:       sweepCoord,
		WAL:            sweepWAL,
		Backend:        NewMemKVSnapshotter(nil),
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
		MinCommittedTerm: 1,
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
		require.NoError(t, kvSweep.WithTable(func(tbl *kvstore.Table) error {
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
			60: {shardID: 60, kind: ShardKindKV, kv: kvSweep, replica: repSweep},
		},
	}
	// Start from cursor nil (start of keyspace) so all 150 expired keys lie ahead
	// deterministically within the single tick.
	sweepNode.sweepMountedKVShards(ctx, map[uint32][]byte{60: nil}, map[uint32]bool{60: true})
	sm := sweepNode.KVMetrics()
	require.Greater(t, sm.SweepPasses, uint64(1), "adaptive sweep must run multiple bounded passes on heavy expiration wave")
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

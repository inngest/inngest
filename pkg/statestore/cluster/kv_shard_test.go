package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
	"github.com/inngest/inngest/pkg/statestore/kvstore/kvpebble"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/stretchr/testify/require"
)

const kvTestShard uint32 = 42

func kvTestTenant(id byte) [32]byte {
	var t [32]byte
	t[0] = id
	return t
}

func kvTestKey(t *testing.T, kind kvstore.Kind, ns, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewKey(kvTestTenant(1), kind, ns, name)
	require.NoError(t, err)
	return k
}

type kvBackendKind string

const (
	kvBackendMem    kvBackendKind = "mem"
	kvBackendPebble kvBackendKind = "pebble"
)

type kvBackendHarness struct {
	kind      kvBackendKind
	simFS     *sim.SimFS
	pebbleFS  vfs.FS
	pebbleDir string
}

func newKVBackendHarness(t *testing.T, kind kvBackendKind, seed uint64) *kvBackendHarness {
	t.Helper()
	switch kind {
	case kvBackendMem:
		return &kvBackendHarness{
			kind:  kind,
			simFS: sim.NewSimFS(sim.NewRand(seed)),
		}
	case kvBackendPebble:
		return &kvBackendHarness{
			kind:      kind,
			pebbleFS:  vfs.NewCrashableMem(),
			pebbleDir: "kv-shard",
		}
	default:
		t.Fatalf("unknown backend kind %q", kind)
		return nil
	}
}

func (h *kvBackendHarness) newBackend(t *testing.T) KVSnapshotEngine {
	t.Helper()
	switch h.kind {
	case kvBackendMem:
		return NewMemKVSnapshotterWithFS(nil, h.simFS)
	case kvBackendPebble:
		b, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           h.pebbleDir,
			FS:            h.pebbleFS,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		return b
	default:
		t.Fatalf("unknown backend kind %q", h.kind)
		return nil
	}
}

func (h *kvBackendHarness) crashDropUnsynced() {
	if h.kind == kvBackendMem && h.simFS != nil {
		h.simFS.Crash(sim.PowerLossDropAll)
	}
}

func (h *kvBackendHarness) hasQuarantineEntry(t *testing.T) bool {
	t.Helper()
	switch h.kind {
	case kvBackendMem:
		names, err := h.simFS.List()
		require.NoError(t, err)
		for _, n := range names {
			if strings.HasPrefix(n, sys.QuarantineDir+"/"+kvMemSnapFilename+"-") {
				return true
			}
		}
		return false
	case kvBackendPebble:
		names, err := h.pebbleFS.List(h.pebbleDir + ".quarantine")
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		require.NoError(t, err)
		return len(names) > 0
	default:
		return false
	}
}

func forEachKVBackend(t *testing.T, fn func(t *testing.T, kind kvBackendKind)) {
	for _, kind := range []kvBackendKind{kvBackendMem, kvBackendPebble} {
		t.Run(string(kind), func(t *testing.T) {
			fn(t, kind)
		})
	}
}

func openKVTestShard(
	t *testing.T,
	clk *sim.SimClock,
	walFS sys.FileStore,
	backend KVSnapshotEngine,
	modify func(*KVShardConfig),
) (*KVShard, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	cfg := KVShardConfig{
		ShardID:  kvTestShard,
		Clock:    clk,
		WALCoord: coord,
		Backend:  backend,
	}
	if modify != nil {
		modify(&cfg)
	}
	sh, err := OpenKVShard(cfg)
	require.NoError(t, err)
	return sh, coord
}

// kvPrimaryRecords executes ops on a primary KVShard at term 1 and returns the
// RecKVOp records produced (LSN 1 is the RecTermBarrier).
func kvPrimaryRecords(
	t *testing.T,
	clk *sim.SimClock,
	kind kvBackendKind,
	ops func(ctx context.Context, tbl *kvstore.Table),
) []wal.Record {
	t.Helper()
	ctx := context.Background()
	h := newKVBackendHarness(t, kind, 101)
	sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(100)), h.newBackend(t), nil)
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()
	var recs []wal.Record
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		recs = append(recs, cloneWALRecord(rec))
		return nil
	}))
	_, err := sh.AppendTermBarrier(1)
	require.NoError(t, err)
	ops(ctx, sh.Table())
	return recs
}

func TestKVShardBasicCRUDListsAndFencing(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 11)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(10)), h.newBackend(t), nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		l1 := kvTestKey(t, kvstore.KindList, "ns", "list1")

		meta, err := sh.Table().Set(ctx, kvstore.SetReq{
			Key:   k1,
			Value: []byte("hello"),
			TTL:   time.Hour,
		})
		require.NoError(t, err)
		require.Equal(t, uint64(1), meta.Version)

		gotMeta, gotVal, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, uint64(1), gotMeta.Version)
		require.Equal(t, []byte("hello"), gotVal)

		require.NoError(t, sh.Table().Extend(ctx, k1, 2*time.Hour))

		pushed, err := sh.Table().Push(ctx, kvstore.PushReq{
			Key:  l1,
			Item: kvstore.Item{ID: "i1", Value: []byte("item-one")},
			TTL:  time.Hour,
		})
		require.NoError(t, err)
		require.True(t, pushed)

		st, err := sh.Table().Stat(ctx, l1)
		require.NoError(t, err)
		require.Equal(t, uint32(1), st.Count)

		items, err := sh.Table().Peek(ctx, l1, 10, 0)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, []byte("item-one"), items[0].Value)

		// Verify RecKVOp was recorded in WAL.
		var sawKVOp int
		require.NoError(t, coord.WAL().ReplayShard(kvTestShard, 1, func(rec wal.Record) error {
			if rec.Type == wal.RecKVOp {
				sawKVOp++
			}
			return nil
		}))
		require.Equal(t, 3, sawKVOp)
		require.Equal(t, "KVOp", wal.RecKVOp.String())

		// Fencing blocks primary writes; Unfence re-enables them.
		_, _, _, err = sh.Fence()
		require.NoError(t, err)
		require.True(t, sh.IsFenced())
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("blocked")})
		require.ErrorIs(t, err, engine.ErrFenced)

		// Follower mode also blocks client writes.
		sh.UnfenceFollower(2)
		require.False(t, sh.IsFenced())
		require.Equal(t, uint64(2), sh.Term())
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("follower-blocked")})
		require.ErrorIs(t, err, engine.ErrFenced)

		sh.Unfence(3)
		require.Equal(t, uint64(3), sh.Term())
		require.NoError(t, sh.Table().Delete(ctx, kvstore.DeleteReq{Key: k1}))
		_, _, err = sh.Table().Get(ctx, k1, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)
	})
}

func TestKVShardRestartAndWALReplayPreservesUncommittedOverlay(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvstore.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("v3")})
			require.NoError(t, err)
			// Overwrite k1 and delete k2 in the uncommitted tail.
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1-uncommitted")})
			require.NoError(t, err)
			require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: k2}))
		})
		require.Len(t, recs, 5)
		require.Equal(t, uint64(2), recs[0].LSN)
		require.Equal(t, uint64(6), recs[4].LSN)

		walFS := sim.NewSimFS(sim.NewRand(20))
		h := newKVBackendHarness(t, kind, 21)

		f, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)
		f.Unfence(1)

		// Commit LSN 2..3 (k1=v1, k2=v2) and flush engine + advance checkpoint.
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:2], 3))
		require.Equal(t, uint64(3), f.CommittedLSN())
		require.Equal(t, uint64(3), f.EngineAppliedLSN())
		require.NoError(t, f.ReclaimWAL())

		// Commit LSN 4 (k3=v3); keep LSN 5 (k1 overwrite) and LSN 6 (k2 delete)
		// durable in WAL and in overlay ONLY — never applied to engine.
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], 4))
		require.Equal(t, uint64(4), f.CommittedLSN())
		require.Equal(t, uint64(4), f.EngineAppliedLSN())

		require.NoError(t, f.Close())
		require.NoError(t, coord.Close())

		// Reopen: LSN 4 is committed and applied to engine; LSN 5..6 stay in
		// overlay uncommitted and must not leak to the engine.
		f2, coord2 := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer func() {
			_ = f2.Close()
			_ = coord2.Close()
		}()
		require.Equal(t, uint64(4), f2.CommittedLSN())
		require.Equal(t, uint64(4), f2.EngineAppliedLSN())
		require.Positive(t, f2.Table().OverlayBytes(), "uncommitted suffix must stay in overlay after restart")

		// k3 has no uncommitted overlay record so reading it returns v3.
		_, val, err := f2.Table().Get(ctx, k3, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v3"), val)

		// k1 has uncommitted overlay record at LSN 5: reading while fenced fails with ErrFenced.
		_, _, err = f2.Table().Get(ctx, k1, nil)
		require.ErrorIs(t, err, engine.ErrFenced)

		// Unfence and block a reader on k1; committing LSN 6 wakes it and applies to engine.
		f2.Unfence(1)
		readDone := make(chan []byte, 1)
		readErr := make(chan error, 1)
		go func() {
			_, v, gErr := f2.Table().Get(ctx, k1, nil)
			readErr <- gErr
			readDone <- v
		}()
		f2.SetCommittedLSN(6)
		require.NoError(t, <-readErr)
		require.Equal(t, []byte("v1-uncommitted"), <-readDone)
		require.Equal(t, uint64(6), f2.EngineAppliedLSN())
		require.Zero(t, f2.Table().OverlayBytes())

		_, _, err = f2.Table().Get(ctx, k2, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)
	})
}

func TestKVShardSuffixTruncationDropsOverlayWithoutTouchingEngine(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvstore.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("committed-1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("committed-2")})
			require.NoError(t, err)
			// Uncommitted suffix: overwrite k1, delete k2, create k3.
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("diverged-1")})
			require.NoError(t, err)
			require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: k2}))
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("diverged-3")})
			require.NoError(t, err)
		})

		walFS := sim.NewSimFS(sim.NewRand(30))
		h := newKVBackendHarness(t, kind, 31)
		f, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer func() {
			_ = f.Close()
			_ = coord.Close()
		}()
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)
		f.Unfence(1)

		// Commit LSN 2..3 (k1, k2); keep LSN 4..6 uncommitted in overlay.
		require.NoError(t, f.ApplyReplicatedWithCommit(recs, 3))
		require.Equal(t, uint64(3), f.EngineAppliedLSN())
		require.Positive(t, f.Table().OverlayBytes())

		// Truncating below applied LSN is rejected by TruncateUnappliedSuffix.
		require.ErrorIs(t, f.TruncateUnappliedSuffix(2, 1, recs[0].PrefixHash), engine.ErrSuffixAlreadyApplied)

		// Truncate to LSN 3: drops overlay 4..6 without touching engine.
		require.NoError(t, f.TruncateUnappliedSuffix(3, 1, recs[1].PrefixHash))
		require.Equal(t, uint64(3), f.EngineAppliedLSN())
		require.Zero(t, f.Table().OverlayBytes())

		_, v1, err := f.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("committed-1"), v1)
		_, v2, err := f.Table().Get(ctx, k2, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("committed-2"), v2)
		_, _, err = f.Table().Get(ctx, k3, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)

		// Also verify TruncateWAL + RebuildFromWAL path on a second uncommitted tail.
		newRecs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvstore.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("committed-1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("committed-2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("tail-again")})
			require.NoError(t, err)
		})
		require.NoError(t, f.ApplyReplicatedWithCommit(newRecs[2:], 3))
		require.Positive(t, f.Table().OverlayBytes())

		_, _, _, err = f.Fence()
		require.NoError(t, err)
		require.NoError(t, f.TruncateWAL(1, 3, recs[1].PrefixHash))
		require.NoError(t, f.RebuildFromWAL(3))
		require.Zero(t, f.Table().OverlayBytes())
		require.Equal(t, uint64(3), f.EngineAppliedLSN())

		// Refused rollback below EngineAppliedLSN latches NeedsCatchup + install.inprogress.
		require.ErrorIs(t, f.RebuildFromWAL(2), ErrNeedCatchup)
		require.True(t, f.NeedsCatchup())
		marked, err := f.backend.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, marked)
	})
}

// flushHookEngine wraps a kvstore.Engine to run a hook during Flush.
type flushHookEngine struct {
	kvstore.Engine
	onFlush func()
}

func (e *flushHookEngine) Flush() (uint64, error) {
	if fn := e.onFlush; fn != nil {
		e.onFlush = nil
		fn()
	}
	return e.Engine.Flush()
}

type flushHookBackend struct {
	KVSnapshotEngine
	mu      sync.Mutex
	onFlush func()
}

func (b *flushHookBackend) Open() (kvstore.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return &flushHookEngine{
		Engine: eng,
		onFlush: func() {
			b.mu.Lock()
			fn := b.onFlush
			b.onFlush = nil
			b.mu.Unlock()
			if fn != nil {
				fn()
			}
		},
	}, nil
}

func TestKVShardReclaimWALGuardsAndFlushConcurrency(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvstore.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("v3")})
			require.NoError(t, err)
		})

		t.Run("skips_fenced_and_never_passes_flushed", func(t *testing.T) {
			h := newKVBackendHarness(t, kind, 40)
			f, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(41)), h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer func() {
				_ = f.Close()
				_ = coord.Close()
			}()
			_, err := f.AppendTermBarrier(1)
			require.NoError(t, err)
			// Commit LSN 2 only; LSN 3..4 remain uncommitted in overlay.
			require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
			require.Equal(t, uint64(2), f.EngineAppliedLSN())

			// Fenced: ReclaimWAL is a no-op and must not advance checkpoint.
			require.True(t, f.IsFenced())
			require.NoError(t, f.ReclaimWAL())
			safe, ok := coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(0), safe)

			// Unfence: ReclaimWAL flushes engine (at LSN 2) and sets checkpoint to 3 (flushedLSN+1),
			// never past flushedLSN even though WAL durableLSN is 4.
			f.Unfence(1)
			require.NoError(t, f.ReclaimWAL())
			safe, ok = coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(3), safe)
		})

		t.Run("drops_pass_overlapping_reset_and_does_not_hold_applyMu", func(t *testing.T) {
			h := newKVBackendHarness(t, kind, 42)
			hookBackend := &flushHookBackend{KVSnapshotEngine: h.newBackend(t)}
			f, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(43)), hookBackend, func(c *KVShardConfig) {
				c.CommitTracking = true
			})
			defer func() {
				_ = f.Close()
				_ = coord.Close()
			}()
			_, err := f.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, f.ApplyReplicatedWithCommit(recs[:2], 3))

			applyMuHeld := false
			var resetErr error
			hookBackend.mu.Lock()
			hookBackend.onFlush = func() {
				if !f.applyMu.TryLock() {
					applyMuHeld = true
					return
				}
				f.applyMu.Unlock()
				// Reset coordinator + WAL while Flush is running.
				coord.ResetShardCheckpoint(kvTestShard, 0)
				resetErr = coord.WAL().AppendShardReset(kvTestShard, 1, 2, recs[0].PrefixHash)
			}
			hookBackend.mu.Unlock()

			require.NoError(t, f.ReclaimWAL())
			require.False(t, applyMuHeld, "ReclaimWAL must not hold applyMu during Engine.Flush")
			require.NoError(t, resetErr)

			// Stale reclaim pass must NOT advance checkpoint past reset.
			safe, ok := coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(0), safe)
		})

		t.Run("close_waits_for_inflight_reclaim", func(t *testing.T) {
			h := newKVBackendHarness(t, kind, 44)
			hookBackend := &flushHookBackend{KVSnapshotEngine: h.newBackend(t)}
			f, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(45)), hookBackend, func(c *KVShardConfig) {
				c.CommitTracking = true
			})
			defer func() { _ = coord.Close() }()
			_, err := f.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 2))

			closeDone := make(chan error, 1)
			closedDuringFlush := false
			hookBackend.mu.Lock()
			hookBackend.onFlush = func() {
				go func() { closeDone <- f.Close() }()
				deadline := time.Now().Add(100 * time.Millisecond)
				for time.Now().Before(deadline) {
					if f.closed.Load() {
						closedDuringFlush = true
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
			hookBackend.mu.Unlock()

			require.NoError(t, f.ReclaimWAL())
			require.False(t, closedDuringFlush, "Close returned while ReclaimWAL was flushing")
			select {
			case err := <-closeDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not complete after ReclaimWAL finished")
			}
		})
	})
}

func TestKVShardDeferredEngineApplyAndOverlayPressure(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 50)
		var pressureCalls atomic.Int32
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(51)), h.newBackend(t), func(c *KVShardConfig) {
			c.DeferEngineApply = true
			c.OverlayBytes = 1 << 20
			c.OverlayPressureBytes = 256
			c.OnOverlayPressure = func() {
				pressureCalls.Add(1)
			}
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: bytes.Repeat([]byte("a"), 512)})
		require.NoError(t, err)

		// Commit watermark advanced in memory with zero disk persist; engine has NOT received record yet.
		require.Equal(t, uint64(1), sh.CommittedLSN())
		require.Equal(t, uint64(1), coord.WAL().CommittedLSN(kvTestShard))
		require.Equal(t, uint64(0), coord.WAL().PersistedCommittedLSN(kvTestShard))
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())
		require.Positive(t, sh.Table().OverlayBytes())
		require.Positive(t, pressureCalls.Load(), "OnOverlayPressure should trigger when overlay crosses threshold")

		// Readers still see the committed value immediately from the overlay.
		_, val, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("a"), 512), val)

		// Calling ApplyPersisted BEFORE wal.ckpt is persisted must NOT apply to engine.
		require.NoError(t, sh.ApplyPersisted(1))
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())

		// Simulate the single node-wide persist loop writing wal.ckpt, then calling ApplyPersisted.
		require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
		require.NoError(t, sh.ApplyPersisted(1))
		require.Equal(t, uint64(1), sh.EngineAppliedLSN())
		require.Zero(t, sh.Table().OverlayBytes())

		// Value is now served cleanly from the engine.
		_, val, err = sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("a"), 512), val)
	})
}

func TestKVShardCommitTrackingBlocksPrimaryWriteUntilCommitOrFence(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 55)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(56)), h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		setErr := make(chan error, 1)
		go func() {
			_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("pending")})
			setErr <- err
		}()

		require.Eventually(t, func() bool {
			return sh.DurableLSN() == 1
		}, 2*time.Second, time.Millisecond)
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())

		sh.SetCommittedLSN(1)
		require.NoError(t, <-setErr)
		require.Equal(t, uint64(1), sh.EngineAppliedLSN())

		// A second write that is fenced before commit returns ErrMutationOutcomeUnknown wrapping ErrFenced.
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		set2Err := make(chan error, 1)
		go func() {
			_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("fenced")})
			set2Err <- err
		}()
		require.Eventually(t, func() bool {
			return sh.DurableLSN() == 2
		}, 2*time.Second, time.Millisecond)
		_, _, _, err := sh.Fence()
		require.NoError(t, err)
		err = <-set2Err
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, engine.ErrFenced)
	})
}

// pebbleNoRenameFS wraps a vfs.FS and fails renames into the quarantine directory.
type pebbleNoRenameFS struct {
	vfs.FS
}

func (f pebbleNoRenameFS) Rename(oldname, newname string) error {
	if strings.Contains(newname, ".quarantine") {
		return errors.New("crash before quarantine rename")
	}
	return f.FS.Rename(oldname, newname)
}

func TestKVShardQuarantineMarkerAndEngineAheadOfWAL(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")

		populateFlushedShard := func(t *testing.T, clk *sim.SimClock, walFS *sim.SimFS, h *kvBackendHarness) {
			t.Helper()
			sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvstore.Table) {
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("persisted")})
				require.NoError(t, err)
			})
			_, err := sh.AppendTermBarrier(1)
			require.NoError(t, err)
			sh.Unfence(1)
			require.NoError(t, sh.ApplyReplicatedWithCommit(recs, 2))
			require.NoError(t, sh.ReclaimWAL())
			require.NoError(t, sh.Close())
			require.NoError(t, coord.Close())
		}

		t.Run("wal_lost_quarantines_and_logs_error", func(t *testing.T) {
			logs := captureQuarantineLog(t)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVBackendHarness(t, kind, 60)
			populateFlushedShard(t, clk, sim.NewSimFS(sim.NewRand(61)), h)

			// Reopen with a brand-new empty WAL (simulating WAL loss).
			freshWAL := sim.NewSimFS(sim.NewRand(62))
			sh2, coord2 := openKVTestShard(t, clk, freshWAL, h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			require.True(t, sh2.NeedsCatchup())
			require.True(t, sh2.IsFenced())
			require.Equal(t, uint64(0), sh2.EngineAppliedLSN())
			require.True(t, h.hasQuarantineEntry(t))

			marked, err := sh2.backend.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)

			level, attrs := logs.last(t)
			require.Equal(t, slog.LevelError, level)
			require.Equal(t, "wal_lost_or_damaged", attrs["cause"])
			require.Equal(t, false, attrs["fork"])
			require.Equal(t, uint64(kvTestShard), attrs["shard_id"])
			require.Equal(t, uint64(2), attrs["snapshot_lsn"])
			require.Equal(t, uint64(0), attrs["wal_durable_lsn"])

			_, _, err = sh2.Table().Get(ctx, k1, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			require.NoError(t, sh2.Close())
			require.NoError(t, coord2.Close())

			// Double crash / restart BEFORE catchup completes MUST preserve NeedsCatchup & marker.
			sh3, coord3 := openKVTestShard(t, clk, freshWAL, h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer func() {
				_ = sh3.Close()
				_ = coord3.Close()
			}()
			require.True(t, sh3.NeedsCatchup())
			marked, err = sh3.backend.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)
		})

		t.Run("wal_reset_quarantines_and_logs_info", func(t *testing.T) {
			logs := captureQuarantineLog(t)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(63))
			h := newKVBackendHarness(t, kind, 64)
			populateFlushedShard(t, clk, walFS, h)

			// Simulate crash after RecShardReset(0,0,0) before local engine dir was wiped.
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			require.NoError(t, w.AppendShardReset(kvTestShard, 0, 0, 0))
			require.NoError(t, w.Close())
			walFS.Crash(sim.PowerLossDropAll)
			h.crashDropUnsynced()

			sh2, coord2 := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer func() {
				_ = sh2.Close()
				_ = coord2.Close()
			}()
			require.True(t, sh2.NeedsCatchup())
			require.True(t, h.hasQuarantineEntry(t))
			level, attrs := logs.last(t)
			require.Equal(t, slog.LevelInfo, level)
			require.Equal(t, "reset", attrs["cause"])
		})

		t.Run("crash_between_marker_and_quarantine_rename", func(t *testing.T) {
			logs := captureQuarantineLog(t)
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVBackendHarness(t, kind, 65)
			populateFlushedShard(t, clk, sim.NewSimFS(sim.NewRand(66)), h)

			freshWAL := sim.NewSimFS(sim.NewRand(67))
			w, err := wal.Open(freshWAL, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)

			var failBackend KVSnapshotEngine
			switch kind {
			case kvBackendMem:
				failBackend = NewMemKVSnapshotterWithFS(nil, quarantineNoRenameFS{SimFS: h.simFS})
			case kvBackendPebble:
				failBackend, err = NewPebbleKVSnapshotter(kvpebble.Options{
					Dir:           h.pebbleDir,
					FS:            pebbleNoRenameFS{FS: h.pebbleFS},
					MemTableBytes: 256 << 10,
				})
				require.NoError(t, err)
			}

			_, err = OpenKVShard(KVShardConfig{
				ShardID:        kvTestShard,
				Clock:          clk,
				WALCoord:       coord,
				Backend:        failBackend,
				CommitTracking: true,
				StartFenced:    true,
			})
			require.Error(t, err)
			require.NoError(t, coord.Close())

			// Marker MUST be durable BEFORE the failed rename!
			marked, mErr := failBackend.HasInstallMarker()
			require.NoError(t, mErr)
			require.True(t, marked)

			// Reopening on healthy FS completes quarantine and never loads stale keys.
			sh2, coord2 := openKVTestShard(t, clk, freshWAL, h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer func() {
				_ = sh2.Close()
				_ = coord2.Close()
			}()
			require.True(t, sh2.NeedsCatchup())
			require.True(t, h.hasQuarantineEntry(t))
			_, _, err = sh2.Table().Get(ctx, k1, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)
			level, _ := logs.last(t)
			require.Equal(t, slog.LevelError, level)
		})

		t.Run("leftover_install_marker_wipes_and_stays_latched", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(68))
			h := newKVBackendHarness(t, kind, 69)
			populateFlushedShard(t, clk, walFS, h)

			b := h.newBackend(t)
			require.NoError(t, b.WriteInstallMarker())

			sh2, coord2 := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer func() {
				_ = sh2.Close()
				_ = coord2.Close()
			}()
			require.True(t, sh2.NeedsCatchup())
			require.True(t, sh2.IsFenced())
			require.Equal(t, uint64(0), sh2.EngineAppliedLSN())
			_, _, err := sh2.Table().Get(ctx, k1, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)
		})
	})
}

func TestKVShardFileSnapshotStoreRoundTripAndAbort(t *testing.T) {
	runRoundTrip := func(t *testing.T, name string, newPrimaryBackend, newFollowerBackend func(t *testing.T) KVSnapshotEngine, wantTag string, expectZeroByteMarkers bool) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

			primary, pCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(70)), newPrimaryBackend(t), nil)
			defer func() {
				_ = primary.Close()
				_ = pCoord.Close()
			}()
			follower, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(71)), newFollowerBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer func() {
				_ = follower.Close()
				_ = fCoord.Close()
			}()

			require.Equal(t, wantTag, primary.SnapshotEngineTag())
			require.Equal(t, wantTag, follower.SnapshotEngineTag())

			_, err := primary.AppendTermBarrier(1)
			require.NoError(t, err)

			kSmall := kvTestKey(t, kvstore.KindValue, "ns", "small")
			kBlob := kvTestKey(t, kvstore.KindValue, "ns", "blob")
			kDeleted := kvTestKey(t, kvstore.KindValue, "ns", "deleted")
			lKey := kvTestKey(t, kvstore.KindList, "ns", "mylist")
			bigVal := bytes.Repeat([]byte("BLOBDATA-"), 4096) // > 32 KiB exercises Pebble blob files

			_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: kSmall, Value: []byte("tiny"), TTL: time.Hour})
			require.NoError(t, err)
			_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: kBlob, Value: bigVal})
			require.NoError(t, err)
			_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: kDeleted, Value: []byte("gone")})
			require.NoError(t, err)
			require.NoError(t, primary.Table().Delete(ctx, kvstore.DeleteReq{Key: kDeleted}))
			_, err = primary.Table().Push(ctx, kvstore.PushReq{
				Key:  lKey,
				Item: kvstore.Item{ID: "a", Value: []byte("alpha")},
			})
			require.NoError(t, err)

			snapTerm, snapLSN, _, snapHash := primary.WALState()
			require.Equal(t, uint64(6), snapLSN)

			require.NoError(t, primary.FlushForSnapshot(ctx, snapLSN, 0))
			files, unpin, err := primary.PinSnapshot(snapLSN)
			require.NoError(t, err)
			require.NotEmpty(t, files)

			if expectZeroByteMarkers {
				var sawManifestMarker, sawFormatMarker, sawLog, sawBlob bool
				for _, f := range files {
					require.NotEqual(t, "LOCK", f.Name, "LOCK file must not be included in snapshot")
					switch {
					case strings.HasPrefix(f.Name, "marker.manifest."):
						sawManifestMarker = true
						require.Zero(t, f.Size)
					case strings.HasPrefix(f.Name, "marker.format-version."):
						sawFormatMarker = true
						require.Zero(t, f.Size)
					case strings.HasSuffix(f.Name, ".log"):
						sawLog = true
						require.Zero(t, f.Size)
					case strings.HasSuffix(f.Name, ".blob"):
						sawBlob = true
					}
				}
				require.True(t, sawManifestMarker, "missing marker.manifest.* in %+v", files)
				require.True(t, sawFormatMarker, "missing marker.format-version.* in %+v", files)
				require.True(t, sawLog, "missing NNNNNN.log in %+v", files)
				require.True(t, sawBlob, "missing NNNNNN.blob for >16KiB value in %+v", files)
			}

			// First verify AbortSnapshotInstall cleans up staging while keeping NeedsCatchup=true.
			require.NoError(t, follower.WipeForInstall())
			require.True(t, follower.NeedsCatchup())
			require.NoError(t, follower.WriteSnapshotChunk(files[0].Family, files[0].Name, 0, nil))
			follower.AbortSnapshotInstall()
			require.True(t, follower.NeedsCatchup())
			marked, err := follower.backend.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)

			// Now execute full snapshot transfer with small chunks (including zero-byte files).
			require.NoError(t, follower.WipeForInstall())
			const chunkSize = 1024
			buf := make([]byte, chunkSize)
			zeroIdx := 0
			for _, f := range files {
				if f.Size == 0 {
					// Exercise both paths for zero-byte files: explicit 0-byte WriteSnapshotChunk
					// AND FinalizeSnapshotFile without WriteSnapshotChunk.
					if zeroIdx%2 == 0 {
						require.NoError(t, follower.WriteSnapshotChunk(f.Family, f.Name, 0, nil))
					}
					zeroIdx++
					require.NoError(t, follower.FinalizeSnapshotFile(f.Family, f.Name))
					continue
				}
				for off := int64(0); off < f.Size; {
					n, rErr := primary.ReadSnapshotChunk(f.Family, f.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						t.Fatalf("ReadSnapshotChunk(%s, %d): %v", f.Name, off, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.FinalizeSnapshotFile(f.Family, f.Name))
			}

			require.NoError(t, follower.ResetFromSnapshot(snapTerm, snapLSN, snapHash))
			unpin()

			require.False(t, follower.NeedsCatchup())
			marked, err = follower.backend.HasInstallMarker()
			require.NoError(t, err)
			require.False(t, marked)
			require.Equal(t, snapLSN, follower.AppliedLSN())
			require.Equal(t, snapLSN, follower.CommittedLSN())
			require.Equal(t, snapLSN, follower.EngineAppliedLSN())

			fTerm, fDur, _, fHash := follower.WALState()
			require.Equal(t, snapTerm, fTerm)
			require.Equal(t, snapLSN, fDur)
			require.Equal(t, snapHash, fHash)

			// Verify all values, blobs, deletes, and lists match on follower.
			follower.Unfence(snapTerm)
			m, v, err := follower.Table().Get(ctx, kSmall, nil)
			require.NoError(t, err)
			require.Equal(t, uint64(1), m.Version)
			require.Equal(t, []byte("tiny"), v)

			_, v, err = follower.Table().Get(ctx, kBlob, nil)
			require.NoError(t, err)
			require.Equal(t, bigVal, v)

			_, _, err = follower.Table().Get(ctx, kDeleted, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			items, err := follower.Table().Peek(ctx, lKey, 10, 0)
			require.NoError(t, err)
			require.Len(t, items, 1)
			require.Equal(t, []byte("alpha"), items[0].Value)

			// Verify a post-snapshot replicated record applies cleanly on top.
			var postRec wal.Record
			primary.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				postRec = cloneWALRecord(rec)
				return nil
			}))
			kPost := kvTestKey(t, kvstore.KindValue, "ns", "post")
			_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: kPost, Value: []byte("after-snap")})
			require.NoError(t, err)
			require.Equal(t, snapLSN+1, postRec.LSN)

			require.NoError(t, follower.ApplyReplicatedWithCommit([]wal.Record{postRec}, postRec.LSN))
			_, v, err = follower.Table().Get(ctx, kPost, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("after-snap"), v)
		})
	}

	runRoundTrip(t, "mem",
		func(t *testing.T) KVSnapshotEngine { return NewMemKVSnapshotter(nil) },
		func(t *testing.T) KVSnapshotEngine { return NewMemKVSnapshotter(nil) },
		KVMemSnapshotEngineTag, false,
	)
	runRoundTrip(t, "pebble_memfs",
		func(t *testing.T) KVSnapshotEngine {
			b, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: "p", FS: vfs.NewMem(), MemTableBytes: 256 << 10})
			require.NoError(t, err)
			return b
		},
		func(t *testing.T) KVSnapshotEngine {
			b, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: "f", FS: vfs.NewMem(), MemTableBytes: 256 << 10})
			require.NoError(t, err)
			return b
		},
		KVPebbleSnapshotEngineTag, true,
	)
	runRoundTrip(t, "pebble_osfs_hardlinks",
		func(t *testing.T) KVSnapshotEngine {
			b, err := NewPebbleKVSnapshotter(kvpebble.Options{
				Dir:           filepath.Join(t.TempDir(), "primary-db"),
				FS:            vfs.Default,
				MemTableBytes: 256 << 10,
			})
			require.NoError(t, err)
			return b
		},
		func(t *testing.T) KVSnapshotEngine {
			b, err := NewPebbleKVSnapshotter(kvpebble.Options{
				Dir:           filepath.Join(t.TempDir(), "follower-db"),
				FS:            vfs.Default,
				MemTableBytes: 256 << 10,
			})
			require.NoError(t, err)
			return b
		},
		KVPebbleSnapshotEngineTag, true,
	)
}

func TestKVShardReplicaFullCatchupAndEngineTagMismatch(t *testing.T) {
	setupCluster := func(t *testing.T, primaryKind, followerKind kvBackendKind) (
		clk *sim.SimClock,
		coord *MemCoordinator,
		shardID uint32,
		primaryID string,
		followerID string,
		pShard *KVShard,
		fShard *KVShard,
		pRep *Replica,
		fRep *Replica,
	) {
		t.Helper()
		clk = sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord = NewMemCoordinator(clk)
		t.Cleanup(func() { _ = coord.Close() })

		tbl, err := coord.Propose(context.Background(), Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "node-1", Addr: "node-1:9000", AZ: "az-a", BootID: "boot-node-1"},
				{ID: "node-2", Addr: "node-2:9000", AZ: "az-b", BootID: "boot-node-2"},
			},
			RF:            2,
			NumRunShards:  1,
			NumIdemShards: 1,
		})
		require.NoError(t, err)
		shardID = tbl.IdemShardIDs[0]
		row, _ := tbl.Shard(shardID)
		primaryID = row.Primary
		followerID = row.Replicas[1]
		if followerID == primaryID {
			followerID = row.Replicas[0]
		}
		tbl, err = coord.Propose(context.Background(), Command{
			Type:           CmdShrinkInSync,
			ShardID:        shardID,
			ExpectedEpoch:  row.Epoch,
			ExpectedTerm:   row.Term,
			ProposerNodeID: row.Primary,
			ProposerBootID: row.PrimaryBootID,
			NodeID:         followerID,
		})
		require.NoError(t, err)

		mt := NewMemTransport(clk)
		makeReplica := func(nodeID string, kind kvBackendKind, seed uint64) (*KVShard, *Replica) {
			w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)), wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			wc := wal.NewNodeWALCoordinator(w, clk)
			h := newKVBackendHarness(t, kind, seed+100)
			sh, err := OpenKVShard(KVShardConfig{
				ShardID:        shardID,
				Clock:          clk,
				WALCoord:       wc,
				Backend:        h.newBackend(t),
				CommitTracking: true,
			})
			require.NoError(t, err)
			addr := nodeID + ":9000"
			rep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				Kind:              ShardKindIdem,
				NodeID:            nodeID,
				BootID:            "boot-" + nodeID,
				SelfAddr:          addr,
				Clock:             clk,
				WALCoord:          wc,
				Coordinator:       coord,
				Transport:         mt.Client(addr),
				Store:             sh,
				CatchupChunkBytes: 4096,
			})
			require.NoError(t, err)
			sh.SetReadCommitWaiter(rep.WaitCommitted)
			mt.Register(addr, rep.HandleRPC)
			t.Cleanup(func() {
				rep.Stop()
				_ = sh.Close()
				_ = wc.Close()
			})
			return sh, rep
		}

		pShard, pRep = makeReplica(primaryID, primaryKind, 8001)
		fShard, fRep = makeReplica(followerID, followerKind, 8002)

		ctx := context.Background()
		require.NoError(t, fRep.ApplyTable(ctx, tbl))
		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		sent := pRep.OnReportSent()
		pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())
		return
	}

	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		_, coord, shardID, primaryID, followerID, pShard, fShard, pRep, fRep := setupCluster(t, kind, kind)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		_, err := pShard.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("one")})
		require.NoError(t, err)
		_, err = pShard.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: bytes.Repeat([]byte("X"), 20<<10)})
		require.NoError(t, err)

		require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8003))))
		require.Eventually(t, func() bool {
			row, _ := coord.Table().Shard(shardID)
			return slices.Contains(row.InSync, followerID)
		}, 2*time.Second, 5*time.Millisecond)
		require.False(t, fShard.NeedsCatchup())
		require.Zero(t, pRep.ActiveCatchupSessions())

		_, v1, err := fShard.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("one"), v1)
		_, v2, err := fShard.Table().Get(ctx, k2, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("X"), 20<<10), v2)

		// Post-catchup writes replicate normally.
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")
		_, err = pShard.Table().Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("three")})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, v, gErr := fShard.Table().Get(ctx, k3, nil)
			return gErr == nil && string(v) == "three"
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("engine_tag_mismatch_leaves_follower_untouched", func(t *testing.T) {
		ctx := context.Background()
		_, _, _, primaryID, _, pShard, fShard, pRep, fRep := setupCluster(t, kvBackendPebble, kvBackendMem)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		_, err := pShard.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("from-pebble")})
		require.NoError(t, err)

		err = fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8004)))
		require.ErrorIs(t, err, ErrSnapshotEngineMismatch)
		require.Contains(t, err.Error(), KVPebbleSnapshotEngineTag)
		require.Contains(t, err.Error(), KVMemSnapshotEngineTag)
		require.False(t, fShard.NeedsCatchup(), "refused snapshot must not wipe follower or set NeedsCatchup")
		marked, mErr := fShard.backend.HasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, marked)

		require.Eventually(t, func() bool {
			return pRep.ActiveCatchupSessions() == 0
		}, 2*time.Second, 5*time.Millisecond, fmt.Sprintf("active sessions=%d", pRep.ActiveCatchupSessions()))
	})
}

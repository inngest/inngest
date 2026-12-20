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

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpebble"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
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
	h.crashWithConfig(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
}

func (h *kvBackendHarness) crashWithConfig(cfg vfs.CrashCloneCfg) {
	switch h.kind {
	case kvBackendMem:
		if h.simFS != nil {
			mode := sim.PowerLossDropAll
			if cfg.UnsyncedDataPercent > 0 {
				mode = sim.PowerLossReorderSubset
			}
			h.simFS.Crash(mode)
		}
	case kvBackendPebble:
		if h.pebbleFS == nil {
			return
		}
		memFS, ok := h.pebbleFS.(*vfs.MemFS)
		if !ok {
			panic(fmt.Sprintf("kvBackendHarness.crashWithConfig requires crashable *vfs.MemFS, got %T", h.pebbleFS))
		}
		// CrashClone captures a crash-consistent snapshot of synced files and
		// directories in a fresh crashable MemFS. Any live engine handle stays
		// bound to the abandoned pre-crash FS until closed by the caller.
		h.pebbleFS = memFS.CrashClone(cfg)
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
	ops func(ctx context.Context, tbl *kvengine.Table),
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

		require.NoError(t, sh.Table().Extend(ctx, k1, clk.NowMS()+(2*time.Hour).Milliseconds()))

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

		items, err := sh.Table().Peek(ctx, l1, 10, kvstore.NoMaxSeq)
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

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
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

		h.crashDropUnsynced()
		require.NoError(t, f.Close())
		require.NoError(t, coord.Close())
		walFS.Crash(sim.PowerLossDropAll)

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

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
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
		f.UnfenceFollower(1)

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
		newRecs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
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

// flushHookEngine wraps a kvengine.Engine to run a hook during Flush.
type flushHookEngine struct {
	kvengine.Engine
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

func (b *flushHookBackend) Open() (kvengine.Engine, error) {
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

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("v3")})
			require.NoError(t, err)
		})

		t.Run("fenced_stops_at_commit_and_never_passes_flushed", func(t *testing.T) {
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
			_, durable, _, _ := f.WALState()
			require.Equal(t, uint64(4), durable)

			// a fenced follower with A == C checkpoints and moves its WAL floor
			// to C+1.  records 3 and 4 are durable above the commit point, so
			// a floor past 3 lets the WAL delete records the primary can still
			// commit.
			require.True(t, f.IsFenced())
			require.NoError(t, f.ReclaimWAL())
			safe, ok := coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(3), safe)

			// the commit point moves to 3 while the fence stays.  the floor
			// follows it to C+1, which is record 4.
			require.NoError(t, f.ApplyReplicatedWithCommit(nil, 3))
			require.Equal(t, uint64(3), f.EngineAppliedLSN())
			require.True(t, f.IsFenced())
			require.NoError(t, f.ReclaimWAL())
			safe, ok = coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(4), safe)

			// after the unfence, ReclaimWAL flushes the engine at LSN 3 and
			// keeps the floor at 4, one past the flushed LSN.  record 4 stays
			// in the WAL.
			f.Unfence(1)
			require.NoError(t, f.ReclaimWAL())
			safe, ok = coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(4), safe)
		})

		t.Run("drops_pass_overlapping_reset_and_releases_applyMu", func(t *testing.T) {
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
				done := make(chan error, 1)
				go func() {
					done <- f.rt.AppendReplicated(nil)
				}()
				select {
				case err := <-done:
					if err != nil {
						resetErr = err
						return
					}
				case <-time.After(500 * time.Millisecond):
					applyMuHeld = true
					return
				}
				// Reset coordinator + WAL while Flush is running (keeping D >= C so
				// out-of-band test injection does not violate LSNOrder invariants).
				coord.ResetShardCheckpoint(kvTestShard, 0)
				resetErr = coord.WAL().AppendShardReset(kvTestShard, 1, 3, recs[1].PrefixHash)
			}
			hookBackend.mu.Unlock()

			require.NoError(t, f.ReclaimWAL())
			require.False(t, applyMuHeld, "ReclaimWAL must release applyMu during Engine.Flush")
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
					if f.rt.Closed() {
						closedDuringFlush = true
						return
					}
					time.Sleep(time.Millisecond)
				}
			}
			hookBackend.mu.Unlock()

			if recErr := f.ReclaimWAL(); recErr != nil {
				require.ErrorIs(t, recErr, engine.ErrEngineClosed)
			}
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
			recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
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

			smallMeta, err := primary.Table().Set(ctx, kvstore.SetReq{Key: kSmall, Value: []byte("tiny"), TTL: time.Hour})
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
			pinID, pinnedLSN, files, unpin, err := primary.PinSnapshotWithHandle(snapLSN)
			require.NoError(t, err)
			require.Equal(t, snapLSN, pinnedLSN)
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
					require.NoError(t, follower.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
					continue
				}
				for off := int64(0); off < f.Size; {
					n, rErr := primary.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						t.Fatalf("ReadSnapshotChunkForPin(%d, %s, %d): %v", pinID, f.Name, off, rErr)
					}
					if n > 0 {
						require.NoError(t, follower.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, follower.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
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
			require.Equal(t, smallMeta.Version, m.Version)
			require.Equal(t, []byte("tiny"), v)

			_, v, err = follower.Table().Get(ctx, kBlob, nil)
			require.NoError(t, err)
			require.Equal(t, bigVal, v)

			_, _, err = follower.Table().Get(ctx, kDeleted, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)

			items, err := follower.Table().Peek(ctx, lKey, 10, kvstore.NoMaxSeq)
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

// applyHookEngine wraps a kvengine.Engine to run a hook during Apply.
type applyHookEngine struct {
	kvengine.Engine
	onApply func()
}

func (e *applyHookEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if fn := e.onApply; fn != nil {
		e.onApply = nil
		fn()
	}
	return e.Engine.Apply(muts, lsn)
}

type applyHookBackend struct {
	KVSnapshotEngine
	mu      sync.Mutex
	onApply func()
}

func (b *applyHookBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return &applyHookEngine{
		Engine: eng,
		onApply: func() {
			b.mu.Lock()
			fn := b.onApply
			b.onApply = nil
			b.mu.Unlock()
			if fn != nil {
				fn()
			}
		},
	}, nil
}

func TestKVShardAdvanceCommitUnblocksReadsBeforePersist(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("fast-read")})
			require.NoError(t, err)
		})

		h := newKVBackendHarness(t, kind, 910)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(911)), h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.StartFenced = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()
		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)
		sh.Unfence(1)

		var waiterCalls atomic.Int32
		sh.SetReadCommitWaiter(func(_ context.Context, _ uint64) error {
			waiterCalls.Add(1)
			return errors.New("unexpected WaitCommitted after AdvanceCommit")
		})

		// Replicate LSN 2 and advance commit watermark with zero disk persist.
		require.NoError(t, sh.ApplyReplicatedWithCommit(recs, 2))
		require.Equal(t, uint64(2), sh.CommittedLSN())
		require.Equal(t, uint64(0), coord.WAL().PersistedCommittedLSN(kvTestShard))
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())
		require.Positive(t, sh.Table().OverlayBytes())

		// Table.AdvanceCommit already raised Table.committed, so Get answers
		// directly from the overlay without calling ReadCommitWaiter and before
		// WAL.PersistCommittedAll or ApplyPersisted runs.
		_, val, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("fast-read"), val)
		require.Zero(t, waiterCalls.Load())
	})
}

func TestKVShardPersistCommittedAllDrainsMultipleShards(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(920))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		shardIDs := []uint32{101, 102, 103}
		shards := make([]*KVShard, len(shardIDs))
		keys := make([]kvstore.Key, len(shardIDs))
		for i, sid := range shardIDs {
			h := newKVBackendHarness(t, kind, uint64(921+i))
			sh, err := OpenKVShard(KVShardConfig{
				ShardID:          sid,
				Clock:            clk,
				WALCoord:         coord,
				Backend:          h.newBackend(t),
				DeferEngineApply: true,
			})
			require.NoError(t, err)
			shards[i] = sh
			defer func(s *KVShard) { _ = s.Close() }(sh)

			keys[i] = kvTestKey(t, kvstore.KindValue, "ns", fmt.Sprintf("k-%d", sid))
			_, err = sh.Table().Set(ctx, kvstore.SetReq{
				Key:   keys[i],
				Value: []byte(fmt.Sprintf("val-%d", sid)),
			})
			require.NoError(t, err)
			require.Equal(t, uint64(1), sh.CommittedLSN())
			require.Equal(t, uint64(0), w.PersistedCommittedLSN(sid))
			require.Equal(t, uint64(0), sh.EngineAppliedLSN())
		}

		// Persist all 3 shards' committed watermarks in a single wal.ckpt write.
		syncsBefore := walFS.Stats().SyncDirCount
		require.NoError(t, w.PersistCommittedAll())
		require.Equal(t, syncsBefore+1, walFS.Stats().SyncDirCount)

		// Wake every shard's background apply worker; each drains its overlay.
		for _, sh := range shards {
			sh.NotifyPersistedCommit()
		}
		for i, sh := range shards {
			require.Eventually(t, func() bool {
				return sh.EngineAppliedLSN() == 1 && sh.Table().OverlayBytes() == 0
			}, 2*time.Second, time.Millisecond, "shard %d did not drain overlay", shardIDs[i])

			_, got, err := sh.Table().Get(ctx, keys[i], nil)
			require.NoError(t, err)
			require.Equal(t, []byte(fmt.Sprintf("val-%d", shardIDs[i])), got)
		}
	})
}

func TestKVShardInFlightApplyDrainedBeforeResetAndClose(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		t.Run("stale_apply_blocked_by_reset_gen", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVBackendHarness(t, kind, 930)
			sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(931)), h.newBackend(t), func(c *KVShardConfig) {
				c.DeferEngineApply = true
			})
			defer func() {
				_ = sh.Close()
				_ = coord.Close()
			}()

			k1 := kvTestKey(t, kvstore.KindValue, "ns", "stale")
			_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("pre-reset")})
			require.NoError(t, err)
			require.NoError(t, coord.WAL().PersistCommittedAll())
			require.Equal(t, uint64(0), sh.EngineAppliedLSN())

			// Pause an ApplyPersisted call after reading resetGen and persistedLSN,
			// complete a full WipeForInstall + ResetFromSnapshot to an empty shard,
			// then resume the stale ApplyPersisted call.
			entered := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			hook := func() {
				once.Do(func() {
					close(entered)
					<-release
				})
			}
			sh.beforeApplyHook.Store(&hook)

			applyDone := make(chan error, 1)
			go func() {
				applyDone <- sh.ApplyPersisted(1)
			}()
			<-entered
			sh.beforeApplyHook.Store(nil)

			// Take a clean empty snapshot from a fresh shard to install on sh.
			emptyH := newKVBackendHarness(t, kind, 932)
			emptySh, emptyCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(933)), emptyH.newBackend(t), nil)
			defer func() {
				_ = emptySh.Close()
				_ = emptyCoord.Close()
			}()
			pinID, pinnedLSN, files, unpin, err := emptySh.PinSnapshotWithHandle(0)
			require.NoError(t, err)
			require.Zero(t, pinnedLSN)

			require.NoError(t, sh.WipeForInstall())
			buf := make([]byte, 4096)
			for _, f := range files {
				if f.Size == 0 {
					require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
					continue
				}
				for off := int64(0); off < f.Size; {
					n, rErr := emptySh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						t.Fatalf("ReadSnapshotChunkForPin: %v", rErr)
					}
					if n > 0 {
						require.NoError(t, sh.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			}
			unpin()
			require.NoError(t, sh.ResetFromSnapshot(2, 0, 0))
			sh.Unfence(2)

			// Resume the stale pre-reset ApplyPersisted; resetGen mismatch must drop it.
			close(release)
			require.NoError(t, <-applyDone)
			require.Equal(t, uint64(0), sh.EngineAppliedLSN())
			_, _, err = sh.Table().Get(ctx, k1, nil)
			require.ErrorIs(t, err, kvstore.ErrNotFound)
		})

		t.Run("inflight_apply_drained_before_wipe_and_close", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

			for _, op := range []string{"wipe", "close"} {
				t.Run(op, func(t *testing.T) {
					h := newKVBackendHarness(t, kind, 940)
					hookBackend := &applyHookBackend{KVSnapshotEngine: h.newBackend(t)}
					sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(941)), hookBackend, func(c *KVShardConfig) {
						c.DeferEngineApply = true
					})
					defer func() { _ = coord.Close() }()

					k1 := kvTestKey(t, kvstore.KindValue, "ns", "inflight")
					_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("busy")})
					require.NoError(t, err)
					require.NoError(t, coord.WAL().PersistCommittedAll())

					inApply := make(chan struct{})
					releaseApply := make(chan struct{})
					hookBackend.mu.Lock()
					hookBackend.onApply = func() {
						close(inApply)
						<-releaseApply
					}
					hookBackend.mu.Unlock()

					// Wake background worker and wait until it is inside Engine.Apply.
					sh.NotifyPersistedCommit()
					<-inApply

					opDone := make(chan error, 1)
					go func() {
						if op == "wipe" {
							opDone <- sh.WipeForInstall()
						} else {
							opDone <- sh.Close()
						}
					}()

					// WipeForInstall / Close MUST wait until Engine.Apply finishes.
					select {
					case err := <-opDone:
						t.Fatalf("%s returned early while Engine.Apply was in flight (err=%v)", op, err)
					case <-time.After(50 * time.Millisecond):
					}

					close(releaseApply)
					select {
					case err := <-opDone:
						require.NoError(t, err)
					case <-time.After(5 * time.Second):
						t.Fatalf("%s did not complete after Engine.Apply finished", op)
					}
					if op == "wipe" {
						require.NoError(t, sh.Close())
					}
				})
			}
		})
	})
}

func TestKVShardTrailingNonKVRecordsAdvanceMarkerForReclaim(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 950)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(951)), h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		// LSN 1: RecTermBarrier(1), LSN 2: KV Set, LSN 3..4: trailing RecTermBarriers.
		tb1, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)
		require.Equal(t, uint64(1), tb1)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		setDone := make(chan error, 1)
		go func() {
			_, sErr := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			setDone <- sErr
		}()
		require.Eventually(t, func() bool {
			return sh.DurableLSN() == 2
		}, 2*time.Second, time.Millisecond)
		sh.SetCommittedLSN(2)
		require.NoError(t, <-setDone)

		tb2, err := sh.AppendTermBarrier(2)
		require.NoError(t, err)
		require.Equal(t, uint64(3), tb2)
		tb3, err := sh.AppendTermBarrier(3)
		require.NoError(t, err)
		require.Equal(t, uint64(4), tb3)

		// Commit and persist up to trailing non-KV LSN 4, then apply.
		sh.SetCommittedLSN(4)
		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.NoError(t, sh.ApplyPersisted(4))
		require.Equal(t, uint64(4), sh.EngineAppliedLSN())

		// ReclaimWAL must flush the marker at 4 and advance WAL checkpoint to 5.
		require.NoError(t, sh.ReclaimWAL())
		safe, ok := coord.EffectiveSafeLSN(kvTestShard)
		require.True(t, ok)
		require.Equal(t, uint64(5), safe)
	})
}

func TestKVShardVersionMonotonicAcrossDeleteAndRestart(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(960))
		h := newKVBackendHarness(t, kind, 961)
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "ver")

		sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), nil)
		m1, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("one")})
		require.NoError(t, err)
		m2, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("two")})
		require.NoError(t, err)
		require.Equal(t, m1.Version+1, m2.Version)
		require.NoError(t, sh.Table().Delete(ctx, kvstore.DeleteReq{Key: k1}))
		_, err = sh.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, sh.ReclaimWAL())
		require.NoError(t, sh.Close())
		require.NoError(t, coord.Close())

		// Reopen and recreate k1; version must strictly exceed m2.Version.
		sh2, coord2 := openKVTestShard(t, clk, walFS, h.newBackend(t), nil)
		defer func() {
			_ = sh2.Close()
			_ = coord2.Close()
		}()
		m3, err := sh2.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("three")})
		require.NoError(t, err)
		require.Greater(t, m3.Version, m2.Version)
	})
}

func TestKVShardInFlightApplyDrainedBeforeReplicatedReset(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 970)
		hookBackend := &applyHookBackend{KVSnapshotEngine: h.newBackend(t)}
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(971)), hookBackend, func(c *KVShardConfig) {
			c.DeferEngineApply = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "inflight-reset")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("busy")})
		require.NoError(t, err)
		require.NoError(t, coord.WAL().PersistCommittedAll())

		inApply := make(chan struct{})
		releaseApply := make(chan struct{})
		hookBackend.mu.Lock()
		hookBackend.onApply = func() {
			close(inApply)
			<-releaseApply
		}
		hookBackend.mu.Unlock()

		sh.NotifyPersistedCommit()
		<-inApply

		genBefore := sh.rt.ResetGen()
		resetDone := make(chan error, 1)
		go func() {
			resetDone <- sh.ApplyReplicatedWithCommit([]wal.Record{{
				Type:    wal.RecShardReset,
				ShardID: kvTestShard,
				Term:    2,
				LSN:     0,
			}}, 0)
		}()

		// Replicated RecShardReset MUST wait until the in-flight apply finishes
		// before mutating the WAL, resetGen, or Table.
		select {
		case err := <-resetDone:
			t.Fatalf("ApplyReplicatedWithCommit(RecShardReset) returned while Engine.Apply was in flight (err=%v)", err)
		case <-time.After(50 * time.Millisecond):
		}
		require.Equal(t, genBefore, sh.rt.ResetGen(), "resetGen mutated while Engine.Apply was in flight")

		close(releaseApply)
		select {
		case err := <-resetDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("ApplyReplicatedWithCommit(RecShardReset) did not complete after Engine.Apply finished")
		}
		require.Greater(t, sh.rt.ResetGen(), genBefore)
		require.Equal(t, uint64(0), sh.CommittedLSN())
		require.Zero(t, sh.Table().OverlayBytes())
	})
}

type errInjectApplyEngine struct {
	kvengine.Engine
	mu      *sync.Mutex
	failErr *error
}

func (e *errInjectApplyEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	e.mu.Lock()
	err := *e.failErr
	e.mu.Unlock()
	if err != nil {
		return err
	}
	return e.Engine.Apply(muts, lsn)
}

type errInjectApplyBackend struct {
	KVSnapshotEngine
	mu      sync.Mutex
	failErr error
}

func (b *errInjectApplyBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return &errInjectApplyEngine{
		Engine:  eng,
		mu:      &b.mu,
		failErr: &b.failErr,
	}, nil
}

func (b *errInjectApplyBackend) setFailErr(err error) {
	b.mu.Lock()
	b.failErr = err
	b.mu.Unlock()
}

func TestKVShardApplyWorkerErrorTrackingAndRetry(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 980)
		errBackend := &errInjectApplyBackend{KVSnapshotEngine: h.newBackend(t)}
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(981)), errBackend, func(c *KVShardConfig) {
			c.DeferEngineApply = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "retry-key")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("retry-val")})
		require.NoError(t, err)
		require.Nil(t, sh.LastApplyError())
		require.False(t, sh.HasPendingApply(), "not yet persisted in wal.ckpt")

		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.True(t, sh.HasPendingApply(), "persisted commit ahead of engine")

		injected := fmt.Errorf("injected engine apply error: %w", kvstore.ErrOverlayFull)
		errBackend.setFailErr(injected)

		sh.NotifyPersistedCommit()
		require.Eventually(t, func() bool {
			return errors.Is(sh.LastApplyError(), injected)
		}, 2*time.Second, time.Millisecond)
		require.True(t, sh.HasPendingApply())
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())

		// Clear the injected error and notify again: worker retries, succeeds,
		// drains the overlay, and clears LastApplyError.
		errBackend.setFailErr(nil)
		sh.NotifyPersistedCommit()
		require.Eventually(t, func() bool {
			return sh.EngineAppliedLSN() == 1 && sh.LastApplyError() == nil && !sh.HasPendingApply()
		}, 2*time.Second, time.Millisecond)
		require.Zero(t, sh.Table().OverlayBytes())

		_, val, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("retry-val"), val)
	})
}

func TestKVShardAppendTermBarrierNoDeadlockWithConcurrentWrites(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kind, 990)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(991)), h.newBackend(t), nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		const numWorkers = 6
		const numBarriers = 80

		valKeys := make([]kvstore.Key, numWorkers)
		listKeys := make([]kvstore.Key, numWorkers)
		baseExp := clk.NowMS() + time.Hour.Milliseconds()
		for i := range numWorkers {
			valKeys[i] = kvTestKey(t, kvstore.KindValue, "dl", fmt.Sprintf("v-%d", i))
			listKeys[i] = kvTestKey(t, kvstore.KindList, "dl", fmt.Sprintf("l-%d", i))
			_, err := sh.Table().Set(ctx, kvstore.SetReq{
				Key:         valKeys[i],
				Value:       []byte("init"),
				ExpiresAtMS: baseExp,
			})
			require.NoError(t, err)
		}

		stopWriters := make(chan struct{})
		errCh := make(chan error, numWorkers+1)
		var succeeded atomic.Int64
		var wg sync.WaitGroup

		for w := range numWorkers {
			wg.Add(1)
			go func(worker int) {
				defer wg.Done()
				k := valKeys[worker]
				lk := listKeys[worker]
				for iter := 0; ; iter++ {
					select {
					case <-stopWriters:
						return
					case <-ctx.Done():
						return
					default:
					}
					switch iter % 3 {
					case 0:
						_, err := sh.Table().Set(ctx, kvstore.SetReq{
							Key:         k,
							Value:       []byte(fmt.Sprintf("w%d-i%d", worker, iter)),
							ExpiresAtMS: baseExp + int64(iter+1)*1000,
						})
						if err == nil {
							succeeded.Add(1)
						} else if !errors.Is(err, engine.ErrFenced) {
							errCh <- fmt.Errorf("worker %d Set(%d): %w", worker, iter, err)
							return
						}
					case 1:
						err := sh.Table().Extend(ctx, k, baseExp+int64(iter+2)*1000)
						if err == nil {
							succeeded.Add(1)
						} else if !errors.Is(err, engine.ErrFenced) {
							errCh <- fmt.Errorf("worker %d Extend(%d): %w", worker, iter, err)
							return
						}
					case 2:
						_, err := sh.Table().Push(ctx, kvstore.PushReq{
							Key:  lk,
							Item: kvstore.Item{ID: fmt.Sprintf("item-%d", iter), Value: []byte("p")},
						})
						if err == nil {
							succeeded.Add(1)
						} else if !errors.Is(err, engine.ErrFenced) {
							errCh <- fmt.Errorf("worker %d Push(%d): %w", worker, iter, err)
							return
						}
					}
				}
			}(w)
		}

		// Ensure concurrent writers are actively succeeding before starting the
		// barrier loop so the test cannot trivially pass with all writes failing.
		require.Eventually(t, func() bool {
			return succeeded.Load() >= int64(numWorkers)
		}, 2*time.Second, time.Millisecond)
		writesBeforeBarriers := succeeded.Load()

		barrierDone := make(chan struct{})
		go func() {
			defer close(barrierDone)
			for term := uint64(1); term <= numBarriers; term++ {
				if _, err := sh.AppendTermBarrier(term); err != nil {
					errCh <- fmt.Errorf("AppendTermBarrier(%d): %w", term, err)
					return
				}
			}
		}()

		select {
		case <-barrierDone:
		case <-time.After(5 * time.Second):
			close(stopWriters)
			t.Fatal("deadlock detected: AppendTermBarrier did not finish within 5s under concurrent Table writes")
		}

		// Let writers complete additional writes after the final barrier.
		require.Eventually(t, func() bool {
			return succeeded.Load() > writesBeforeBarriers
		}, 2*time.Second, time.Millisecond)

		close(stopWriters)
		writersDone := make(chan struct{})
		go func() {
			wg.Wait()
			close(writersDone)
		}()
		select {
		case <-writersDone:
		case <-time.After(5 * time.Second):
			t.Fatal("deadlock detected: Table writers did not exit within 5s")
		}

		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}
		require.Equal(t, uint64(numBarriers), sh.Term())
		require.Greater(t, succeeded.Load(), writesBeforeBarriers, "expected concurrent writes to succeed alongside AppendTermBarrier")
	})
}

type kvFlushHookStore struct {
	*KVShard
	onAfterFlush func()
}

func (s *kvFlushHookStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	if err := s.KVShard.FlushForSnapshot(ctx, snapLSN, maxBytesPerSec); err != nil {
		return err
	}
	if s.onAfterFlush != nil {
		s.onAfterFlush()
	}
	return nil
}

func TestKVShardReplicaFullCatchupUnderLiveWrites(t *testing.T) {
	setupLiveCluster := func(t *testing.T, kind kvBackendKind, wrapPrimary func(*KVShard) shardStore) (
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
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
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
		makeReplica := func(nodeID string, seed uint64, wrap func(*KVShard) shardStore) (*KVShard, *Replica) {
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
			var st shardStore = sh
			if wrap != nil {
				st = wrap(sh)
			}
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
				Store:             st,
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

		pShard, pRep = makeReplica(primaryID, 8101, wrapPrimary)
		fShard, fRep = makeReplica(followerID, 8102, nil)

		ctx := context.Background()
		require.NoError(t, fRep.ApplyTable(ctx, tbl))
		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		sent := pRep.OnReportSent()
		pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())
		return
	}

	assertKVParity := func(t *testing.T, ctx context.Context, pShard, fShard *KVShard, valKeys, listKeys []kvstore.Key) {
		t.Helper()
		for _, k := range valKeys {
			pm, pv, pErr := pShard.Table().Get(ctx, k, nil)
			fm, fv, fErr := fShard.Table().Get(ctx, k, nil)
			if errors.Is(pErr, kvstore.ErrNotFound) {
				require.ErrorIs(t, fErr, kvstore.ErrNotFound, "key %s missing on primary must be missing on follower", k.Name[:k.NameLen])
				continue
			}
			require.NoError(t, pErr)
			require.NoError(t, fErr)
			require.Equal(t, pm.Version, fm.Version)
			require.Equal(t, pv, fv)
		}
		for _, lk := range listKeys {
			pItems, pErr := pShard.Table().Peek(ctx, lk, 0, kvstore.NoMaxSeq)
			fItems, fErr := fShard.Table().Peek(ctx, lk, 0, kvstore.NoMaxSeq)
			require.NoError(t, pErr)
			require.NoError(t, fErr)
			require.Equal(t, pItems, fItems)
		}
	}

	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		t.Run("deterministic_advance_between_flush_and_pin", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			var hookShard *KVShard
			var hookOnce sync.Once
			var advancedAfterFlush atomic.Bool
			kBetween1 := kvTestKey(t, kvstore.KindValue, "live", "between-1")
			kBetween2 := kvTestKey(t, kvstore.KindValue, "live", "between-2")
			kBetweenList := kvTestKey(t, kvstore.KindList, "live", "between-list")

			coord, shardID, primaryID, followerID, pShard, fShard, pRep, fRep := setupLiveCluster(t, kind, func(sh *KVShard) shardStore {
				hookShard = sh
				return &kvFlushHookStore{
					KVShard: sh,
					onAfterFlush: func() {
						hookOnce.Do(func() {
							// Commit and apply new writes AFTER FlushForSnapshot and BEFORE
							// PinSnapshot so engine.AppliedLSN() strictly exceeds snapLSN.
							_, err := hookShard.Table().Set(ctx, kvstore.SetReq{Key: kBetween1, Value: []byte("mid-catchup-1")})
							require.NoError(t, err)
							_, err = hookShard.Table().Set(ctx, kvstore.SetReq{Key: kBetween2, Value: bytes.Repeat([]byte("M"), 20<<10)})
							require.NoError(t, err)
							_, err = hookShard.Table().Push(ctx, kvstore.PushReq{
								Key:  kBetweenList,
								Item: kvstore.Item{ID: "mid", Value: []byte("mid-item")},
							})
							require.NoError(t, err)
							advancedAfterFlush.Store(true)
						})
					},
				}
			})

			kBefore := kvTestKey(t, kvstore.KindValue, "live", "before")
			_, err := pShard.Table().Set(ctx, kvstore.SetReq{Key: kBefore, Value: []byte("initial")})
			require.NoError(t, err)

			require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8103))))
			require.True(t, advancedAfterFlush.Load(), "hook must have advanced engine LSN between flush and pin")
			require.Eventually(t, func() bool {
				row, _ := coord.Table().Shard(shardID)
				return slices.Contains(row.InSync, followerID)
			}, 3*time.Second, 5*time.Millisecond)
			require.False(t, fShard.NeedsCatchup())
			require.Zero(t, pRep.ActiveCatchupSessions())

			// Write after catchup to confirm live replication chains cleanly on top of actualSnapLSN.
			kAfter := kvTestKey(t, kvstore.KindValue, "live", "after")
			_, err = pShard.Table().Set(ctx, kvstore.SetReq{Key: kAfter, Value: []byte("post-catchup")})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return fShard.CommittedLSN() >= pShard.CommittedLSN()
			}, 3*time.Second, 5*time.Millisecond)

			assertKVParity(t, ctx, pShard, fShard,
				[]kvstore.Key{kBefore, kBetween1, kBetween2, kAfter},
				[]kvstore.Key{kBetweenList},
			)
		})

		t.Run("concurrent_live_writes", func(t *testing.T) {
			if lockrank.Enabled {
				t.Skip("the lockrank build tag slows each lock, and the follower's ack then does not reach the last LSN of four writers in 5 seconds")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			coord, shardID, primaryID, followerID, pShard, fShard, pRep, fRep := setupLiveCluster(t, kind, nil)

			const numWorkers = 4
			const keysPerWorker = 8
			valKeys := make([]kvstore.Key, 0, numWorkers*keysPerWorker)
			listKeys := make([]kvstore.Key, numWorkers)
			for w := range numWorkers {
				listKeys[w] = kvTestKey(t, kvstore.KindList, "live", fmt.Sprintf("list-%d", w))
				for j := range keysPerWorker {
					k := kvTestKey(t, kvstore.KindValue, "live", fmt.Sprintf("w%d-k%d", w, j))
					valKeys = append(valKeys, k)
					_, err := pShard.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("seed")})
					require.NoError(t, err)
				}
			}

			stopWrites := make(chan struct{})
			var totalWrites atomic.Int64
			errCh := make(chan error, numWorkers)
			var wg sync.WaitGroup
			for w := range numWorkers {
				wg.Add(1)
				go func(worker int) {
					defer wg.Done()
					lk := listKeys[worker]
					for iter := 0; ; iter++ {
						select {
						case <-stopWrites:
							return
						case <-ctx.Done():
							return
						default:
						}
						k := valKeys[worker*keysPerWorker+(iter%keysPerWorker)]
						switch iter % 5 {
						case 0, 1:
							val := []byte(fmt.Sprintf("w%d-iter%d", worker, iter))
							if iter%10 == 0 {
								val = bytes.Repeat([]byte{byte('A' + worker)}, 18<<10)
							}
							if _, err := pShard.Table().Set(ctx, kvstore.SetReq{Key: k, Value: val}); err != nil {
								errCh <- fmt.Errorf("worker %d Set(%d): %w", worker, iter, err)
								return
							}
						case 2:
							if _, err := pShard.Table().Push(ctx, kvstore.PushReq{
								Key:  lk,
								Item: kvstore.Item{ID: fmt.Sprintf("w%d-i%d", worker, iter), Value: []byte("item")},
							}); err != nil {
								errCh <- fmt.Errorf("worker %d Push(%d): %w", worker, iter, err)
								return
							}
						case 3:
							if err := pShard.Table().Delete(ctx, kvstore.DeleteReq{Key: k}); err != nil {
								errCh <- fmt.Errorf("worker %d Delete(%d): %w", worker, iter, err)
								return
							}
						case 4:
							if _, err := pShard.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("recreated")}); err != nil {
								errCh <- fmt.Errorf("worker %d Set recreate(%d): %w", worker, iter, err)
								return
							}
						}
						totalWrites.Add(1)
					}
				}(w)
			}

			// Wait for live writers to get underway before starting full catchup.
			require.Eventually(t, func() bool {
				return totalWrites.Load() >= 20
			}, 5*time.Second, time.Millisecond)

			require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8104))))
			require.Eventually(t, func() bool {
				row, _ := coord.Table().Shard(shardID)
				return slices.Contains(row.InSync, followerID)
			}, 5*time.Second, 5*time.Millisecond)

			// Let writers issue additional mutations while follower is InSync.
			writesAtInSync := totalWrites.Load()
			require.Eventually(t, func() bool {
				return totalWrites.Load() >= writesAtInSync+16
			}, 5*time.Second, time.Millisecond)

			close(stopWrites)
			wg.Wait()
			close(errCh)
			for err := range errCh {
				require.NoError(t, err)
			}

			require.Eventually(t, func() bool {
				return fShard.CommittedLSN() >= pShard.CommittedLSN() && fShard.AppliedLSN() >= pShard.CommittedLSN()
			}, 5*time.Second, 5*time.Millisecond)
			require.False(t, fShard.NeedsCatchup())
			require.Zero(t, pRep.ActiveCatchupSessions())

			assertKVParity(t, ctx, pShard, fShard, valKeys, listKeys)
		})
	})
}

func TestKVShardFinishFailsAfterFenceTruncateAndLSNReuse(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8201))
	sh, coord := openKVTestShard(t, clk, walFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.CommitTracking = true
	})
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "base")
	k2 := kvTestKey(t, kvstore.KindValue, "ns", "reuse")

	// Commit LSN 1 as the durable anchor.
	done1 := make(chan error, 1)
	go func() {
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("anchor")})
		done1 <- err
	}()
	require.Eventually(t, func() bool {
		_, dur, _, _ := sh.WALState()
		return dur >= 1
	}, 2*time.Second, time.Millisecond)
	sh.SetCommittedLSN(1)
	require.NoError(t, <-done1)

	// Stage a record directly at LSN 2, then pause before Finish while the
	// shard is fenced, truncated back to LSN 1, unfenced, and a replacement
	// write commits at reused LSN 2.
	anchorTerm, anchorLSN, _, anchorHash := sh.WALState()
	require.Equal(t, uint64(1), anchorLSN)

	curTbl := sh.Table()
	log := &kvShardLog{shard: sh}
	log.table.Store(curTbl)
	staged, err := log.Stage(kvengine.AppendMutation(nil, kvengine.Mutation{
		Op:    kvengine.OpPut,
		Key:   k2,
		Meta:  kvstore.Meta{Version: 2, ValueLen: 9},
		Value: []byte("truncated"),
	}))
	require.NoError(t, err)
	require.Equal(t, uint64(2), staged.LSN)

	_, _, _, err = sh.Fence()
	require.NoError(t, err)
	require.NoError(t, sh.TruncateWAL(anchorTerm, anchorLSN, anchorHash))
	sh.Unfence(anchorTerm)

	// Commit a replacement write at reused LSN 2.
	done2 := make(chan error, 1)
	go func() {
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("replacement")})
		done2 <- err
	}()
	require.Eventually(t, func() bool {
		_, dur, _, _ := sh.WALState()
		return dur >= 2
	}, 2*time.Second, time.Millisecond)
	sh.SetCommittedLSN(2)
	require.NoError(t, <-done2)

	// The pre-fence write's Finish must NOT acknowledge success even though
	// committedLSN >= 2 on the reused LSN.
	finishErr := log.Finish(ctx, staged)
	require.ErrorIs(t, finishErr, engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, finishErr, engine.ErrFenced)

	_, val, err := sh.Table().Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("replacement"), val)
}

func TestKVShardOldTableCannotStageAfterResetFromSnapshot(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8202))
	sh, coord := openKVTestShard(t, clk, walFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.DeferEngineApply = true
	})
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "before")
	k2 := kvTestKey(t, kvstore.KindValue, "ns", "stale-caller")

	oldTbl := sh.Table()
	_, err := oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)

	// Install an empty snapshot (replacing the Table) and unfence as primary.
	emptySnap := NewMemKVSnapshotter(nil)
	emptyEng, err := emptySnap.Open()
	require.NoError(t, err)
	defer func() { _ = emptyEng.Close() }()
	emptyPinID, _, files, unpin, err := emptySnap.PinSnapshotWithHandle(emptyEng, 0)
	require.NoError(t, err)
	defer unpin()

	require.NoError(t, sh.WipeForInstall())
	for _, f := range files {
		buf := make([]byte, f.Size)
		if f.Size > 0 {
			n, rErr := emptySnap.ReadSnapshotChunkForPin(emptyPinID, f.Family, f.Name, 0, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			buf = buf[:n]
		}
		require.NoError(t, sh.WriteSnapshotChunk(f.Family, f.Name, 0, buf))
		require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(t, sh.ResetFromSnapshot(2, 0, 0))
	sh.Unfence(2)

	newTbl := sh.Table()
	require.NotSame(t, oldTbl, newTbl)

	// k1 is still in oldTbl's overlay so oldTbl.Set(k1) reaches oldTbl's Log.Stage
	// without touching the closed engine; isCurrentTable must reject it with ErrFenced
	// and never append to the WAL.
	_, err = oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("ghost")})
	require.ErrorIs(t, err, engine.ErrFenced)
	require.False(t, errors.Is(err, engine.ErrMutationOutcomeUnknown), "rejection must happen in Stage before appending to WAL")

	_, dur, staged, _ := sh.WALState()
	require.Equal(t, uint64(0), dur)
	require.Equal(t, uint64(0), staged)
	require.Equal(t, uint64(0), sh.wal.ShardStagedLSN(sh.shardID))
	_, _, err = newTbl.Get(ctx, k1, nil)
	require.ErrorIs(t, err, kvstore.ErrNotFound)

	// Writes through the new Table continue to work normally.
	_, err = newTbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("live")})
	require.NoError(t, err)
	_, val, err := newTbl.Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("live"), val)
}

func TestKVShardDroppedEngineBehindCheckpointRequiresCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8301))
	h := newKVBackendHarness(t, kvBackendPebble, 8302)

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")

	sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
		c.CommitTracking = false
	})
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
	require.NoError(t, err)
	require.NoError(t, sh.ReclaimWAL())
	_, err = coord.Reclaim(0)
	require.NoError(t, err)
	require.Greater(t, coord.WAL().Checkpoint(kvTestShard), uint64(1))
	require.NoError(t, sh.Close())
	require.NoError(t, coord.Close())

	// Simulate losing the Pebble directory after wal.ckpt is durable.
	require.NoError(t, h.pebbleFS.RemoveAll(h.pebbleDir))

	// Reopen with StartFenced=false to prove openAndRecover itself latches both
	// NeedsCatchup and IsFenced instead of silently serving ErrNotFound.
	sh2, coord2 := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
		c.CommitTracking = true
		c.StartFenced = false
	})
	require.True(t, sh2.NeedsCatchup())
	require.True(t, sh2.IsFenced())
	marked, err := sh2.backend.HasInstallMarker()
	require.NoError(t, err)
	require.True(t, marked)
	require.NoError(t, sh2.Close())
	require.NoError(t, coord2.Close())

	// A subsequent restart before catchup completes must remain latched.
	sh3, coord3 := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
		c.CommitTracking = true
		c.StartFenced = false
	})
	defer func() {
		_ = sh3.Close()
		_ = coord3.Close()
	}()
	require.True(t, sh3.NeedsCatchup())
	require.True(t, sh3.IsFenced())

	// Also verify WAL reset anchor ahead of engine marker refuses to serve.
	walFSReset := sim.NewSimFS(sim.NewRand(8303))
	wR, err := wal.Open(walFSReset, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	require.NoError(t, wR.AppendShardReset(kvTestShard, 1, 5, 0xabc))
	require.NoError(t, wR.Close())

	hReset := newKVBackendHarness(t, kvBackendPebble, 8304)
	shR, coordR := openKVTestShard(t, clk, walFSReset, hReset.newBackend(t), func(c *KVShardConfig) {
		c.CommitTracking = true
		c.StartFenced = false
	})
	defer func() {
		_ = shR.Close()
		_ = coordR.Close()
	}()
	require.True(t, shR.NeedsCatchup())
	require.True(t, shR.IsFenced())
}

func TestKVShardResetFromSnapshotRequiresExactAppliedLSN(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "exact-lsn")

		hp := newKVBackendHarness(t, kind, 8311)
		primary, pCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8310)), hp.newBackend(t), nil)
		defer func() {
			_ = primary.Close()
			_ = pCoord.Close()
		}()

		_, err := primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2")})
		require.NoError(t, err)
		require.NoError(t, primary.FlushForSnapshot(ctx, 2, 0))

		pinID, snapLSN, files, unpin, err := primary.PinSnapshotWithHandle(2)
		require.NoError(t, err)
		require.Equal(t, uint64(2), snapLSN)
		defer unpin()

		transfer := func(dst *KVShard) {
			require.NoError(t, dst.WipeForInstall())
			buf := make([]byte, 4096)
			for _, f := range files {
				for off := int64(0); off < f.Size; {
					n, rErr := primary.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			}
		}

		hf := newKVBackendHarness(t, kind, 8313)
		follower, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8312)), hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer func() {
			_ = follower.Close()
			_ = fCoord.Close()
		}()

		// Marker 2 < snapLSN 5 must be rejected without clearing install marker.
		transfer(follower)
		err = follower.ResetFromSnapshot(1, 5, 0x111)
		require.Error(t, err)
		require.True(t, follower.NeedsCatchup())
		marked, mErr := follower.backend.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)

		// Marker 2 > snapLSN 1 must also be rejected without clearing install marker.
		transfer(follower)
		err = follower.ResetFromSnapshot(1, 1, 0x222)
		require.Error(t, err)
		require.True(t, follower.NeedsCatchup())
		marked, mErr = follower.backend.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)

		// Exact match snapLSN == 2 succeeds and clears install marker.
		transfer(follower)
		require.NoError(t, follower.ResetFromSnapshot(1, 2, 0x333))
		require.False(t, follower.NeedsCatchup())
		marked, mErr = follower.backend.HasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, marked)
	})
}

func TestKVShardWithTableConcurrentInstallAndClosePebble(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	dir := filepath.Join(t.TempDir(), "pebble-kv")
	backend, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           dir,
		FS:            vfs.Default,
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)

	sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8320)), backend, func(c *KVShardConfig) {
		c.CommitTracking = false
	})
	defer func() { _ = coord.Close() }()

	valKeys := make([]kvstore.Key, 8)
	listKeys := make([]kvstore.Key, 4)
	for i := range valKeys {
		valKeys[i] = kvTestKey(t, kvstore.KindValue, "stress", fmt.Sprintf("v-%d", i))
	}
	for i := range listKeys {
		listKeys[i] = kvTestKey(t, kvstore.KindList, "stress", fmt.Sprintf("l-%d", i))
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	recordErr := func(err error) {
		if err == nil ||
			errors.Is(err, kvstore.ErrNotFound) ||
			errors.Is(err, engine.ErrFenced) ||
			errors.Is(err, engine.ErrEngineClosed) ||
			errors.Is(err, engine.ErrMutationOutcomeUnknown) ||
			errors.Is(err, kvstore.ErrOverlayFull) {
			return
		}
		select {
		case errCh <- err:
		default:
		}
	}

	for g := range 32 {
		id := g
		wg.Go(func() {
			var buf []byte
			for i := 0; !stop.Load(); i++ {
				switch (id + i) % 4 {
				case 0:
					k := valKeys[(id+i)%len(valKeys)]
					err := sh.WithTable(func(tbl *kvengine.Table) error {
						_, sErr := tbl.Set(ctx, kvstore.SetReq{
							Key:   k,
							Value: []byte(fmt.Sprintf("val-%d-%d", id, i)),
						})
						return sErr
					})
					recordErr(err)
				case 1:
					k := valKeys[(id+i)%len(valKeys)]
					err := sh.WithTable(func(tbl *kvengine.Table) error {
						_, got, gErr := tbl.Get(ctx, k, buf[:0])
						buf = got[:0]
						return gErr
					})
					recordErr(err)
				case 2:
					k := listKeys[(id+i)%len(listKeys)]
					err := sh.WithTable(func(tbl *kvengine.Table) error {
						_, pErr := tbl.Peek(ctx, k, 4, kvstore.NoMaxSeq)
						return pErr
					})
					recordErr(err)
				default:
					err := sh.WithTable(func(tbl *kvengine.Table) error {
						_, _, sErr := tbl.Sweep(ctx, nil, 4)
						return sErr
					})
					recordErr(err)
				}
			}
		})
	}

	buf := make([]byte, 4096)
	for round := uint64(1); round <= 5; round++ {
		time.Sleep(10 * time.Millisecond)
		term, lsn, hash, fErr := sh.Fence()
		require.NoError(t, fErr)
		require.NoError(t, sh.FlushForSnapshot(ctx, lsn, 0))
		pinID, pinned, files, unpin, pErr := sh.PinSnapshotWithHandle(lsn)
		require.NoError(t, pErr)
		require.Equal(t, lsn, pinned)

		require.NoError(t, sh.WipeForInstall())
		for _, f := range files {
			for off := int64(0); off < f.Size; {
				n, rErr := sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, sh.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}
		unpin()
		require.NoError(t, sh.ResetFromSnapshot(term+1, lsn, hash))
		sh.Unfence(term + 1)
	}

	// Close while all 32 goroutines are still calling WithTable concurrently.
	require.NoError(t, sh.Close())
	stop.Store(true)
	wg.Wait()

	// Post-close WithTable must return ErrEngineClosed.
	err = sh.WithTable(func(_ *kvengine.Table) error { return nil })
	require.ErrorIs(t, err, engine.ErrEngineClosed)

	select {
	case unexpected := <-errCh:
		t.Fatalf("unexpected WithTable error during install/close stress: %v", unexpected)
	default:
	}
}

type openCountingBackend struct {
	KVSnapshotEngine
	openCalls atomic.Int64
	wipeCalls atomic.Int64
}

func (b *openCountingBackend) Open() (kvengine.Engine, error) {
	b.openCalls.Add(1)
	return b.KVSnapshotEngine.Open()
}

func (b *openCountingBackend) WipeLocal() error {
	b.wipeCalls.Add(1)
	return b.KVSnapshotEngine.WipeLocal()
}

func TestKVShardFirstOpenCrashRetryOnEmptyShard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

	corruptPebbleDir := func(t *testing.T, pfs vfs.FS, dir string) {
		t.Helper()
		eng, err := kvpebble.Open(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		require.NoError(t, eng.Close())

		names, err := pfs.List(dir)
		require.NoError(t, err)
		corrupted := 0
		for _, name := range names {
			if strings.HasPrefix(name, "MANIFEST-") {
				f, cErr := pfs.Create(pfs.PathJoin(dir, name), vfs.WriteCategoryUnspecified)
				require.NoError(t, cErr)
				_, wErr := f.Write([]byte("corrupt-partial-first-open-manifest"))
				require.NoError(t, wErr)
				require.NoError(t, f.Close())
				corrupted++
			}
		}
		require.Positive(t, corrupted, "expected at least one MANIFEST file to corrupt")
	}

	t.Run("pebble_interrupted_first_open_staging_dir_cleaned_up", func(t *testing.T) {
		pfs := vfs.NewCrashableMem()
		dir := "staged-first-open"
		initDir := dir + ".init"
		corruptPebbleDir(t, pfs, initDir)

		base, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		counting := &openCountingBackend{KVSnapshotEngine: base}

		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8330)), counting, nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()
		require.Equal(t, int64(1), counting.openCalls.Load())
		require.Equal(t, int64(0), counting.wipeCalls.Load())
		require.False(t, sh.NeedsCatchup())

		_, statErr := pfs.Stat(initDir)
		require.ErrorIs(t, statErr, os.ErrNotExist)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "after-staged-init")
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("ok")})
		require.NoError(t, err)
		_, got, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("ok"), got)
	})

	t.Run("pebble_precreated_empty_dir_with_leftover_staging_dir", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			fs   vfs.FS
			dir  func(t *testing.T) string
		}{
			{
				name: "mem_vfs",
				fs:   vfs.NewCrashableMem(),
				dir: func(t *testing.T) string {
					return "precreated-empty"
				},
			},
			{
				name: "os_vfs",
				fs:   vfs.Default,
				dir: func(t *testing.T) string {
					return filepath.Join(t.TempDir(), "precreated-empty")
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := tc.dir(t)
				initDir := dir + ".init"
				require.NoError(t, tc.fs.MkdirAll(dir, 0o755))
				corruptPebbleDir(t, tc.fs, initDir)

				base, err := NewPebbleKVSnapshotter(kvpebble.Options{
					Dir:           dir,
					FS:            tc.fs,
					MemTableBytes: 256 << 10,
				})
				require.NoError(t, err)
				counting := &openCountingBackend{KVSnapshotEngine: base}

				sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8332)), counting, nil)
				require.Equal(t, int64(1), counting.openCalls.Load())
				require.Equal(t, int64(0), counting.wipeCalls.Load())
				require.False(t, sh.NeedsCatchup())

				_, statErr := tc.fs.Stat(initDir)
				require.ErrorIs(t, statErr, os.ErrNotExist)

				k1 := kvTestKey(t, kvstore.KindValue, "ns", "precreated")
				_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("persisted")})
				require.NoError(t, err)
				require.NoError(t, sh.ReclaimWAL())
				require.NoError(t, sh.Close())
				require.NoError(t, coord.Close())

				// Reopening the initialized directory in no-WAL mode preserves the flushed data.
				base2, err := NewPebbleKVSnapshotter(kvpebble.Options{
					Dir:           dir,
					FS:            tc.fs,
					MemTableBytes: 256 << 10,
				})
				require.NoError(t, err)
				sh2, err := OpenKVShard(KVShardConfig{
					ShardID: kvTestShard,
					Clock:   clk,
					Backend: base2,
				})
				require.NoError(t, err)
				defer func() { _ = sh2.Close() }()

				_, got, err := sh2.Table().Get(ctx, k1, nil)
				require.NoError(t, err)
				require.Equal(t, []byte("persisted"), got)
			})
		}
	})

	t.Run("corrupt_live_dir_not_wiped_even_with_empty_wal", func(t *testing.T) {
		pfs := vfs.NewCrashableMem()
		dir := "corrupt-live-empty-wal"
		corruptPebbleDir(t, pfs, dir)

		w, err := wal.Open(sim.NewSimFS(sim.NewRand(8333)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		base, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		counting := &openCountingBackend{KVSnapshotEngine: base}

		_, openErr := OpenKVShard(KVShardConfig{
			ShardID:  kvTestShard,
			Clock:    clk,
			WALCoord: coord,
			Backend:  counting,
		})
		require.Error(t, openErr)
		require.Equal(t, int64(1), counting.openCalls.Load())
		require.Equal(t, int64(0), counting.wipeCalls.Load())

		names, listErr := pfs.List(dir)
		require.NoError(t, listErr)
		require.NotEmpty(t, names, "corrupt live directory must not be silently wiped")
	})

	t.Run("non_empty_wal_does_not_silently_wipe_corrupt_dir", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(8331))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		_, err = w.AppendTermBarrier(kvTestShard, 1, 0, 0)
		require.NoError(t, err)
		require.NoError(t, w.Close())

		pfs := vfs.NewCrashableMem()
		dir := "corrupt-non-empty"
		corruptPebbleDir(t, pfs, dir)

		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = coord.Close() }()

		base, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		counting := &openCountingBackend{KVSnapshotEngine: base}

		_, openErr := OpenKVShard(KVShardConfig{
			ShardID:  kvTestShard,
			Clock:    clk,
			WALCoord: coord,
			Backend:  counting,
		})
		require.Error(t, openErr)
		require.Equal(t, int64(1), counting.openCalls.Load())
		require.Equal(t, int64(0), counting.wipeCalls.Load())
	})
}

type applySpyEngine struct {
	kvengine.Engine
	mu        sync.Mutex
	batchLSNs []uint64
	batchSize []int
}

func (e *applySpyEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	var sz int
	for i := range muts {
		sz += len(muts[i].Value)
	}
	e.mu.Lock()
	e.batchLSNs = append(e.batchLSNs, lsn)
	e.batchSize = append(e.batchSize, sz)
	e.mu.Unlock()
	return e.Engine.Apply(muts, lsn)
}

type applySpyBackend struct {
	KVSnapshotEngine
	mu  sync.Mutex
	spy *applySpyEngine
}

func (b *applySpyBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	spy := &applySpyEngine{Engine: eng}
	b.mu.Lock()
	b.spy = spy
	b.mu.Unlock()
	return spy, nil
}

func TestKVShardBoundedStartupWALReplay(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(8340))
		h := newKVBackendHarness(t, kind, 8341)

		// Write 20 records of 3 KiB each (~60 KiB total) without flushing the
		// engine so startup must replay all 20 records from WAL.
		sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		const numKeys = 20
		keys := make([]kvstore.Key, numKeys)
		vals := make([][]byte, numKeys)
		for i := range numKeys {
			keys[i] = kvTestKey(t, kvstore.KindValue, "replay", fmt.Sprintf("k-%02d", i))
			vals[i] = bytes.Repeat([]byte{byte('a' + i%26)}, 3<<10)
			sh.SetCommittedLSN(uint64(i))
			done := make(chan error, 1)
			go func() {
				_, sErr := sh.Table().Set(ctx, kvstore.SetReq{Key: keys[i], Value: vals[i]})
				done <- sErr
			}()
			require.Eventually(t, func() bool {
				return sh.DurableLSN() >= uint64(i+1)
			}, 2*time.Second, time.Millisecond)
			sh.SetCommittedLSN(uint64(i + 1))
			require.NoError(t, <-done)
		}
		require.NoError(t, coord.WAL().PersistCommittedAll())
		// Crash without flushing the engine so unsynced memtable/SST state is
		// dropped and markerLSN stays 0 on reopen.
		h.crashDropUnsynced()
		require.NoError(t, sh.Close())
		require.NoError(t, coord.Close())
		walFS.Crash(sim.PowerLossDropAll)

		// Reopen with OverlayBytes=16 KiB (~1/4 of WAL payload) and a huge
		// ApplyBatchBytes=1 MiB so multiple intermediate eng.Apply calls prove
		// startup replay drained incrementally inside ReplayShardRange.
		const overlayBudget = int64(16 << 10)
		spyBackend := &applySpyBackend{KVSnapshotEngine: h.newBackend(t)}
		sh2, coord2 := openKVTestShard(t, clk, walFS, spyBackend, func(c *KVShardConfig) {
			c.CommitTracking = true
			c.OverlayBytes = overlayBudget
			c.ApplyBatchBytes = 1 << 20
		})
		defer func() {
			_ = sh2.Close()
			_ = coord2.Close()
		}()

		spyBackend.mu.Lock()
		batchLSNs := slices.Clone(spyBackend.spy.batchLSNs)
		batchSizes := slices.Clone(spyBackend.spy.batchSize)
		spyBackend.mu.Unlock()

		require.GreaterOrEqual(t, len(batchLSNs), 4, "expected incremental startup drain batches, got %v", batchLSNs)
		for i, sz := range batchSizes {
			require.LessOrEqual(t, int64(sz), overlayBudget, "startup replay batch %d (lsn %d) exceeded overlay budget", i, batchLSNs[i])
		}
		require.Zero(t, sh2.Table().OverlayBytes())
		require.Equal(t, uint64(numKeys), sh2.EngineAppliedLSN())

		for i := range numKeys {
			_, got, err := sh2.Table().Get(ctx, keys[i], nil)
			require.NoError(t, err)
			require.Equal(t, vals[i], got)
		}
	})
}

func TestKVShardFollowerOverlayBudgetBackpressure(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "bp", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "bp", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "bp", "k3")
		k4 := kvTestKey(t, kvstore.KindValue, "bp", "k4")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for _, k := range []kvstore.Key{k1, k2, k3, k4} {
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("z"), 1500)})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 4)

		var pressureHits atomic.Int64
		hf := newKVBackendHarness(t, kind, 8351)
		f, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8350)), hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 6 << 10
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer func() {
			_ = f.Close()
			_ = fCoord.Close()
		}()
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)

		// First two records fit within the 6 KiB budget (each 1500B rounds to 2048B + 768B recCost = 2816B).
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], recs[0].LSN))
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[1:2], recs[1].LSN))
		durableBefore := f.DurableLSN()
		require.Equal(t, recs[1].LSN, durableBefore)

		// Third record must be rejected with ErrOverlayFull BEFORE appending to WAL.
		err = f.ApplyReplicatedWithCommit(recs[2:3], recs[2].LSN)
		require.ErrorIs(t, err, kvstore.ErrOverlayFull)
		require.Equal(t, durableBefore, f.DurableLSN(), "rejected batch must not append to WAL")
		require.LessOrEqual(t, f.Table().OverlayBytes(), f.Table().OverlayBudget())
		require.Positive(t, pressureHits.Load())

		// Drain committed records to free overlay budget, then retry remaining records.
		require.NoError(t, fCoord.WAL().PersistCommittedAll())
		require.NoError(t, f.ApplyPersisted(durableBefore))
		require.Zero(t, f.Table().OverlayBytes())

		require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], recs[3].LSN))
		require.Equal(t, recs[3].LSN, f.DurableLSN())
		_, val, err := f.Table().Get(ctx, k4, nil)
		require.NoError(t, err)
		require.Len(t, val, 1500)
	})
}

func TestKVShardFollowerOverlayExactCostBackpressureNoDivergence(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		listKey := kvTestKey(t, kvstore.KindList, "bp_exact", "inbox")

		// Generate small 64B Set + multi-mutation list Push records where raw
		// payload length is far smaller than actual overlay cost (recCost=512
		// per mutation + power-of-two buffer per value).
		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for i := range 6 {
				k := kvTestKey(t, kvstore.KindValue, "bp_exact", fmt.Sprintf("k-%d", i))
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("a"), 64)})
				require.NoError(t, err)
			}
			for i := range 6 {
				_, err := tbl.Push(ctx, kvstore.PushReq{
					Key: listKey,
					Item: kvstore.Item{
						ID:    fmt.Sprintf("item-%d", i),
						Value: bytes.Repeat([]byte("b"), 64),
					},
					Overwrite: true,
					TTL:       time.Hour,
				})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 12)

		// Budget fits the first batch (recs[:4]) plus a partial amount, but is
		// strictly below the exact overlay cost of recs[4:] (even though raw
		// payload bytes of recs[4:] are tiny and would have passed a naive check).
		var firstPayloads [][]byte
		for _, r := range recs[:4] {
			firstPayloads = append(firstPayloads, r.Payload)
		}
		var secondPayloads [][]byte
		for _, r := range recs[4:] {
			secondPayloads = append(secondPayloads, r.Payload)
		}

		hf := newKVBackendHarness(t, kind, 8356)
		f, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8355)), hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 64 << 10
		})
		firstCost, err := f.Table().ReplicatedBatchOverlayCost(firstPayloads)
		require.NoError(t, err)
		secondCost, err := f.Table().ReplicatedBatchOverlayCost(secondPayloads)
		require.NoError(t, err)
		_ = f.Close()
		_ = fCoord.Close()

		// Choose budget = firstCost + secondCost - 1 (exact 1-byte overflow!).
		tightBudget := firstCost + secondCost - 1
		var pressureHits atomic.Int64
		hf2 := newKVBackendHarness(t, kind, 8358)
		f2, f2Coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8357)), hf2.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = tightBudget
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer func() {
			_ = f2.Close()
			_ = f2Coord.Close()
		}()

		barrierLSN, err := f2.AppendTermBarrier(1)
		require.NoError(t, err)
		fol := NewFollower(f2.ShardID(), f2, clk)
		fol.SetWAL(f2Coord.WAL())
		fol.UpdateMembership(1, 1)
		bTerm, bDur, _, bHash := f2.WALState()
		require.Equal(t, barrierLSN, bDur)
		require.Equal(t, uint64(1), bTerm)

		// First batch (recs[:4]) fits exactly.
		ack1 := fol.HandleBatch(ReplBatchMsg{
			ShardID:            f2.ShardID(),
			Epoch:              1,
			Term:               1,
			PrevLSN:            bDur,
			PrevPrefixHash:     bHash,
			LeaderCommittedLSN: recs[3].LSN,
			Records:            recs[:4],
		})
		require.True(t, ack1.OK, "first batch err=%s", ack1.ErrMsg)
		require.Equal(t, recs[3].LSN, ack1.DurableLSN)
		require.Equal(t, firstCost, f2.Table().OverlayBytes())

		// Second batch (recs[4:]) exceeds tightBudget by 1 byte. Must return
		// clean backpressure (OK=false, NeedCatchup=false, applyDiverged=false)
		// without advancing WAL DurableLSN.
		_, prevDur, _, prevHash := f2.WALState()
		batch2 := ReplBatchMsg{
			ShardID:            f2.ShardID(),
			Epoch:              1,
			Term:               1,
			PrevLSN:            prevDur,
			PrevPrefixHash:     prevHash,
			LeaderCommittedLSN: recs[len(recs)-1].LSN,
			Records:            recs[4:],
		}
		ack2 := fol.HandleBatch(batch2)
		require.False(t, ack2.OK)
		require.False(t, ack2.NeedCatchup, "overlay backpressure must not trigger full catchup")
		require.False(t, fol.NeedsCatchup(), "follower must stay eligible for retry without full copy")
		require.False(t, fol.HasFatalDivergence(), "WAL must not diverge ahead of overlay")
		require.Equal(t, prevDur, f2.DurableLSN(), "rejected batch must not reach follower WAL")
		require.Positive(t, pressureHits.Load())

		// Drain committed overlay records, then retry the exact same batch2.
		require.NoError(t, f2Coord.WAL().PersistCommittedAll())
		require.NoError(t, f2.ApplyPersisted(prevDur))
		require.Zero(t, f2.Table().OverlayBytes())

		ack3 := fol.HandleBatch(batch2)
		require.True(t, ack3.OK, "retry after overlay drain err=%s", ack3.ErrMsg)
		require.Equal(t, recs[len(recs)-1].LSN, ack3.DurableLSN)
		require.Equal(t, secondCost, f2.Table().OverlayBytes())

		items, err := f2.Table().Peek(ctx, listKey, 10, kvstore.NoMaxSeq)
		require.NoError(t, err)
		require.Len(t, items, 6)
	})
}

func TestKVShardOverlappingPinnedSnapshotReads(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "overlap", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "overlap", "k2")

		hp := newKVBackendHarness(t, kind, 8361)
		primary, pCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8360)), hp.newBackend(t), nil)
		defer func() {
			_ = primary.Close()
			_ = pCoord.Close()
		}()

		// Snapshot 1: only k1="v1".
		_, err := primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, primary.FlushForSnapshot(ctx, 1, 0))
		pinID1, snapLSN1, files1, unpin1, err := primary.PinSnapshotWithHandle(1)
		require.NoError(t, err)
		require.Equal(t, uint64(1), snapLSN1)
		defer unpin1()

		// Snapshot 2 (overlapping with pin 1): k1="v2" and k2="extra".
		_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2")})
		require.NoError(t, err)
		_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("extra")})
		require.NoError(t, err)
		require.NoError(t, primary.FlushForSnapshot(ctx, 3, 0))
		pinID2, snapLSN2, files2, unpin2, err := primary.PinSnapshotWithHandle(3)
		require.NoError(t, err)
		require.Equal(t, uint64(3), snapLSN2)
		require.NotEqual(t, pinID1, pinID2)
		defer unpin2()

		installFromPin := func(t *testing.T, seed uint64, pinID, snapLSN uint64, files []SnapshotFile) (*KVShard, *wal.NodeWALCoordinator) {
			t.Helper()
			hf := newKVBackendHarness(t, kind, seed+1)
			f, fc := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(seed)), hf.newBackend(t), func(c *KVShardConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			require.NoError(t, f.WipeForInstall())
			buf := make([]byte, 4096)
			for _, sf := range files {
				for off := int64(0); off < sf.Size; {
					n, rErr := primary.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						require.NoError(t, rErr)
					}
					if n > 0 {
						require.NoError(t, f.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, f.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
			}
			require.NoError(t, f.ResetFromSnapshot(1, snapLSN, 0x1234))
			return f, fc
		}

		// Session 1 reads snapshot 1 EVEN WHILE session 2's newer pin is active.
		f1, fc1 := installFromPin(t, 8362, pinID1, snapLSN1, files1)
		defer func() {
			_ = f1.Close()
			_ = fc1.Close()
		}()
		_, got1, err := f1.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v1"), got1)
		_, _, err = f1.Table().Get(ctx, k2, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)

		// Session 2 reads snapshot 2.
		f2, fc2 := installFromPin(t, 8364, pinID2, snapLSN2, files2)
		defer func() {
			_ = f2.Close()
			_ = fc2.Close()
		}()
		_, got2k1, err := f2.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v2"), got2k1)
		_, got2k2, err := f2.Table().Get(ctx, k2, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("extra"), got2k2)

		// Unpinning pin 1 rejects reads on pin 1 while pin 2 stays readable.
		unpin1()
		probe := make([]byte, 16)
		_, err = primary.ReadSnapshotChunkForPin(pinID1, files1[0].Family, files1[0].Name, 0, probe)
		require.Error(t, err)
		_, err = primary.ReadSnapshotChunkForPin(pinID2, files2[0].Family, files2[0].Name, 0, probe)
		if err != nil {
			require.ErrorIs(t, err, io.EOF)
		}

		// Unpinning pin 2 rejects reads on pin 2 as well.
		unpin2()
		_, err = primary.ReadSnapshotChunkForPin(pinID2, files2[0].Family, files2[0].Name, 0, probe)
		require.Error(t, err)
	})
}

type stalledHealthEngine struct {
	kvengine.Engine
	flushBlockCh chan struct{}
	applyBlockCh chan struct{}
	applyEntered chan struct{}
	flushErr     atomic.Pointer[error]
	applyErr     atomic.Pointer[error]
	bgErr        atomic.Pointer[error]
}

func (e *stalledHealthEngine) FlushContext(ctx context.Context) (uint64, error) {
	if p := e.flushErr.Load(); p != nil {
		return 0, *p
	}
	if e.flushBlockCh != nil {
		select {
		case <-e.flushBlockCh:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	if fce, ok := e.Engine.(flushContextEngine); ok {
		return fce.FlushContext(ctx)
	}
	return e.Engine.Flush()
}

func (e *stalledHealthEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if e.applyBlockCh != nil {
		if e.applyEntered != nil {
			select {
			case e.applyEntered <- struct{}{}:
			default:
			}
		}
		<-e.applyBlockCh
	}
	if p := e.applyErr.Load(); p != nil {
		return *p
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *stalledHealthEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, lsn uint64, partSeq partition.PartitionSeq) error {
	if e.applyBlockCh != nil {
		if e.applyEntered != nil {
			select {
			case e.applyEntered <- struct{}{}:
			default:
			}
		}
		<-e.applyBlockCh
	}
	if p := e.applyErr.Load(); p != nil {
		return *p
	}
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.ApplyWithPartitionSeq(muts, lsn, partSeq)
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *stalledHealthEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.AppliedPartitionSeq()
	}
	return 0
}

func (e *stalledHealthEngine) BackgroundError() error {
	if p := e.bgErr.Load(); p != nil {
		return *p
	}
	if bge, ok := e.Engine.(bgErrorEngine); ok {
		return bge.BackgroundError()
	}
	return nil
}

type stalledHealthBackend struct {
	KVSnapshotEngine
	eng *stalledHealthEngine
}

func (b *stalledHealthBackend) Open() (kvengine.Engine, error) {
	inner, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	b.eng.Engine = inner
	return b.eng, nil
}

func TestKVShardStalledFlushAndUnhealthyError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	k1 := kvTestKey(t, kvstore.KindValue, "health", "k1")

	t.Run("stalled_reclaim_flush_times_out_without_marking_unhealthy", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 8371)
		stalledEng := &stalledHealthEngine{
			flushBlockCh: make(chan struct{}),
		}
		var unblockOnce sync.Once
		unblockFlush := func() { unblockOnce.Do(func() { close(stalledEng.flushBlockCh) }) }
		defer unblockFlush()

		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8370)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              stalledEng,
		}, nil)
		defer func() {
			unblockFlush()
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		err = sh.ReclaimWALContext(shortCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		// A slow flush timeout must NOT poison UnhealthyError.
		require.NoError(t, sh.UnhealthyError())

		// Healthy shard must keep accepting replicated batches and promotion drains.
		require.NoError(t, sh.ApplyReplicatedWithCommit(nil, 1))
		require.NoError(t, sh.FlushPendingReplicatedContext(ctx))

		// Once the flush stall lifts, WAL reclaim succeeds and advances the checkpoint.
		unblockFlush()
		require.NoError(t, sh.ReclaimWALContext(ctx))
		require.NoError(t, sh.UnhealthyError())
	})

	t.Run("stalled_apply_flush_pending_times_out_without_marking_unhealthy", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 8373)
		stalledEng := &stalledHealthEngine{
			applyBlockCh: make(chan struct{}),
			applyEntered: make(chan struct{}, 1),
		}
		var unblockOnce sync.Once
		unblockApply := func() { unblockOnce.Do(func() { close(stalledEng.applyBlockCh) }) }

		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8372)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              stalledEng,
		}, func(c *KVShardConfig) {
			c.DeferEngineApply = true
		})
		defer func() {
			unblockApply()
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		err = sh.FlushPendingReplicatedContext(shortCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		// A slow promotion drain timeout must NOT poison UnhealthyError.
		require.NoError(t, sh.UnhealthyError())

		// A retry while still blocked joins the in-flight drain and times out cleanly.
		shortCtx2, cancel2 := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel2()
		err = sh.FlushPendingReplicatedContext(shortCtx2)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, sh.UnhealthyError())

		// Once the stall lifts, the subsequent drain completes cleanly.
		unblockApply()
		require.NoError(t, sh.FlushPendingReplicatedContext(ctx))
		require.NoError(t, sh.UnhealthyError())
		require.GreaterOrEqual(t, sh.EngineAppliedLSN(), sh.CommittedLSN())
	})

	t.Run("real_flush_io_error_surfaces_in_unhealthy_and_clears_on_recovery", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 8376)
		stalledEng := &stalledHealthEngine{}
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8377)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              stalledEng,
		}, nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		ioErr := fmt.Errorf("disk I/O error: %w", io.ErrUnexpectedEOF)
		stalledEng.flushErr.Store(&ioErr)
		err = sh.ReclaimWALContext(ctx)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.UnhealthyError(), io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.ApplyReplicatedWithCommit(nil, 1), io.ErrUnexpectedEOF)

		// Fatal storage I/O error stays latched even after the underlying fault clears
		// (health clears only on a completed snapshot install).
		stalledEng.flushErr.Store(nil)
		require.ErrorIs(t, sh.ReclaimWALContext(ctx), io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.UnhealthyError(), io.ErrUnexpectedEOF)
	})

	t.Run("engine_background_error_surfaces_in_unhealthy", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 8375)
		stalledEng := &stalledHealthEngine{}
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8374)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              stalledEng,
		}, nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		require.NoError(t, sh.UnhealthyError())
		diskErr := errors.New("pebble background compaction IO error")
		stalledEng.bgErr.Store(&diskErr)
		require.ErrorIs(t, sh.UnhealthyError(), diskErr)
		require.ErrorIs(t, sh.ApplyReplicatedWithCommit(nil, 1), diskErr)
	})
}

func TestKVShardTruncateRequiresFencingAndPreservesAckedWrites(t *testing.T) {
	t.Run("unfenced_primary_rejects_truncate_and_loses_zero_acked_writes", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVBackendHarness(t, kvBackendMem, 8401)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8400)), h.newBackend(t), nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		anchorLSN, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)
		anchorTerm, _, _, anchorHash := sh.WALState()

		const numWriters = 4
		const writesPerWriter = 40
		type ackedKV struct {
			key kvstore.Key
			val []byte
		}
		acked := make([]ackedKV, numWriters)
		for i := range numWriters {
			acked[i].key = kvTestKey(t, kvstore.KindValue, "trunc-fence", fmt.Sprintf("k-%d", i))
		}

		stopTrunc := make(chan struct{})
		var truncAttempts atomic.Int64
		truncErrCh := make(chan error, 4)
		var truncWG sync.WaitGroup
		truncWG.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stopTrunc:
					return
				default:
				}
				var tErr error
				if i%2 == 0 {
					tErr = sh.TruncateWAL(anchorTerm, anchorLSN, anchorHash)
				} else {
					tErr = sh.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash)
				}
				if !errors.Is(tErr, ErrNotFenced) {
					truncErrCh <- fmt.Errorf("iter %d: got %v, want ErrNotFenced", i, tErr)
					return
				}
				truncAttempts.Add(1)
			}
		})

		writerErrCh := make(chan error, numWriters)
		var writerWG sync.WaitGroup
		for w := range numWriters {
			id := w
			writerWG.Go(func() {
				for iter := range writesPerWriter {
					val := []byte(fmt.Sprintf("w%d-v%d", id, iter))
					if _, sErr := sh.Table().Set(ctx, kvstore.SetReq{
						Key:   acked[id].key,
						Value: val,
					}); sErr != nil {
						writerErrCh <- fmt.Errorf("writer %d iter %d: %w", id, iter, sErr)
						return
					}
					acked[id].val = val
				}
			})
		}

		writerWG.Wait()
		close(stopTrunc)
		truncWG.Wait()
		close(truncErrCh)
		close(writerErrCh)
		for wErr := range writerErrCh {
			require.NoError(t, wErr)
		}
		for tErr := range truncErrCh {
			require.NoError(t, tErr)
		}
		require.Positive(t, truncAttempts.Load())

		for i := range numWriters {
			_, got, gErr := sh.Table().Get(ctx, acked[i].key, nil)
			require.NoError(t, gErr)
			require.Equal(t, acked[i].val, got, "acknowledged write lost for writer %d", i)
		}

		// Follower mode (UnfenceFollower) blocks primary writes:
		// TruncateUnappliedSuffix is allowed while TruncateWAL still requires Fence.
		_, _, _, err = sh.Fence()
		require.NoError(t, err)
		sh.UnfenceFollower(1)
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: acked[0].key, Value: []byte("blocked")})
		require.ErrorIs(t, err, engine.ErrFenced)
		_, dur, _, hash := sh.WALState()
		require.ErrorIs(t, sh.TruncateWAL(1, dur, hash), ErrNotFenced)
		require.NoError(t, sh.TruncateUnappliedSuffix(dur, 1, hash))
	})

	t.Run("fenced_truncate_rejects_inflight_finish_and_never_commits_stale_state", func(t *testing.T) {
		for _, useUnapplied := range []bool{false, true} {
			name := "TruncateWAL"
			if useUnapplied {
				name = "TruncateUnappliedSuffix"
			}
			t.Run(name, func(t *testing.T) {
				ctx := context.Background()
				clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
				h := newKVBackendHarness(t, kvBackendMem, 8405)
				sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8404)), h.newBackend(t), func(c *KVShardConfig) {
					c.CommitTracking = true
				})
				defer func() {
					_ = sh.Close()
					_ = coord.Close()
				}()

				kAnchor := kvTestKey(t, kvstore.KindValue, "inflight", "anchor")
				kTarget := kvTestKey(t, kvstore.KindValue, "inflight", "target")

				// Commit LSN 1 as durable anchor.
				done1 := make(chan error, 1)
				go func() {
					_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kAnchor, Value: []byte("anchor")})
					done1 <- err
				}()
				require.Eventually(t, func() bool {
					return sh.DurableLSN() >= 1
				}, 2*time.Second, time.Millisecond)
				sh.SetCommittedLSN(1)
				require.NoError(t, <-done1)

				anchorTerm, anchorLSN, _, anchorHash := sh.WALState()
				require.Equal(t, uint64(1), anchorLSN)

				// Start a writer at LSN 2 that blocks in Finish waiting for commit.
				staleDone := make(chan error, 1)
				go func() {
					_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kTarget, Value: []byte("stale-uncommitted")})
					staleDone <- err
				}()
				require.Eventually(t, func() bool {
					return sh.DurableLSN() >= 2
				}, 2*time.Second, time.Millisecond)

				genBefore := sh.rt.StageGen()
				_, _, _, err := sh.Fence()
				require.NoError(t, err)
				if useUnapplied {
					require.NoError(t, sh.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash))
				} else {
					require.NoError(t, sh.TruncateWAL(anchorTerm, anchorLSN, anchorHash))
					require.NoError(t, sh.RebuildFromWAL(anchorLSN))
				}
				require.Greater(t, sh.rt.StageGen(), genBefore)

				// The blocked writer must fail with ErrMutationOutcomeUnknown wrapping ErrFenced.
				staleErr := <-staleDone
				require.ErrorIs(t, staleErr, engine.ErrMutationOutcomeUnknown)
				require.ErrorIs(t, staleErr, engine.ErrFenced)

				// Unfence and commit a replacement write at reused LSN 2.
				sh.Unfence(anchorTerm)
				replDone := make(chan error, 1)
				go func() {
					_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kTarget, Value: []byte("replacement")})
					replDone <- err
				}()
				require.Eventually(t, func() bool {
					return sh.DurableLSN() >= 2
				}, 2*time.Second, time.Millisecond)
				sh.SetCommittedLSN(2)
				require.NoError(t, <-replDone)

				_, got, err := sh.Table().Get(ctx, kTarget, nil)
				require.NoError(t, err)
				require.Equal(t, []byte("replacement"), got)
			})
		}
	})
}

func TestKVShardFinishRejectsTermMismatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	k1 := kvTestKey(t, kvstore.KindValue, "term-guard", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "term-guard", "k2")

	t.Run("direct_finish_after_term_advance_without_fence_or_stagegen_bump", func(t *testing.T) {
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8410)), NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
			c.CommitTracking = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)

		curTbl := sh.Table()
		log := &kvShardLog{shard: sh}
		log.table.Store(curTbl)
		staged, err := log.Stage(kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k1,
			Meta:  kvstore.Meta{Version: 1, ValueLen: 2},
			Value: []byte("v1"),
		}))
		require.NoError(t, err)
		require.Equal(t, uint64(1), staged.Record.Term)

		// Advance term via SetTerm WITHOUT fencing, changing stageGen, or swapping
		// the Table so only the term guard in Finish catches the stale write.
		genBefore := sh.rt.StageGen()
		sh.SetTerm(2)
		require.Equal(t, genBefore, sh.rt.StageGen())
		require.False(t, sh.IsFenced())
		sh.SetCommittedLSN(staged.LSN)

		err = log.Finish(ctx, staged)
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, engine.ErrFenced)
	})

	t.Run("commit_wait_wakes_and_rejects_after_term_advance", func(t *testing.T) {
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8411)), NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
			c.CommitTracking = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)

		curTbl := sh.Table()
		log := &kvShardLog{shard: sh}
		log.table.Store(curTbl)
		staged, err := log.Stage(kvengine.AppendMutation(nil, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k2,
			Meta:  kvstore.Meta{Version: 1, ValueLen: 2},
			Value: []byte("v2"),
		}))
		require.NoError(t, err)
		require.Equal(t, uint64(1), staged.Record.Term)

		finishDone := make(chan error, 1)
		go func() {
			finishDone <- log.Finish(ctx, staged)
		}()

		// Wait until WAL is durable and Finish is waiting in waitCommittedFor.
		require.Eventually(t, func() bool {
			return sh.DurableLSN() >= staged.LSN
		}, 2*time.Second, time.Millisecond)
		select {
		case err := <-finishDone:
			t.Fatalf("Finish returned before commit/term change: %v", err)
		case <-time.After(10 * time.Millisecond):
		}

		// Advance term without fencing or bumping stageGen, then advance commit
		// to wake waitCommittedFor: stale term check must reject Finish.
		sh.SetTerm(2)
		sh.SetCommittedLSN(staged.LSN)

		err = <-finishDone
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, engine.ErrFenced)
	})
}

func TestKVShardStageGenDetectsResetTruncateAndInstall(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	kAnchor := kvTestKey(t, kvstore.KindValue, "gen-guard", "anchor")
	kStale := kvTestKey(t, kvstore.KindValue, "gen-guard", "stale")

	cases := []struct {
		name string
		op   func(t *testing.T, sh *KVShard, anchorTerm, anchorLSN, anchorHash uint64)
	}{
		{
			name: "AppendShardReset",
			op: func(t *testing.T, sh *KVShard, anchorTerm, anchorLSN, anchorHash uint64) {
				require.NoError(t, sh.AppendShardReset(anchorTerm, anchorLSN, anchorHash))
			},
		},
		{
			name: "TruncateWAL",
			op: func(t *testing.T, sh *KVShard, anchorTerm, anchorLSN, anchorHash uint64) {
				_, _, _, err := sh.Fence()
				require.NoError(t, err)
				require.NoError(t, sh.TruncateWAL(anchorTerm, anchorLSN, anchorHash))
				require.NoError(t, sh.RebuildFromWAL(anchorLSN))
				sh.Unfence(anchorTerm)
			},
		},
		{
			name: "TruncateUnappliedSuffix",
			op: func(t *testing.T, sh *KVShard, anchorTerm, anchorLSN, anchorHash uint64) {
				_, _, _, err := sh.Fence()
				require.NoError(t, err)
				require.NoError(t, sh.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash))
				sh.Unfence(anchorTerm)
			},
		},
		{
			name: "SnapshotInstall",
			op: func(t *testing.T, sh *KVShard, anchorTerm, anchorLSN, anchorHash uint64) {
				_, _, _, err := sh.Fence()
				require.NoError(t, err)
				require.NoError(t, sh.FlushForSnapshot(ctx, anchorLSN, 0))
				pinID, pinned, files, unpin, err := sh.PinSnapshotWithHandle(anchorLSN)
				require.NoError(t, err)
				require.Equal(t, anchorLSN, pinned)
				defer unpin()

				require.NoError(t, sh.WipeForInstall())
				buf := make([]byte, 4096)
				for _, f := range files {
					for off := int64(0); off < f.Size; {
						n, rErr := sh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
						if rErr != nil && !errors.Is(rErr, io.EOF) {
							require.NoError(t, rErr)
						}
						if n > 0 {
							require.NoError(t, sh.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
							off += int64(n)
						}
						if errors.Is(rErr, io.EOF) {
							break
						}
					}
					require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
				}
				require.NoError(t, sh.ResetFromSnapshot(anchorTerm, anchorLSN, anchorHash))
				sh.Unfence(anchorTerm)
			},
		},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8420+uint64(idx))), NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
				c.CommitTracking = true
			})
			defer func() {
				_ = sh.Close()
				_ = coord.Close()
			}()

			// Commit LSN 1 at term 1 as anchor.
			_, err := sh.AppendTermBarrier(1)
			require.NoError(t, err)
			done1 := make(chan error, 1)
			go func() {
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kAnchor, Value: []byte("anchor")})
				done1 <- err
			}()
			require.Eventually(t, func() bool {
				return sh.DurableLSN() >= 2
			}, 2*time.Second, time.Millisecond)
			sh.SetCommittedLSN(2)
			require.NoError(t, <-done1)

			anchorTerm, anchorLSN, _, anchorHash := sh.WALState()
			require.Equal(t, uint64(1), anchorTerm)
			require.Equal(t, uint64(2), anchorLSN)

			curTbl := sh.Table()
			log := &kvShardLog{shard: sh}
			log.table.Store(curTbl)
			staged, err := log.Stage(kvengine.AppendMutation(nil, kvengine.Mutation{
				Op:    kvengine.OpPut,
				Key:   kStale,
				Meta:  kvstore.Meta{Version: 1, ValueLen: 5},
				Value: []byte("stale"),
			}))
			require.NoError(t, err)
			genBefore := sh.rt.StageGen()

			// Run the lifecycle mutation keeping the SAME term and leaving the
			// shard unfenced, then advance committedLSN past staged.LSN.
			tc.op(t, sh, anchorTerm, anchorLSN, anchorHash)
			require.Greater(t, sh.rt.StageGen(), genBefore)
			require.Equal(t, anchorTerm, sh.Term())
			require.False(t, sh.IsFenced())

			// Even if committedLSN advances to cover staged.LSN (e.g. LSN reuse),
			// Finish must reject the pre-bump Staged handle.
			sh.SetCommittedLSN(staged.LSN)
			err = log.Finish(ctx, staged)
			require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, err, engine.ErrFenced)
		})
	}
}

func TestKVShardFinishWithReplicationHookAcrossTruncate(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	kAnchor := kvTestKey(t, kvstore.KindValue, "hook-trunc", "anchor")
	kTarget := kvTestKey(t, kvstore.KindValue, "hook-trunc", "target")

	for _, commitTracking := range []bool{false, true} {
		modeName := "commit_on_finish"
		if commitTracking {
			modeName = "commit_tracking"
		}
		t.Run(modeName, func(t *testing.T) {
			sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8430)), NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
				c.CommitTracking = commitTracking
			})
			defer func() {
				_ = sh.Close()
				_ = coord.Close()
			}()

			// Commit LSN 1 as durable anchor before installing the blocking hook.
			if commitTracking {
				done1 := make(chan error, 1)
				go func() {
					_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kAnchor, Value: []byte("anchor")})
					done1 <- err
				}()
				require.Eventually(t, func() bool {
					return sh.DurableLSN() >= 1
				}, 2*time.Second, time.Millisecond)
				sh.SetCommittedLSN(1)
				require.NoError(t, <-done1)
			} else {
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kAnchor, Value: []byte("anchor")})
				require.NoError(t, err)
			}

			anchorTerm, anchorLSN, _, anchorHash := sh.WALState()
			require.Equal(t, uint64(1), anchorLSN)

			hookEntered := make(chan uint64, 1)
			hookRelease := make(chan struct{})
			var blockFirst atomic.Bool
			blockFirst.Store(true)
			sh.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
				if blockFirst.CompareAndSwap(true, false) {
					hookEntered <- rec.LSN
					<-hookRelease
				}
				return nil
			}))

			// Start writer 1: stages LSN 2 and pauses inside ReplicationHook.OnMutation.
			staleDone := make(chan error, 1)
			go func() {
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kTarget, Value: []byte("stale-hook-write")})
				staleDone <- err
			}()

			stagedLSN := <-hookEntered
			require.Equal(t, uint64(2), stagedLSN)

			// While writer 1 is paused in the hook, fence, truncate back to LSN 1,
			// unfence at the SAME term, and commit a replacement write at reused LSN 2.
			_, _, _, err := sh.Fence()
			require.NoError(t, err)
			require.NoError(t, sh.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash))
			sh.Unfence(anchorTerm)

			replDone := make(chan error, 1)
			go func() {
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kTarget, Value: []byte("replacement-after-truncate")})
				replDone <- err
			}()
			if commitTracking {
				require.Eventually(t, func() bool {
					return sh.DurableLSN() >= 2
				}, 2*time.Second, time.Millisecond)
				sh.SetCommittedLSN(2)
			}
			require.NoError(t, <-replDone)

			// Release writer 1's hook returning nil: post-hook stale check in Finish
			// must reject writer 1 instead of acknowledging or committing stale state.
			close(hookRelease)
			staleErr := <-staleDone
			require.ErrorIs(t, staleErr, engine.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, staleErr, engine.ErrFenced)

			_, got, err := sh.Table().Get(ctx, kTarget, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("replacement-after-truncate"), got)
		})
	}
}

func TestKVShardOverlayFullCommitDeadlockBreaksAndDrains(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k3")
		k4 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k4")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for _, k := range []kvstore.Key{k1, k2, k3, k4} {
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("d"), 1500)})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 4)

		var pressureHits atomic.Int64
		hf := newKVBackendHarness(t, kind, 8391)
		f, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(8390)), hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 6 << 10
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer func() {
			_ = f.Close()
			_ = fCoord.Close()
		}()
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)

		// Fill follower overlay to 100% with UNCOMMITTED records (leaderCommittedLSN = 0).
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 0))
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[1:2], 0))
		durableBefore := f.DurableLSN()
		require.Equal(t, recs[1].LSN, durableBefore)
		require.Zero(t, f.CommittedLSN(), "precondition: overlay filled while uncommitted")
		require.Zero(t, fCoord.WAL().CommittedLSN(f.ShardID()))

		// a rejected batch never reaches the WAL prefix check, so the shard cannot
		// know that its local prefix matches the leader.  the commit watermark
		// stays put and the follower sends its verified commit in a second call.
		pressureBefore := pressureHits.Load()
		err = f.ApplyReplicatedWithCommit(recs[2:3], recs[2].LSN)
		require.ErrorIs(t, err, kvstore.ErrOverlayFull)
		require.Equal(t, durableBefore, f.DurableLSN(), "rejected batch must not append to WAL")
		require.Zero(t, f.CommittedLSN(), "rejected batch must not advance CommittedLSN")
		require.Zero(t, fCoord.WAL().CommittedLSN(f.ShardID()), "rejected batch must not record a commit")
		require.Greater(t, pressureHits.Load(), pressureBefore, "OnOverlayPressure must fire to wake commit-persist loop")

		// the verified commit-only call advances the durable prefix and the
		// applier drains the overlay.
		require.NoError(t, f.ApplyReplicatedWithCommit(nil, durableBefore))
		require.Equal(t, durableBefore, f.CommittedLSN())
		require.NoError(t, fCoord.WAL().PersistCommittedAll())
		f.NotifyPersistedCommit()
		require.Eventually(t, func() bool {
			return f.Table().OverlayBytes() == 0 && f.EngineAppliedLSN() >= durableBefore
		}, 3*time.Second, 2*time.Millisecond, "applier must drain committed overlay prefix")

		// Retry the previously rejected batch: must now succeed cleanly.
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], recs[3].LSN))
		require.Equal(t, recs[3].LSN, f.DurableLSN())
		require.Equal(t, recs[3].LSN, f.CommittedLSN())

		_, val, err := f.Table().Get(ctx, k4, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("d"), 1500), val)
	})
}

// appliedLSNHookEngine intercepts Engine.AppliedLSN once after Apply so tests
// can deterministically pause right before applyPersistedWithGen acquires
// applyStateMu to publish appliedLSN and release applyInFlight.
type appliedLSNHookEngine struct {
	kvengine.Engine
	backend *appliedLSNHookBackend
}

func (e *appliedLSNHookEngine) AppliedLSN() uint64 {
	e.backend.mu.Lock()
	fn := e.backend.onAppliedLSN
	e.backend.onAppliedLSN = nil
	e.backend.mu.Unlock()
	if fn != nil {
		fn()
	}
	return e.Engine.AppliedLSN()
}

type appliedLSNHookBackend struct {
	KVSnapshotEngine
	mu           sync.Mutex
	onAppliedLSN func()
}

func (b *appliedLSNHookBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return &appliedLSNHookEngine{
		Engine:  eng,
		backend: b,
	}, nil
}

func TestKVShardApplyPersistedDoesNotClobberResetAppliedLSN(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		t.Run("wipe_for_install_keeps_applied_lsn_zero", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVBackendHarness(t, kind, 9101)
			hookBackend := &appliedLSNHookBackend{KVSnapshotEngine: h.newBackend(t)}
			sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9102)), hookBackend, func(c *KVShardConfig) {
				c.DeferEngineApply = true
			})
			defer func() {
				_ = sh.Close()
				_ = coord.Close()
			}()

			for i := 1; i <= 3; i++ {
				k := kvTestKey(t, kvstore.KindValue, "ns", fmt.Sprintf("k-%d", i))
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte(fmt.Sprintf("v-%d", i))})
				require.NoError(t, err)
			}
			require.NoError(t, coord.WAL().PersistCommittedAll())
			require.Equal(t, uint64(0), sh.AppliedLSN())

			// Pause right after eng.Apply (inside eng.AppliedLSN) and again right
			// after applyStateMu.Unlock so we deterministically verify both that
			// WipeForInstall blocks until advanceAppliedLSN completes and that
			// releasing ApplyPersisted afterwards cannot clobber the wiped LSN.
			postApplyEntered := make(chan struct{})
			postApplyRelease := make(chan struct{})
			hookBackend.mu.Lock()
			hookBackend.onAppliedLSN = func() {
				close(postApplyEntered)
				<-postApplyRelease
			}
			hookBackend.mu.Unlock()

			afterUnlockEntered := make(chan struct{})
			afterUnlockRelease := make(chan struct{})
			var afterOnce sync.Once
			afterHook := func() {
				afterOnce.Do(func() {
					close(afterUnlockEntered)
					<-afterUnlockRelease
				})
			}
			sh.afterApplyHook.Store(&afterHook)

			applyDone := make(chan error, 1)
			go func() {
				applyDone <- sh.ApplyPersisted(3)
			}()
			<-postApplyEntered

			wipeDone := make(chan error, 1)
			go func() {
				wipeDone <- sh.WipeForInstall()
			}()

			// WipeForInstall must wait while applyInFlight > 0 (before advanceAppliedLSN runs).
			select {
			case err := <-wipeDone:
				t.Fatalf("WipeForInstall returned early before apply released applyInFlight (err=%v)", err)
			case <-time.After(50 * time.Millisecond):
			}

			// Allow applyPersistedWithGen to publish appliedLSN under applyStateMu,
			// decrement applyInFlight, and pause immediately after Unlock.
			close(postApplyRelease)
			<-afterUnlockEntered
			sh.afterApplyHook.Store(nil)

			// WipeForInstall now completes and resets AppliedLSN to 0 while the old
			// apply worker has not yet returned from applyPersistedWithGen.
			select {
			case err := <-wipeDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("WipeForInstall timed out waiting for drained apply")
			}
			require.Equal(t, uint64(0), sh.AppliedLSN())

			// Resuming the old apply worker must NOT clobber AppliedLSN back to 3.
			close(afterUnlockRelease)
			require.NoError(t, <-applyDone)
			require.Equal(t, uint64(0), sh.AppliedLSN())
		})

		t.Run("reset_from_snapshot_at_lower_lsn_not_clobbered", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVBackendHarness(t, kind, 9103)
			sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9104)), h.newBackend(t), func(c *KVShardConfig) {
				c.DeferEngineApply = true
			})
			defer func() {
				_ = sh.Close()
				_ = coord.Close()
			}()

			for i := 1; i <= 3; i++ {
				k := kvTestKey(t, kvstore.KindValue, "ns", fmt.Sprintf("pre-%d", i))
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("pre-reset")})
				require.NoError(t, err)
			}
			require.NoError(t, coord.WAL().PersistCommittedAll())

			// Build a snapshot at a lower LSN (1 < 3) from a fresh primary shard.
			srcH := newKVBackendHarness(t, kind, 9105)
			srcSh, srcCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9106)), srcH.newBackend(t), nil)
			defer func() {
				_ = srcSh.Close()
				_ = srcCoord.Close()
			}()
			kSnap := kvTestKey(t, kvstore.KindValue, "ns", "snap-only")
			_, err := srcSh.Table().Set(ctx, kvstore.SetReq{Key: kSnap, Value: []byte("snap-v1")})
			require.NoError(t, err)
			require.NoError(t, srcSh.FlushForSnapshot(ctx, 1, 0))
			pinID, pinnedLSN, files, unpin, err := srcSh.PinSnapshotWithHandle(1)
			require.NoError(t, err)
			require.Equal(t, uint64(1), pinnedLSN)

			afterUnlockEntered := make(chan struct{})
			afterUnlockRelease := make(chan struct{})
			var afterOnce sync.Once
			afterHook := func() {
				afterOnce.Do(func() {
					close(afterUnlockEntered)
					<-afterUnlockRelease
				})
			}
			sh.afterApplyHook.Store(&afterHook)

			applyDone := make(chan error, 1)
			go func() {
				applyDone <- sh.ApplyPersisted(3)
			}()
			<-afterUnlockEntered
			sh.afterApplyHook.Store(nil)

			// Complete WipeForInstall + ResetFromSnapshot at lower LSN 1 while the
			// old worker is paused immediately after applyStateMu.Unlock.
			require.NoError(t, sh.WipeForInstall())
			buf := make([]byte, 4096)
			for _, f := range files {
				if f.Size == 0 {
					require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
					continue
				}
				for off := int64(0); off < f.Size; {
					n, rErr := srcSh.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
					if rErr != nil && !errors.Is(rErr, io.EOF) {
						t.Fatalf("ReadSnapshotChunkForPin: %v", rErr)
					}
					if n > 0 {
						require.NoError(t, sh.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
						off += int64(n)
					}
					if errors.Is(rErr, io.EOF) {
						break
					}
				}
				require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
			}
			unpin()

			_, _, _, snapHash := srcSh.WALState()
			require.NoError(t, sh.ResetFromSnapshot(2, pinnedLSN, snapHash))
			require.Equal(t, uint64(1), sh.AppliedLSN())

			// Resume old worker: AppliedLSN must remain at snapshot LSN 1, never 3.
			close(afterUnlockRelease)
			require.NoError(t, <-applyDone)
			require.Equal(t, uint64(1), sh.AppliedLSN())
			require.Equal(t, uint64(1), sh.EngineAppliedLSN())

			sh.Unfence(2)
			_, got, err := sh.Table().Get(ctx, kSnap, nil)
			require.NoError(t, err)
			require.Equal(t, []byte("snap-v1"), got)
		})
	})
}

type transientOpenErrBackend struct {
	KVSnapshotEngine
	failRemaining atomic.Int64
	openErr       error
	openCalls     atomic.Int64
	wipeCalls     atomic.Int64
}

func (b *transientOpenErrBackend) Open() (kvengine.Engine, error) {
	b.openCalls.Add(1)
	if b.failRemaining.Add(-1) >= 0 {
		return nil, b.openErr
	}
	return b.KVSnapshotEngine.Open()
}

func (b *transientOpenErrBackend) WipeLocal() error {
	b.wipeCalls.Add(1)
	return b.KVSnapshotEngine.WipeLocal()
}

func TestKVShardTransientOpenErrorPreservesSurvivingPebbleData(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	kSurvivor := kvTestKey(t, kvstore.KindValue, "ns", "survivor")

	t.Run("empty_wal_after_wal_loss_quarantines_on_clean_reopen", func(t *testing.T) {
		pfs := vfs.NewCrashableMem()
		dir := "pebble-wal-loss-transient"

		// Write and flush a durable key to Pebble alongside an initial WAL.
		base1, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		sh1, coord1 := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9201)), base1, nil)
		_, err = sh1.Table().Set(ctx, kvstore.SetReq{Key: kSurvivor, Value: []byte("important")})
		require.NoError(t, err)
		require.NoError(t, sh1.ReclaimWAL())
		require.NoError(t, sh1.Close())
		require.NoError(t, coord1.Close())

		// Reopen with a brand-new empty WAL (simulating WAL loss) and one
		// injected transient Open error. OpenKVShard must fail without wiping
		// Pebble so the surviving data is preserved.
		emptyWAL, err := wal.Open(sim.NewSimFS(sim.NewRand(9202)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		emptyCoord := wal.NewNodeWALCoordinator(emptyWAL, clk)
		defer func() { _ = emptyCoord.Close() }()

		base2, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		transientErr := errors.New("transient pebble open EIO")
		faulty := &transientOpenErrBackend{
			KVSnapshotEngine: base2,
			openErr:          transientErr,
		}
		faulty.failRemaining.Store(1)

		_, openErr := OpenKVShard(KVShardConfig{
			ShardID:  kvTestShard,
			Clock:    clk,
			WALCoord: emptyCoord,
			Backend:  faulty,
		})
		require.ErrorIs(t, openErr, transientErr)
		require.Equal(t, int64(1), faulty.openCalls.Load())
		require.Equal(t, int64(0), faulty.wipeCalls.Load())

		names, listErr := pfs.List(dir)
		require.NoError(t, listErr)
		require.NotEmpty(t, names, "surviving Pebble DB must not be wiped on transient Open error")

		// Clean reopen against the same empty WAL must detect Pebble ahead of
		// the WAL, quarantine the surviving DB, and latch NeedsCatchup=true.
		base3, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		sh3, err := OpenKVShard(KVShardConfig{
			ShardID:  kvTestShard,
			Clock:    clk,
			WALCoord: emptyCoord,
			Backend:  base3,
		})
		require.NoError(t, err)
		defer func() { _ = sh3.Close() }()

		require.True(t, sh3.NeedsCatchup())
		require.True(t, sh3.IsFenced())

		quarRoot := dir + ".quarantine"
		quarEntries, qErr := pfs.List(quarRoot)
		require.NoError(t, qErr)
		require.Len(t, quarEntries, 1)

		// verify the quarantined Pebble DB still contains the surviving key.
		qEng, qOpenErr := kvpebble.Open(kvpebble.Options{
			Dir:           pfs.PathJoin(quarRoot, quarEntries[0]),
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, qOpenErr)
		defer func() { _ = qEng.Close() }()
		require.Equal(t, uint64(1), qEng.AppliedLSN())
		_, pinned, found, gErr := qEng.Get(kSurvivor)
		require.NoError(t, gErr)
		require.True(t, found)
		defer pinned.Release()
		require.Equal(t, []byte("important"), pinned.Bytes)
	})

	t.Run("no_wal_mode_preserves_data_across_transient_open_error", func(t *testing.T) {
		pfs := vfs.NewCrashableMem()
		dir := "pebble-no-wal-transient"

		base1, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		sh1, err := OpenKVShard(KVShardConfig{
			ShardID: kvTestShard,
			Clock:   clk,
			Backend: base1,
		})
		require.NoError(t, err)
		_, err = sh1.Table().Set(ctx, kvstore.SetReq{Key: kSurvivor, Value: []byte("no-wal-preserved")})
		require.NoError(t, err)
		require.NoError(t, sh1.FlushForSnapshot(ctx, 1, 0))
		require.NoError(t, sh1.Close())

		// Inject one transient Open error in no-WAL mode: must fail without wiping.
		base2, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		transientErr := errors.New("transient no-wal pebble open EIO")
		faulty := &transientOpenErrBackend{
			KVSnapshotEngine: base2,
			openErr:          transientErr,
		}
		faulty.failRemaining.Store(1)

		_, openErr := OpenKVShard(KVShardConfig{
			ShardID: kvTestShard,
			Clock:   clk,
			Backend: faulty,
		})
		require.ErrorIs(t, openErr, transientErr)
		require.Equal(t, int64(1), faulty.openCalls.Load())
		require.Equal(t, int64(0), faulty.wipeCalls.Load())

		// Clean reopen in no-WAL mode must recover the preserved data intact.
		base3, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:           dir,
			FS:            pfs,
			MemTableBytes: 256 << 10,
		})
		require.NoError(t, err)
		sh3, err := OpenKVShard(KVShardConfig{
			ShardID: kvTestShard,
			Clock:   clk,
			Backend: base3,
		})
		require.NoError(t, err)
		defer func() { _ = sh3.Close() }()

		require.False(t, sh3.NeedsCatchup())
		_, got, err := sh3.Table().Get(ctx, kSurvivor, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("no-wal-preserved"), got)
	})
}

func TestKVShardApplyReplicatedWithTruncateRespectsOverlayBudgetBeforeWAL(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		keys := make([]kvstore.Key, 7)
		for i := range keys {
			keys[i] = kvTestKey(t, kvstore.KindValue, "trunc_bp", fmt.Sprintf("k%d", i+1))
		}
		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for i, k := range keys {
				val := bytes.Repeat([]byte{byte('a' + i)}, 1500)
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 7)

		probeEng := kvengine.NewMemEngine()
		probeTbl, err := kvengine.NewTable(kvengine.TableOptions{Engine: probeEng, Log: &kvShardLog{}, Clock: clk})
		require.NoError(t, err)
		oneCost, err := probeTbl.ReplicatedBatchOverlayCost([][]byte{recs[0].Payload})
		require.NoError(t, err)
		require.Positive(t, oneCost)
		require.NoError(t, probeEng.Close())

		// Budget contains 6 records: 5 pre-filled + room for 1 more, NOT 2 more.
		var pressureHits atomic.Int64
		hf := newKVBackendHarness(t, kind, 9301)
		f, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9300)), hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 6 * oneCost
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer func() {
			_ = f.Close()
			_ = fCoord.Close()
		}()
		_, err = f.AppendTermBarrier(1)
		require.NoError(t, err)

		// Pre-fill overlay with records 1..5 (committed at LSN 5, not yet applied).
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:5], recs[4].LSN))
		require.Equal(t, recs[4].LSN, f.DurableLSN())
		require.Equal(t, 5*oneCost, f.Table().OverlayBytes())

		// Batch with RecShardTruncate(5) + RecKVOp(6) + RecKVOp(7) exceeds remaining
		// budget and must return ErrOverlayFull BEFORE writing anything to the WAL.
		rec6 := recs[5]
		rec7 := recs[6]
		truncBatch := []wal.Record{
			{
				ShardID:    kvTestShard,
				Term:       recs[4].Term,
				LSN:        recs[4].LSN,
				PrefixHash: recs[4].PrefixHash,
				Type:       wal.RecShardTruncate,
			},
			rec6,
			rec7,
		}
		err = f.ApplyReplicatedWithCommit(truncBatch, rec7.LSN)
		require.ErrorIs(t, err, kvstore.ErrOverlayFull)
		require.Positive(t, pressureHits.Load())
		require.Equal(t, recs[4].LSN, f.DurableLSN(), "rejected truncate batch must not append LSN 6/7 to WAL")
		require.NoError(t, f.UnhealthyError(), "overlay rejection before WAL write must keep shard healthy")

		var walLSNs []uint64
		var sawTrunc bool
		require.NoError(t, fCoord.WAL().ReplayShardRange(kvTestShard, 1, 0, func(r wal.Record) error {
			if r.Type == wal.RecShardTruncate {
				sawTrunc = true
			}
			walLSNs = append(walLSNs, r.LSN)
			return nil
		}))
		require.False(t, sawTrunc, "rejected batch must not persist RecShardTruncate in WAL")
		require.NotContains(t, walLSNs, rec6.LSN)
		require.NotContains(t, walLSNs, rec7.LSN)

		// Drain committed records 1..5 to free overlay headroom, then retry.
		require.NoError(t, fCoord.WAL().PersistCommittedAll())
		require.NoError(t, f.ApplyPersisted(recs[4].LSN))
		require.Zero(t, f.Table().OverlayBytes())

		require.NoError(t, f.ApplyReplicatedWithCommit(truncBatch, rec7.LSN))
		require.Equal(t, rec7.LSN, f.DurableLSN())
		_, got6, err := f.Table().Get(ctx, keys[5], nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{'f'}, 1500), got6)
		_, got7, err := f.Table().Get(ctx, keys[6], nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{'g'}, 1500), got7)

		// Also verify corrupt RecKVOp payloads are rejected BEFORE WAL append even
		// when DeferEngineApply is false.
		hs := newKVBackendHarness(t, kind, 9303)
		standalone, sCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9302)), hs.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = false
		})
		defer func() {
			_ = standalone.Close()
			_ = sCoord.Close()
		}()
		_, err = standalone.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, standalone.ApplyReplicatedWithCommit(recs[:1], recs[0].LSN))
		beforeBad := standalone.DurableLSN()
		badRec := recs[1]
		badRec.Payload = []byte{0xff, 0x01, 0x02}
		err = standalone.ApplyReplicatedWithCommit([]wal.Record{badRec}, badRec.LSN)
		require.ErrorIs(t, err, kvengine.ErrBadPayload)
		require.Equal(t, beforeBad, standalone.DurableLSN(), "corrupt payload must not be appended to WAL")
	})
}

func TestKVShardGlobalLSNMultiShardReclaimReopenPreservesData(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	const (
		shard1ID uint32 = 1
		shard2ID uint32 = 2
	)

	t.Run("multi_shard_reclaim_recovers_cleanly", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9310))
		pfs1 := vfs.NewCrashableMem()
		dir1 := "pebble-global-sh1"
		pfs2 := vfs.NewCrashableMem()
		dir2 := "pebble-global-sh2"

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		b1, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir1, FS: pfs1, MemTableBytes: 256 << 10})
		require.NoError(t, err)
		sh1, err := OpenKVShard(KVShardConfig{ShardID: shard1ID, Clock: clk, WALCoord: coord, Backend: b1})
		require.NoError(t, err)

		b2, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir2, FS: pfs2, MemTableBytes: 256 << 10})
		require.NoError(t, err)
		sh2, err := OpenKVShard(KVShardConfig{ShardID: shard2ID, Clock: clk, WALCoord: coord, Backend: b2})
		require.NoError(t, err)

		// Shard 1 writes global LSNs 1..10, flushes Pebble, and checkpoints at 11.
		for i := 1; i <= 10; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s1", fmt.Sprintf("k-%d", i))
			_, err := sh1.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte(fmt.Sprintf("v1-%d", i))})
			require.NoError(t, err)
		}
		require.Equal(t, uint64(10), sh1.DurableLSN())
		require.NoError(t, sh1.ReclaimWAL())

		// Shard 2 writes global LSNs 11..100, flushes, and reclaims older segments so
		// global OldestRetainedLSN advances past shard 1's markerLSN+1 (11).
		for i := 11; i <= 100; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s2", fmt.Sprintf("k-%d", i))
			_, err := sh2.Table().Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("x"), 128)})
			require.NoError(t, err)
		}
		require.Equal(t, uint64(100), sh2.DurableLSN())
		require.NoError(t, sh2.ReclaimWAL())
		require.NoError(t, w.SealActiveSegment())
		reclaimed, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Positive(t, reclaimed)
		require.Equal(t, uint64(11), w.Checkpoint(shard1ID))
		require.GreaterOrEqual(t, w.OldestRetainedLSN(), uint64(101))

		// Shard 1 writes LSN 101+ (not flushed to Pebble) so reopen must replay
		// from WAL while global OldestRetainedLSN > wantFrom (11).
		kPost := kvTestKey(t, kvstore.KindValue, "s1", "post-reclaim")
		_, err = sh1.Table().Set(ctx, kvstore.SetReq{Key: kPost, Value: []byte("v-post")})
		require.NoError(t, err)
		require.GreaterOrEqual(t, sh1.DurableLSN(), uint64(101))

		require.NoError(t, sh1.Close())
		require.NoError(t, sh2.Close())
		require.NoError(t, coord.Close())

		// Reopen WAL + shard 1: must recover cleanly without wiping Pebble.
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = coord2.Close() }()

		b1Reopen, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir1, FS: pfs1, MemTableBytes: 256 << 10})
		require.NoError(t, err)
		sh1Reopen, err := OpenKVShard(KVShardConfig{ShardID: shard1ID, Clock: clk, WALCoord: coord2, Backend: b1Reopen})
		require.NoError(t, err)
		defer func() { _ = sh1Reopen.Close() }()

		require.False(t, sh1Reopen.NeedsCatchup(), "legitimate multi-shard reclamation must not trigger catchup")
		for i := 1; i <= 10; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s1", fmt.Sprintf("k-%d", i))
			_, got, err := sh1Reopen.Table().Get(ctx, k, nil)
			require.NoError(t, err)
			require.Equal(t, []byte(fmt.Sprintf("v1-%d", i)), got)
		}
		_, gotPost, err := sh1Reopen.Table().Get(ctx, kPost, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v-post"), gotPost)
	})

	t.Run("genuine_missing_prefix_without_checkpoint_still_refuses", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9311))
		pfs := vfs.NewCrashableMem()
		dir := "pebble-global-missing"

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		b, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir, FS: pfs, MemTableBytes: 256 << 10})
		require.NoError(t, err)
		sh, err := OpenKVShard(KVShardConfig{ShardID: shard1ID, Clock: clk, WALCoord: coord, Backend: b})
		require.NoError(t, err)

		for i := 1; i <= 50; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s1", fmt.Sprintf("gap-%d", i))
			_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("y"), 128)})
			require.NoError(t, err)
		}
		require.NoError(t, sh.Close())
		require.NoError(t, coord.Close())

		// Delete the oldest WAL segment externally while wal.ckpt has no checkpoint
		// for shard 1, creating a genuine missing WAL prefix.
		files, err := walFS.List()
		require.NoError(t, err)
		var segs []string
		for _, name := range files {
			if strings.HasPrefix(name, "wal-") && strings.HasSuffix(name, ".seg") {
				segs = append(segs, name)
			}
		}
		slices.Sort(segs)
		require.GreaterOrEqual(t, len(segs), 2)
		require.NoError(t, walFS.Remove(segs[0]))

		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = coord2.Close() }()
		require.Equal(t, uint64(0), w2.Checkpoint(shard1ID))
		require.Greater(t, w2.OldestRetainedLSN(), uint64(1))

		b2, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir, FS: pfs, MemTableBytes: 256 << 10})
		require.NoError(t, err)
		sh2, err := OpenKVShard(KVShardConfig{ShardID: shard1ID, Clock: clk, WALCoord: coord2, Backend: b2})
		require.NoError(t, err)
		defer func() { _ = sh2.Close() }()

		require.True(t, sh2.NeedsCatchup(), "genuine missing prefix in global-LSN mode must refuse and require catchup")
		require.True(t, sh2.IsFenced())
	})
}

func TestKVShardFlushForSnapshotRefusesUncommittedLSN(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "flush_guard", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "flush_guard", "k2")

		recs := kvPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
		})
		require.Len(t, recs, 2)

		h := newKVBackendHarness(t, kind, 9321)
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9320)), h.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()
		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)

		// Replicate LSN 1 and LSN 2, but only commit up to LSN 1.
		require.NoError(t, sh.ApplyReplicatedWithCommit(recs, recs[0].LSN))
		require.Equal(t, recs[1].LSN, sh.DurableLSN())
		require.Equal(t, recs[0].LSN, sh.CommittedLSN())

		// FlushForSnapshot at uncommitted durableLSN must refuse without persisting
		// wal.ckpt or applying LSN 2 to the backing engine.
		err = sh.FlushForSnapshot(ctx, recs[1].LSN, 0)
		require.ErrorIs(t, err, ErrCatchupAborted)
		require.Equal(t, recs[0].LSN, sh.CommittedLSN())
		require.Less(t, coord.WAL().PersistedCommittedLSN(kvTestShard), recs[1].LSN)
		require.Less(t, sh.EngineAppliedLSN(), recs[1].LSN)

		// Flushing at the committed LSN succeeds and applies only LSN 1.
		require.NoError(t, sh.FlushForSnapshot(ctx, recs[0].LSN, 0))
		require.Equal(t, recs[0].LSN, sh.EngineAppliedLSN())
		require.Equal(t, recs[0].LSN, coord.WAL().PersistedCommittedLSN(kvTestShard))

		// Once LSN 2 commits, FlushForSnapshot(LSN 2) succeeds cleanly.
		sh.SetCommittedLSN(recs[1].LSN)
		require.NoError(t, sh.FlushForSnapshot(ctx, recs[1].LSN, 0))
		require.Equal(t, recs[1].LSN, sh.EngineAppliedLSN())
		require.Equal(t, recs[1].LSN, coord.WAL().PersistedCommittedLSN(kvTestShard))
	})
}

type quarantineStatErrFS struct {
	vfs.FS
	quarRoot  string
	statErr   error
	statCalls atomic.Int64
}

func (f *quarantineStatErrFS) Stat(name string) (vfs.FileInfo, error) {
	if strings.HasPrefix(name, f.quarRoot+"/") {
		f.statCalls.Add(1)
		return nil, f.statErr
	}
	return f.FS.Stat(name)
}

type fakeSizeFileInfo struct {
	vfs.FileInfo
	size int64
}

func (fi fakeSizeFileInfo) Size() int64 { return fi.size }

type quarantineFakeSizeFS struct {
	vfs.FS
	fakeFileName string
	fakeSize     int64
}

func (f *quarantineFakeSizeFS) Stat(name string) (vfs.FileInfo, error) {
	info, err := f.FS.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() && f.FS.PathBase(name) == f.fakeFileName {
		return fakeSizeFileInfo{FileInfo: info, size: f.fakeSize}, nil
	}
	return info, nil
}

func TestPebbleKVSnapshotterQuarantineErrorNoInfiniteLoopAndTimestampSort(t *testing.T) {
	t.Run("stat_error_returns_immediately_without_infinite_loop", func(t *testing.T) {
		memFS := vfs.NewMem()
		dir := "/data/kv"
		require.NoError(t, memFS.MkdirAll(dir, 0o755))
		f, err := memFS.Create(memFS.PathJoin(dir, "blob"), vfs.WriteCategoryUnspecified)
		require.NoError(t, err)
		_, err = f.Write([]byte("payload"))
		require.NoError(t, err)
		require.NoError(t, f.Close())

		eio := errors.New("injected quarantine stat EIO")
		faultFS := &quarantineStatErrFS{
			FS:       memFS,
			quarRoot: dir + ".quarantine",
			statErr:  eio,
		}
		snap, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir, FS: faultFS})
		require.NoError(t, err)

		err = snap.Quarantine(10, time.Unix(1_700_000_200, 0), slog.LevelError)
		require.ErrorIs(t, err, eio)
		require.Equal(t, int64(1), faultFS.statCalls.Load(), "Stat error must abort collision loop immediately")
	})

	t.Run("collision_suffix_sorts_by_real_timestamp", func(t *testing.T) {
		for _, dir := range []string{"/data/kv", "/data/kv-shard-1"} {
			t.Run(filepath.Base(dir), func(t *testing.T) {
				memFS := vfs.NewMem()
				sizedFS := &quarantineFakeSizeFS{
					FS:           memFS,
					fakeFileName: "blob",
					fakeSize:     sys.QuarantineMaxBytes / 2,
				}
				snap, err := NewPebbleKVSnapshotter(kvpebble.Options{Dir: dir, FS: sizedFS})
				require.NoError(t, err)

				writeBlob := func(targetDir string) {
					require.NoError(t, memFS.MkdirAll(targetDir, 0o755))
					bf, cErr := memFS.Create(memFS.PathJoin(targetDir, "blob"), vfs.WriteCategoryUnspecified)
					require.NoError(t, cErr)
					_, wErr := bf.Write([]byte("x"))
					require.NoError(t, wErr)
					require.NoError(t, bf.Close())
				}

				base := snap.baseName()
				quarRoot := snap.quarantineRoot()
				olderEntry := fmt.Sprintf("%s-10-1700000100", base)
				newerEntry := fmt.Sprintf("%s-10-1700000200", base)
				collidedEntry := fmt.Sprintf("%s-10-1700000200-1", base)

				// Pre-seed one older entry and one newer entry (each half the cap).
				writeBlob(memFS.PathJoin(quarRoot, olderEntry))
				writeBlob(memFS.PathJoin(quarRoot, newerEntry))

				// Quarantine a new DB at the same timestamp as newerEntry -> creates "-1" suffix.
				// Total size is 1.5x cap, so olderEntry must be evicted and collidedEntry kept.
				writeBlob(dir)
				require.NoError(t, snap.Quarantine(10, time.Unix(1_700_000_200, 0), slog.LevelError))

				remaining, err := memFS.List(quarRoot)
				require.NoError(t, err)
				slices.Sort(remaining)
				require.Equal(t, []string{newerEntry, collidedEntry}, remaining,
					"collision-suffixed entry must sort by real timestamp, evicting older entry")
			})
		}
	})
}

func TestPebbleKVSnapshotterTrailingSlashDir(t *testing.T) {
	memFS := vfs.NewMem()
	snap, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           "/data/kv///",
		FS:            memFS,
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)

	require.Equal(t, "/data/kv", snap.opts.Dir)
	require.Equal(t, "/data", snap.parentDir())
	require.Equal(t, "kv", snap.baseName())
	require.Equal(t, "/data/kv.marker/"+installmarker.FileName, snap.markerPath())
	require.Equal(t, "/data/kv.init", snap.initDirPath())
	require.Equal(t, "/data/kv.install", snap.installDirPath())
	require.Equal(t, "/data/kv.quarantine", snap.quarantineRoot())

	// Exercise marker, Open, WipeForInstall, AbortInstall, and Quarantine to verify
	// none of the auxiliary paths land inside /data/kv.
	require.NoError(t, snap.WriteInstallMarker())
	marked, err := snap.HasInstallMarker()
	require.NoError(t, err)
	require.True(t, marked)
	_, err = memFS.Stat("/data/kv.marker/" + installmarker.FileName)
	require.NoError(t, err)
	require.NoError(t, snap.RemoveInstallMarker())

	eng, err := snap.Open()
	require.NoError(t, err)
	require.NoError(t, eng.Close())

	innerNames, err := memFS.List("/data/kv")
	require.NoError(t, err)
	for _, n := range innerNames {
		require.False(t, strings.HasPrefix(n, ".install") || strings.HasPrefix(n, ".init") || strings.HasPrefix(n, ".quarantine") || strings.HasPrefix(n, ".marker"),
			"auxiliary path %q must not be placed inside db dir", n)
	}

	require.NoError(t, snap.Quarantine(1, time.Unix(1_700_000_000, 0), slog.LevelInfo))
	quarEntries, err := memFS.List("/data/kv.quarantine")
	require.NoError(t, err)
	require.Len(t, quarEntries, 1)

	require.NoError(t, snap.WipeForInstall())
	_, err = memFS.Stat("/data/kv.install")
	require.NoError(t, err)
	snap.AbortInstall()

	// Root and dot paths must be rejected.
	for _, badDir := range []string{"", "/", "///", "."} {
		_, badErr := NewPebbleKVSnapshotter(kvpebble.Options{Dir: badDir, FS: memFS})
		require.ErrorIs(t, badErr, statestore.ErrInvalidArg, "dir %q must be rejected", badDir)
	}
}

func TestKVShardAbortSnapshotInstallAfterCommitInstallDoesNotMountUnverifiedDB(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "abort_after_commit", "k1")

		hp := newKVBackendHarness(t, kind, 9331)
		primary, pCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9330)), hp.newBackend(t), nil)
		defer func() {
			_ = primary.Close()
			_ = pCoord.Close()
		}()

		_, err := primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2")})
		require.NoError(t, err)
		require.NoError(t, primary.FlushForSnapshot(ctx, 2, 0))

		pinID, snapLSN, files, unpin, err := primary.PinSnapshotWithHandle(2)
		require.NoError(t, err)
		require.Equal(t, uint64(2), snapLSN)
		defer unpin()

		fWALFS := sim.NewSimFS(sim.NewRand(9332))
		hf := newKVBackendHarness(t, kind, 9333)
		follower, fCoord := openKVTestShard(t, clk, fWALFS, hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})

		require.NoError(t, follower.WipeForInstall())
		buf := make([]byte, 4096)
		for _, f := range files {
			for off := int64(0); off < f.Size; {
				n, rErr := primary.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
				if rErr != nil && !errors.Is(rErr, io.EOF) {
					require.NoError(t, rErr)
				}
				if n > 0 {
					require.NoError(t, follower.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
					off += int64(n)
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
			}
			require.NoError(t, follower.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
		}

		// ResetFromSnapshot runs CommitInstall (swapping .install -> opts.Dir /
		// writing kv.snap), then fails verification because applied LSN 2 != 5.
		err = follower.ResetFromSnapshot(1, 5, 0x111)
		require.Error(t, err)
		require.True(t, follower.NeedsCatchup())

		// AbortSnapshotInstall must wipe the swapped-in unverified DB instead of
		// mounting it into the follower's engine/table.
		follower.AbortSnapshotInstall()
		require.True(t, follower.NeedsCatchup())
		marked, mErr := follower.backend.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)
		require.Equal(t, uint64(0), follower.EngineAppliedLSN(), "aborted install must not mount unverified snapshot LSN")
		_, _, err = follower.Table().Get(ctx, k1, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound, "aborted install must not expose unverified snapshot keys")

		require.NoError(t, follower.Close())
		require.NoError(t, fCoord.Close())

		// Reopening after abort must also stay empty and latched on NeedsCatchup.
		reopened, rCoord := openKVTestShard(t, clk, fWALFS, hf.newBackend(t), func(c *KVShardConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer func() {
			_ = reopened.Close()
			_ = rCoord.Close()
		}()
		require.True(t, reopened.NeedsCatchup())
		require.Equal(t, uint64(0), reopened.EngineAppliedLSN())
		_, _, err = reopened.Table().Get(ctx, k1, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)
	})
}

// pebblePermanentFaultFS wraps a vfs.FS and permanently fails SST creation
// (with an optional delay) while fail is set.
type pebblePermanentFaultFS struct {
	vfs.FS
	fail  atomic.Bool
	delay time.Duration
	err   error
}

func (f *pebblePermanentFaultFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if f.fail.Load() && strings.HasSuffix(name, ".sst") {
		if f.delay > 0 {
			time.Sleep(f.delay)
		}
		return nil, f.err
	}
	return f.FS.Create(name, category)
}

func TestKVShardHarnessCrashDropUnsyncedPebble(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))
	h := newKVBackendHarness(t, kvBackendPebble, 9402)

	// Write an unsynced file directly to pebbleFS and confirm crashDropUnsynced
	// drops it (proving CrashClone actually discards unsynced FS mutations).
	f, err := h.pebbleFS.Create("unsynced-probe.tmp", vfs.WriteCategoryUnspecified)
	require.NoError(t, err)
	_, err = f.Write([]byte("ephemeral"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	h.crashDropUnsynced()
	_, err = h.pebbleFS.Stat("unsynced-probe.tmp")
	require.ErrorIs(t, err, os.ErrNotExist)

	k1 := kvTestKey(t, kvstore.KindValue, "crash_probe", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "crash_probe", "k2")

	sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), nil)
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("flushed-v1")})
	require.NoError(t, err)
	require.NoError(t, sh.ReclaimWAL())
	flushedLSN := sh.EngineAppliedLSN()
	require.Equal(t, uint64(1), flushedLSN)

	// Apply k2 to Pebble's memtable WITHOUT flushing to disk, then power-loss crash.
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("unflushed-v2")})
	require.NoError(t, err)
	require.Equal(t, uint64(2), sh.EngineAppliedLSN())

	h.crashDropUnsynced()
	require.NoError(t, sh.Close())
	require.NoError(t, coord.Close())
	walFS.Crash(sim.PowerLossDropAll)

	// Opening the raw Pebble engine directly on the crash-cloned FS must show
	// only the flushed LSN (k2 was dropped from the unflushed memtable).
	rawBackend := h.newBackend(t)
	rawEng, err := rawBackend.Open()
	require.NoError(t, err)
	require.Equal(t, flushedLSN, rawEng.AppliedLSN())
	_, pin, ok, err := rawEng.Get(k2)
	require.NoError(t, err)
	pin.Release()
	require.False(t, ok, "unflushed memtable key must not survive Pebble CrashClone")
	require.NoError(t, rawEng.Close())
	require.NoError(t, rawBackend.Close())

	// Opening the full KVShard must replay k2 from the surviving WAL.
	sh2, coord2 := openKVTestShard(t, clk, walFS, h.newBackend(t), nil)
	defer func() {
		_ = sh2.Close()
		_ = coord2.Close()
	}()
	require.Equal(t, uint64(2), sh2.EngineAppliedLSN())
	_, val1, err := sh2.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("flushed-v1"), val1)
	_, val2, err := sh2.Table().Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("unflushed-v2"), val2)
}

func TestKVShardCloseUnderPermanentPebbleAndWALFault(t *testing.T) {
	assertCloseBounded := func(t *testing.T, sh *KVShard, coord *wal.NodeWALCoordinator) {
		t.Helper()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- sh.Close()
		}()
		select {
		case closeErr := <-closeDone:
			// Under a permanently faulted disk, Close may return a disk error
			// or nil; the invariant being verified is bounded non-deadlocking return.
			t.Logf("KVShard.Close returned under permanent fault: %v", closeErr)
		case <-time.After(5 * time.Second):
			t.Fatal("KVShard.Close deadlocked under permanent disk fault")
		}
		coordDone := make(chan error, 1)
		go func() {
			coordDone <- coord.Close()
		}()
		select {
		case coordErr := <-coordDone:
			t.Logf("NodeWALCoordinator.Close returned under permanent fault: %v", coordErr)
		case <-time.After(5 * time.Second):
			t.Fatal("NodeWALCoordinator.Close deadlocked under permanent disk fault")
		}
	}

	t.Run("permanent_pebble_sst_fault_with_timed_out_reclaim_and_flush", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9501))
		pebbleErr := errors.New("permanent pebble SST EIO")
		faultFS := &pebblePermanentFaultFS{
			FS:    vfs.NewCrashableMem(),
			delay: 60 * time.Millisecond,
			err:   pebbleErr,
		}
		backend, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:                    "kv-perm-fault",
			FS:                     faultFS,
			MemTableBytes:          256 << 10,
			DisableValueSeparation: true,
		})
		require.NoError(t, err)

		sh, coord := openKVTestShard(t, clk, walFS, backend, func(c *KVShardConfig) {
			c.CommitTracking = false
		})

		k := kvTestKey(t, kvstore.KindValue, "perm_fault", "k")
		payload := bytes.Repeat([]byte("p"), 100<<10)

		// Establish a baseline flush before injecting permanent SST errors.
		for range 4 {
			_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: payload})
			require.NoError(t, err)
		}
		require.NoError(t, sh.ReclaimWALContext(ctx))

		// Permanently fail Pebble SST creation and fill memtables toward the
		// Pebble write-stall threshold.
		faultFS.fail.Store(true)
		for range 3 {
			_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: payload})
			require.NoError(t, err)
		}

		// ReclaimWALContext times out promptly while SST creation is failing.
		reclaimCtx, reclaimCancel := context.WithTimeout(ctx, 20*time.Millisecond)
		err = sh.ReclaimWALContext(reclaimCtx)
		reclaimCancel()
		require.Error(t, err)

		// FlushForSnapshot also fails/times out promptly under the same fault.
		flushCtx, flushCancel := context.WithTimeout(ctx, 20*time.Millisecond)
		err = sh.FlushForSnapshot(flushCtx, sh.DurableLSN(), 0)
		flushCancel()
		require.Error(t, err)

		// Keep faultFS.fail permanently true and verify KVShard.Close returns promptly.
		require.True(t, faultFS.fail.Load())
		assertCloseBounded(t, sh, coord)
	})

	t.Run("permanent_pebble_and_wal_sync_fault_simultaneous", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(9502))
		walErr := errors.New("permanent WAL sync EIO")
		pebbleErr := errors.New("permanent pebble SST EIO")
		faultFS := &pebblePermanentFaultFS{
			FS:    vfs.NewCrashableMem(),
			delay: 50 * time.Millisecond,
			err:   pebbleErr,
		}
		backend, err := NewPebbleKVSnapshotter(kvpebble.Options{
			Dir:                    "kv-dual-fault",
			FS:                     faultFS,
			MemTableBytes:          256 << 10,
			DisableValueSeparation: true,
		})
		require.NoError(t, err)

		sh, coord := openKVTestShard(t, clk, walFS, backend, func(c *KVShardConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		sh.SetReplicationHook(idemRecordHook(func(_ context.Context, _ wal.Record) error {
			return nil
		}))

		k := kvTestKey(t, kvstore.KindValue, "dual_fault", "k")
		payload := bytes.Repeat([]byte("w"), 100<<10)

		writeAndCommit := func(n int) {
			for range n {
				done := make(chan error, 1)
				prev := sh.DurableLSN()
				go func() {
					_, sErr := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: payload})
					done <- sErr
				}()
				require.Eventually(t, func() bool {
					return sh.DurableLSN() > prev
				}, 2*time.Second, time.Millisecond)
				sh.SetCommittedLSN(sh.DurableLSN())
				require.NoError(t, <-done)
			}
		}

		writeAndCommit(3)
		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.NoError(t, sh.ApplyPersisted(sh.CommittedLSN()))
		require.NoError(t, sh.ReclaimWALContext(ctx))

		// Permanently break Pebble SST creation, apply enough committed data to
		// trigger background flush attempts, and then permanently break WAL syncs too.
		faultFS.fail.Store(true)
		writeAndCommit(3)
		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.NoError(t, sh.ApplyPersisted(sh.CommittedLSN()))

		walFS.InjectSyncError(walErr, 1_000_000)

		// Subsequent WAL-backed writes fail cleanly on WAL sync.
		_, writeErr := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("after-wal-fault")})
		require.Error(t, writeErr)

		// ReclaimWALContext and FlushForSnapshot both fail/timeout cleanly.
		reclaimCtx, reclaimCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		err = sh.ReclaimWALContext(reclaimCtx)
		reclaimCancel()
		require.Error(t, err)

		flushCtx, flushCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		err = sh.FlushForSnapshot(flushCtx, sh.CommittedLSN(), 0)
		flushCancel()
		require.Error(t, err)

		// Notify background apply worker while WAL sync and Pebble SST faults are
		// both permanently active, then close immediately.
		sh.NotifyPersistedCommit()
		assertCloseBounded(t, sh, coord)
	})
}

// kvShardLog.Stage uses rt.WithEngine so PauseAndDrainOps can finish pending writes
// before the table changes.  a retired table must reject writes before they reach the WAL.
func TestKVShardStageRespectsPauseOpsAndRetiresOldTableLog(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9601))
	sh, coord := openKVTestShard(t, clk, walFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.DeferEngineApply = true
	})
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()

	k1 := kvTestKey(t, kvstore.KindValue, "b1", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "b1", "k2")

	oldTbl := sh.Table()
	_, err := oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)
	lsnBeforePause := sh.DurableLSN()
	require.Equal(t, uint64(1), lsnBeforePause)

	// 1. While PauseAndDrainOps is active (as during WipeForInstall / ResetFromSnapshot),
	//    direct Table.Set must NOT append to the WAL; it must fail with ErrFenced.
	sh.rt.PauseAndDrainOps()
	_, err = oldTbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("during-pause")})
	sh.rt.ResumeOps()
	require.ErrorIs(t, err, engine.ErrFenced, "Stage must reject while ops are paused")
	require.Equal(t, lsnBeforePause, sh.DurableLSN(), "paused Stage must not append to WAL")
	require.Equal(t, lsnBeforePause, sh.wal.ShardStagedLSN(sh.shardID), "paused Stage must not stage WAL record")

	// 2. Capture oldTbl across WipeForInstall + ResetFromSnapshot + Unfence and
	//    race oldTbl.Set concurrently; zero writes from oldTbl may land after reset.
	emptySnap := NewMemKVSnapshotter(nil)
	emptyEng, err := emptySnap.Open()
	require.NoError(t, err)
	defer func() { _ = emptyEng.Close() }()
	emptyPinID, _, files, unpin, err := emptySnap.PinSnapshotWithHandle(emptyEng, 0)
	require.NoError(t, err)
	defer unpin()

	require.NoError(t, sh.WipeForInstall())
	// Immediately after WipeForInstall (even before ResetFromSnapshot), oldTbl's
	// log is retired and must return ErrFenced rather than staging into WAL.
	_, err = oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("after-wipe")})
	require.ErrorIs(t, err, engine.ErrFenced)

	for _, f := range files {
		buf := make([]byte, f.Size)
		if f.Size > 0 {
			n, rErr := emptySnap.ReadSnapshotChunkForPin(emptyPinID, f.Family, f.Name, 0, buf)
			if rErr != nil && !errors.Is(rErr, io.EOF) {
				require.NoError(t, rErr)
			}
			buf = buf[:n]
		}
		require.NoError(t, sh.WriteSnapshotChunk(f.Family, f.Name, 0, buf))
		require.NoError(t, sh.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
	}
	require.NoError(t, sh.ResetFromSnapshot(2, 0, 0))
	sh.Unfence(2)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				_, wErr := oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("stale-race")})
				require.ErrorIs(t, wErr, engine.ErrFenced)
			}
		}()
	}
	wg.Wait()

	_, dur, staged, _ := sh.WALState()
	require.Equal(t, uint64(0), dur, "stale table must never append to replacement WAL")
	require.Equal(t, uint64(0), staged, "stale table must never stage into replacement WAL")
}

// a rejected snapshot must leave the active KV engine open for reads.
func TestKVShardRejectedResetFromSnapshotPreservesHealthyEngine(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9602))
	h := newKVBackendHarness(t, kvBackendPebble, 9603)
	sh, coord := openKVTestShard(t, clk, walFS, h.newBackend(t), nil)
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()

	k1 := kvTestKey(t, kvstore.KindValue, "b2", "healthy-key")
	k2 := kvTestKey(t, kvstore.KindValue, "b2", "post-reject-key")
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("alive")})
	require.NoError(t, err)

	// Rejected ResetFromSnapshot on a healthy shard (no active install).
	err = sh.ResetFromSnapshot(2, 99, 0xdeadbeef)
	require.Error(t, err)
	require.NoError(t, sh.UnhealthyError(), "rejected ResetFromSnapshot must not latch health")
	require.False(t, sh.NeedsCatchup(), "rejected ResetFromSnapshot must not latch NeedsCatchup")

	// Healthy engine MUST remain open, readable, and writable!
	_, got, err := sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err, "healthy KV engine must remain readable after rejected ResetFromSnapshot")
	require.Equal(t, []byte("alive"), got)

	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("still-writable")})
	require.NoError(t, err, "healthy KV engine must remain writable after rejected ResetFromSnapshot")
	_, got2, err := sh.Table().Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("still-writable"), got2)

	// Direct VerifyInstalledSnapshot while !Installing must also reject without touching healthy engine.
	_, err = sh.engAdapter.VerifyInstalledSnapshot(ctx, 1)
	require.Error(t, err)
	_, got, err = sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("alive"), got)
}

// FlushPendingReplicatedContext must wait for committed writes even when
// PinSnapshot pauses apply.
func TestKVShardFlushPendingReplicatedContextDoesNotReturnEarlyWhileApplyPaused(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9604))
	sh, coord := openKVTestShard(t, clk, walFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.DeferEngineApply = true
	})
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()

	k1 := kvTestKey(t, kvstore.KindValue, "b3", "paused-apply")
	// Pause apply BEFORE staging/committing so the background applier cannot
	// drain the record ahead of FlushPendingReplicatedContext.
	sh.rt.PauseAndDrainApply()

	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)
	require.Equal(t, uint64(1), sh.CommittedLSN())
	require.Equal(t, uint64(0), sh.AppliedLSN())

	// While Apply is paused, FlushPendingReplicatedContext MUST NOT return nil
	// with AppliedLSN() < CommittedLSN(); it must wait and honor ctx timeout.
	shortCtx, cancel := context.WithTimeout(ctx, 35*time.Millisecond)
	err = sh.FlushPendingReplicatedContext(shortCtx)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded, "FlushPendingReplicatedContext must not return nil while AppliedLSN < target")
	require.Equal(t, uint64(0), sh.AppliedLSN())

	// Once Apply is resumed, FlushPendingReplicatedContext completes and covers target.
	resumed := make(chan struct{})
	go func() {
		time.Sleep(15 * time.Millisecond)
		sh.rt.ResumeApply()
		close(resumed)
	}()
	require.NoError(t, sh.FlushPendingReplicatedContext(ctx))
	<-resumed
	require.GreaterOrEqual(t, sh.AppliedLSN(), uint64(1))
	require.GreaterOrEqual(t, sh.EngineAppliedLSN(), uint64(1))
}

type kvPartialVGOnlyEngine struct {
	inner     kvengine.Engine
	getMaxErr atomic.Pointer[error]
}

func (e *kvPartialVGOnlyEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	return e.inner.Apply(muts, lsn)
}
func (e *kvPartialVGOnlyEngine) AppliedLSN() uint64     { return e.inner.AppliedLSN() }
func (e *kvPartialVGOnlyEngine) Flush() (uint64, error) { return e.inner.Flush() }
func (e *kvPartialVGOnlyEngine) Close() error           { return e.inner.Close() }
func (e *kvPartialVGOnlyEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	return e.inner.GetMeta(k)
}
func (e *kvPartialVGOnlyEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	return e.inner.Get(k)
}
func (e *kvPartialVGOnlyEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	return e.inner.GetListItemSeq(k, itemID)
}
func (e *kvPartialVGOnlyEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	return e.inner.ScanListItems(k, minSeq, maxSeq, fn)
}
func (e *kvPartialVGOnlyEngine) ScanMeta(cursor []byte, limit int, fn func(kvstore.Key, kvstore.Meta) bool) ([]byte, error) {
	return e.inner.ScanMeta(cursor, limit, fn)
}
func (e *kvPartialVGOnlyEngine) GetWithMaxBytes(k kvstore.Key, maxValBytes int) (kvstore.Meta, kvengine.Pinned, bool, error) {
	if ep := e.getMaxErr.Load(); ep != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, *ep
	}
	return e.inner.Get(k)
}

type kvCustomEngineBackend struct {
	KVSnapshotEngine
	wrap func(kvengine.Engine) kvengine.Engine
}

func (b *kvCustomEngineBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return b.wrap(eng), nil
}

type kvReadFaultEngine struct {
	kvengine.Engine
	getErr atomic.Pointer[error]
}

func (e *kvReadFaultEngine) Get(k kvstore.Key) (kvstore.Meta, kvengine.Pinned, bool, error) {
	if ep := e.getErr.Load(); ep != nil {
		return kvstore.Meta{}, kvengine.Pinned{}, false, *ep
	}
	return e.Engine.Get(k)
}

//   - FlushForSnapshot fatal flush errors must latch UnhealthyError()
//   - pebble.ErrCorruption on Get must classify as ClassFatalStorage and latch UnhealthyError()
//   - wrapReadObservingEngine must preserve partial optional interfaces (e.g. ValueGetterWithMaxBytes
//     alone) and route fatal errors from GetWithMaxBytes to UnhealthyError().
func TestKVShardFatalStorageErrorsLatchHealth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	k1 := kvTestKey(t, kvstore.KindValue, "b4", "k1")

	t.Run("flush_for_snapshot_fatal_error_latches_health", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 9610)
		faultEng := &stalledHealthEngine{}
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9611)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              faultEng,
		}, nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		flushIOErr := fmt.Errorf("snapshot flush I/O failure: %w", io.ErrUnexpectedEOF)
		faultEng.flushErr.Store(&flushIOErr)

		err = sh.FlushForSnapshot(ctx, sh.CommittedLSN(), 0)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.UnhealthyError(), io.ErrUnexpectedEOF, "FlushForSnapshot fatal flush error must latch UnhealthyError")
	})

	t.Run("pebble_corruption_on_get_latches_health", func(t *testing.T) {
		var faultEng *kvReadFaultEngine
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9612)), &kvCustomEngineBackend{
			KVSnapshotEngine: NewMemKVSnapshotter(nil),
			wrap: func(inner kvengine.Engine) kvengine.Engine {
				faultEng = &kvReadFaultEngine{Engine: inner}
				return faultEng
			},
		}, nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		corruptErr := fmt.Errorf("sst checksum mismatch: %w", pebble.ErrCorruption)
		faultEng.getErr.Store(&corruptErr)

		_, _, err = sh.Table().Get(ctx, k1, nil)
		require.ErrorIs(t, err, pebble.ErrCorruption)
		require.ErrorIs(t, sh.UnhealthyError(), pebble.ErrCorruption, "pebble.ErrCorruption on Get must latch UnhealthyError")
	})

	t.Run("partial_interface_value_getter_with_max_bytes_latches_health", func(t *testing.T) {
		var partialEng *kvPartialVGOnlyEngine
		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9613)), &kvCustomEngineBackend{
			KVSnapshotEngine: NewMemKVSnapshotter(nil),
			wrap: func(inner kvengine.Engine) kvengine.Engine {
				partialEng = &kvPartialVGOnlyEngine{inner: inner}
				return partialEng
			},
		}, nil)
		defer func() {
			_ = sh.Close()
			_ = coord.Close()
		}()

		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		corruptErr := fmt.Errorf("partial vg read corruption: %w", pebble.ErrCorruption)
		partialEng.getMaxErr.Store(&corruptErr)

		// Table.GetViewWithMaxBytes uses ValueGetterWithMaxBytes ONLY if wrapReadObservingEngine
		// preserved that interface despite ListSnapshotter / ListMetaScanner being absent.
		err = sh.Table().GetViewWithMaxBytes(ctx, k1, 1024, func(kvstore.Meta, []byte) error { return nil })
		require.ErrorIs(t, err, pebble.ErrCorruption, "wrapReadObservingEngine must preserve partial ValueGetterWithMaxBytes interface")
		require.ErrorIs(t, sh.UnhealthyError(), pebble.ErrCorruption, "fatal error from GetWithMaxBytes must latch UnhealthyError")
	})
}

// TestFollowerSharedWALHaltDoesNotLatchNeedCatchup is a regression test for
// B19 (`cluster/follower.go:1320-1343`): when a node's shared WAL is halted,
// Follower.HandleBatch must reject with OK=false, NeedCatchup=false and MUST
// NOT latch NeedsCatchup on every healthy shard sharing the WAL, whereas a
// shard-local fatal storage error MUST still return NeedCatchup=true.
func TestFollowerSharedWALHaltDoesNotLatchNeedCatchup(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9620))
	sh, coord := openKVTestShard(t, clk, walFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.StartFenced = true
		c.DeferEngineApply = true
	})
	defer func() {
		_ = sh.Close()
		_ = coord.Close()
	}()
	sh.UnfenceFollower(1)

	fol := NewFollower(sh.ShardID(), sh, clk)
	fol.SetWAL(coord.WAL())

	// Halt the shared WAL via a write/sync fault on an unrelated shard.
	walFS.InjectSyncError(errors.New("shared disk EIO"), 100)
	_, _ = coord.WAL().AppendTermBarrier(999, 1, 0, 0)
	require.True(t, coord.WAL().Halted(), "expected shared WAL to be halted")
	require.ErrorIs(t, sh.UnhealthyError(), wal.ErrWALHalted)

	ack := fol.HandleBatch(ReplBatchMsg{
		ShardID: sh.ShardID(),
		Epoch:   1,
		Term:    1,
	})
	require.False(t, ack.OK, "halted WAL must reject replication batch")
	require.False(t, ack.NeedCatchup, "shared WAL halt must NOT set NeedCatchup=true")
	require.False(t, fol.NeedsCatchup(), "shared WAL halt must NOT latch follower needsCatchup")

	// Contrast: a shard-local fatal storage error (non-halted WAL) MUST still
	// latch NeedsCatchup and reply NeedCatchup=true.
	walFS2 := sim.NewSimFS(sim.NewRand(9621))
	sh2, coord2 := openKVTestShard(t, clk, walFS2, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.StartFenced = true
		c.DeferEngineApply = true
	})
	defer func() {
		_ = sh2.Close()
		_ = coord2.Close()
	}()
	sh2.UnfenceFollower(1)
	fol2 := NewFollower(sh2.ShardID(), sh2, clk)
	fol2.SetWAL(coord2.WAL())

	sh2.rt.RecordReadError(pebble.ErrCorruption)
	require.ErrorIs(t, sh2.UnhealthyError(), pebble.ErrCorruption)
	require.False(t, coord2.WAL().Halted())

	ack2 := fol2.HandleBatch(ReplBatchMsg{
		ShardID: sh2.ShardID(),
		Epoch:   1,
		Term:    1,
	})
	require.False(t, ack2.OK)
	require.True(t, ack2.NeedCatchup, "shard-local fatal storage error must still set NeedCatchup=true")
	require.True(t, fol2.NeedsCatchup(), "shard-local fatal storage error must still latch follower needsCatchup")
}

// TestKVShardCanceledWriteDoesNotStallTailOrSubsequentWrites verifies through
// a real Replicator + Tail that canceling Writer 1's context after WAL staging
// (before Finish) still hands LSN 1 to the Replicator/Tail so an unrelated
// subsequent write at LSN 2 replicates and commits without stalling on a missing LSN.
func TestKVShardCanceledWriteDoesNotStallTailOrSubsequentWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_770_000_000, 0))
	pFS := sim.NewSimFS(sim.NewRand(9630))
	fFS := sim.NewSimFS(sim.NewRand(9631))

	primary, pCoord := openKVTestShard(t, clk, pFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() {
		_ = primary.Close()
		_ = pCoord.Close()
	}()
	follower, fCoord := openKVTestShard(t, clk, fFS, NewMemKVSnapshotter(nil), func(c *KVShardConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer func() {
		_ = follower.Close()
		_ = fCoord.Close()
	}()

	bLSN, err := primary.AppendTermBarrier(1)
	require.NoError(t, err)
	primary.Unfence(1)
	follower.UnfenceFollower(1)

	fol := NewFollower(follower.ShardID(), follower, clk)
	fol.SetWAL(fCoord.WAL())

	mt := NewMemTransport(clk)
	var gateMu sync.Mutex
	gateCh := make(chan struct{})
	close(gateCh) // open initially
	mt.Register("n2:9000", func(reqCtx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		gateMu.Lock()
		ch := gateCh
		gateMu.Unlock()
		select {
		case <-ch:
		case <-reqCtx.Done():
			return 0, nil, reqCtx.Err()
		}
		require.Equal(t, MsgReplBatch, msgID)
		batch, decErr := DecodeReplBatch(payload)
		require.NoError(t, decErr)
		ack := fol.HandleBatch(batch)
		return MsgReplAck, EncodeReplAck(ack), nil
	})

	tail := NewTail(1<<20, 1024)
	// Seed the term barrier record (LSN 1) into Tail just like Node promotion does.
	var barrierCount int
	err = pCoord.WAL().ReplayShardRange(primary.ShardID(), 1, bLSN, func(rec wal.Record) error {
		tail.Append(rec)
		barrierCount++
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, barrierCount)

	rep := NewReplicator(ReplicatorConfig{
		ShardID:     primary.ShardID(),
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		BarrierLSN:  bLSN,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		WAL:         pCoord.WAL(),
		ResolveAddr: func(id string) string { return id + ":9000" },
		AckTimeout:  2 * time.Second,
		OnCommitted: func(lsn uint64) {
			primary.SetCommittedLSN(lsn)
		},
	})
	defer rep.Stop()
	rep.SetHeadLSN(bLSN)
	primary.SetReplicationHook(rep)
	primary.SetReadCommitWaiter(rep.WaitCommitted)

	// Prove the primary -> Replicator -> Tail -> Follower pipeline is healthy before cancellation.
	k0 := kvTestKey(t, kvstore.KindValue, "cancel-tail", "k0")
	k1 := kvTestKey(t, kvstore.KindValue, "cancel-tail", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "cancel-tail", "k2")

	w0Ctx, w0Cancel := context.WithTimeout(ctx, 2*time.Second)
	defer w0Cancel()
	_, err = primary.Table().Set(w0Ctx, kvstore.SetReq{Key: k0, Value: []byte("v0")})
	require.NoError(t, err, "baseline write before cancellation must commit and replicate")
	require.Equal(t, uint64(2), primary.CommittedLSN())
	require.Equal(t, uint64(2), follower.DurableLSN())

	// Cancel Writer 1's context after staging LSN 3 into the WAL, BEFORE Finish
	// hands the record to the replication hook.
	// pause follower delivery while Writer 1 runs so Writer 1 deterministically
	// observes context.Canceled in WaitCommitted (rather than racing ahead of
	// a fast local MemTransport ack), while still testing that LSN 3 reaches Tail.
	gateMu.Lock()
	gateCh = make(chan struct{})
	gateMu.Unlock()

	var cancelOnce sync.Once
	w1Ctx, w1Cancel := context.WithCancel(ctx)
	sim.SetPointHook(func(point string) {
		if point == "shard.stage.after_wal" {
			cancelOnce.Do(w1Cancel)
		}
	})
	defer sim.SetPointHook(nil)

	_, err = primary.Table().Set(w1Ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, err, context.Canceled)

	// Re-open follower delivery and issue an unrelated write at LSN 4 with a
	// fresh context.  If LSN 3 was dropped before reaching Tail, Tail buffers
	// LSN 4 waiting for LSN 3 and this write hangs until timeout.
	sim.SetPointHook(nil)
	gateMu.Lock()
	close(gateCh)
	gateMu.Unlock()

	w2Ctx, w2Cancel := context.WithTimeout(ctx, 2*time.Second)
	defer w2Cancel()
	_, err = primary.Table().Set(w2Ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
	require.NoError(t, err, "unrelated write after canceled write must not stall waiting on missing Tail LSN")
	require.GreaterOrEqual(t, primary.CommittedLSN(), uint64(4))
	require.GreaterOrEqual(t, follower.DurableLSN(), uint64(4))
}

func TestKVShardVerifyCutAndConcurrentReadsDuringWipe(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()

		t.Run("VerifyCutRejectsLSNMismatchAndZeroPrefixHashBeforeReset", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			pHarness := newKVBackendHarness(t, kind, 9101)
			primary, pCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9101)), pHarness.newBackend(t), func(c *KVShardConfig) {
				c.ShardID = 9101
			})
			defer func() {
				_ = primary.Close()
				_ = pCoord.Close()
			}()

			k1 := kvTestKey(t, kvstore.KindValue, "ns", "verify-cut-k1")
			k2 := kvTestKey(t, kvstore.KindValue, "ns", "verify-cut-k2")
			_, err := primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)

			snapLSN := primary.CommittedLSN()
			require.GreaterOrEqual(t, snapLSN, uint64(2))
			require.NoError(t, primary.FlushForSnapshot(ctx, snapLSN, 0))
			pinID, pinnedLSN, files, unpin, err := primary.PinSnapshotWithHandle(snapLSN)
			require.NoError(t, err)
			defer unpin()
			require.Equal(t, snapLSN, pinnedLSN)

			fHarness := newKVBackendHarness(t, kind, 9102)
			follower, fCoord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9102)), fHarness.newBackend(t), func(c *KVShardConfig) {
				c.ShardID = 9102
			})
			defer func() {
				_ = follower.Close()
				_ = fCoord.Close()
			}()
			_, _, _, err = follower.Fence()
			require.NoError(t, err)

			transfer := func() {
				require.NoError(t, follower.WipeForInstall())
				buf := make([]byte, 4096)
				for _, sf := range files {
					for off := int64(0); off < sf.Size; {
						n, rErr := primary.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
						if rErr != nil && !errors.Is(rErr, io.EOF) {
							require.NoError(t, rErr)
						}
						if n > 0 {
							require.NoError(t, follower.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
							off += int64(n)
						}
						if errors.Is(rErr, io.EOF) {
							break
						}
					}
					require.NoError(t, follower.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
				}
			}

			// 1. Mismatched snapLSN fails in VerifyCut BEFORE RecShardReset and keeps marker.
			transfer()
			err = follower.ResetFromSnapshot(2, pinnedLSN+1, 0x1234)
			require.Error(t, err)
			_, hasReset := follower.wal.ShardResetAnchor(9102)
			require.False(t, hasReset, "RecShardReset must not be appended when VerifyCut fails")
			marked, mErr := follower.backend.HasInstallMarker()
			require.NoError(t, mErr)
			require.True(t, marked, "install marker must stay on disk when VerifyCut fails")
			require.True(t, follower.NeedsCatchup())
			follower.AbortSnapshotInstall()

			// 2. Zero prefixHash at snapLSN > 0 fails BEFORE RecShardReset and keeps marker.
			transfer()
			err = follower.ResetFromSnapshot(2, pinnedLSN, 0)
			require.ErrorIs(t, err, wal.ErrPrefixHashMismatch)
			_, hasReset = follower.wal.ShardResetAnchor(9102)
			require.False(t, hasReset)
			marked, mErr = follower.backend.HasInstallMarker()
			require.NoError(t, mErr)
			require.True(t, marked)
			require.True(t, follower.NeedsCatchup())

			// 3. Valid ResetFromSnapshot succeeds, appends RecShardReset, and clears marker.
			require.NoError(t, follower.ResetFromSnapshot(2, pinnedLSN, 0x1234))
			anc, hasReset := follower.wal.ShardResetAnchor(9102)
			require.True(t, hasReset)
			require.Equal(t, pinnedLSN, anc.LSN)
			marked, mErr = follower.backend.HasInstallMarker()
			require.NoError(t, mErr)
			require.False(t, marked)
			require.False(t, follower.NeedsCatchup())
		})

		t.Run("WipeForInstallFastFailsReadsWithoutBlocking", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			shHarness := newKVBackendHarness(t, kind, 9103)
			sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9103)), shHarness.newBackend(t), func(c *KVShardConfig) {
				c.ShardID = 9103
			})
			defer func() {
				_ = sh.Close()
				_ = coord.Close()
			}()

			k1 := kvTestKey(t, kvstore.KindValue, "ns", "wipe-read-k1")
			_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)

			wipePaused := make(chan struct{})
			releaseWipe := make(chan struct{})
			var pauseOnce sync.Once
			sim.SetPointHook(func(point string) {
				if point == "shard.install.before_marker" {
					pauseOnce.Do(func() {
						close(wipePaused)
						<-releaseWipe
					})
				}
			})
			defer sim.SetPointHook(nil)

			wipeDone := make(chan error, 1)
			go func() {
				wipeDone <- sh.WipeForInstall()
			}()

			select {
			case <-wipePaused:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for KV WipeForInstall pause")
			}

			readErrCh := make(chan error, 4)
			for range 4 {
				go func() {
					readErrCh <- sh.WithTable(func(tbl *kvengine.Table) error {
						_, _, gErr := tbl.Get(ctx, k1, nil)
						return gErr
					})
				}()
			}
			for range 4 {
				select {
				case rErr := <-readErrCh:
					require.ErrorIs(t, rErr, engine.ErrFenced, "KV read during WipeForInstall must fail fast with ErrFenced")
				case <-time.After(500 * time.Millisecond):
					close(releaseWipe)
					t.Fatal("KV read blocked waiting for WipeForInstall")
				}
			}

			close(releaseWipe)
			require.NoError(t, <-wipeDone)
		})
	})
}

func TestKVShardRunEngineFileSnapshotStoreContract(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9201))
	coldFS := sim.NewSimFS(sim.NewRand(9202))
	eng, err := engine.New(
		engine.WithShardID(9201),
		engine.WithClock(clk),
		engine.WithWALStore(walFS),
		engine.WithColdStore(coldFS),
		engine.WithKeyTTL(time.Hour),
		engine.WithArenaBytes(4<<20),
	)
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	var store FileSnapshotStore = runEngineSnapshot{Engine: eng}
	makeRunReq := func(seq byte, key string) record.CreateRecordReq {
		var id ulid.ULID
		id[15] = seq
		return record.CreateRecordReq{
			ID: id,
			Meta: record.RecordMeta{
				ID:   id,
				Body: []byte(key),
			},
			Events: [][]byte{[]byte(`{"name":"` + key + `"}`)},
		}
	}

	_, err = eng.CreateRecord(ctx, makeRunReq(1, "s1"))
	require.NoError(t, err)
	lsn1 := eng.DurableLSN()
	require.NoError(t, eng.FlushDirtyForSnapshot(ctx, lsn1, 0))

	pinID1, actual1, files1, unpin1, err := store.PinSnapshotWithHandle(lsn1)
	require.NoError(t, err)
	require.NotZero(t, pinID1)
	require.Equal(t, lsn1, actual1)
	require.NotEmpty(t, files1)

	_, err = eng.CreateRecord(ctx, makeRunReq(2, "s2"))
	require.NoError(t, err)
	lsn2 := eng.DurableLSN()
	require.NoError(t, eng.FlushDirtyForSnapshot(ctx, lsn2, 0))

	pinID2, actual2, files2, unpin2, err := store.PinSnapshotWithHandle(lsn2)
	require.NoError(t, err)
	require.Greater(t, pinID2, pinID1)
	require.Equal(t, lsn2, actual2)
	require.Greater(t, len(files2), len(files1))

	// Read from pinID1 while pinID2 is active.
	buf := make([]byte, 4096)
	n, err := store.ReadSnapshotChunkForPin(pinID1, SnapshotFamilyBlock, files1[0].Name, 0, buf)
	require.True(t, err == nil || errors.Is(err, io.EOF))
	require.Greater(t, n, 0)

	// pinID1 must reject a file that exists only in pinID2.
	var onlyInPin2 string
	pin1Set := make(map[string]bool, len(files1))
	for _, f := range files1 {
		pin1Set[f.Name] = true
	}
	for _, f := range files2 {
		if !pin1Set[f.Name] {
			onlyInPin2 = f.Name
			break
		}
	}
	require.NotEmpty(t, onlyInPin2)
	_, err = store.ReadSnapshotChunkForPin(pinID1, SnapshotFamilyBlock, onlyInPin2, 0, buf)
	require.Error(t, err)

	// Unpinning pinID1 invalidates pinID1 while pinID2 stays readable.
	unpin1()
	_, err = store.ReadSnapshotChunkForPin(pinID1, SnapshotFamilyBlock, files1[0].Name, 0, buf)
	require.Error(t, err)

	n, err = store.ReadSnapshotChunkForPin(pinID2, SnapshotFamilyBlock, onlyInPin2, 0, buf)
	require.True(t, err == nil || errors.Is(err, io.EOF))
	require.Greater(t, n, 0)
	unpin2()
}

// TestKVShardPebbleDecodeErrorLatchesUnhealthy verifies on-disk kvpebble
// decode/corruption errors (such as a malformed meta record) are classified as
// shard.ClassFatalStorage and immediately latch KVShard.UnhealthyError().
func TestKVShardPebbleDecodeErrorLatchesUnhealthy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9301))
	pebbleFS := vfs.NewMem()
	const dbDir = "kv-pebble-decode-err"

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	backend1, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           dbDir,
		FS:            pebbleFS,
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)
	sh1, err := OpenKVShard(KVShardConfig{
		ShardID:  9301,
		Clock:    clk,
		WALCoord: wc,
		Backend:  backend1,
	})
	require.NoError(t, err)

	k := kvTestKey(t, kvstore.KindValue, "decode-err", "k1")
	_, err = sh1.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("valid-value")})
	require.NoError(t, err)
	require.NoError(t, sh1.FlushForSnapshot(ctx, sh1.AppliedLSN(), 0))
	require.NoError(t, sh1.Close())

	// Corrupt the physical meta record (suffix 0x00, excluding \xffapplied-lsn)
	// directly in Pebble so kvpebble returns errBadMeta on Get.
	db, err := pebble.Open(dbDir, &pebble.Options{FS: pebbleFS, DisableWAL: true})
	require.NoError(t, err)
	iter, err := db.NewIter(nil)
	require.NoError(t, err)
	corrupted := false
	for iter.First(); iter.Valid(); iter.Next() {
		rawKey := bytes.Clone(iter.Key())
		if len(rawKey) > 0 && rawKey[0] != 0xff && rawKey[len(rawKey)-1] == 0x00 {
			require.NoError(t, db.Set(rawKey, []byte{0xde, 0xad, 0xbe}, pebble.NoSync))
			corrupted = true
			break
		}
	}
	require.NoError(t, iter.Close())
	require.True(t, corrupted, "must locate physical KV meta key in Pebble")
	require.NoError(t, db.Flush())
	require.NoError(t, db.Close())

	// Reopen KVShard and read the corrupted key -> must fail AND latch UnhealthyError.
	backend2, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           dbDir,
		FS:            pebbleFS,
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)
	sh2, err := OpenKVShard(KVShardConfig{
		ShardID:  9301,
		Clock:    clk,
		WALCoord: wc,
		Backend:  backend2,
	})
	require.NoError(t, err)
	defer func() { _ = sh2.Close() }()

	_, _, getErr := sh2.Table().Get(ctx, k, nil)
	require.Error(t, getErr, "reading malformed meta record from Pebble must error")
	require.Contains(t, getErr.Error(), "malformed meta record")
	require.Error(t, sh2.UnhealthyError(), "kvpebble decode error must latch KVShard.UnhealthyError() as ClassFatalStorage")
}

type countingApplyKVEngine struct {
	kvengine.Engine
	applyCalls *atomic.Int64
	totalMuts  *atomic.Int64
}

func (e *countingApplyKVEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	e.applyCalls.Add(1)
	e.totalMuts.Add(int64(len(muts)))
	return e.Engine.Apply(muts, lsn)
}

type countingApplyKVBackend struct {
	KVSnapshotEngine
	applyCalls atomic.Int64
	totalMuts  atomic.Int64
}

func (b *countingApplyKVBackend) Open() (kvengine.Engine, error) {
	eng, err := b.KVSnapshotEngine.Open()
	if err != nil {
		return nil, err
	}
	return &countingApplyKVEngine{
		Engine:     eng,
		applyCalls: &b.applyCalls,
		totalMuts:  &b.totalMuts,
	}, nil
}

// TestKVShardRuntimePebbleBatchCoalescing verifies C6: burst writes flowing
// through KVShard + shard.Runtime coalesce multiple committed WAL records
// into fewer Pebble batches (records/batch > 1).
func TestKVShardRuntimePebbleBatchCoalescing(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9311))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	pebBackend, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           "kv-pebble-coalesce",
		FS:            vfs.NewMem(),
		MemTableBytes: 2 << 20,
	})
	require.NoError(t, err)
	counting := &countingApplyKVBackend{KVSnapshotEngine: pebBackend}

	sh, err := OpenKVShard(KVShardConfig{
		ShardID:          9311,
		Clock:            clk,
		WALCoord:         wc,
		Backend:          counting,
		CommitTracking:   true,
		DeferEngineApply: true,
		OverlayBytes:     8 << 20,
		ApplyBatchBytes:  4 << 20,
	})
	require.NoError(t, err)
	defer func() { _ = sh.Close() }()

	sh.SetTerm(1)
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		sh.SetCommittedLSN(rec.LSN)
		return nil
	}))
	sh.Unfence(1)

	// Stage and commit a burst of 64 distinct keys while wal.ckpt persistence
	// has not yet fired, so records accumulate in the committed overlay.
	const numKeys = 64
	keys := make([]kvstore.Key, numKeys)
	for i := range numKeys {
		keys[i] = kvTestKey(t, kvstore.KindValue, "coalesce", fmt.Sprintf("k-%03d", i))
		_, setErr := sh.Table().Set(ctx, kvstore.SetReq{
			Key:   keys[i],
			Value: []byte(fmt.Sprintf("val-%03d", i)),
		})
		require.NoError(t, setErr)
	}
	require.Zero(t, counting.applyCalls.Load(), "deferred apply must not apply before commit is persisted")

	// Persist commit point and drain through shard.Runtime's applier.
	require.NoError(t, sh.PersistAndApplyCommitted())
	require.Equal(t, uint64(numKeys), sh.EngineAppliedLSN())

	batches := counting.applyCalls.Load()
	muts := counting.totalMuts.Load()
	require.Greater(t, batches, int64(0), "expected at least one Pebble Apply batch")
	require.Equal(t, int64(numKeys), muts, "all %d mutations must apply", numKeys)
	recordsPerBatch := float64(muts) / float64(batches)
	require.Greater(t, recordsPerBatch, 1.0,
		"KVShard + shard.Runtime must coalesce burst writes into multi-record Pebble batches (got %.2f records/batch: %d muts / %d batches)",
		recordsPerBatch, muts, batches)

	// Verify every key is durably readable after overlay drain.
	for i, k := range keys {
		_, got, getErr := sh.Table().Get(ctx, k, nil)
		require.NoError(t, getErr)
		require.Equal(t, fmt.Sprintf("val-%03d", i), string(got))
	}
}

// TestQueueShardWaitOverlayOutcomeRoutesThroughRuntime verifies B3: foreground
// Queue Table operations (waitOverlayOutcome) MUST route apply through
// shard.Runtime (via runtimeApplyDriver.driveRuntimeApplyOnce), advancing
// Runtime.Watermarks().A and emitting Runtime apply trace events rather than
// bypassing shard.Runtime via direct Table.drainCommittedLocked.
func TestQueueShardWaitOverlayOutcomeRoutesThroughRuntime(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9321))
	coldFS := sim.NewSimFS(sim.NewRand(9322))
	coldFS.SetRequireAlignedIO(coldqueue.PageSize)

	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()

	coldStore, err := coldqueue.Open(coldqueue.Options{
		FS:                    coldFS,
		Clock:                 clk,
		SyncIO:                true,
		PromoteThresholdBytes: 4 << 10,
		MaxStagingBytes:       64 << 10,
	})
	require.NoError(t, err)

	// DeferApply=false disables the background applier goroutine so ONLY
	// Table.waitOverlayOutcome -> runtimeApplyDriver can drive shard.Runtime apply.
	qs, err := OpenQueueShard(QueueShardConfig{
		ShardID:                 9321,
		VShard:                  coldqueue.VShardID(9321),
		Clock:                   clk,
		WALCoord:                wc,
		ColdStore:               coldStore,
		ColdIndex:               queueengine.NewMemColdIndex(),
		DeferApply:              false,
		CommitTracking:          false,
		OverlayBytes:            2 << 20,
		MaxKHot:                 16,
		MinKHot:                 8,
		L0SlotMaxBytes:          1024,
		DefaultProvisionalTTLMS: 2000,
		DefaultLeaseTTLMS:       5000,
	})
	require.NoError(t, err)
	defer func() { _ = qs.Close() }()

	var runtimeApplyEvents atomic.Int32
	qs.Runtime().SetTraceSink(func(ev shard.TraceEvent) {
		switch ev.Action {
		case "ApplyCompleteHead", "ApplyCompleteBatch":
			runtimeApplyEvents.Add(1)
		}
	})
	defer qs.Runtime().SetTraceSink(nil)

	ptr := queueTestPtr(1, 1, 9321)
	var gid [16]byte
	gid[15] = 1
	resp, err := qs.Table().Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("b3-route-item"),
		AtMS:    clk.NowMS(),
		Payload: []byte("b3-payload"),
	})
	require.NoError(t, err)
	require.Greater(t, resp.LSN, uint64(0))

	// If waitOverlayOutcome bypassed runtimeApplyDriver and called
	// drainCommittedLocked directly, Runtime.Watermarks().A would remain 0 and
	// zero Runtime apply trace events would be emitted!
	require.Equal(t, resp.LSN, qs.Runtime().Watermarks().A,
		"waitOverlayOutcome must advance shard.Runtime applied watermark via runtimeApplyDriver")
	require.GreaterOrEqual(t, runtimeApplyEvents.Load(), int32(1),
		"waitOverlayOutcome must route apply through shard.Runtime and emit ApplyComplete* trace events")
}

type twoPhasePinSpyBackend struct {
	*PebbleKVSnapshotter

	beginCalls    atomic.Int32
	finishCalls   atomic.Int32
	abortCalls    atomic.Int32
	onePhaseCalls atomic.Int32

	finishEntered chan struct{}
	finishRelease chan struct{}
	finishOnce    sync.Once
	finishErr     atomic.Pointer[error]
}

var _ TwoPhaseKVSnapshotEngine = (*twoPhasePinSpyBackend)(nil)

func (b *twoPhasePinSpyBackend) PinSnapshotWithHandle(eng kvengine.Engine, minSnapLSN uint64) (uint64, uint64, []SnapshotFile, func(), error) {
	b.onePhaseCalls.Add(1)
	return b.PebbleKVSnapshotter.PinSnapshotWithHandle(eng, minSnapLSN)
}

func (b *twoPhasePinSpyBackend) BeginPinSnapshot(eng kvengine.Engine, minSnapLSN uint64) (uint64, uint64, error) {
	b.beginCalls.Add(1)
	return b.PebbleKVSnapshotter.BeginPinSnapshot(eng, minSnapLSN)
}

func (b *twoPhasePinSpyBackend) FinishPinSnapshot(pinID uint64) ([]SnapshotFile, func(), error) {
	b.finishCalls.Add(1)
	if b.finishEntered != nil {
		b.finishOnce.Do(func() {
			close(b.finishEntered)
			<-b.finishRelease
		})
	}
	if errPtr := b.finishErr.Load(); errPtr != nil && *errPtr != nil {
		return nil, nil, *errPtr
	}
	return b.PebbleKVSnapshotter.FinishPinSnapshot(pinID)
}

func (b *twoPhasePinSpyBackend) AbortPendingPin(pinID uint64) {
	b.abortCalls.Add(1)
	b.PebbleKVSnapshotter.AbortPendingPin(pinID)
}

func TestKVShardPebblePinSnapshotUsesTwoPhaseOffLock(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7741)

	walFS := sim.NewSimFS(rng.Derive("wal"))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithLZ4(false))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	memFS := vfs.NewMem()
	snap, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           "/data/kv",
		FS:            memFS,
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)

	spy := &twoPhasePinSpyBackend{
		PebbleKVSnapshotter: snap,
		finishEntered:       make(chan struct{}),
		finishRelease:       make(chan struct{}),
	}

	kv, err := OpenKVShard(KVShardConfig{
		ShardID:  kvTestShard,
		Clock:    clk,
		WALCoord: wc,
		WAL:      w,
		Backend:  spy,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kv.Close() })

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
	require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
		_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
		return setErr
	}))
	require.NoError(t, kv.FlushForSnapshot(ctx, 1, 0))

	type pinResult struct {
		pinID     uint64
		pinnedLSN uint64
		files     []SnapshotFile
		unpin     func()
		err       error
	}
	resCh := make(chan pinResult, 1)
	go func() {
		pinID, pinnedLSN, files, unpin, pErr := kv.PinSnapshotWithHandle(1)
		resCh <- pinResult{pinID: pinID, pinnedLSN: pinnedLSN, files: files, unpin: unpin, err: pErr}
	}()

	select {
	case <-spy.finishEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for FinishPinSnapshot")
	}

	// While FinishPinSnapshot is running, WithEnginePinned, WithReclaim, and
	// foreground writes must all be completely unblocked.
	offLockDone := make(chan struct{})
	go func() {
		defer close(offLockDone)
		kv.rt.PauseAndDrainOps()
		kv.rt.ResumeOps()
		require.NoError(t, kv.rt.WithReclaim(func() error { return nil }))
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
			_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2"), TTL: time.Hour})
			return setErr
		}))
	}()
	select {
	case <-offLockDone:
	case <-time.After(5 * time.Second):
		close(spy.finishRelease)
		t.Fatal("PauseAndDrainOps/WithReclaim/writes blocked while FinishPinSnapshot ran")
	}

	close(spy.finishRelease)
	res := <-resCh
	require.NoError(t, res.err)
	require.NotZero(t, res.pinID)
	require.GreaterOrEqual(t, res.pinnedLSN, uint64(1))
	require.NotEmpty(t, res.files)
	require.NotNil(t, res.unpin)
	res.unpin()

	require.Equal(t, int32(1), spy.beginCalls.Load(), "must call BeginPinSnapshot")
	require.Equal(t, int32(1), spy.finishCalls.Load(), "must call FinishPinSnapshot")
	require.Zero(t, spy.onePhaseCalls.Load(), "must not fall back to single-phase PinSnapshotWithHandle")

	// Verify FinishPinSnapshot error calls AbortPendingPin, cleans up checkpoint
	// dirs, and releases the WAL pin.
	appliedBeforeErr := kv.AppliedLSN()
	wc.UpdateCheckpoint(kvTestShard, appliedBeforeErr+10)
	injectedErr := errors.New("injected finish pin error")
	spy.finishErr.Store(&injectedErr)
	_, _, _, _, err = kv.PinSnapshotWithHandle(1)
	require.ErrorIs(t, err, injectedErr)
	require.Equal(t, int32(1), spy.abortCalls.Load(), "FinishPinSnapshot failure must call AbortPendingPin")

	entries, err := memFS.List("/data")
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.Contains(entry, ".ckpt-"), "unexpected leftover checkpoint dir after FinishPinSnapshot abort: %s", entry)
	}
	safeLSN, registered := wc.EffectiveSafeLSN(kvTestShard)
	require.True(t, registered)
	require.Equal(t, appliedBeforeErr+10, safeLSN, "WAL pin must be released on FinishPinSnapshot failure")
}

// TestKVShardFlushForSnapshotFlushesBufferedWAL verifies that when WALDelay > 0
// at RF>=2 allows a record to quorum-commit before the primary's local WAL
// fsyncs it (CommittedLSN >= snapLSN > DurableLSN), FlushForSnapshot syncs the
// buffered WAL instead of aborting catchup start.
func TestKVShardFlushForSnapshotFlushesBufferedWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7742)

	walFS := sim.NewSimFS(rng.Derive("wal"))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour), wal.WithLZ4(false))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	snap, err := NewPebbleKVSnapshotter(kvpebble.Options{
		Dir:           "/data/kv-buffered",
		FS:            vfs.NewMem(),
		MemTableBytes: 256 << 10,
	})
	require.NoError(t, err)

	kv, err := OpenKVShard(KVShardConfig{
		ShardID:          kvTestShard,
		Clock:            clk,
		WALCoord:         wc,
		WAL:              w,
		Backend:          snap,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kv.Close() })

	// Simulate RF>=2 buffered primary WAL where peer quorum ack commits before local Fdatasync.
	wc.SetShardAutoSync(kvTestShard, false)
	kv.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		kv.SetCommittedLSN(rec.LSN)
		return nil
	}))

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "buffered-k1")
	require.NoError(t, kv.WithTable(func(tbl *kvengine.Table) error {
		_, setErr := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1"), TTL: time.Hour})
		return setErr
	}))

	snapLSN := kv.CommittedLSN()
	require.Positive(t, snapLSN)
	require.Less(t, kv.DurableLSN(), snapLSN, "precondition: committed record must still be buffered in local WAL")

	require.NoError(t, kv.FlushForSnapshot(ctx, snapLSN, 0))
	require.GreaterOrEqual(t, kv.DurableLSN(), snapLSN)

	// Genuinely unstaged future LSN must still be rejected.
	kv.SetCommittedLSN(snapLSN + 1)
	require.ErrorIs(t, kv.FlushForSnapshot(ctx, snapLSN+1, 0), ErrCatchupAborted)
}

func (s *KVShard) getReplicationHook() engine.ReplicationHook {
	switch h := s.rt.ReplicationHook().(type) {
	case *kvLocalSyncHookAdapter:
		return h.base
	case *kvRepHookAdapter:
		return h.inner
	default:
		return nil
	}
}

func (s *KVShard) getReadCommitWaiter() engine.ReadCommitWaiter {
	if a, ok := s.rt.ReadCommitWaiter().(*kvReadWaiterAdapter); ok {
		return a.inner
	}
	return nil
}

// TestKVShardDeferredApplyWithoutWAL verifies that embedded in-memory KV shards
// configured with DeferEngineApply=true and no WAL/WALCoord open cleanly using
// ApplyModeBackground, drain writes to the engine, clear the pending overlay,
// and serve accurate readback.
func TestKVShardDeferredApplyWithoutWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))

	sh, err := OpenKVShard(KVShardConfig{
		ShardID:          kvTestShard,
		Clock:            clk,
		Backend:          NewMemKVSnapshotter(nil),
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, sh.Close()) }()

	k1 := kvTestKey(t, kvstore.KindValue, "inmem", "k1")
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("val-1")})
	require.NoError(t, err)
	require.GreaterOrEqual(t, sh.CommittedLSN(), uint64(1))

	require.Eventually(t, func() bool {
		return sh.AppliedLSN() >= sh.CommittedLSN() &&
			sh.EngineAppliedLSN() >= sh.CommittedLSN() &&
			sh.Table().OverlayBytes() == 0
	}, 5*time.Second, 5*time.Millisecond)

	meta, val, err := sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Positive(t, meta.Version)
	require.Equal(t, []byte("val-1"), val)
}

// TestKVShardFlushPendingReplicatedContextSharedFlushCoalescesAndPropagatesError
// verifies that concurrent FlushPendingReplicatedContext callers coalesce onto
// a single in-flight shared flush, canceling one caller leaves the shared flush
// running for siblings, and flush errors propagate to coalesced waiters.
func TestKVShardFlushPendingReplicatedContextSharedFlushCoalescesAndPropagatesError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_100, 0))

	t.Run("CoalesceAndCancelOneWaiterLeavesSiblingRunning", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 9611)
		stalledEng := &stalledHealthEngine{
			applyBlockCh: make(chan struct{}),
			applyEntered: make(chan struct{}, 4),
		}
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(stalledEng.applyBlockCh) }) }

		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9612)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              stalledEng,
		}, func(c *KVShardConfig) {
			c.DeferEngineApply = true
		})
		defer func() {
			unblock()
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "shared", "k1")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.Equal(t, uint64(1), sh.CommittedLSN())

		// Caller 1 starts the shared flush and will be canceled.
		ctx1, cancel1 := context.WithCancel(ctx)
		err1Ch := make(chan error, 1)
		go func() {
			err1Ch <- sh.FlushPendingReplicatedContext(ctx1)
		}()

		// Wait until the shared flush actually enters Engine.Apply.
		select {
		case <-stalledEng.applyEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for shared flush to enter Engine.Apply")
		}

		// Caller 2 joins the same in-flight shared flush.
		err2Ch := make(chan error, 1)
		go func() {
			err2Ch <- sh.FlushPendingReplicatedContext(ctx)
		}()
		time.Sleep(15 * time.Millisecond)

		// Cancel caller 1: caller 1 must return context.Canceled while caller 2 stays blocked.
		cancel1()
		select {
		case err1 := <-err1Ch:
			require.ErrorIs(t, err1, context.Canceled)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for canceled caller 1")
		}
		select {
		case err2 := <-err2Ch:
			t.Fatalf("caller 2 completed prematurely before unblock: %v", err2)
		case <-time.After(15 * time.Millisecond):
		}

		// Unblock Engine.Apply -> caller 2 succeeds cleanly via the single coalesced flush.
		unblock()
		select {
		case err2 := <-err2Ch:
			require.NoError(t, err2)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sibling caller 2")
		}
		require.GreaterOrEqual(t, sh.EngineAppliedLSN(), uint64(1))
	})

	t.Run("PropagatesFlushErrorToCoalescedWaiters", func(t *testing.T) {
		h := newKVBackendHarness(t, kvBackendPebble, 9613)
		stalledEng := &stalledHealthEngine{
			applyBlockCh: make(chan struct{}),
			applyEntered: make(chan struct{}, 4),
		}
		fatalErr := errors.New("injected apply failure")
		stalledEng.applyErr.Store(&fatalErr)
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(stalledEng.applyBlockCh) }) }

		sh, coord := openKVTestShard(t, clk, sim.NewSimFS(sim.NewRand(9614)), &stalledHealthBackend{
			KVSnapshotEngine: h.newBackend(t),
			eng:              stalledEng,
		}, func(c *KVShardConfig) {
			c.DeferEngineApply = true
		})
		defer func() {
			unblock()
			_ = sh.Close()
			_ = coord.Close()
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "shared-err", "k1")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)

		err1Ch := make(chan error, 1)
		err2Ch := make(chan error, 1)
		go func() { err1Ch <- sh.FlushPendingReplicatedContext(ctx) }()
		select {
		case <-stalledEng.applyEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for shared flush entry")
		}
		go func() { err2Ch <- sh.FlushPendingReplicatedContext(ctx) }()
		time.Sleep(15 * time.Millisecond)

		unblock()
		for i, ch := range []chan error{err1Ch, err2Ch} {
			select {
			case gotErr := <-ch:
				require.Error(t, gotErr, "caller %d must observe shared flush error", i+1)
				require.ErrorIs(t, gotErr, fatalErr)
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for caller %d error", i+1)
			}
		}
	})
}

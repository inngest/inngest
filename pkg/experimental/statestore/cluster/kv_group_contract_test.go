package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/installmarker"
	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine/kvpool"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Shared KVGroup contract test helpers
// =============================================================================

// kvGroupPrimaryRecords runs ops on a fresh primary KVGroup starting after an
// initial term-1 barrier (so the returned RecPartitionBatch records begin at LSN 2).
func kvGroupPrimaryRecords(
	t *testing.T,
	clk *sim.SimClock,
	kind kvBackendKind,
	ops func(ctx context.Context, tbl *kvengine.Table),
) []wal.Record {
	t.Helper()
	ctx := context.Background()
	h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 7001)
	sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(7002)), h, nil)
	defer closeKVGroupAndHarness(t, sh, coord, h)

	_, err := sh.AppendTermBarrier(1)
	require.NoError(t, err)

	var recs []wal.Record
	sh.SetReplicationHook(idemRecordHook(func(_ context.Context, rec wal.Record) error {
		require.Equal(t, wal.RecPartitionBatch, rec.Type)
		recs = append(recs, cloneWALRecord(rec))
		return nil
	}))
	ops(ctx, sh.Table())
	return recs
}

func makeKVGroupEnvelopePayload(t *testing.T, groupID uint32, seq partition.PartitionSeq, mut kvengine.Mutation) []byte {
	t.Helper()
	inner := kvengine.AppendMutation(nil, mut)
	env, err := partition.EncodeEnvelope(partition.MutationEnvelope{
		PartitionID:    defaultKVPartitionIDForGroup(groupID),
		OwnershipEpoch: 1,
		FirstSeq:       seq,
		BatchCount:     1,
		Payload:        inner,
	})
	require.NoError(t, err)
	return env
}

func kvGroupBatchOverlayCost(t *testing.T, recs []wal.Record) int64 {
	t.Helper()
	var total int64
	for _, r := range recs {
		env, err := partition.DecodeEnvelope(r.Payload, true)
		require.NoError(t, err)
		c, err := kvengine.PayloadOverlayCost(env.Payload)
		require.NoError(t, err)
		total += c
	}
	return total
}

// kvGroupContractWrapEngine wraps a kvengine.Engine for KVGroup contract tests
// while preserving kvengine.PartitionSeqEngine.
type kvGroupContractWrapEngine struct {
	kvengine.Engine
	mu          *sync.Mutex
	onApply     *func()
	onApplied   *func()
	applyErr    *atomic.Pointer[error]
	applyBlock  chan struct{}
	applyNotify chan struct{}
	batchLSNs   *[]uint64
	batchSizes  *[]int
}

func (e *kvGroupContractWrapEngine) AppliedPartitionSeq() partition.PartitionSeq {
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.AppliedPartitionSeq()
	}
	return 0
}

func (e *kvGroupContractWrapEngine) beforeApply(muts []kvengine.Mutation, lsn uint64) error {
	if e.mu != nil && e.onApply != nil {
		e.mu.Lock()
		fn := *e.onApply
		*e.onApply = nil
		e.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
	if e.applyBlock != nil {
		if e.applyNotify != nil {
			select {
			case e.applyNotify <- struct{}{}:
			default:
			}
		}
		<-e.applyBlock
	}
	if e.applyErr != nil {
		if ep := e.applyErr.Load(); ep != nil && *ep != nil {
			return *ep
		}
	}
	if e.mu != nil && e.batchLSNs != nil {
		var sz int
		for i := range muts {
			sz += len(muts[i].Value)
		}
		e.mu.Lock()
		*e.batchLSNs = append(*e.batchLSNs, lsn)
		*e.batchSizes = append(*e.batchSizes, sz)
		e.mu.Unlock()
	}
	return nil
}

func (e *kvGroupContractWrapEngine) Apply(muts []kvengine.Mutation, lsn uint64) error {
	if err := e.beforeApply(muts, lsn); err != nil {
		return err
	}
	return e.Engine.Apply(muts, lsn)
}

func (e *kvGroupContractWrapEngine) ApplyWithPartitionSeq(muts []kvengine.Mutation, groupLSN uint64, partSeq partition.PartitionSeq) error {
	if err := e.beforeApply(muts, groupLSN); err != nil {
		return err
	}
	if pse, ok := e.Engine.(kvengine.PartitionSeqEngine); ok {
		return pse.ApplyWithPartitionSeq(muts, groupLSN, partSeq)
	}
	return e.Engine.Apply(muts, groupLSN)
}

func (e *kvGroupContractWrapEngine) AppliedLSN() uint64 {
	if e.mu != nil && e.onApplied != nil {
		e.mu.Lock()
		fn := *e.onApplied
		*e.onApplied = nil
		e.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
	return e.Engine.AppliedLSN()
}

// kvGroupOneShotFlushMetaFS invokes onFlush once when MemPool persists kvgroup.memsnap.tmp.
type kvGroupOneShotFlushMetaFS struct {
	*sim.SimFS
	mu      *sync.Mutex
	onFlush *func()
}

func (f kvGroupOneShotFlushMetaFS) Open(name string) (sys.File, error) {
	if name == kvGroupMemSnapTmpName && f.mu != nil && f.onFlush != nil {
		f.mu.Lock()
		fn := *f.onFlush
		*f.onFlush = nil
		f.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
	return f.SimFS.Open(name)
}

// kvGroupOneShotFlushPebbleFS invokes onFlush once when Pebble creates an .sst file.
type kvGroupOneShotFlushPebbleFS struct {
	vfs.FS
	mu      *sync.Mutex
	onFlush *func()
}

func (f *kvGroupOneShotFlushPebbleFS) Create(name string, category vfs.DiskWriteCategory) (vfs.File, error) {
	if strings.HasSuffix(name, ".sst") && f.mu != nil && f.onFlush != nil {
		f.mu.Lock()
		fn := *f.onFlush
		*f.onFlush = nil
		f.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
	return f.FS.Create(name, category)
}

func openKVGroupWithFlushHook(
	t *testing.T,
	clk *sim.SimClock,
	walFS *sim.SimFS,
	h *kvGroupConformHarness,
	hookMu *sync.Mutex,
	onFlush *func(),
	mutateCfg func(*KVGroupConfig),
) (*KVGroup, *wal.NodeWALCoordinator) {
	t.Helper()
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	var pfsOverride vfs.FS
	if h.kind == kvBackendPebble {
		pfsOverride = &kvGroupOneShotFlushPebbleFS{FS: h.pebbleFS, mu: hookMu, onFlush: onFlush}
	}
	pdb, mdb := h.openPool(t, pfsOverride)
	var metaFS sys.FileStore
	if h.metaFS != nil {
		metaFS = kvGroupOneShotFlushMetaFS{SimFS: h.metaFS, mu: hookMu, onFlush: onFlush}
	}
	cfg := KVGroupConfig{
		GroupID:     h.groupID,
		NodeID:      "n1",
		Clock:       clk,
		WALCoord:    coord,
		WAL:         w,
		PebbleDB:    pdb,
		MemDB:       mdb,
		PebbleFS:    h.pebbleFS,
		SnapshotDir: h.snapDir,
		MetaFS:      metaFS,
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	g, err := OpenKVGroup(cfg)
	require.NoError(t, err)
	return g, coord
}

// =============================================================================
// 1. Fencing, Follower Write Blocking, and RecPartitionBatch WAL Records
// =============================================================================

func TestKVGroupContractFencingFollowerBlockAndWALRecords(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 11)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(10)), h, nil)
		defer closeKVGroupAndHarness(t, sh, coord, h)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		l1 := kvTestKey(t, kvstore.KindList, "ns", "list1")

		meta, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("hello"), TTL: time.Hour})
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

		// Verify RecPartitionBatch was recorded in WAL for all 3 mutations.
		var sawPartBatch int
		require.NoError(t, coord.WAL().ReplayShard(kvTestShard, 1, func(rec wal.Record) error {
			if rec.Type == wal.RecPartitionBatch {
				sawPartBatch++
			}
			return nil
		}))
		require.Equal(t, 3, sawPartBatch)

		// Fencing blocks primary writes; UnfenceFollower blocks client writes; Unfence re-enables them.
		_, _, _, err = sh.Fence()
		require.NoError(t, err)
		require.True(t, sh.IsFenced())
		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("blocked")})
		require.ErrorIs(t, err, engine.ErrFenced)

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

// =============================================================================
// 2. Restart + WAL Replay Preserves Uncommitted Overlay
// =============================================================================

func TestKVGroupContractRestartAndWALReplayPreservesUncommittedOverlay(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("v3")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1-uncommitted")})
			require.NoError(t, err)
			require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: k2}))
		})
		require.Len(t, recs, 5)
		require.Equal(t, uint64(2), recs[0].LSN)
		require.Equal(t, uint64(6), recs[4].LSN)

		walFS := sim.NewSimFS(sim.NewRand(20))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 21)

		f, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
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

		crashKVGroup(t, f, coord, walFS, h)

		// Reopen: LSN 4 is committed and applied to engine; LSN 5..6 stay in
		// overlay uncommitted and must not leak to the engine.
		f2, coord2 := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer closeKVGroupAndHarness(t, f2, coord2, h)
		require.Equal(t, uint64(4), f2.CommittedLSN())
		require.Equal(t, uint64(4), f2.EngineAppliedLSN())
		require.Positive(t, f2.OverlayBytes(), "uncommitted suffix must stay in overlay after restart")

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
		require.Zero(t, f2.OverlayBytes())

		_, _, err = f2.Table().Get(ctx, k2, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)
	})
}

// =============================================================================
// 3. Suffix Truncation Drops Overlay Without Touching Engine
// =============================================================================

func TestKVGroupContractSuffixTruncationDropsOverlayWithoutTouchingEngine(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("committed-1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("committed-2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("diverged-1")})
			require.NoError(t, err)
			require.NoError(t, tbl.Delete(ctx, kvstore.DeleteReq{Key: k2}))
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("diverged-3")})
			require.NoError(t, err)
		})

		walFS := sim.NewSimFS(sim.NewRand(30))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 31)
		f, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer closeKVGroupAndHarness(t, f, coord, h)
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)
		f.UnfenceFollower(1)

		require.NoError(t, f.ApplyReplicatedWithCommit(recs, 3))
		require.Equal(t, uint64(3), f.EngineAppliedLSN())
		require.Positive(t, f.OverlayBytes())

		// Truncating below applied LSN is rejected by TruncateUnappliedSuffix.
		require.ErrorIs(t, f.TruncateUnappliedSuffix(2, 1, recs[0].PrefixHash), engine.ErrSuffixAlreadyApplied)

		// Truncate to LSN 3: drops overlay 4..6 without touching engine.
		require.NoError(t, f.TruncateUnappliedSuffix(3, 1, recs[1].PrefixHash))
		require.Equal(t, uint64(3), f.EngineAppliedLSN())
		require.Zero(t, f.OverlayBytes())

		_, v1, err := f.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("committed-1"), v1)
		_, v2, err := f.Table().Get(ctx, k2, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("committed-2"), v2)
		_, _, err = f.Table().Get(ctx, k3, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)

		// Verify TruncateWAL + RebuildFromWAL path on a second uncommitted tail.
		newRecs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("committed-1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("committed-2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("tail-again")})
			require.NoError(t, err)
		})
		require.NoError(t, f.ApplyReplicatedWithCommit(newRecs[2:], 3))
		require.Positive(t, f.OverlayBytes())

		_, _, _, err = f.Fence()
		require.NoError(t, err)
		require.NoError(t, f.TruncateWAL(1, 3, recs[1].PrefixHash))
		require.NoError(t, f.RebuildFromWAL(3))
		require.Zero(t, f.OverlayBytes())
		require.Equal(t, uint64(3), f.EngineAppliedLSN())

		// Refused rollback below EngineAppliedLSN latches NeedsCatchup + install.inprogress.
		require.ErrorIs(t, f.RebuildFromWAL(2), ErrNeedCatchup)
		require.True(t, f.NeedsCatchup())
		marked, err := f.HasInstallMarker()
		require.NoError(t, err)
		require.True(t, marked)
	})
}

// =============================================================================
// 4. ReclaimWAL Guards and Flush Concurrency
// =============================================================================

func TestKVGroupContractReclaimWALGuardsAndFlushConcurrency(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("v3")})
			require.NoError(t, err)
		})

		t.Run("fenced_stops_at_commit_and_never_passes_flushed", func(t *testing.T) {
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 40)
			f, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(41)), h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer closeKVGroupAndHarness(t, f, coord, h)
			_, err := f.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, f.ApplyReplicatedWithCommit(recs, 2))
			require.Equal(t, uint64(2), f.EngineAppliedLSN())
			_, durable, _, _ := f.WALState()
			require.Equal(t, uint64(4), durable)

			require.True(t, f.IsFenced())
			require.NoError(t, f.ReclaimWAL())
			safe, ok := coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(3), safe)

			require.NoError(t, f.ApplyReplicatedWithCommit(nil, 3))
			require.Equal(t, uint64(3), f.EngineAppliedLSN())
			require.True(t, f.IsFenced())
			require.NoError(t, f.ReclaimWAL())
			safe, ok = coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(4), safe)

			f.Unfence(1)
			require.NoError(t, f.ReclaimWAL())
			safe, ok = coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(4), safe)
		})

		t.Run("drops_pass_overlapping_reset_and_releases_applyMu", func(t *testing.T) {
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 42)
			var hookMu sync.Mutex
			var onFlush func()
			f, coord := openKVGroupWithFlushHook(t, clk, sim.NewSimFS(sim.NewRand(43)), h, &hookMu, &onFlush, func(c *KVGroupConfig) {
				c.CommitTracking = true
			})
			defer closeKVGroupAndHarness(t, f, coord, h)
			_, err := f.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, f.ApplyReplicatedWithCommit(recs[:2], 3))

			applyMuHeld := false
			var resetErr error
			hookMu.Lock()
			onFlush = func() {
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
				coord.ResetShardCheckpoint(kvTestShard, 0)
				resetErr = coord.WAL().AppendShardReset(kvTestShard, 1, 3, recs[1].PrefixHash)
			}
			hookMu.Unlock()

			require.NoError(t, f.ReclaimWAL())
			require.False(t, applyMuHeld, "ReclaimWAL must release applyMu during DB flush")
			require.NoError(t, resetErr)

			safe, ok := coord.EffectiveSafeLSN(kvTestShard)
			require.True(t, ok)
			require.Equal(t, uint64(0), safe)
		})

		t.Run("close_waits_for_inflight_reclaim", func(t *testing.T) {
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 44)
			var hookMu sync.Mutex
			var onFlush func()
			f, coord := openKVGroupWithFlushHook(t, clk, sim.NewSimFS(sim.NewRand(45)), h, &hookMu, &onFlush, func(c *KVGroupConfig) {
				c.CommitTracking = true
			})
			defer func() {
				_ = h.closePool()
				_ = coord.Close()
			}()
			_, err := f.AppendTermBarrier(1)
			require.NoError(t, err)
			require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 2))

			closeDone := make(chan error, 1)
			closedDuringFlush := false
			hookMu.Lock()
			onFlush = func() {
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
			hookMu.Unlock()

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

// =============================================================================
// 5. Deferred Engine Apply and Overlay Pressure
// =============================================================================

func TestKVGroupContractDeferredEngineApplyAndOverlayPressure(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 50)
		var pressureCalls atomic.Int32
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(51)), h, func(c *KVGroupConfig) {
			c.DeferEngineApply = true
			c.OverlayBytes = 1 << 20
			c.OverlayPressureBytes = 256
			c.OnOverlayPressure = func() {
				pressureCalls.Add(1)
			}
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: bytes.Repeat([]byte("a"), 512)})
		require.NoError(t, err)

		require.Equal(t, uint64(1), sh.CommittedLSN())
		require.Equal(t, uint64(1), coord.WAL().CommittedLSN(kvTestShard))
		require.Equal(t, uint64(0), coord.WAL().PersistedCommittedLSN(kvTestShard))
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())
		require.Positive(t, sh.OverlayBytes())
		require.Positive(t, pressureCalls.Load(), "OnOverlayPressure should trigger when overlay crosses threshold")

		_, val, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("a"), 512), val)

		// ApplyPersisted BEFORE wal.ckpt is persisted must NOT apply to engine.
		require.NoError(t, sh.ApplyPersisted(1))
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())

		require.NoError(t, coord.WAL().PersistCommittedLSN(kvTestShard, 1))
		require.NoError(t, sh.ApplyPersisted(1))
		require.Equal(t, uint64(1), sh.EngineAppliedLSN())
		require.Zero(t, sh.OverlayBytes())

		_, val, err = sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("a"), 512), val)
	})
}

// =============================================================================
// 6. CommitTracking Blocks Primary Write Until Commit or Fence
// =============================================================================

func TestKVGroupContractCommitTrackingBlocksPrimaryWriteUntilCommitOrFence(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 55)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(56)), h, func(c *KVGroupConfig) {
			c.CommitTracking = true
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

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

// =============================================================================
// 7. Quarantine Marker and Engine Ahead of WAL
// =============================================================================

func TestKVGroupContractQuarantineMarkerAndEngineAheadOfWAL(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")

		populateFlushedGroup := func(t *testing.T, clk *sim.SimClock, walFS *sim.SimFS, h *kvGroupConformHarness) {
			t.Helper()
			sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("persisted")})
				require.NoError(t, err)
			})
			_, err := sh.AppendTermBarrier(1)
			require.NoError(t, err)
			sh.Unfence(1)
			require.NoError(t, sh.ApplyReplicatedWithCommit(recs, 2))
			require.NoError(t, sh.ReclaimWAL())
			closeKVGroupAndHarness(t, sh, coord, h)
		}

		t.Run("wal_lost_quarantines_and_double_crash_preserves_latched", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 60)
			populateFlushedGroup(t, clk, sim.NewSimFS(sim.NewRand(61)), h)

			freshWAL := sim.NewSimFS(sim.NewRand(62))
			sh2, coord2 := openKVTestGroup(t, clk, freshWAL, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			require.True(t, sh2.NeedsCatchup())
			require.True(t, sh2.IsFenced())
			require.Equal(t, uint64(0), sh2.EngineAppliedLSN())
			marked, err := sh2.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)

			require.Nil(t, sh2.Table(), "Table() must return nil and not recreate default partition while NeedsCatchup")

			closeKVGroupAndHarness(t, sh2, coord2, h)

			// Double crash / restart BEFORE catchup completes MUST preserve NeedsCatchup & marker.
			sh3, coord3 := openKVTestGroup(t, clk, freshWAL, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer closeKVGroupAndHarness(t, sh3, coord3, h)
			require.True(t, sh3.NeedsCatchup())
			marked, err = sh3.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)
		})

		t.Run("wal_reset_quarantines", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(63))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 64)
			populateFlushedGroup(t, clk, walFS, h)

			// Simulate crash after RecShardReset(0,0,0) before local engine was wiped.
			w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			require.NoError(t, w.AppendShardReset(kvTestShard, 0, 0, 0))
			require.NoError(t, w.Close())
			walFS.Crash(sim.PowerLossDropAll)

			sh2, coord2 := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer closeKVGroupAndHarness(t, sh2, coord2, h)
			require.True(t, sh2.NeedsCatchup())
			require.True(t, sh2.IsFenced())
			marked, err := sh2.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)
			require.Nil(t, sh2.Table(), "Table() must return nil and not recreate default partition while NeedsCatchup")
		})

		t.Run("crash_between_marker_and_quarantine_wipe", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 65)
			populateFlushedGroup(t, clk, sim.NewSimFS(sim.NewRand(66)), h)

			freshWAL := sim.NewSimFS(sim.NewRand(67))
			w, err := wal.Open(freshWAL, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			coord := wal.NewNodeWALCoordinator(w, clk)

			failCfg := KVGroupConfig{
				GroupID:        kvTestShard,
				NodeID:         "n1",
				Clock:          clk,
				WALCoord:       coord,
				WAL:            w,
				CommitTracking: true,
				StartFenced:    true,
			}
			switch kind {
			case kvBackendMem:
				// Write wipe.started so recovery enters the quarantine-wipe path
				// (rather than A1 keep-data preservation) and exercises the
				// crash-between-install-marker-and-local-wipe boundary.
				require.NoError(t, installmarker.WriteNamed(h.metaFS, "wipe.started"))
				_, mdb := h.openPool(t, nil)
				failCfg.MemDB = mdb
				failCfg.MetaFS = failMemSnapRemoveFS{SimFS: h.metaFS}
				_, err = OpenKVGroup(failCfg)
				require.Error(t, err)
				require.NoError(t, h.closePool())
				require.NoError(t, coord.Close())
			case kvBackendPebble:
				failPFS := &failFlushPebbleFS{FS: h.pebbleFS}
				pdb, _ := h.openPool(t, failPFS)
				failPFS.failCreate.Store(true)
				failCfg.PebbleDB = pdb
				failCfg.PebbleFS = h.pebbleFS
				failCfg.SnapshotDir = h.snapDir
				_, err = OpenKVGroup(failCfg)
				require.Error(t, err)
				crashedFS := h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
				require.NoError(t, h.closePool())
				require.NoError(t, coord.Close())
				h.pebbleFS = crashedFS
			}

			// Reopening on healthy FS sees marker, wipes local engine, and never loads stale keys.
			sh2, coord2 := openKVTestGroup(t, clk, freshWAL, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer closeKVGroupAndHarness(t, sh2, coord2, h)
			require.True(t, sh2.NeedsCatchup())
			marked, err := sh2.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)
			require.Nil(t, sh2.Table(), "Table() must return nil and not recreate default partition while NeedsCatchup")
		})

		t.Run("leftover_install_marker_wipes_and_stays_latched", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			walFS := sim.NewSimFS(sim.NewRand(68))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 69)
			populateFlushedGroup(t, clk, walFS, h)

			// Write install.inprogress directly before reopening.
			shPre, coordPre := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			require.NoError(t, shPre.writeInstallMarker())
			closeKVGroupAndHarness(t, shPre, coordPre, h)

			sh2, coord2 := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
				c.CommitTracking = true
				c.StartFenced = true
			})
			defer closeKVGroupAndHarness(t, sh2, coord2, h)
			require.True(t, sh2.NeedsCatchup())
			require.True(t, sh2.IsFenced())
			require.Equal(t, uint64(0), sh2.EngineAppliedLSN())
			require.Nil(t, sh2.Table(), "Table() must return nil and not recreate default partition while NeedsCatchup")
		})
	})
}

// =============================================================================
// 8. FileSnapshotStore Round Trip and Abort (Mem, Pebble MemFS, Pebble OSFS)
// =============================================================================

func TestKVGroupContractFileSnapshotStoreRoundTripAndAbort(t *testing.T) {
	runRoundTrip := func(t *testing.T, name string, openPair func(t *testing.T, clk *sim.SimClock) (*KVGroup, *KVGroup, func()), wantTag string) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			primary, follower, cleanup := openPair(t, clk)
			defer cleanup()

			require.Equal(t, wantTag, primary.SnapshotEngineTag())
			require.Equal(t, wantTag, follower.SnapshotEngineTag())

			_, err := primary.AppendTermBarrier(1)
			require.NoError(t, err)

			kSmall := kvTestKey(t, kvstore.KindValue, "ns", "small")
			kBlob := kvTestKey(t, kvstore.KindValue, "ns", "blob")
			kDeleted := kvTestKey(t, kvstore.KindValue, "ns", "deleted")
			lKey := kvTestKey(t, kvstore.KindList, "ns", "mylist")
			bigVal := bytes.Repeat([]byte("BLOBDATA-"), 4096)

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

			// Verify AbortSnapshotInstall cleans up staging while keeping NeedsCatchup=true + marker.
			require.NoError(t, follower.WipeForInstall())
			require.True(t, follower.NeedsCatchup())
			require.NoError(t, follower.WriteSnapshotChunk(files[0].Family, files[0].Name, 0, nil))
			follower.AbortSnapshotInstall()
			require.True(t, follower.NeedsCatchup())
			marked, err := follower.HasInstallMarker()
			require.NoError(t, err)
			require.True(t, marked)

			// Full snapshot transfer with small 1 KiB chunks.
			require.NoError(t, follower.WipeForInstall())
			const chunkSize = 1024
			buf := make([]byte, chunkSize)
			for _, f := range files {
				if f.Size == 0 {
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
			marked, err = follower.HasInstallMarker()
			require.NoError(t, err)
			require.False(t, marked)
			require.Equal(t, snapLSN, follower.AppliedLSN())
			require.Equal(t, snapLSN, follower.CommittedLSN())
			require.Equal(t, snapLSN, follower.EngineAppliedLSN())

			fTerm, fDur, _, fHash := follower.WALState()
			require.Equal(t, snapTerm, fTerm)
			require.Equal(t, snapLSN, fDur)
			require.Equal(t, snapHash, fHash)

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

	runRoundTrip(t, "mem", func(t *testing.T, clk *sim.SimClock) (*KVGroup, *KVGroup, func()) {
		hp := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 70)
		hf := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 71)
		p, pc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(72)), hp, nil)
		f, fc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(73)), hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		return p, f, func() {
			closeKVGroupAndHarness(t, p, pc, hp)
			closeKVGroupAndHarness(t, f, fc, hf)
		}
	}, KVGroupMemSnapshotEngineTag)

	runRoundTrip(t, "pebble_memfs", func(t *testing.T, clk *sim.SimClock) (*KVGroup, *KVGroup, func()) {
		hp := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 74)
		hf := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 75)
		p, pc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(76)), hp, nil)
		f, fc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(77)), hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		return p, f, func() {
			closeKVGroupAndHarness(t, p, pc, hp)
			closeKVGroupAndHarness(t, f, fc, hf)
		}
	}, KVGroupPebbleSnapshotEngineTag)

	runRoundTrip(t, "pebble_osfs", func(t *testing.T, clk *sim.SimClock) (*KVGroup, *KVGroup, func()) {
		pDir := filepath.Join(t.TempDir(), "primary-pool")
		fDir := filepath.Join(t.TempDir(), "follower-pool")
		pPool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir: pDir, FS: vfs.Default, Class: pebblepool.ClassKV, NumDBs: 1, MemTableBytes: 256 << 10, Clock: clk,
		})
		require.NoError(t, err)
		fPool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir: fDir, FS: vfs.Default, Class: pebblepool.ClassKV, NumDBs: 1, MemTableBytes: 256 << 10, Clock: clk,
		})
		require.NoError(t, err)

		pw, err := wal.Open(sim.NewSimFS(sim.NewRand(78)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		pc := wal.NewNodeWALCoordinator(pw, clk)
		p, err := OpenKVGroup(KVGroupConfig{
			GroupID: kvTestShard, NodeID: "n1", Clock: clk, WALCoord: pc, WAL: pw,
			PebbleDB: pPool.DBForGroup(kvTestShard), PebbleFS: vfs.Default,
			SnapshotDir: filepath.Join(t.TempDir(), "p-snap"),
		})
		require.NoError(t, err)

		fw, err := wal.Open(sim.NewSimFS(sim.NewRand(79)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		fc := wal.NewNodeWALCoordinator(fw, clk)
		f, err := OpenKVGroup(KVGroupConfig{
			GroupID: kvTestShard, NodeID: "n2", Clock: clk, WALCoord: fc, WAL: fw,
			PebbleDB: fPool.DBForGroup(kvTestShard), PebbleFS: vfs.Default,
			SnapshotDir:    filepath.Join(t.TempDir(), "f-snap"),
			CommitTracking: true,
			StartFenced:    true,
		})
		require.NoError(t, err)

		return p, f, func() {
			_ = p.Close()
			_ = pPool.Close()
			_ = pc.Close()
			_ = f.Close()
			_ = fPool.Close()
			_ = fc.Close()
		}
	}, KVGroupPebbleSnapshotEngineTag)
}

// =============================================================================
// 9. Replica Full Catchup and Engine Tag Mismatch
// =============================================================================

func TestKVGroupContractReplicaFullCatchupAndEngineTagMismatch(t *testing.T) {
	setupCluster := func(t *testing.T, primaryKind, followerKind kvBackendKind) (
		clk *sim.SimClock,
		coord *MemCoordinator,
		shardID uint32,
		primaryID string,
		followerID string,
		pGroup *KVGroup,
		fGroup *KVGroup,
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
			RF:           2,
			NumRunShards: 1,
			NumKVShards:  1,
		})
		require.NoError(t, err)
		shardID = tbl.KVShardIDs[0]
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
		makeReplica := func(nodeID string, kind kvBackendKind, seed uint64) (*KVGroup, *Replica) {
			h := newKVGroupConformHarness(t, kind, shardID, clk, seed+100)
			sh, wc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed)), h, func(c *KVGroupConfig) {
				c.NodeID = nodeID
				c.CommitTracking = true
			})
			addr := nodeID + ":9000"
			rep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				Kind:              ShardKindKV,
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
				closeKVGroupAndHarness(t, sh, wc, h)
			})
			return sh, rep
		}

		pGroup, pRep = makeReplica(primaryID, primaryKind, 8001)
		fGroup, fRep = makeReplica(followerID, followerKind, 8002)

		ctx := context.Background()
		require.NoError(t, fRep.ApplyTable(ctx, tbl))
		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		sent := pRep.OnReportSent()
		pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())
		return
	}

	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		_, coord, shardID, primaryID, followerID, pGroup, fGroup, pRep, fRep := setupCluster(t, kind, kind)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")
		_, err := pGroup.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("one")})
		require.NoError(t, err)
		_, err = pGroup.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: bytes.Repeat([]byte("X"), 20<<10)})
		require.NoError(t, err)

		require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8003))))
		require.Eventually(t, func() bool {
			row, _ := coord.Table().Shard(shardID)
			return slices.Contains(row.InSync, followerID)
		}, 2*time.Second, 5*time.Millisecond)
		require.False(t, fGroup.NeedsCatchup())
		require.Zero(t, pRep.ActiveCatchupSessions())

		_, v1, err := fGroup.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("one"), v1)
		_, v2, err := fGroup.Table().Get(ctx, k2, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("X"), 20<<10), v2)

		k3 := kvTestKey(t, kvstore.KindValue, "ns", "k3")
		_, err = pGroup.Table().Set(ctx, kvstore.SetReq{Key: k3, Value: []byte("three")})
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			_, v, gErr := fGroup.Table().Get(ctx, k3, nil)
			return gErr == nil && string(v) == "three"
		}, 2*time.Second, 5*time.Millisecond)
	})

	t.Run("engine_tag_mismatch_leaves_follower_untouched", func(t *testing.T) {
		ctx := context.Background()
		_, _, _, primaryID, _, pGroup, fGroup, pRep, fRep := setupCluster(t, kvBackendPebble, kvBackendMem)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
		_, err := pGroup.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("from-pebble")})
		require.NoError(t, err)

		err = fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8004)))
		require.ErrorIs(t, err, ErrSnapshotEngineMismatch)
		require.Contains(t, err.Error(), KVGroupPebbleSnapshotEngineTag)
		require.Contains(t, err.Error(), KVGroupMemSnapshotEngineTag)
		require.False(t, fGroup.NeedsCatchup(), "refused snapshot must not wipe follower or set NeedsCatchup")
		marked, mErr := fGroup.HasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, marked)

		require.Eventually(t, func() bool {
			return pRep.ActiveCatchupSessions() == 0
		}, 2*time.Second, 5*time.Millisecond)
	})
}

// =============================================================================
// 10. AdvanceCommit Unblocks Reads Before Persist
// =============================================================================

func TestKVGroupContractAdvanceCommitUnblocksReadsBeforePersist(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("fast-read")})
			require.NoError(t, err)
		})

		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 910)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(911)), h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.StartFenced = true
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)
		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)
		sh.Unfence(1)

		var waiterCalls atomic.Int32
		sh.SetReadCommitWaiter(func(_ context.Context, _ uint64) error {
			waiterCalls.Add(1)
			return errors.New("unexpected WaitCommitted after AdvanceCommit")
		})

		require.NoError(t, sh.ApplyReplicatedWithCommit(recs, 2))
		require.Equal(t, uint64(2), sh.CommittedLSN())
		require.Equal(t, uint64(0), coord.WAL().PersistedCommittedLSN(kvTestShard))
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())
		require.Positive(t, sh.OverlayBytes())

		_, val, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("fast-read"), val)
		require.Zero(t, waiterCalls.Load())
	})
}

// =============================================================================
// 11. PersistCommittedAll Drains Multiple Groups in One Sync
// =============================================================================

func TestKVGroupContractPersistCommittedAllDrainsMultipleGroups(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(920))
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		defer func() { _ = coord.Close() }()

		groupIDs := []uint32{101, 102, 103}
		groups := make([]*KVGroup, len(groupIDs))
		harnesses := make([]*kvGroupConformHarness, len(groupIDs))
		keys := make([]kvstore.Key, len(groupIDs))
		for i, gid := range groupIDs {
			h := newKVGroupConformHarness(t, kind, gid, clk, uint64(921+i))
			harnesses[i] = h
			pdb, mdb := h.openPool(t, nil)
			sh, err := OpenKVGroup(KVGroupConfig{
				GroupID:          gid,
				NodeID:           "n1",
				Clock:            clk,
				WALCoord:         coord,
				WAL:              w,
				PebbleDB:         pdb,
				MemDB:            mdb,
				PebbleFS:         h.pebbleFS,
				SnapshotDir:      h.snapDir,
				MetaFS:           h.metaFS,
				DeferEngineApply: true,
			})
			require.NoError(t, err)
			groups[i] = sh
			defer func(g *KVGroup, hr *kvGroupConformHarness) {
				_ = g.Close()
				_ = hr.closePool()
			}(sh, h)

			keys[i] = kvTestKey(t, kvstore.KindValue, "ns", fmt.Sprintf("k-%d", gid))
			_, err = sh.Table().Set(ctx, kvstore.SetReq{
				Key:   keys[i],
				Value: []byte(fmt.Sprintf("val-%d", gid)),
			})
			require.NoError(t, err)
			require.Equal(t, uint64(1), sh.CommittedLSN())
			require.Equal(t, uint64(0), w.PersistedCommittedLSN(gid))
			require.Equal(t, uint64(0), sh.EngineAppliedLSN())
		}

		syncsBefore := walFS.Stats().SyncDirCount
		require.NoError(t, w.PersistCommittedAll())
		require.Equal(t, syncsBefore+1, walFS.Stats().SyncDirCount)

		for _, sh := range groups {
			sh.NotifyPersistedCommit()
		}
		for i, sh := range groups {
			require.Eventually(t, func() bool {
				return sh.EngineAppliedLSN() == 1 && sh.OverlayBytes() == 0
			}, 2*time.Second, time.Millisecond, "group %d did not drain overlay", groupIDs[i])

			_, got, err := sh.Table().Get(ctx, keys[i], nil)
			require.NoError(t, err)
			require.Equal(t, []byte(fmt.Sprintf("val-%d", groupIDs[i])), got)
		}
	})
}

// =============================================================================
// 12. In-Flight Apply Drained Before Reset and Close
// =============================================================================

func TestKVGroupContractInFlightApplyDrainedBeforeResetAndClose(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		t.Run("stale_apply_blocked_by_reset_gen", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 930)
			sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(931)), h, func(c *KVGroupConfig) {
				c.DeferEngineApply = true
			})
			defer closeKVGroupAndHarness(t, sh, coord, h)

			k1 := kvTestKey(t, kvstore.KindValue, "ns", "stale")
			_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("pre-reset")})
			require.NoError(t, err)
			require.NoError(t, coord.WAL().PersistCommittedAll())
			require.Equal(t, uint64(0), sh.EngineAppliedLSN())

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

			installEmptyKVGroupSnapshot(t, clk, kind, 932, sh, nil)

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
					h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 940)
					var hookMu sync.Mutex
					var onApply func()
					sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(941)), h, func(c *KVGroupConfig) {
						c.DeferEngineApply = true
						c.wrapEngine = func(eng kvengine.Engine) kvengine.Engine {
							return &kvGroupContractWrapEngine{Engine: eng, mu: &hookMu, onApply: &onApply}
						}
					})
					defer func() {
						_ = h.closePool()
						_ = coord.Close()
					}()

					k1 := kvTestKey(t, kvstore.KindValue, "ns", "inflight")
					_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("busy")})
					require.NoError(t, err)
					require.NoError(t, coord.WAL().PersistCommittedAll())

					inApply := make(chan struct{})
					releaseApply := make(chan struct{})
					hookMu.Lock()
					onApply = func() {
						close(inApply)
						<-releaseApply
					}
					hookMu.Unlock()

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

// =============================================================================
// 13. Trailing Non-KV Records (TermBarriers) Advance Marker For Reclaim
// =============================================================================

func TestKVGroupContractTrailingNonKVRecordsAdvanceMarkerForReclaim(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 950)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(951)), h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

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

		sh.SetCommittedLSN(4)
		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.NoError(t, sh.ApplyPersisted(4))
		require.Equal(t, uint64(4), sh.EngineAppliedLSN())

		require.NoError(t, sh.ReclaimWAL())
		safe, ok := coord.EffectiveSafeLSN(kvTestShard)
		require.True(t, ok)
		require.Equal(t, uint64(5), safe)
	})
}

// =============================================================================
// 14. Version Monotonic Across Delete and Restart
// =============================================================================

func TestKVGroupContractVersionMonotonicAcrossDeleteAndRestart(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(960))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 961)
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "ver")

		sh, coord := openKVTestGroup(t, clk, walFS, h, nil)
		m1, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("one")})
		require.NoError(t, err)
		m2, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("two")})
		require.NoError(t, err)
		require.Equal(t, m1.Version+1, m2.Version)
		require.NoError(t, sh.Table().Delete(ctx, kvstore.DeleteReq{Key: k1}))
		_, err = sh.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, sh.ReclaimWAL())
		closeKVGroupAndHarness(t, sh, coord, h)

		sh2, coord2 := openKVTestGroup(t, clk, walFS, h, nil)
		defer closeKVGroupAndHarness(t, sh2, coord2, h)
		m3, err := sh2.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("three")})
		require.NoError(t, err)
		require.Greater(t, m3.Version, m2.Version)
	})
}

// =============================================================================
// 15. In-Flight Apply Drained Before Replicated Reset
// =============================================================================

func TestKVGroupContractInFlightApplyDrainedBeforeReplicatedReset(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 970)
		var hookMu sync.Mutex
		var onApply func()
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(971)), h, func(c *KVGroupConfig) {
			c.DeferEngineApply = true
			c.wrapEngine = func(eng kvengine.Engine) kvengine.Engine {
				return &kvGroupContractWrapEngine{Engine: eng, mu: &hookMu, onApply: &onApply}
			}
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "inflight-reset")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("busy")})
		require.NoError(t, err)
		require.NoError(t, coord.WAL().PersistCommittedAll())

		inApply := make(chan struct{})
		releaseApply := make(chan struct{})
		hookMu.Lock()
		onApply = func() {
			close(inApply)
			<-releaseApply
		}
		hookMu.Unlock()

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
		require.Zero(t, sh.OverlayBytes())
	})
}

// =============================================================================
// 16. Apply Worker Error Tracking and Retry
// =============================================================================

func TestKVGroupContractApplyWorkerErrorTrackingAndRetry(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 980)
		var applyErr atomic.Pointer[error]
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(981)), h, func(c *KVGroupConfig) {
			c.DeferEngineApply = true
			c.wrapEngine = func(eng kvengine.Engine) kvengine.Engine {
				return &kvGroupContractWrapEngine{Engine: eng, applyErr: &applyErr}
			}
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

		k1 := kvTestKey(t, kvstore.KindValue, "ns", "retry-key")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("retry-val")})
		require.NoError(t, err)
		require.Nil(t, sh.LastApplyError())
		require.False(t, sh.HasPendingApply(), "not yet persisted in wal.ckpt")

		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.True(t, sh.HasPendingApply(), "persisted commit ahead of engine")

		injected := fmt.Errorf("injected engine apply error: %w", kvstore.ErrOverlayFull)
		applyErr.Store(&injected)

		sh.NotifyPersistedCommit()
		require.Eventually(t, func() bool {
			return errors.Is(sh.LastApplyError(), injected)
		}, 2*time.Second, time.Millisecond)
		require.True(t, sh.HasPendingApply())
		require.Equal(t, uint64(0), sh.EngineAppliedLSN())

		applyErr.Store(nil)
		sh.NotifyPersistedCommit()
		require.Eventually(t, func() bool {
			return sh.EngineAppliedLSN() == 1 && sh.LastApplyError() == nil && !sh.HasPendingApply()
		}, 2*time.Second, time.Millisecond)
		require.Zero(t, sh.OverlayBytes())

		_, val, err := sh.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("retry-val"), val)
	})
}

// =============================================================================
// 17. AppendTermBarrier No Deadlock With Concurrent Writes
// =============================================================================

func TestKVGroupContractAppendTermBarrierNoDeadlockWithConcurrentWrites(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 990)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(991)), h, nil)
		defer closeKVGroupAndHarness(t, sh, coord, h)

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
		require.Greater(t, succeeded.Load(), writesBeforeBarriers)
	})
}

// =============================================================================
// 18. Replica Full Catchup Under Live Writes
// =============================================================================

type kvGroupFlushHookStore struct {
	*KVGroup
	onAfterFlush func()
}

func (s *kvGroupFlushHookStore) FlushForSnapshot(ctx context.Context, snapLSN uint64, maxBytesPerSec int64) error {
	if err := s.KVGroup.FlushForSnapshot(ctx, snapLSN, maxBytesPerSec); err != nil {
		return err
	}
	if s.onAfterFlush != nil {
		s.onAfterFlush()
	}
	return nil
}

func TestKVGroupContractReplicaFullCatchupUnderLiveWrites(t *testing.T) {
	setupLiveCluster := func(t *testing.T, kind kvBackendKind, wrapPrimary func(*KVGroup) shardStore) (
		coord *MemCoordinator,
		shardID uint32,
		primaryID string,
		followerID string,
		pGroup *KVGroup,
		fGroup *KVGroup,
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
			RF:           2,
			NumRunShards: 1,
			NumKVShards:  1,
		})
		require.NoError(t, err)
		shardID = tbl.KVShardIDs[0]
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
		makeReplica := func(nodeID string, seed uint64, wrap func(*KVGroup) shardStore) (*KVGroup, *Replica) {
			h := newKVGroupConformHarness(t, kind, shardID, clk, seed+100)
			sh, wc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed)), h, func(c *KVGroupConfig) {
				c.NodeID = nodeID
				c.CommitTracking = true
			})
			var st shardStore = sh
			if wrap != nil {
				st = wrap(sh)
			}
			addr := nodeID + ":9000"
			rep, err := NewReplica(ReplicaConfig{
				ShardID:           shardID,
				Kind:              ShardKindKV,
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
				closeKVGroupAndHarness(t, sh, wc, h)
			})
			return sh, rep
		}

		pGroup, pRep = makeReplica(primaryID, 8101, wrapPrimary)
		fGroup, fRep = makeReplica(followerID, 8102, nil)

		ctx := context.Background()
		require.NoError(t, fRep.ApplyTable(ctx, tbl))
		require.NoError(t, pRep.ApplyTable(ctx, tbl))
		sent := pRep.OnReportSent()
		pRep.OnReportAck(sent, 30*time.Second, clk.NowMS())
		return
	}

	assertKVParity := func(t *testing.T, ctx context.Context, pGroup, fGroup *KVGroup, valKeys, listKeys []kvstore.Key) {
		t.Helper()
		for _, k := range valKeys {
			pm, pv, pErr := pGroup.Table().Get(ctx, k, nil)
			fm, fv, fErr := fGroup.Table().Get(ctx, k, nil)
			if errors.Is(pErr, kvstore.ErrNotFound) {
				require.ErrorIs(t, fErr, kvstore.ErrNotFound)
				continue
			}
			require.NoError(t, pErr)
			require.NoError(t, fErr)
			require.Equal(t, pm.Version, fm.Version)
			require.Equal(t, pv, fv)
		}
		for _, lk := range listKeys {
			pItems, pErr := pGroup.Table().Peek(ctx, lk, 0, kvstore.NoMaxSeq)
			fItems, fErr := fGroup.Table().Peek(ctx, lk, 0, kvstore.NoMaxSeq)
			require.NoError(t, pErr)
			require.NoError(t, fErr)
			require.Equal(t, pItems, fItems)
		}
	}

	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		t.Run("deterministic_advance_between_flush_and_pin", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			var hookGroup *KVGroup
			var hookOnce sync.Once
			var advancedAfterFlush atomic.Bool
			kBetween1 := kvTestKey(t, kvstore.KindValue, "live", "between-1")
			kBetween2 := kvTestKey(t, kvstore.KindValue, "live", "between-2")
			kBetweenList := kvTestKey(t, kvstore.KindList, "live", "between-list")

			coord, shardID, primaryID, followerID, pGroup, fGroup, pRep, fRep := setupLiveCluster(t, kind, func(sh *KVGroup) shardStore {
				hookGroup = sh
				return &kvGroupFlushHookStore{
					KVGroup: sh,
					onAfterFlush: func() {
						hookOnce.Do(func() {
							_, err := hookGroup.Table().Set(ctx, kvstore.SetReq{Key: kBetween1, Value: []byte("mid-catchup-1")})
							require.NoError(t, err)
							_, err = hookGroup.Table().Set(ctx, kvstore.SetReq{Key: kBetween2, Value: bytes.Repeat([]byte("M"), 20<<10)})
							require.NoError(t, err)
							_, err = hookGroup.Table().Push(ctx, kvstore.PushReq{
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
			_, err := pGroup.Table().Set(ctx, kvstore.SetReq{Key: kBefore, Value: []byte("initial")})
			require.NoError(t, err)

			require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8103))))
			require.True(t, advancedAfterFlush.Load())
			require.Eventually(t, func() bool {
				row, _ := coord.Table().Shard(shardID)
				return slices.Contains(row.InSync, followerID)
			}, 3*time.Second, 5*time.Millisecond)
			require.False(t, fGroup.NeedsCatchup())
			require.Zero(t, pRep.ActiveCatchupSessions())

			kAfter := kvTestKey(t, kvstore.KindValue, "live", "after")
			_, err = pGroup.Table().Set(ctx, kvstore.SetReq{Key: kAfter, Value: []byte("post-catchup")})
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				return fGroup.CommittedLSN() >= pGroup.CommittedLSN()
			}, 3*time.Second, 5*time.Millisecond)

			assertKVParity(t, ctx, pGroup, fGroup,
				[]kvstore.Key{kBefore, kBetween1, kBetween2, kAfter},
				[]kvstore.Key{kBetweenList},
			)
		})

		t.Run("concurrent_live_writes", func(t *testing.T) {
			if lockrank.Enabled {
				t.Skip("lockrank slows lock acquisition so four live writers do not drain in 5s")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			coord, shardID, primaryID, followerID, pGroup, fGroup, pRep, fRep := setupLiveCluster(t, kind, nil)

			const numWorkers = 4
			const keysPerWorker = 8
			valKeys := make([]kvstore.Key, 0, numWorkers*keysPerWorker)
			listKeys := make([]kvstore.Key, numWorkers)
			for w := range numWorkers {
				listKeys[w] = kvTestKey(t, kvstore.KindList, "live", fmt.Sprintf("list-%d", w))
				for j := range keysPerWorker {
					k := kvTestKey(t, kvstore.KindValue, "live", fmt.Sprintf("w%d-k%d", w, j))
					valKeys = append(valKeys, k)
					_, err := pGroup.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("seed")})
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
							if _, err := pGroup.Table().Set(ctx, kvstore.SetReq{Key: k, Value: val}); err != nil {
								errCh <- fmt.Errorf("worker %d Set(%d): %w", worker, iter, err)
								return
							}
						case 2:
							if _, err := pGroup.Table().Push(ctx, kvstore.PushReq{
								Key:  lk,
								Item: kvstore.Item{ID: fmt.Sprintf("w%d-i%d", worker, iter), Value: []byte("item")},
							}); err != nil {
								errCh <- fmt.Errorf("worker %d Push(%d): %w", worker, iter, err)
								return
							}
						case 3:
							if err := pGroup.Table().Delete(ctx, kvstore.DeleteReq{Key: k}); err != nil {
								errCh <- fmt.Errorf("worker %d Delete(%d): %w", worker, iter, err)
								return
							}
						case 4:
							if _, err := pGroup.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("recreated")}); err != nil {
								errCh <- fmt.Errorf("worker %d Set recreate(%d): %w", worker, iter, err)
								return
							}
						}
						totalWrites.Add(1)
					}
				}(w)
			}

			require.Eventually(t, func() bool {
				return totalWrites.Load() >= 20
			}, 5*time.Second, time.Millisecond)

			require.NoError(t, fRep.RunFullCatchup(ctx, primaryID+":9000", sim.NewSimFS(sim.NewRand(8104))))
			require.Eventually(t, func() bool {
				row, _ := coord.Table().Shard(shardID)
				return slices.Contains(row.InSync, followerID)
			}, 5*time.Second, 5*time.Millisecond)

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
				return fGroup.CommittedLSN() >= pGroup.CommittedLSN() && fGroup.AppliedLSN() >= pGroup.CommittedLSN()
			}, 5*time.Second, 5*time.Millisecond)
			require.False(t, fGroup.NeedsCatchup())
			require.Zero(t, pRep.ActiveCatchupSessions())

			assertKVParity(t, ctx, pGroup, fGroup, valKeys, listKeys)
		})
	})
}

// =============================================================================
// 19. Finish Fails After Fence, Truncate, and LSN Reuse
// =============================================================================

func TestKVGroupContractFinishFailsAfterFenceTruncateAndLSNReuse(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8200)
	sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8201)), h, func(c *KVGroupConfig) {
		c.CommitTracking = true
	})
	defer closeKVGroupAndHarness(t, sh, coord, h)

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "base")
	k2 := kvTestKey(t, kvstore.KindValue, "ns", "reuse")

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

	anchorTerm, anchorLSN, _, anchorHash := sh.WALState()
	require.Equal(t, uint64(1), anchorLSN)

	part := sh.partition(defaultKVPartitionIDForGroup(kvTestShard))
	require.NotNil(t, part)
	pLog := part.log
	staged, err := pLog.Stage(makeKVGroupEnvelopePayload(t, kvTestShard, 2, kvengine.Mutation{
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

	finishErr := pLog.Finish(ctx, staged)
	require.ErrorIs(t, finishErr, engine.ErrMutationOutcomeUnknown)
	require.ErrorIs(t, finishErr, engine.ErrFenced)

	_, val, err := sh.Table().Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("replacement"), val)
}

// =============================================================================
// 20. Old Table Cannot Stage After ResetFromSnapshot
// =============================================================================

func TestKVGroupContractOldTableCannotStageAfterResetFromSnapshot(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8201)
	sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8202)), h, func(c *KVGroupConfig) {
		c.DeferEngineApply = true
	})
	defer closeKVGroupAndHarness(t, sh, coord, h)

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "before")
	k2 := kvTestKey(t, kvstore.KindValue, "ns", "stale-caller")

	oldTbl := sh.Table()
	_, err := oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)

	installEmptyKVGroupSnapshot(t, clk, kvBackendMem, 8203, sh, nil)

	newTbl := sh.Table()
	require.NotSame(t, oldTbl, newTbl)

	_, err = oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("ghost")})
	require.ErrorIs(t, err, engine.ErrFenced)
	require.False(t, errors.Is(err, engine.ErrMutationOutcomeUnknown), "rejection must happen in Stage before appending to WAL")

	_, dur, staged, _ := sh.WALState()
	require.Equal(t, uint64(0), dur)
	require.Equal(t, uint64(0), staged)
	require.Equal(t, uint64(0), sh.wal.ShardStagedLSN(sh.GroupID()))
	_, _, err = newTbl.Get(ctx, k1, nil)
	require.ErrorIs(t, err, kvstore.ErrNotFound)

	_, err = newTbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("live")})
	require.NoError(t, err)
	_, val, err := newTbl.Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("live"), val)
}

// =============================================================================
// 21. Dropped Engine Behind Checkpoint Requires Catchup
// =============================================================================

func TestKVGroupContractDroppedEngineBehindCheckpointRequiresCatchup(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(8301))
	h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 8302)

	k1 := kvTestKey(t, kvstore.KindValue, "ns", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "ns", "k2")

	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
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
	closeKVGroupAndHarness(t, sh, coord, h)

	// Simulate losing the Pebble pool directory after wal.ckpt is durable.
	require.NoError(t, h.pebbleFS.RemoveAll(h.pebbleDir))

	sh2, coord2 := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.StartFenced = false
	})
	require.True(t, sh2.NeedsCatchup())
	require.True(t, sh2.IsFenced())
	marked, err := sh2.HasInstallMarker()
	require.NoError(t, err)
	require.True(t, marked)
	closeKVGroupAndHarness(t, sh2, coord2, h)

	// Subsequent restart before catchup completes must remain latched.
	sh3, coord3 := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.StartFenced = false
	})
	defer closeKVGroupAndHarness(t, sh3, coord3, h)
	require.True(t, sh3.NeedsCatchup())
	require.True(t, sh3.IsFenced())

	// Also verify WAL reset anchor ahead of engine marker refuses to serve.
	walFSReset := sim.NewSimFS(sim.NewRand(8303))
	wR, err := wal.Open(walFSReset, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	require.NoError(t, wR.AppendShardReset(kvTestShard, 1, 5, 0xabc))
	require.NoError(t, wR.Close())

	hReset := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 8304)
	shR, coordR := openKVTestGroup(t, clk, walFSReset, hReset, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.StartFenced = false
	})
	defer closeKVGroupAndHarness(t, shR, coordR, hReset)
	require.True(t, shR.NeedsCatchup())
	require.True(t, shR.IsFenced())
}

// =============================================================================
// 22. ResetFromSnapshot Requires Exact Applied LSN
// =============================================================================

func TestKVGroupContractResetFromSnapshotRequiresExactAppliedLSN(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ns", "exact-lsn")

		hp := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8311)
		primary, pCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8310)), hp, nil)
		defer closeKVGroupAndHarness(t, primary, pCoord, hp)

		_, err := primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		_, err = primary.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v2")})
		require.NoError(t, err)
		require.NoError(t, primary.FlushForSnapshot(ctx, 2, 0))

		pinID, snapLSN, files, unpin, err := primary.PinSnapshotWithHandle(2)
		require.NoError(t, err)
		require.Equal(t, uint64(2), snapLSN)
		defer unpin()

		transfer := func(dst *KVGroup) {
			require.NoError(t, dst.WipeForInstall())
			copyKVSnapshotFiles(t, primary, pinID, dst, files)
		}

		hf := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8313)
		follower, fCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8312)), hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer closeKVGroupAndHarness(t, follower, fCoord, hf)

		// Marker 2 < snapLSN 5 must be rejected without clearing install marker.
		transfer(follower)
		err = follower.ResetFromSnapshot(1, 5, 0x111)
		require.Error(t, err)
		require.True(t, follower.NeedsCatchup())
		marked, mErr := follower.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)

		// Marker 2 > snapLSN 1 must also be rejected without clearing install marker.
		transfer(follower)
		err = follower.ResetFromSnapshot(1, 1, 0x222)
		require.Error(t, err)
		require.True(t, follower.NeedsCatchup())
		marked, mErr = follower.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)

		// Exact match snapLSN == 2 succeeds and clears install marker.
		transfer(follower)
		require.NoError(t, follower.ResetFromSnapshot(1, 2, 0x333))
		require.False(t, follower.NeedsCatchup())
		marked, mErr = follower.HasInstallMarker()
		require.NoError(t, mErr)
		require.False(t, marked)
	})
}

// =============================================================================
// 23. WithTable Concurrent Install and Close (OSFS PebblePool)
// =============================================================================

func TestKVGroupContractWithTableConcurrentInstallAndClosePebble(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	poolDir := filepath.Join(t.TempDir(), "pebble-kv-pool")
	pool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           poolDir,
		FS:            vfs.Default,
		Class:         pebblepool.ClassKV,
		NumDBs:        1,
		MemTableBytes: 256 << 10,
		Clock:         clk,
	})
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	w, err := wal.Open(sim.NewSimFS(sim.NewRand(8320)), wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	coord := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = coord.Close() }()

	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:        kvTestShard,
		NodeID:         "n1",
		Clock:          clk,
		WALCoord:       coord,
		WAL:            w,
		PebbleDB:       pool.DBForGroup(kvTestShard),
		PebbleFS:       vfs.Default,
		SnapshotDir:    filepath.Join(t.TempDir(), "snap-meta"),
		CommitTracking: false,
	})
	require.NoError(t, err)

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

	for round := uint64(1); round <= 5; round++ {
		time.Sleep(10 * time.Millisecond)
		term, lsn, hash, fErr := sh.Fence()
		require.NoError(t, fErr)
		require.NoError(t, sh.FlushForSnapshot(ctx, lsn, 0))
		pinID, pinned, files, unpin, pErr := sh.PinSnapshotWithHandle(lsn)
		require.NoError(t, pErr)
		require.Equal(t, lsn, pinned)

		require.NoError(t, sh.WipeForInstall())
		copyKVSnapshotFiles(t, sh, pinID, sh, files)
		unpin()
		require.NoError(t, sh.ResetFromSnapshot(term+1, lsn, hash))
		sh.Unfence(term + 1)
	}

	require.NoError(t, sh.Close())
	stop.Store(true)
	wg.Wait()

	err = sh.WithTable(func(_ *kvengine.Table) error { return nil })
	require.ErrorIs(t, err, engine.ErrEngineClosed)

	select {
	case unexpected := <-errCh:
		t.Fatalf("unexpected WithTable error during install/close stress: %v", unexpected)
	default:
	}
}

// =============================================================================
// 24. Bounded Startup WAL Replay
// =============================================================================

func TestKVGroupContractBoundedStartupWALReplay(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		walFS := sim.NewSimFS(sim.NewRand(8340))
		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8341)

		sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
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
		crashKVGroup(t, sh, coord, walFS, h)

		const overlayBudget = int64(16 << 10)
		var spyMu sync.Mutex
		var batchLSNs []uint64
		var batchSizes []int
		sh2, coord2 := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.OverlayBytes = overlayBudget
			c.ApplyBatchBytes = 1 << 20
			c.wrapEngine = func(eng kvengine.Engine) kvengine.Engine {
				return &kvGroupContractWrapEngine{
					Engine:     eng,
					mu:         &spyMu,
					batchLSNs:  &batchLSNs,
					batchSizes: &batchSizes,
				}
			}
		})
		defer closeKVGroupAndHarness(t, sh2, coord2, h)

		spyMu.Lock()
		gotLSNs := slices.Clone(batchLSNs)
		gotSizes := slices.Clone(batchSizes)
		spyMu.Unlock()

		require.GreaterOrEqual(t, len(gotLSNs), 4, "expected incremental startup drain batches, got %v", gotLSNs)
		for i, sz := range gotSizes {
			require.LessOrEqual(t, int64(sz), overlayBudget, "startup replay batch %d (lsn %d) exceeded overlay budget", i, gotLSNs[i])
		}
		require.Zero(t, sh2.OverlayBytes())
		require.Equal(t, uint64(numKeys), sh2.EngineAppliedLSN())

		for i := range numKeys {
			_, got, err := sh2.Table().Get(ctx, keys[i], nil)
			require.NoError(t, err)
			require.Equal(t, vals[i], got)
		}
	})
}

// =============================================================================
// 25. Follower Overlay Budget Backpressure
// =============================================================================

func TestKVGroupContractFollowerOverlayBudgetBackpressure(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "bp", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "bp", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "bp", "k3")
		k4 := kvTestKey(t, kvstore.KindValue, "bp", "k4")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for _, k := range []kvstore.Key{k1, k2, k3, k4} {
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("z"), 1500)})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 4)

		var pressureHits atomic.Int64
		hf := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8351)
		f, fCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8350)), hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 6 << 10
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer closeKVGroupAndHarness(t, f, fCoord, hf)
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)

		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], recs[0].LSN))
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[1:2], recs[1].LSN))
		durableBefore := f.DurableLSN()
		require.Equal(t, recs[1].LSN, durableBefore)

		err = f.ApplyReplicatedWithCommit(recs[2:3], recs[2].LSN)
		require.ErrorIs(t, err, kvstore.ErrOverlayFull)
		require.Equal(t, durableBefore, f.DurableLSN(), "rejected batch must not append to WAL")
		require.LessOrEqual(t, f.OverlayBytes(), f.OverlayBudget())
		require.Positive(t, pressureHits.Load())

		require.NoError(t, fCoord.WAL().PersistCommittedAll())
		require.NoError(t, f.ApplyPersisted(durableBefore))
		require.Zero(t, f.OverlayBytes())

		require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], recs[3].LSN))
		require.Equal(t, recs[3].LSN, f.DurableLSN())
		_, val, err := f.Table().Get(ctx, k4, nil)
		require.NoError(t, err)
		require.Len(t, val, 1500)
	})
}

// =============================================================================
// 26. Follower Overlay Exact-Cost Backpressure (Zero WAL Divergence)
// =============================================================================

func TestKVGroupContractFollowerOverlayExactCostBackpressureNoDivergence(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		listKey := kvTestKey(t, kvstore.KindList, "bp_exact", "inbox")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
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

		firstCost := kvGroupBatchOverlayCost(t, recs[:4])
		secondCost := kvGroupBatchOverlayCost(t, recs[4:])
		tightBudget := firstCost + secondCost - 1

		var pressureHits atomic.Int64
		hf2 := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8358)
		f2, f2Coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8357)), hf2, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = tightBudget
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer closeKVGroupAndHarness(t, f2, f2Coord, hf2)

		barrierLSN, err := f2.AppendTermBarrier(1)
		require.NoError(t, err)
		fol := NewFollower(f2.ShardID(), f2, clk)
		fol.SetWAL(f2Coord.WAL())
		fol.UpdateMembership(1, 1)
		bTerm, bDur, _, bHash := f2.WALState()
		require.Equal(t, barrierLSN, bDur)
		require.Equal(t, uint64(1), bTerm)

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
		require.Equal(t, firstCost, f2.OverlayBytes())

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
		require.False(t, fol.NeedsCatchup())
		require.False(t, fol.HasFatalDivergence(), "WAL must not diverge ahead of overlay")
		require.Equal(t, prevDur, f2.DurableLSN(), "rejected batch must not reach follower WAL")
		require.Positive(t, pressureHits.Load())

		require.NoError(t, f2Coord.WAL().PersistCommittedAll())
		require.NoError(t, f2.ApplyPersisted(prevDur))
		require.Zero(t, f2.OverlayBytes())

		ack3 := fol.HandleBatch(batch2)
		require.True(t, ack3.OK, "retry after overlay drain err=%s", ack3.ErrMsg)
		require.Equal(t, recs[len(recs)-1].LSN, ack3.DurableLSN)
		require.Equal(t, secondCost, f2.OverlayBytes())

		items, err := f2.Table().Peek(ctx, listKey, 10, kvstore.NoMaxSeq)
		require.NoError(t, err)
		require.Len(t, items, 6)
	})
}

// =============================================================================
// 27. Overlapping Pinned Snapshot Reads
// =============================================================================

func TestKVGroupContractOverlappingPinnedSnapshotReads(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "overlap", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "overlap", "k2")

		hp := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8361)
		primary, pCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8360)), hp, nil)
		defer closeKVGroupAndHarness(t, primary, pCoord, hp)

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

		installFromPin := func(t *testing.T, seed uint64, pinID, snapLSN uint64, files []SnapshotFile) (*KVGroup, *wal.NodeWALCoordinator, *kvGroupConformHarness) {
			t.Helper()
			hf := newKVGroupConformHarness(t, kind, kvTestShard, clk, seed+1)
			f, fc := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(seed)), hf, func(c *KVGroupConfig) {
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
			return f, fc, hf
		}

		// Session 1 reads snapshot 1 EVEN WHILE session 2's newer pin is active.
		f1, fc1, hf1 := installFromPin(t, 8362, pinID1, snapLSN1, files1)
		defer closeKVGroupAndHarness(t, f1, fc1, hf1)
		_, got1, err := f1.Table().Get(ctx, k1, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v1"), got1)
		_, _, err = f1.Table().Get(ctx, k2, nil)
		require.ErrorIs(t, err, kvstore.ErrNotFound)

		// Session 2 reads snapshot 2.
		f2, fc2, hf2 := installFromPin(t, 8364, pinID2, snapLSN2, files2)
		defer closeKVGroupAndHarness(t, f2, fc2, hf2)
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

// =============================================================================
// 28. Stalled Flush & UnhealthyError Classification
// =============================================================================

func TestKVGroupContractStalledFlushAndUnhealthyError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	k1 := kvTestKey(t, kvstore.KindValue, "health", "k1")

	t.Run("stalled_reclaim_flush_times_out_without_marking_unhealthy", func(t *testing.T) {
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 8371)
		var hookMu sync.Mutex
		release := make(chan struct{})
		var unblockOnce sync.Once
		unblockFlush := func() { unblockOnce.Do(func() { close(release) }) }
		defer unblockFlush()
		onFlush := func() { <-release }

		pfs := &kvGroupOneShotFlushPebbleFS{
			FS:      h.pebbleFS,
			mu:      &hookMu,
			onFlush: &onFlush,
		}

		w, err := wal.Open(sim.NewSimFS(sim.NewRand(8370)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		pdb, _ := h.openPool(t, pfs)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:     h.groupID,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pdb,
			PebbleFS:    pfs,
			SnapshotDir: h.snapDir,
		})
		require.NoError(t, err)
		defer func() {
			unblockFlush()
			closeKVGroupAndHarness(t, sh, coord, h)
		}()

		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()
		err = sh.ReclaimWALContext(shortCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		// A slow flush timeout must NOT poison UnhealthyError.
		require.NoError(t, sh.UnhealthyError())

		// Healthy group must keep accepting replicated batches and promotion drains.
		require.NoError(t, sh.ApplyReplicatedWithCommit(nil, 1))
		require.NoError(t, sh.FlushPendingReplicatedContext(ctx))

		// Once the flush stall lifts, WAL reclaim succeeds and advances the checkpoint.
		unblockFlush()
		require.NoError(t, sh.ReclaimWALContext(ctx))
		require.NoError(t, sh.UnhealthyError())
	})

	t.Run("stalled_apply_flush_pending_times_out_without_marking_unhealthy", func(t *testing.T) {
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 8373)
		applyBlock := make(chan struct{})
		applyNotify := make(chan struct{}, 1)
		var unblockOnce sync.Once
		unblockApply := func() { unblockOnce.Do(func() { close(applyBlock) }) }

		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8372)), h, func(c *KVGroupConfig) {
			c.DeferEngineApply = true
			c.wrapEngine = func(inner kvengine.Engine) kvengine.Engine {
				return &kvGroupContractWrapEngine{
					Engine:      inner,
					applyBlock:  applyBlock,
					applyNotify: applyNotify,
				}
			}
		})
		defer func() {
			unblockApply()
			closeKVGroupAndHarness(t, sh, coord, h)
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

	t.Run("real_flush_io_error_surfaces_in_unhealthy_and_latches", func(t *testing.T) {
		ioErr := fmt.Errorf("disk I/O error: %w", io.ErrUnexpectedEOF)
		faultFS := &pebblePermanentFaultFS{
			FS:  vfs.NewCrashableMem(),
			err: ioErr,
		}
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 8376)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(8377)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		pdb, _ := h.openPool(t, faultFS)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:     h.groupID,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pdb,
			PebbleFS:    faultFS,
			SnapshotDir: h.snapDir,
		})
		require.NoError(t, err)
		defer closeKVGroupAndHarness(t, sh, coord, h)

		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		faultFS.fail.Store(true)
		err = sh.ReclaimWALContext(ctx)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.UnhealthyError(), io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.ApplyReplicatedWithCommit(nil, 1), io.ErrUnexpectedEOF)

		// Fatal storage I/O error stays latched even after the underlying fault clears
		// (health clears only on a completed snapshot install).
		faultFS.fail.Store(false)
		require.ErrorIs(t, sh.ReclaimWALContext(ctx), io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.UnhealthyError(), io.ErrUnexpectedEOF)
	})

	t.Run("engine_background_error_surfaces_in_unhealthy", func(t *testing.T) {
		diskErr := errors.New("pebble background compaction IO error")
		faultFS := &pebblePermanentFaultFS{
			FS:  vfs.NewCrashableMem(),
			err: diskErr,
		}
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool-bg-err",
			FS:            faultFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 64 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(8374)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:     kvTestShard,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pool.DBForGroup(kvTestShard),
			PebbleFS:    faultFS,
			SnapshotDir: "shard-bg-err/kv",
		})
		require.NoError(t, err)
		defer func() {
			_ = sh.Close()
			_ = pool.Close()
			_ = coord.Close()
		}()

		require.NoError(t, sh.UnhealthyError())
		faultFS.fail.Store(true)
		// Write enough data to trigger a Pebble background memtable flush that hits faultFS.
		bigVal := bytes.Repeat([]byte("b"), 48<<10)
		for i := range 4 {
			k := kvTestKey(t, kvstore.KindValue, "bg", fmt.Sprintf("k-%d", i))
			_, wErr := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: bigVal})
			if wErr != nil {
				break
			}
		}
		require.Eventually(t, func() bool {
			return errors.Is(sh.UnhealthyError(), diskErr)
		}, 3*time.Second, 5*time.Millisecond, "Pebble background error must surface in KVGroup.UnhealthyError")
		require.ErrorIs(t, sh.ApplyReplicatedWithCommit(nil, 1), diskErr)
	})
}

// =============================================================================
// 29. Truncate Requires Fencing & Preserves Acknowledged Writes
// =============================================================================

func TestKVGroupContractTruncateRequiresFencingAndPreservesAckedWrites(t *testing.T) {
	t.Run("unfenced_primary_rejects_truncate_and_loses_zero_acked_writes", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8401)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8400)), h, nil)
		defer closeKVGroupAndHarness(t, sh, coord, h)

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
				h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8405)
				sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8404)), h, func(c *KVGroupConfig) {
					c.CommitTracking = true
				})
				defer closeKVGroupAndHarness(t, sh, coord, h)

				kAnchor := kvTestKey(t, kvstore.KindValue, "inflight", "anchor")
				kTarget := kvTestKey(t, kvstore.KindValue, "inflight", "target")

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

				staleErr := <-staleDone
				require.ErrorIs(t, staleErr, engine.ErrMutationOutcomeUnknown)
				require.ErrorIs(t, staleErr, engine.ErrFenced)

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

// =============================================================================
// 30. Finish Rejects Term Mismatch
// =============================================================================

func TestKVGroupContractFinishRejectsTermMismatch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	k1 := kvTestKey(t, kvstore.KindValue, "term-guard", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "term-guard", "k2")

	t.Run("direct_finish_after_term_advance_without_fence_or_stagegen_bump", func(t *testing.T) {
		h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8410)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8410)), h, func(c *KVGroupConfig) {
			c.CommitTracking = true
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)

		require.NotNil(t, sh.Table())
		part := sh.partition(defaultKVPartitionIDForGroup(sh.GroupID()))
		require.NotNil(t, part)
		payload := makeKVGroupEnvelopePayload(t, sh.GroupID(), 1, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k1,
			Meta:  kvstore.Meta{Version: 1, ValueLen: 2},
			Value: []byte("v1"),
		})
		staged, err := part.log.Stage(payload)
		require.NoError(t, err)
		require.Equal(t, uint64(1), staged.Record.Term)

		genBefore := sh.rt.StageGen()
		sh.SetTerm(2)
		require.Equal(t, genBefore, sh.rt.StageGen())
		require.False(t, sh.IsFenced())
		sh.SetCommittedLSN(staged.LSN)

		err = part.log.Finish(ctx, staged)
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, engine.ErrFenced)
	})

	t.Run("commit_wait_wakes_and_rejects_after_term_advance", func(t *testing.T) {
		h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8411)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8411)), h, func(c *KVGroupConfig) {
			c.CommitTracking = true
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)

		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)

		require.NotNil(t, sh.Table())
		part := sh.partition(defaultKVPartitionIDForGroup(sh.GroupID()))
		require.NotNil(t, part)
		payload := makeKVGroupEnvelopePayload(t, sh.GroupID(), 1, kvengine.Mutation{
			Op:    kvengine.OpPut,
			Key:   k2,
			Meta:  kvstore.Meta{Version: 1, ValueLen: 2},
			Value: []byte("v2"),
		})
		staged, err := part.log.Stage(payload)
		require.NoError(t, err)
		require.Equal(t, uint64(1), staged.Record.Term)

		finishDone := make(chan error, 1)
		go func() {
			finishDone <- part.log.Finish(ctx, staged)
		}()

		require.Eventually(t, func() bool {
			return sh.DurableLSN() >= staged.LSN
		}, 2*time.Second, time.Millisecond)
		select {
		case err := <-finishDone:
			t.Fatalf("Finish returned before commit/term change: %v", err)
		case <-time.After(10 * time.Millisecond):
		}

		sh.SetTerm(2)
		sh.SetCommittedLSN(staged.LSN)

		err = <-finishDone
		require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, err, engine.ErrFenced)
	})
}

// =============================================================================
// 31. StageGen Detects Reset, Truncate, and SnapshotInstall
// =============================================================================

func TestKVGroupContractStageGenDetectsResetTruncateAndInstall(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	kAnchor := kvTestKey(t, kvstore.KindValue, "gen-guard", "anchor")
	kStale := kvTestKey(t, kvstore.KindValue, "gen-guard", "stale")

	cases := []struct {
		name string
		op   func(t *testing.T, sh *KVGroup, anchorTerm, anchorLSN, anchorHash uint64)
	}{
		{
			name: "AppendShardReset",
			op: func(t *testing.T, sh *KVGroup, anchorTerm, anchorLSN, anchorHash uint64) {
				require.NoError(t, sh.AppendShardReset(anchorTerm, anchorLSN, anchorHash))
			},
		},
		{
			name: "TruncateWAL",
			op: func(t *testing.T, sh *KVGroup, anchorTerm, anchorLSN, anchorHash uint64) {
				_, _, _, err := sh.Fence()
				require.NoError(t, err)
				require.NoError(t, sh.TruncateWAL(anchorTerm, anchorLSN, anchorHash))
				require.NoError(t, sh.RebuildFromWAL(anchorLSN))
				sh.Unfence(anchorTerm)
			},
		},
		{
			name: "TruncateUnappliedSuffix",
			op: func(t *testing.T, sh *KVGroup, anchorTerm, anchorLSN, anchorHash uint64) {
				_, _, _, err := sh.Fence()
				require.NoError(t, err)
				require.NoError(t, sh.TruncateUnappliedSuffix(anchorLSN, anchorTerm, anchorHash))
				sh.Unfence(anchorTerm)
			},
		},
		{
			name: "SnapshotInstall",
			op: func(t *testing.T, sh *KVGroup, anchorTerm, anchorLSN, anchorHash uint64) {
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
			h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8420+uint64(idx))
			sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8420+uint64(idx))), h, func(c *KVGroupConfig) {
				c.CommitTracking = true
			})
			defer closeKVGroupAndHarness(t, sh, coord, h)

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

			part := sh.partition(defaultKVPartitionIDForGroup(sh.GroupID()))
			require.NotNil(t, part)
			staged, err := part.log.Stage(makeKVGroupEnvelopePayload(t, sh.GroupID(), 2, kvengine.Mutation{
				Op:    kvengine.OpPut,
				Key:   kStale,
				Meta:  kvstore.Meta{Version: 1, ValueLen: 5},
				Value: []byte("stale"),
			}))
			require.NoError(t, err)
			genBefore := sh.rt.StageGen()

			tc.op(t, sh, anchorTerm, anchorLSN, anchorHash)
			require.Greater(t, sh.rt.StageGen(), genBefore)
			require.Equal(t, anchorTerm, sh.Term())
			require.False(t, sh.IsFenced())

			sh.SetCommittedLSN(staged.LSN)
			err = part.log.Finish(ctx, staged)
			require.ErrorIs(t, err, engine.ErrMutationOutcomeUnknown)
			require.ErrorIs(t, err, engine.ErrFenced)
		})
	}
}

// =============================================================================
// 32. Finish With ReplicationHook Across Truncate
// =============================================================================

func TestKVGroupContractFinishWithReplicationHookAcrossTruncate(t *testing.T) {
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
			h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 8430)
			sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8430)), h, func(c *KVGroupConfig) {
				c.CommitTracking = commitTracking
			})
			defer closeKVGroupAndHarness(t, sh, coord, h)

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

			staleDone := make(chan error, 1)
			go func() {
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: kTarget, Value: []byte("stale-hook-write")})
				staleDone <- err
			}()

			stagedLSN := <-hookEntered
			require.Equal(t, uint64(2), stagedLSN)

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

// =============================================================================
// 33. Overlay Full Commit Deadlock Breaks & Drains
// =============================================================================

func TestKVGroupContractOverlayFullCommitDeadlockBreaksAndDrains(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k2")
		k3 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k3")
		k4 := kvTestKey(t, kvstore.KindValue, "ov_deadlock", "k4")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for _, k := range []kvstore.Key{k1, k2, k3, k4} {
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("d"), 1500)})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 4)

		var pressureHits atomic.Int64
		hf := newKVGroupConformHarness(t, kind, kvTestShard, clk, 8391)
		f, fCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(8390)), hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 6 << 10
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer closeKVGroupAndHarness(t, f, fCoord, hf)
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)

		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:1], 0))
		require.NoError(t, f.ApplyReplicatedWithCommit(recs[1:2], 0))
		durableBefore := f.DurableLSN()
		require.Equal(t, recs[1].LSN, durableBefore)
		require.Zero(t, f.CommittedLSN())
		require.Zero(t, fCoord.WAL().CommittedLSN(f.ShardID()))

		pressureBefore := pressureHits.Load()
		err = f.ApplyReplicatedWithCommit(recs[2:3], recs[2].LSN)
		require.ErrorIs(t, err, kvstore.ErrOverlayFull)
		require.Equal(t, durableBefore, f.DurableLSN())
		require.Zero(t, f.CommittedLSN())
		require.Zero(t, fCoord.WAL().CommittedLSN(f.ShardID()))
		require.Greater(t, pressureHits.Load(), pressureBefore)

		require.NoError(t, f.ApplyReplicatedWithCommit(nil, durableBefore))
		require.Equal(t, durableBefore, f.CommittedLSN())
		require.NoError(t, fCoord.WAL().PersistCommittedAll())
		f.NotifyPersistedCommit()
		require.Eventually(t, func() bool {
			return f.OverlayBytes() == 0 && f.EngineAppliedLSN() >= durableBefore
		}, 3*time.Second, 2*time.Millisecond)

		require.NoError(t, f.ApplyReplicatedWithCommit(recs[2:], recs[3].LSN))
		require.Equal(t, recs[3].LSN, f.DurableLSN())
		require.Equal(t, recs[3].LSN, f.CommittedLSN())

		_, val, err := f.Table().Get(ctx, k4, nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte("d"), 1500), val)
	})
}

// =============================================================================
// 34. ApplyPersisted Does Not Clobber Reset AppliedLSN
// =============================================================================

func TestKVGroupContractApplyPersistedDoesNotClobberResetAppliedLSN(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		t.Run("wipe_for_install_keeps_applied_lsn_zero", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			var hookMu sync.Mutex
			var onApply func()
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9101)
			sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9102)), h, func(c *KVGroupConfig) {
				c.DeferEngineApply = true
				c.wrapEngine = func(inner kvengine.Engine) kvengine.Engine {
					return &kvGroupContractWrapEngine{
						Engine:  inner,
						mu:      &hookMu,
						onApply: &onApply,
					}
				}
			})
			defer closeKVGroupAndHarness(t, sh, coord, h)

			for i := 1; i <= 3; i++ {
				k := kvTestKey(t, kvstore.KindValue, "ns", fmt.Sprintf("k-%d", i))
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte(fmt.Sprintf("v-%d", i))})
				require.NoError(t, err)
			}
			require.NoError(t, coord.WAL().PersistCommittedAll())
			require.Equal(t, uint64(0), sh.AppliedLSN())

			postApplyEntered := make(chan struct{})
			postApplyRelease := make(chan struct{})
			hookMu.Lock()
			onApply = func() {
				close(postApplyEntered)
				<-postApplyRelease
			}
			hookMu.Unlock()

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

			select {
			case err := <-wipeDone:
				t.Fatalf("WipeForInstall returned early before apply released applyInFlight (err=%v)", err)
			case <-time.After(50 * time.Millisecond):
			}

			close(postApplyRelease)
			<-afterUnlockEntered
			sh.afterApplyHook.Store(nil)

			select {
			case err := <-wipeDone:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("WipeForInstall timed out waiting for drained apply")
			}
			require.Equal(t, uint64(0), sh.AppliedLSN())

			close(afterUnlockRelease)
			require.NoError(t, <-applyDone)
			require.Equal(t, uint64(0), sh.AppliedLSN())
		})

		t.Run("reset_from_snapshot_at_lower_lsn_not_clobbered", func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9103)
			sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9104)), h, func(c *KVGroupConfig) {
				c.DeferEngineApply = true
			})
			defer closeKVGroupAndHarness(t, sh, coord, h)

			for i := 1; i <= 3; i++ {
				k := kvTestKey(t, kvstore.KindValue, "ns", fmt.Sprintf("pre-%d", i))
				_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("pre-reset")})
				require.NoError(t, err)
			}
			require.NoError(t, coord.WAL().PersistCommittedAll())

			srcH := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9105)
			srcSh, srcCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9106)), srcH, nil)
			defer closeKVGroupAndHarness(t, srcSh, srcCoord, srcH)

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

// =============================================================================
// 35. ApplyReplicatedWithTruncate Respects Overlay Budget & Payload Validation Before WAL
// =============================================================================

func TestKVGroupContractApplyReplicatedWithTruncateRespectsOverlayBudgetBeforeWAL(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))

		keys := make([]kvstore.Key, 7)
		for i := range keys {
			keys[i] = kvTestKey(t, kvstore.KindValue, "trunc_bp", fmt.Sprintf("k%d", i+1))
		}
		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			for i, k := range keys {
				val := bytes.Repeat([]byte{byte('a' + i)}, 1500)
				_, err := tbl.Set(ctx, kvstore.SetReq{Key: k, Value: val})
				require.NoError(t, err)
			}
		})
		require.Len(t, recs, 7)

		oneCost := kvGroupBatchOverlayCost(t, recs[:1])
		require.Positive(t, oneCost)

		// Budget contains 6 records: 5 pre-filled + room for 1 more, NOT 2 more.
		var pressureHits atomic.Int64
		hf := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9301)
		f, fCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9300)), hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
			c.OverlayBytes = 6 * oneCost
			c.OnOverlayPressure = func() { pressureHits.Add(1) }
		})
		defer closeKVGroupAndHarness(t, f, fCoord, hf)
		_, err := f.AppendTermBarrier(1)
		require.NoError(t, err)

		require.NoError(t, f.ApplyReplicatedWithCommit(recs[:5], recs[4].LSN))
		require.Equal(t, recs[4].LSN, f.DurableLSN())
		require.Equal(t, 5*oneCost, f.OverlayBytes())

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
		require.Equal(t, recs[4].LSN, f.DurableLSN())
		require.NoError(t, f.UnhealthyError())

		var walLSNs []uint64
		var sawTrunc bool
		require.NoError(t, fCoord.WAL().ReplayShardRange(kvTestShard, 1, 0, func(r wal.Record) error {
			if r.Type == wal.RecShardTruncate {
				sawTrunc = true
			}
			walLSNs = append(walLSNs, r.LSN)
			return nil
		}))
		require.False(t, sawTrunc)
		require.NotContains(t, walLSNs, rec6.LSN)
		require.NotContains(t, walLSNs, rec7.LSN)

		require.NoError(t, fCoord.WAL().PersistCommittedAll())
		require.NoError(t, f.ApplyPersisted(recs[4].LSN))
		require.Zero(t, f.OverlayBytes())

		require.NoError(t, f.ApplyReplicatedWithCommit(truncBatch, rec7.LSN))
		require.Equal(t, rec7.LSN, f.DurableLSN())
		_, got6, err := f.Table().Get(ctx, keys[5], nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{'f'}, 1500), got6)
		_, got7, err := f.Table().Get(ctx, keys[6], nil)
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{'g'}, 1500), got7)

		// Corrupt RecPartitionBatch payloads (both bad envelope and bad inner KV payload)
		// must be rejected BEFORE WAL append even when DeferEngineApply is false.
		hs := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9303)
		standalone, sCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9302)), hs, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = false
		})
		defer closeKVGroupAndHarness(t, standalone, sCoord, hs)
		_, err = standalone.AppendTermBarrier(1)
		require.NoError(t, err)
		require.NoError(t, standalone.ApplyReplicatedWithCommit(recs[:1], recs[0].LSN))
		beforeBad := standalone.DurableLSN()

		badEnvRec := recs[1]
		badEnvRec.Payload = []byte{0xff, 0x01, 0x02}
		err = standalone.ApplyReplicatedWithCommit([]wal.Record{badEnvRec}, badEnvRec.LSN)
		require.ErrorIs(t, err, partition.ErrInvalidEnvelope)
		require.Equal(t, beforeBad, standalone.DurableLSN(), "corrupt envelope must not be appended to WAL")

		badInnerEnv, encErr := partition.EncodeEnvelope(partition.MutationEnvelope{
			PartitionID:    defaultKVPartitionIDForGroup(kvTestShard),
			OwnershipEpoch: 1,
			FirstSeq:       2,
			BatchCount:     1,
			Payload:        []byte{0xff, 0x01, 0x02},
		})
		require.NoError(t, encErr)
		badInnerRec := recs[1]
		badInnerRec.Payload = badInnerEnv
		err = standalone.ApplyReplicatedWithCommit([]wal.Record{badInnerRec}, badInnerRec.LSN)
		require.ErrorIs(t, err, kvengine.ErrBadPayload)
		require.Equal(t, beforeBad, standalone.DurableLSN(), "corrupt inner KV payload must not be appended to WAL")
	})
}

// =============================================================================
// 36. Global-LSN Multi-Group Reclaim & Reopen Preserves Data
// =============================================================================

func TestKVGroupContractGlobalLSNMultiGroupReclaimReopenPreservesData(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	const (
		group1ID uint32 = 1
		group2ID uint32 = 2
	)

	t.Run("multi_group_reclaim_recovers_cleanly", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9310))
		pfs := vfs.NewCrashableMem()
		const poolDir = "pebble-global-pool"

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           poolDir,
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        2,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)

		g1, err := OpenKVGroup(KVGroupConfig{
			GroupID:     group1ID,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pool.DBForGroup(group1ID),
			PebbleFS:    pfs,
			SnapshotDir: "g1/kv",
		})
		require.NoError(t, err)

		g2, err := OpenKVGroup(KVGroupConfig{
			GroupID:     group2ID,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pool.DBForGroup(group2ID),
			PebbleFS:    pfs,
			SnapshotDir: "g2/kv",
		})
		require.NoError(t, err)

		for i := 1; i <= 10; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s1", fmt.Sprintf("k-%d", i))
			_, err := g1.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte(fmt.Sprintf("v1-%d", i))})
			require.NoError(t, err)
		}
		require.Equal(t, uint64(10), g1.DurableLSN())
		require.NoError(t, g1.ReclaimWAL())

		for i := 11; i <= 100; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s2", fmt.Sprintf("k-%d", i))
			_, err := g2.Table().Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("x"), 128)})
			require.NoError(t, err)
		}
		require.Equal(t, uint64(100), g2.DurableLSN())
		require.NoError(t, g2.ReclaimWAL())
		require.NoError(t, w.SealActiveSegment())
		reclaimed, err := coord.Reclaim(0)
		require.NoError(t, err)
		require.Positive(t, reclaimed)
		require.Equal(t, uint64(11), w.Checkpoint(group1ID))
		require.GreaterOrEqual(t, w.OldestRetainedLSN(), uint64(101))

		kPost := kvTestKey(t, kvstore.KindValue, "s1", "post-reclaim")
		_, err = g1.Table().Set(ctx, kvstore.SetReq{Key: kPost, Value: []byte("v-post")})
		require.NoError(t, err)
		require.GreaterOrEqual(t, g1.DurableLSN(), uint64(101))

		require.NoError(t, g1.Close())
		require.NoError(t, g2.Close())
		require.NoError(t, pool.Close())
		require.NoError(t, coord.Close())

		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		defer func() { _ = coord2.Close() }()

		pool2, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           poolDir,
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        2,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		defer func() { _ = pool2.Close() }()

		g1Reopen, err := OpenKVGroup(KVGroupConfig{
			GroupID:     group1ID,
			Clock:       clk,
			WALCoord:    coord2,
			PebbleDB:    pool2.DBForGroup(group1ID),
			PebbleFS:    pfs,
			SnapshotDir: "g1/kv",
		})
		require.NoError(t, err)
		defer func() { _ = g1Reopen.Close() }()

		require.False(t, g1Reopen.NeedsCatchup(), "legitimate multi-group reclamation must not trigger catchup")
		for i := 1; i <= 10; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s1", fmt.Sprintf("k-%d", i))
			_, got, err := g1Reopen.Table().Get(ctx, k, nil)
			require.NoError(t, err)
			require.Equal(t, []byte(fmt.Sprintf("v1-%d", i)), got)
		}
		_, gotPost, err := g1Reopen.Table().Get(ctx, kPost, nil)
		require.NoError(t, err)
		require.Equal(t, []byte("v-post"), gotPost)
	})

	t.Run("genuine_missing_prefix_without_checkpoint_still_refuses", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9311))
		pfs := vfs.NewCrashableMem()
		const poolDir = "pebble-global-missing"

		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(false), wal.WithSegmentBytes(4<<10))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)

		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           poolDir,
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)

		g, err := OpenKVGroup(KVGroupConfig{
			GroupID:     group1ID,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pool.DBForGroup(group1ID),
			PebbleFS:    pfs,
			SnapshotDir: "g1/kv",
		})
		require.NoError(t, err)

		for i := 1; i <= 50; i++ {
			k := kvTestKey(t, kvstore.KindValue, "s1", fmt.Sprintf("gap-%d", i))
			_, err := g.Table().Set(ctx, kvstore.SetReq{Key: k, Value: bytes.Repeat([]byte("y"), 128)})
			require.NoError(t, err)
		}
		require.NoError(t, g.Close())
		require.NoError(t, pool.Close())
		require.NoError(t, coord.Close())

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
		require.Equal(t, uint64(0), w2.Checkpoint(group1ID))
		require.Greater(t, w2.OldestRetainedLSN(), uint64(1))

		pool2, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           poolDir,
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		defer func() { _ = pool2.Close() }()

		g2, err := OpenKVGroup(KVGroupConfig{
			GroupID:     group1ID,
			Clock:       clk,
			WALCoord:    coord2,
			PebbleDB:    pool2.DBForGroup(group1ID),
			PebbleFS:    pfs,
			SnapshotDir: "g1/kv",
		})
		require.NoError(t, err)
		defer func() { _ = g2.Close() }()

		require.True(t, g2.NeedsCatchup(), "genuine missing prefix in global-LSN mode must refuse and require catchup")
		require.True(t, g2.IsFenced())
	})
}

// =============================================================================
// 37. FlushForSnapshot Refuses Uncommitted LSN
// =============================================================================

func TestKVGroupContractFlushForSnapshotRefusesUncommittedLSN(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "flush_guard", "k1")
		k2 := kvTestKey(t, kvstore.KindValue, "flush_guard", "k2")

		recs := kvGroupPrimaryRecords(t, clk, kind, func(ctx context.Context, tbl *kvengine.Table) {
			_, err := tbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
			require.NoError(t, err)
			_, err = tbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
			require.NoError(t, err)
		})
		require.Len(t, recs, 2)

		h := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9321)
		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9320)), h, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.DeferEngineApply = true
		})
		defer closeKVGroupAndHarness(t, sh, coord, h)
		_, err := sh.AppendTermBarrier(1)
		require.NoError(t, err)

		require.NoError(t, sh.ApplyReplicatedWithCommit(recs, recs[0].LSN))
		require.Equal(t, recs[1].LSN, sh.DurableLSN())
		require.Equal(t, recs[0].LSN, sh.CommittedLSN())

		err = sh.FlushForSnapshot(ctx, recs[1].LSN, 0)
		require.ErrorIs(t, err, ErrCatchupAborted)
		require.Equal(t, recs[0].LSN, sh.CommittedLSN())
		require.Less(t, coord.WAL().PersistedCommittedLSN(kvTestShard), recs[1].LSN)
		require.Less(t, sh.EngineAppliedLSN(), recs[1].LSN)

		require.NoError(t, sh.FlushForSnapshot(ctx, recs[0].LSN, 0))
		require.Equal(t, recs[0].LSN, sh.EngineAppliedLSN())
		require.Equal(t, recs[0].LSN, coord.WAL().PersistedCommittedLSN(kvTestShard))

		sh.SetCommittedLSN(recs[1].LSN)
		require.NoError(t, sh.FlushForSnapshot(ctx, recs[1].LSN, 0))
		require.Equal(t, recs[1].LSN, sh.EngineAppliedLSN())
		require.Equal(t, recs[1].LSN, coord.WAL().PersistedCommittedLSN(kvTestShard))
	})
}

// =============================================================================
// 38. AbortSnapshotInstall After CommitInstall Does Not Mount Unverified DB
// =============================================================================

func TestKVGroupContractAbortSnapshotInstallAfterCommitInstallDoesNotMountUnverifiedDB(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		k1 := kvTestKey(t, kvstore.KindValue, "abort_after_commit", "k1")

		hp := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9331)
		primary, pCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9330)), hp, nil)
		defer closeKVGroupAndHarness(t, primary, pCoord, hp)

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
		hf := newKVGroupConformHarness(t, kind, kvTestShard, clk, 9333)
		follower, fCoord := openKVTestGroup(t, clk, fWALFS, hf, func(c *KVGroupConfig) {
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

		// ResetFromSnapshot fails verification because applied LSN 2 != 5.
		err = follower.ResetFromSnapshot(1, 5, 0x111)
		require.Error(t, err)
		require.True(t, follower.NeedsCatchup())

		// AbortSnapshotInstall must wipe the unverified DB instead of mounting it.
		follower.AbortSnapshotInstall()
		require.True(t, follower.NeedsCatchup())
		marked, mErr := follower.HasInstallMarker()
		require.NoError(t, mErr)
		require.True(t, marked)
		require.Equal(t, uint64(0), follower.EngineAppliedLSN(), "aborted install must not mount unverified snapshot LSN")
		require.Nil(t, follower.Table(), "aborted install must not expose or lazily recreate table while NeedsCatchup")

		closeKVGroupAndHarness(t, follower, fCoord, hf)

		// Reopening after abort must also stay empty and latched on NeedsCatchup.
		reopened, rCoord := openKVTestGroup(t, clk, fWALFS, hf, func(c *KVGroupConfig) {
			c.CommitTracking = true
			c.StartFenced = true
		})
		defer closeKVGroupAndHarness(t, reopened, rCoord, hf)
		require.True(t, reopened.NeedsCatchup())
		require.Equal(t, uint64(0), reopened.EngineAppliedLSN())
		require.Nil(t, reopened.Table(), "reopened group must not expose or lazily recreate table while NeedsCatchup")
	})
}

// =============================================================================
// 39. CrashClone Drops Unsynced Pebble Memtable & Reopen Replays From WAL
// =============================================================================

func TestKVGroupContractHarnessCrashDropUnsyncedPebble(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9401))
	h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9402)

	// Verify CrashClone drops unsynced files on pebbleFS.
	f, err := h.pebbleFS.Create("unsynced-probe.tmp", vfs.WriteCategoryUnspecified)
	require.NoError(t, err)
	_, err = f.Write([]byte("ephemeral"))
	require.NoError(t, err)
	require.NoError(t, f.Close())
	h.pebbleFS = h.pebbleFS.CrashClone(vfs.CrashCloneCfg{UnsyncedDataPercent: 0})
	_, err = h.pebbleFS.Stat("unsynced-probe.tmp")
	require.ErrorIs(t, err, os.ErrNotExist)

	k1 := kvTestKey(t, kvstore.KindValue, "crash_probe", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "crash_probe", "k2")

	sh, coord := openKVTestGroup(t, clk, walFS, h, nil)
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("flushed-v1")})
	require.NoError(t, err)
	require.NoError(t, sh.ReclaimWAL())
	flushedLSN := sh.EngineAppliedLSN()
	require.Equal(t, uint64(1), flushedLSN)

	// Apply k2 to Pebble's memtable WITHOUT flushing to disk, then power-loss crash.
	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("unflushed-v2")})
	require.NoError(t, err)
	require.Equal(t, uint64(2), sh.EngineAppliedLSN())

	crashKVGroup(t, sh, coord, walFS, h)

	// Opening the raw pebblepool + kvpool directly on the crash-cloned FS must show
	// only the flushed LSN (k2 was dropped from the unflushed memtable).
	rawPool, err := pebblepool.Open(pebblepool.PoolConfig{
		Dir:           h.pebbleDir,
		FS:            h.pebbleFS,
		Class:         pebblepool.ClassKV,
		NumDBs:        1,
		MemTableBytes: 256 << 10,
		Clock:         clk,
	})
	require.NoError(t, err)
	rawDB := rawPool.DBForGroup(h.groupID)
	rawLSN, err := rawDB.CachedGroupAppliedLSN(h.groupID)
	require.NoError(t, err)
	require.Equal(t, flushedLSN, rawLSN)
	rawHandle, err := rawDB.OpenPartition(h.groupID, defaultKVPartitionIDForGroup(h.groupID))
	require.NoError(t, err)
	rawEng, err := kvpool.New(rawHandle)
	require.NoError(t, err)
	_, pin, ok, err := rawEng.Get(k2)
	require.NoError(t, err)
	pin.Release()
	require.False(t, ok, "unflushed memtable key must not survive Pebble CrashClone")
	require.NoError(t, rawEng.Close())
	require.NoError(t, rawPool.Close())

	// Opening the full KVGroup must replay k2 from the surviving WAL.
	sh2, coord2 := openKVTestGroup(t, clk, walFS, h, nil)
	defer closeKVGroupAndHarness(t, sh2, coord2, h)
	require.Equal(t, uint64(2), sh2.EngineAppliedLSN())
	_, val1, err := sh2.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("flushed-v1"), val1)
	_, val2, err := sh2.Table().Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("unflushed-v2"), val2)
}

// =============================================================================
// 40. Close Bounded Under Permanent Pebble & WAL Faults
// =============================================================================

func TestKVGroupContractCloseUnderPermanentPebbleAndWALFault(t *testing.T) {
	assertCloseBounded := func(t *testing.T, sh *KVGroup, pool *pebblepool.Pool, coord *wal.NodeWALCoordinator) {
		t.Helper()
		closeDone := make(chan error, 1)
		go func() {
			closeDone <- sh.Close()
		}()
		select {
		case closeErr := <-closeDone:
			t.Logf("KVGroup.Close returned under permanent fault: %v", closeErr)
		case <-time.After(5 * time.Second):
			t.Fatal("KVGroup.Close deadlocked under permanent disk fault")
		}
		poolDone := make(chan error, 1)
		go func() {
			poolDone <- pool.Close()
		}()
		select {
		case poolErr := <-poolDone:
			t.Logf("pebblepool.Pool.Close returned under permanent fault: %v", poolErr)
		case <-time.After(5 * time.Second):
			t.Fatal("pebblepool.Pool.Close deadlocked under permanent disk fault")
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
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kv-perm-fault",
			FS:            faultFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:        kvTestShard,
			Clock:          clk,
			WALCoord:       coord,
			PebbleDB:       pool.DBForGroup(kvTestShard),
			PebbleFS:       faultFS,
			SnapshotDir:    "perm-fault/kv",
			CommitTracking: false,
		})
		require.NoError(t, err)

		k := kvTestKey(t, kvstore.KindValue, "perm_fault", "k")
		payload := bytes.Repeat([]byte("p"), 100<<10)

		for range 4 {
			_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: payload})
			require.NoError(t, err)
		}
		require.NoError(t, sh.ReclaimWALContext(ctx))

		faultFS.fail.Store(true)
		for range 3 {
			_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: payload})
			require.NoError(t, err)
		}

		reclaimCtx, reclaimCancel := context.WithTimeout(ctx, 20*time.Millisecond)
		err = sh.ReclaimWALContext(reclaimCtx)
		reclaimCancel()
		require.Error(t, err)

		flushCtx, flushCancel := context.WithTimeout(ctx, 20*time.Millisecond)
		err = sh.FlushForSnapshot(flushCtx, sh.DurableLSN(), 0)
		flushCancel()
		require.Error(t, err)

		require.True(t, faultFS.fail.Load())
		assertCloseBounded(t, sh, pool, coord)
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
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kv-dual-fault",
			FS:            faultFS,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 256 << 10,
			Clock:         clk,
		})
		require.NoError(t, err)
		w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:          kvTestShard,
			Clock:            clk,
			WALCoord:         coord,
			PebbleDB:         pool.DBForGroup(kvTestShard),
			PebbleFS:         faultFS,
			SnapshotDir:      "dual-fault/kv",
			CommitTracking:   true,
			DeferEngineApply: true,
		})
		require.NoError(t, err)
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

		faultFS.fail.Store(true)
		writeAndCommit(3)
		require.NoError(t, coord.WAL().PersistCommittedAll())
		require.NoError(t, sh.ApplyPersisted(sh.CommittedLSN()))

		walFS.InjectSyncError(walErr, 1_000_000)

		_, writeErr := sh.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("after-wal-fault")})
		require.Error(t, writeErr)

		reclaimCtx, reclaimCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		err = sh.ReclaimWALContext(reclaimCtx)
		reclaimCancel()
		require.Error(t, err)

		flushCtx, flushCancel := context.WithTimeout(ctx, 25*time.Millisecond)
		err = sh.FlushForSnapshot(flushCtx, sh.CommittedLSN(), 0)
		flushCancel()
		require.Error(t, err)

		sh.NotifyPersistedCommit()
		assertCloseBounded(t, sh, pool, coord)
	})
}

// =============================================================================
// 41. Stage Respects PauseOps & Retires Old Table Log
// =============================================================================

func TestKVGroupContractStageRespectsPauseOpsAndRetiresOldTableLog(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9601))
	h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9601)
	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.DeferEngineApply = true
	})
	defer closeKVGroupAndHarness(t, sh, coord, h)

	k1 := kvTestKey(t, kvstore.KindValue, "b1", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "b1", "k2")

	oldTbl := sh.Table()
	_, err := oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)
	lsnBeforePause := sh.DurableLSN()
	require.Equal(t, uint64(1), lsnBeforePause)

	// 1. While PauseAndDrainOps is active, direct Table.Set must fail with ErrFenced.
	sh.rt.PauseAndDrainOps()
	_, err = oldTbl.Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("during-pause")})
	sh.rt.ResumeOps()
	require.ErrorIs(t, err, engine.ErrFenced, "Stage must reject while ops are paused")
	require.Equal(t, lsnBeforePause, sh.DurableLSN(), "paused Stage must not append to WAL")
	require.Equal(t, lsnBeforePause, sh.wal.ShardStagedLSN(sh.groupID), "paused Stage must not stage WAL record")

	// 2. Capture oldTbl across WipeForInstall + ResetFromSnapshot + Unfence and race oldTbl.Set.
	emptyH := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9602)
	emptyGrp, emptyCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9602)), emptyH, nil)
	defer closeKVGroupAndHarness(t, emptyGrp, emptyCoord, emptyH)
	emptyPinID, _, files, unpin, err := emptyGrp.PinSnapshotWithHandle(0)
	require.NoError(t, err)
	defer unpin()

	require.NoError(t, sh.WipeForInstall())
	_, err = oldTbl.Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("after-wipe")})
	require.ErrorIs(t, err, engine.ErrFenced)

	for _, f := range files {
		buf := make([]byte, f.Size)
		if f.Size > 0 {
			n, rErr := emptyGrp.ReadSnapshotChunkForPin(emptyPinID, f.Family, f.Name, 0, buf)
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

// =============================================================================
// 42. Rejected ResetFromSnapshot Preserves Healthy Engine
// =============================================================================

func TestKVGroupContractRejectedResetFromSnapshotPreservesHealthyEngine(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9602))
	h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9603)
	sh, coord := openKVTestGroup(t, clk, walFS, h, nil)
	defer closeKVGroupAndHarness(t, sh, coord, h)

	k1 := kvTestKey(t, kvstore.KindValue, "b2", "healthy-key")
	k2 := kvTestKey(t, kvstore.KindValue, "b2", "post-reject-key")
	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("alive")})
	require.NoError(t, err)

	err = sh.ResetFromSnapshot(2, 99, 0xdeadbeef)
	require.Error(t, err)
	require.NoError(t, sh.UnhealthyError(), "rejected ResetFromSnapshot must not latch health")
	require.False(t, sh.NeedsCatchup(), "rejected ResetFromSnapshot must not latch NeedsCatchup")

	_, got, err := sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err, "healthy KV engine must remain readable after rejected ResetFromSnapshot")
	require.Equal(t, []byte("alive"), got)

	_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k2, Value: []byte("still-writable")})
	require.NoError(t, err, "healthy KV engine must remain writable after rejected ResetFromSnapshot")
	_, got2, err := sh.Table().Get(ctx, k2, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("still-writable"), got2)

	_, err = sh.engAdapter.VerifyInstalledSnapshot(ctx, 1)
	require.Error(t, err)
	_, got, err = sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Equal(t, []byte("alive"), got)
}

// =============================================================================
// 43. FlushPendingReplicatedContext Does Not Return Early While Apply Paused
// =============================================================================

func TestKVGroupContractFlushPendingReplicatedContextDoesNotReturnEarlyWhileApplyPaused(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9604))
	h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9604)
	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.DeferEngineApply = true
	})
	defer closeKVGroupAndHarness(t, sh, coord, h)

	k1 := kvTestKey(t, kvstore.KindValue, "b3", "paused-apply")
	sh.rt.PauseAndDrainApply()

	_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
	require.NoError(t, err)
	require.Equal(t, uint64(1), sh.CommittedLSN())
	require.Equal(t, uint64(0), sh.AppliedLSN())

	shortCtx, cancel := context.WithTimeout(ctx, 35*time.Millisecond)
	err = sh.FlushPendingReplicatedContext(shortCtx)
	cancel()
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, uint64(0), sh.AppliedLSN())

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

// =============================================================================
// 44. Fatal Storage Errors Latch Health (Flush, Get, GetViewWithMaxBytes)
// =============================================================================

// sstReadFaultFS wraps a vfs.FS and injects readErr on ReadAt/Read of .sst
// files once armed, allowing tests to deterministically inject pebble.ErrCorruption
// on Get and GetWithMaxBytes after pebblepool.Open completes.
type sstReadFaultFS struct {
	vfs.FS
	armed atomic.Bool
	err   error
}

func (f *sstReadFaultFS) Open(name string, opts ...vfs.OpenOption) (vfs.File, error) {
	file, err := f.FS.Open(name, opts...)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(name, ".sst") {
		return &sstReadFaultFile{File: file, parent: f}, nil
	}
	return file, nil
}

type sstReadFaultFile struct {
	vfs.File
	parent *sstReadFaultFS
}

func (f *sstReadFaultFile) Read(p []byte) (int, error) {
	if f.parent.armed.Load() {
		return 0, f.parent.err
	}
	return f.File.Read(p)
}

func (f *sstReadFaultFile) ReadAt(p []byte, off int64) (int, error) {
	if f.parent.armed.Load() {
		return 0, f.parent.err
	}
	return f.File.ReadAt(p, off)
}

func TestKVGroupContractFatalStorageErrorsLatchHealth(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	k1 := kvTestKey(t, kvstore.KindValue, "b4", "k1")

	t.Run("flush_for_snapshot_fatal_error_latches_health", func(t *testing.T) {
		flushIOErr := fmt.Errorf("snapshot flush I/O failure: %w", io.ErrUnexpectedEOF)
		faultFS := &pebblePermanentFaultFS{
			FS:  vfs.NewCrashableMem(),
			err: flushIOErr,
		}
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9610)
		w, err := wal.Open(sim.NewSimFS(sim.NewRand(9611)), wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord := wal.NewNodeWALCoordinator(w, clk)
		pdb, _ := h.openPool(t, faultFS)
		sh, err := OpenKVGroup(KVGroupConfig{
			GroupID:     h.groupID,
			Clock:       clk,
			WALCoord:    coord,
			PebbleDB:    pdb,
			PebbleFS:    faultFS,
			SnapshotDir: h.snapDir,
		})
		require.NoError(t, err)
		defer closeKVGroupAndHarness(t, sh, coord, h)

		_, err = sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.NoError(t, sh.UnhealthyError())

		faultFS.fail.Store(true)
		err = sh.FlushForSnapshot(ctx, sh.CommittedLSN(), 0)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh.UnhealthyError(), io.ErrUnexpectedEOF, "FlushForSnapshot fatal flush error must latch UnhealthyError")
	})

	t.Run("pebble_corruption_on_get_latches_health", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9612))
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9612)
		sh1, coord1 := openKVTestGroup(t, clk, walFS, h, nil)
		// Flush partition/group metadata into SST #1 first, then write k1 into a
		// separate SST #2 so openDB's metadata scan never caches k1's SST block.
		kSeed := kvTestKey(t, kvstore.KindValue, "b4", "a-seed")
		_, err := sh1.Table().Set(ctx, kvstore.SetReq{Key: kSeed, Value: []byte("seed")})
		require.NoError(t, err)
		require.NoError(t, sh1.FlushForSnapshot(ctx, sh1.AppliedLSN(), 0))
		_, err = sh1.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: bytes.Repeat([]byte("v"), 512)})
		require.NoError(t, err)
		require.NoError(t, sh1.FlushForSnapshot(ctx, sh1.AppliedLSN(), 0))
		closeKVGroupAndHarness(t, sh1, coord1, h)

		readIOErr := fmt.Errorf("sst block read failure: %w", io.ErrUnexpectedEOF)
		readFaultFS := &sstReadFaultFS{FS: h.pebbleFS, err: readIOErr}
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		pdb2, _ := h.openPool(t, readFaultFS)
		sh2, err := OpenKVGroup(KVGroupConfig{
			GroupID:     h.groupID,
			Clock:       clk,
			WALCoord:    coord2,
			PebbleDB:    pdb2,
			PebbleFS:    readFaultFS,
			SnapshotDir: h.snapDir,
		})
		require.NoError(t, err)
		defer closeKVGroupAndHarness(t, sh2, coord2, h)
		require.NoError(t, sh2.UnhealthyError())

		// Verify pebble.ErrCorruption also classifies as ClassFatalStorage on KVGroup.
		cls, ok := sh2.engAdapter.ClassifyError(fmt.Errorf("sst checksum mismatch: %w", pebble.ErrCorruption))
		require.True(t, ok)
		require.Equal(t, shard.ClassFatalStorage, cls)

		readFaultFS.armed.Store(true)
		_, _, err = sh2.Table().Get(ctx, k1, nil)
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh2.UnhealthyError(), io.ErrUnexpectedEOF, "fatal storage error on Get must latch UnhealthyError")
	})

	t.Run("value_getter_with_max_bytes_corruption_latches_health", func(t *testing.T) {
		walFS := sim.NewSimFS(sim.NewRand(9613))
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9613)
		sh1, coord1 := openKVTestGroup(t, clk, walFS, h, nil)
		kSeed := kvTestKey(t, kvstore.KindValue, "b4", "a-seed")
		_, err := sh1.Table().Set(ctx, kvstore.SetReq{Key: kSeed, Value: []byte("seed")})
		require.NoError(t, err)
		require.NoError(t, sh1.FlushForSnapshot(ctx, sh1.AppliedLSN(), 0))
		_, err = sh1.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: bytes.Repeat([]byte("m"), 512)})
		require.NoError(t, err)
		require.NoError(t, sh1.FlushForSnapshot(ctx, sh1.AppliedLSN(), 0))
		closeKVGroupAndHarness(t, sh1, coord1, h)

		readIOErr := fmt.Errorf("partial vg read failure: %w", io.ErrUnexpectedEOF)
		readFaultFS := &sstReadFaultFS{FS: h.pebbleFS, err: readIOErr}
		w2, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		coord2 := wal.NewNodeWALCoordinator(w2, clk)
		pdb2, _ := h.openPool(t, readFaultFS)
		sh2, err := OpenKVGroup(KVGroupConfig{
			GroupID:     h.groupID,
			Clock:       clk,
			WALCoord:    coord2,
			PebbleDB:    pdb2,
			PebbleFS:    readFaultFS,
			SnapshotDir: h.snapDir,
		})
		require.NoError(t, err)
		defer closeKVGroupAndHarness(t, sh2, coord2, h)
		require.NoError(t, sh2.UnhealthyError())

		readFaultFS.armed.Store(true)
		err = sh2.Table().GetViewWithMaxBytes(ctx, k1, 1024, func(kvstore.Meta, []byte) error { return nil })
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		require.ErrorIs(t, sh2.UnhealthyError(), io.ErrUnexpectedEOF, "fatal error from GetWithMaxBytes must latch UnhealthyError")
	})
}

// =============================================================================
// 45. Follower Shared WAL Halt Does Not Latch NeedCatchup
// =============================================================================

func TestKVGroupContractFollowerSharedWALHaltDoesNotLatchNeedCatchup(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9620))
	h := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9620)
	sh, coord := openKVTestGroup(t, clk, walFS, h, func(c *KVGroupConfig) {
		c.StartFenced = true
		c.DeferEngineApply = true
	})
	defer closeKVGroupAndHarness(t, sh, coord, h)
	sh.UnfenceFollower(1)

	fol := NewFollower(sh.ShardID(), sh, clk)
	fol.SetWAL(coord.WAL())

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

	// Contrast: a group-local fatal storage error (non-halted WAL) MUST still
	// latch NeedsCatchup and reply NeedCatchup=true.
	walFS2 := sim.NewSimFS(sim.NewRand(9621))
	h2 := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9621)
	sh2, coord2 := openKVTestGroup(t, clk, walFS2, h2, func(c *KVGroupConfig) {
		c.StartFenced = true
		c.DeferEngineApply = true
	})
	defer closeKVGroupAndHarness(t, sh2, coord2, h2)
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
	require.True(t, ack2.NeedCatchup, "group-local fatal storage error must still set NeedCatchup=true")
	require.True(t, fol2.NeedsCatchup(), "group-local fatal storage error must still latch follower needsCatchup")
}

// =============================================================================
// 46. Canceled Write Does Not Stall Tail Or Subsequent Writes
// =============================================================================

func TestKVGroupContractCanceledWriteDoesNotStallTailOrSubsequentWrites(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_770_000_000, 0))
	pFS := sim.NewSimFS(sim.NewRand(9630))
	fFS := sim.NewSimFS(sim.NewRand(9631))

	hp := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9630)
	primary, pCoord := openKVTestGroup(t, clk, pFS, hp, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer closeKVGroupAndHarness(t, primary, pCoord, hp)

	hf := newKVGroupConformHarness(t, kvBackendMem, kvTestShard, clk, 9631)
	follower, fCoord := openKVTestGroup(t, clk, fFS, hf, func(c *KVGroupConfig) {
		c.CommitTracking = true
		c.DeferEngineApply = true
		c.StartFenced = true
	})
	defer closeKVGroupAndHarness(t, follower, fCoord, hf)

	bLSN, err := primary.AppendTermBarrier(1)
	require.NoError(t, err)
	primary.Unfence(1)
	follower.UnfenceFollower(1)

	fol := NewFollower(follower.ShardID(), follower, clk)
	fol.SetWAL(fCoord.WAL())

	mt := NewMemTransport(clk)
	var gateMu sync.Mutex
	gateCh := make(chan struct{})
	close(gateCh)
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

	k0 := kvTestKey(t, kvstore.KindValue, "cancel-tail", "k0")
	k1 := kvTestKey(t, kvstore.KindValue, "cancel-tail", "k1")
	k2 := kvTestKey(t, kvstore.KindValue, "cancel-tail", "k2")

	w0Ctx, w0Cancel := context.WithTimeout(ctx, 2*time.Second)
	defer w0Cancel()
	_, err = primary.Table().Set(w0Ctx, kvstore.SetReq{Key: k0, Value: []byte("v0")})
	require.NoError(t, err)
	require.Equal(t, uint64(2), primary.CommittedLSN())
	require.Equal(t, uint64(2), follower.DurableLSN())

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

	sim.SetPointHook(nil)
	gateMu.Lock()
	close(gateCh)
	gateMu.Unlock()

	w2Ctx, w2Cancel := context.WithTimeout(ctx, 2*time.Second)
	defer w2Cancel()
	_, err = primary.Table().Set(w2Ctx, kvstore.SetReq{Key: k2, Value: []byte("v2")})
	require.NoError(t, err)
	require.GreaterOrEqual(t, primary.CommittedLSN(), uint64(4))
	require.GreaterOrEqual(t, follower.DurableLSN(), uint64(4))
}

// =============================================================================
// 47. VerifyCut & Concurrent Reads During Wipe
// =============================================================================

func TestKVGroupContractVerifyCutAndConcurrentReadsDuringWipe(t *testing.T) {
	forEachKVBackend(t, func(t *testing.T, kind kvBackendKind) {
		ctx := context.Background()

		t.Run("VerifyCutRejectsLSNMismatchAndZeroPrefixHashBeforeReset", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			pHarness := newKVGroupConformHarness(t, kind, 9101, clk, 9101)
			primary, pCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9101)), pHarness, nil)
			defer closeKVGroupAndHarness(t, primary, pCoord, pHarness)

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

			fHarness := newKVGroupConformHarness(t, kind, 9102, clk, 9102)
			follower, fCoord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9102)), fHarness, nil)
			defer closeKVGroupAndHarness(t, follower, fCoord, fHarness)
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
			marked, mErr := follower.HasInstallMarker()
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
			marked, mErr = follower.HasInstallMarker()
			require.NoError(t, mErr)
			require.True(t, marked)
			require.True(t, follower.NeedsCatchup())

			// 3. Valid ResetFromSnapshot succeeds, appends RecShardReset, and clears marker.
			require.NoError(t, follower.ResetFromSnapshot(2, pinnedLSN, 0x1234))
			anc, hasReset := follower.wal.ShardResetAnchor(9102)
			require.True(t, hasReset)
			require.Equal(t, pinnedLSN, anc.LSN)
			marked, mErr = follower.HasInstallMarker()
			require.NoError(t, mErr)
			require.False(t, marked)
			require.False(t, follower.NeedsCatchup())
		})

		t.Run("WipeForInstallFastFailsReadsWithoutBlocking", func(t *testing.T) {
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
			shHarness := newKVGroupConformHarness(t, kind, 9103, clk, 9103)
			sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9103)), shHarness, nil)
			defer closeKVGroupAndHarness(t, sh, coord, shHarness)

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

// =============================================================================
// 48. Pebble Decode Error Latches Unhealthy
// =============================================================================

func TestKVGroupContractPebbleDecodeErrorLatchesUnhealthy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_000_000, 0))
	walFS := sim.NewSimFS(sim.NewRand(9301))
	h := newKVGroupConformHarness(t, kvBackendPebble, 9301, clk, 9301)

	sh1, coord1 := openKVTestGroup(t, clk, walFS, h, nil)
	k := kvTestKey(t, kvstore.KindValue, "decode-err", "k1")
	_, err := sh1.Table().Set(ctx, kvstore.SetReq{Key: k, Value: []byte("valid-value")})
	require.NoError(t, err)
	require.NoError(t, sh1.FlushForSnapshot(ctx, sh1.AppliedLSN(), 0))
	closeKVGroupAndHarness(t, sh1, coord1, h)

	// Corrupt the physical KV meta record (nsData=0x03, suffix 0x00) directly in
	// pebblepool's db-0 so kvpool returns errBadMeta on Get.
	subDir := h.pebbleFS.PathJoin(h.pebbleDir, "db-0")
	db, err := pebble.Open(subDir, &pebble.Options{FS: h.pebbleFS, DisableWAL: true})
	require.NoError(t, err)
	iter, err := db.NewIter(nil)
	require.NoError(t, err)
	corrupted := false
	for iter.First(); iter.Valid(); iter.Next() {
		rawKey := bytes.Clone(iter.Key())
		if len(rawKey) > pebblepool.DataPrefixLen && rawKey[0] == 0x03 && rawKey[len(rawKey)-1] == 0x00 {
			require.NoError(t, db.Set(rawKey, []byte{0xde, 0xad, 0xbe}, pebble.NoSync))
			corrupted = true
			break
		}
	}
	require.NoError(t, iter.Close())
	require.True(t, corrupted, "must locate physical KV meta key in pebblepool db-0")
	require.NoError(t, db.Flush())
	require.NoError(t, db.Close())

	// Reopen KVGroup and read the corrupted key -> must fail AND latch UnhealthyError.
	sh2, coord2 := openKVTestGroup(t, clk, walFS, h, nil)
	defer closeKVGroupAndHarness(t, sh2, coord2, h)

	_, _, getErr := sh2.Table().Get(ctx, k, nil)
	require.Error(t, getErr, "reading malformed meta record from Pebble must error")
	require.Contains(t, getErr.Error(), "malformed meta record")
	require.Error(t, sh2.UnhealthyError(), "kvpool decode error must latch KVGroup.UnhealthyError() as ClassFatalStorage")
}

// =============================================================================
// 49. FlushForSnapshot Flushes Buffered WAL
// =============================================================================

func TestKVGroupContractFlushForSnapshotFlushesBufferedWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 17, 17, 0, 0, 0, time.UTC))
	rng := sim.NewRand(7742)

	walFS := sim.NewSimFS(rng.Derive("wal"))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true), wal.WithWALDelay(time.Hour), wal.WithLZ4(false))
	require.NoError(t, err)
	wc := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = wc.Close() })

	h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 7742)
	pdb, _ := h.openPool(t, nil)
	t.Cleanup(func() { _ = h.closePool() })

	kv, err := OpenKVGroup(KVGroupConfig{
		GroupID:          kvTestShard,
		Clock:            clk,
		WALCoord:         wc,
		WAL:              w,
		PebbleDB:         pdb,
		PebbleFS:         h.pebbleFS,
		SnapshotDir:      h.snapDir,
		CommitTracking:   true,
		DeferEngineApply: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = kv.Close() })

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

	kv.SetCommittedLSN(snapLSN + 1)
	require.ErrorIs(t, kv.FlushForSnapshot(ctx, snapLSN+1, 0), ErrCatchupAborted)
}

// =============================================================================
// 50. Deferred Apply Without WAL
// =============================================================================

func TestKVGroupContractDeferredApplyWithoutWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))

	mp, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
	require.NoError(t, err)
	defer func() { _ = mp.Close() }()

	sh, err := OpenKVGroup(KVGroupConfig{
		GroupID:          kvTestShard,
		Clock:            clk,
		MemDB:            mp.DBForGroup(kvTestShard),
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
			sh.OverlayBytes() == 0
	}, 5*time.Second, 5*time.Millisecond)

	meta, val, err := sh.Table().Get(ctx, k1, nil)
	require.NoError(t, err)
	require.Positive(t, meta.Version)
	require.Equal(t, []byte("val-1"), val)
}

// =============================================================================
// 51. FlushPendingReplicatedContext Shared Flush Coalesces & Propagates Error
// =============================================================================

func TestKVGroupContractFlushPendingReplicatedContextSharedFlushCoalescesAndPropagatesError(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_100, 0))

	t.Run("CoalesceAndCancelOneWaiterLeavesSiblingRunning", func(t *testing.T) {
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9611)
		applyBlock := make(chan struct{})
		applyNotify := make(chan struct{}, 4)
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(applyBlock) }) }

		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9612)), h, func(c *KVGroupConfig) {
			c.DeferEngineApply = true
			c.wrapEngine = func(inner kvengine.Engine) kvengine.Engine {
				return &kvGroupContractWrapEngine{
					Engine:      inner,
					applyBlock:  applyBlock,
					applyNotify: applyNotify,
				}
			}
		})
		defer func() {
			unblock()
			closeKVGroupAndHarness(t, sh, coord, h)
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "shared", "k1")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)
		require.Equal(t, uint64(1), sh.CommittedLSN())

		ctx1, cancel1 := context.WithCancel(ctx)
		err1Ch := make(chan error, 1)
		go func() {
			err1Ch <- sh.FlushPendingReplicatedContext(ctx1)
		}()

		select {
		case <-applyNotify:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for shared flush to enter Engine.Apply")
		}

		err2Ch := make(chan error, 1)
		go func() {
			err2Ch <- sh.FlushPendingReplicatedContext(ctx)
		}()
		time.Sleep(15 * time.Millisecond)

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
		h := newKVGroupConformHarness(t, kvBackendPebble, kvTestShard, clk, 9613)
		applyBlock := make(chan struct{})
		applyNotify := make(chan struct{}, 4)
		var applyErr atomic.Pointer[error]
		fatalErr := errors.New("injected apply failure")
		applyErr.Store(&fatalErr)
		var unblockOnce sync.Once
		unblock := func() { unblockOnce.Do(func() { close(applyBlock) }) }

		sh, coord := openKVTestGroup(t, clk, sim.NewSimFS(sim.NewRand(9614)), h, func(c *KVGroupConfig) {
			c.DeferEngineApply = true
			c.wrapEngine = func(inner kvengine.Engine) kvengine.Engine {
				return &kvGroupContractWrapEngine{
					Engine:      inner,
					applyBlock:  applyBlock,
					applyNotify: applyNotify,
					applyErr:    &applyErr,
				}
			}
		})
		defer func() {
			unblock()
			closeKVGroupAndHarness(t, sh, coord, h)
		}()

		k1 := kvTestKey(t, kvstore.KindValue, "shared-err", "k1")
		_, err := sh.Table().Set(ctx, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		require.NoError(t, err)

		err1Ch := make(chan error, 1)
		err2Ch := make(chan error, 1)
		go func() { err1Ch <- sh.FlushPendingReplicatedContext(ctx) }()
		select {
		case <-applyNotify:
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

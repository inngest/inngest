package shard

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func newPreCommitRollbackEnv(t *testing.T, shardID uint32) *testRuntimeEnv {
	t.Helper()
	return newTestRuntimeEnv(t, shardID, mapEngineConfig{Mode: VisibilityPrimaryPreCommit}, func(c *RuntimeConfig) {
		c.RecordType = wal.RecRunOp
		c.VisibilityMode = VisibilityPrimaryPreCommit
		c.AllowPrimaryApplyBeforeCommit = true
		c.CommitTracking = true
		c.DisableBackgroundApplier = true
	})
}

func stagePreCommit(t *testing.T, rt *Runtime, w *wal.WAL, n int) []Staged {
	t.Helper()
	var out []Staged
	for i := range n {
		st, err := rt.StageWithHook(encodeMapOps(mapOp{Key: fmt.Sprintf("r%d", i), Val: "v"}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, w.WaitDurable(st.Append))
		out = append(out, st)
	}
	return out
}

// TruncateWAL below the commit point must refuse before it changes anything.
// a truncate there drops committed records from the WAL.
func TestRuntimePreCommitTruncateWALRefusesBelowFloor(t *testing.T) {
	env := newPreCommitRollbackEnv(t, 4601)
	staged := stagePreCommit(t, env.rt, env.w, 3)
	env.rt.AdvanceCommit(2)
	require.NoError(t, env.rt.PersistCommit(2))
	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	sg, rg := env.rt.StageGen(), env.rt.ResetGen()
	err = env.rt.TruncateWAL(staged[0].Record.Term, 1, staged[0].Record.PrefixHash)
	require.ErrorIs(t, err, wal.ErrTruncateBelowCommitted)
	require.Equal(t, sg, env.rt.StageGen(), "a refused truncate must not change stageGen")
	require.Equal(t, rg, env.rt.ResetGen(), "a refused truncate must not change resetGen")
	require.Equal(t, uint64(3), env.rt.DurableLSN())
}

// TruncateWAL changes stageGen and resetGen.  a Finish for a record above the
// target must not report success for a record that the WAL no longer has.
func TestRuntimePreCommitTruncateWALBumpsGens(t *testing.T) {
	ctx := context.Background()
	env := newPreCommitRollbackEnv(t, 4602)
	staged := stagePreCommit(t, env.rt, env.w, 3)
	env.rt.AdvanceCommit(1)
	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	sg, rg := env.rt.StageGen(), env.rt.ResetGen()
	require.NoError(t, env.rt.TruncateWAL(staged[0].Record.Term, 1, staged[0].Record.PrefixHash))
	require.Greater(t, env.rt.StageGen(), sg)
	require.Greater(t, env.rt.ResetGen(), rg)

	err = env.rt.Finish(ctx, staged[2])
	require.ErrorIs(t, err, ErrMutationOutcomeUnknown)
}

// RebuildFromWAL above the durable tip must stop at the tip.  watermarks
// above D name records that do not exist.
func TestRuntimePreCommitRebuildStopsAtDurableTip(t *testing.T) {
	ctx := context.Background()
	env := newPreCommitRollbackEnv(t, 4603)
	stagePreCommit(t, env.rt, env.w, 2)
	env.rt.AdvanceCommit(2)
	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	require.NoError(t, env.rt.RebuildFromWAL(ctx, 5, func([]wal.Record, uint64) error { return nil }))
	wm := env.rt.Watermarks()
	require.Equal(t, uint64(2), wm.D)
	require.Equal(t, uint64(2), wm.S)
	require.LessOrEqual(t, wm.A, wm.D)
	require.NoError(t, wm.CheckLSNOrder())
}

// a replay callback error leaves the engine memory unknown.  the shard must
// latch NeedsCatchup and stay fenced, so it neither serves reads nor accepts
// writes from that memory.
func TestRuntimePreCommitRebuildCallbackErrorLatchesNeedsCatchup(t *testing.T) {
	ctx := context.Background()
	env := newPreCommitRollbackEnv(t, 4604)
	stagePreCommit(t, env.rt, env.w, 2)
	env.rt.AdvanceCommit(2)
	_, _, _, err := env.rt.Fence()
	require.NoError(t, err)

	replayErr := errors.New("injected replay failure")
	err = env.rt.RebuildFromWAL(ctx, 2, func([]wal.Record, uint64) error { return replayErr })
	require.ErrorIs(t, err, replayErr)
	require.True(t, env.rt.NeedsCatchup())
	require.True(t, env.rt.Fenced())
	require.Error(t, env.rt.Unfence(2))
}

// a bounded rebuild that must truncate the WAL needs the record at the
// rollback LSN for the truncate anchor.  when reclaim deleted it, the rebuild
// must refuse.  a truncate without the anchor term and hash breaks the WAL
// prefix hash chain.
func TestRuntimePreCommitRebuildRefusesWithoutAnchor(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_340_000, 0))
	eng := newMapEngine(mapEngineConfig{
		FS:   sim.NewSimFS(sim.NewRand(4606)),
		Mode: VisibilityPrimaryPreCommit,
	})
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4605,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		Engine:                        eng,
		WALFS:                         sim.NewSimFS(sim.NewRand(4605)),
		WALOpts: []wal.Option{
			wal.WithClock(clk),
			wal.WithPerShardLSN(true),
			wal.WithSegmentBytes(256),
		},
		Clock:                    clk,
		Term:                     1,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
	})
	require.NoError(t, err)
	defer func() { _ = rt.Close() }()

	big := strings.Repeat("x", 300)
	for i := range 4 {
		st, sErr := rt.StageWithHook(encodeMapOps(mapOp{Key: fmt.Sprintf("a%d", i), Val: big}), func(id RecordID) error {
			rt.AdvancePrimaryAppliedLSN(id.LSN)
			return nil
		})
		require.NoError(t, sErr)
		require.NoError(t, rt.WAL().WaitDurable(st.Append))
	}
	rt.AdvanceCommit(2)
	require.NoError(t, rt.PersistCommit(2))
	// the hook above moves only the runtime A.  the map engine checkpoints
	// what it applied, so mark the pre-commit records as applied in the engine.
	eng.mu.Lock()
	eng.appliedLSN = 4
	eng.mu.Unlock()
	_, err = rt.Checkpoint(ctx, true)
	require.NoError(t, err)
	require.Equal(t, uint64(2), rt.CheckpointLSN())
	_, err = rt.ReclaimWALWithKeepReplay(ctx, 0)
	require.NoError(t, err)
	var found bool
	require.NoError(t, rt.WAL().ReplayShardRange(4605, 2, 2, func(rec wal.Record) error {
		found = found || rec.LSN == 2
		return nil
	}))
	require.False(t, found, "test setup must reclaim the segment with LSN 2")

	_, _, _, err = rt.Fence()
	require.NoError(t, err)
	replayed := false
	err = rt.RebuildFromWAL(ctx, 2, func([]wal.Record, uint64) error {
		replayed = true
		return nil
	})
	require.ErrorIs(t, err, ErrNeedsCatchup)
	require.False(t, replayed, "the rebuild must refuse before it changes engine memory")
	require.Equal(t, uint64(4), rt.DurableLSN(), "the refused rebuild must not truncate the WAL")
}

// AdvancePrimaryAppliedLSN wakes apply waiters and checks the watermark
// order.  without the check, A can pass S and a checkpoint can cover records
// that the WAL does not have.
func TestRuntimePreCommitAdvancePrimaryAppliedLSNChecksOrder(t *testing.T) {
	if !InvariantsEnabled {
		t.Skip("needs -tags invariants")
	}
	env := newPreCommitRollbackEnv(t, 4607)
	stagePreCommit(t, env.rt, env.w, 1)
	require.Panics(t, func() {
		env.rt.AdvancePrimaryAppliedLSN(5)
	})
}

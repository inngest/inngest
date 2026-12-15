package shard

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

// resetHookStaging runs beforeReset once, just before ListStaging.Reset.
type resetHookStaging struct {
	*ListStaging
	beforeReset func(uint64)
}

func (s *resetHookStaging) Reset(lsn uint64) {
	if f := s.beforeReset; f != nil {
		s.beforeReset = nil
		f(lsn)
	}
	s.ListStaging.Reset(lsn)
}

type resetHookEngine struct {
	*listBackedPreCommitEngine
	st *resetHookStaging
}

func (e *resetHookEngine) Staging() Staging { return e.st }

// openRebuildRaceFollower returns a run follower with LSN 1..3 in the WAL,
// LSN 1 committed and applied, and LSN 2..3 staged.
func openRebuildRaceFollower(t *testing.T, seed uint64) (*Runtime, *resetHookEngine) {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_300_000, 0))
	wfs := sim.NewSimFS(sim.NewRand(seed))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	inner := newListBackedPreCommitEngine()
	eng := &resetHookEngine{
		listBackedPreCommitEngine: inner,
		st: &resetHookStaging{
			ListStaging: inner.staging,
		},
	}
	rt, err := OpenRuntime(ctx, RuntimeConfig{
		ShardID:                       4502,
		RecordType:                    wal.RecRunOp,
		VisibilityMode:                VisibilityPrimaryPreCommit,
		AllowPrimaryApplyBeforeCommit: true,
		Engine:                        eng,
		WAL:                           w,
		Clock:                         clk,
		CommitTracking:                true,
		StartFenced:                   true,
		DisableBackgroundApplier:      true,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = rt.Close()
		_ = w.Close()
	})
	require.NoError(t, rt.UnfenceFollower(1))
	var prev uint64
	var recs []wal.Record
	for i := uint64(1); i <= 3; i++ {
		p := encodeMapOps(mapOp{Key: "k" + string(rune('0'+i)), Val: "v"})
		h := wal.NextPrefixHash(prev, 1, i, wal.RecRunOp, p)
		recs = append(recs, wal.Record{
			Type:       wal.RecRunOp,
			ShardID:    4502,
			Term:       1,
			LSN:        i,
			PrefixHash: h,
			Payload:    p,
		})
		prev = h
	}
	require.NoError(t, rt.AppendReplicated(recs))
	rt.AdvanceCommit(1)
	_, _, err = rt.StepApplyUpTo(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, uint64(3), rt.DurableLSN())
	return rt, eng
}

// TestRebuildFromWALCommitDuringReplayKeepsRecord checks that a commit
// published while the replay callback runs still reaches engine memory.  the
// callback applies only LSN 1, so LSN 2 must stay in staging.
func TestRebuildFromWALCommitDuringReplayKeepsRecord(t *testing.T) {
	ctx := context.Background()
	rt, eng := openRebuildRaceFollower(t, 9101)
	require.NoError(t, rt.RebuildFromWALAll(ctx, func(recs []wal.Record, target uint64) error {
		require.Equal(t, uint64(1), target)
		rt.AdvanceCommit(2)
		return eng.resetAndReplay(recs)
	}))
	require.Equal(t, uint64(2), rt.CommittedLSN())
	require.Equal(t, uint64(1), rt.AppliedLSN())
	rt.AdvanceCommit(3)
	_, _, err := rt.StepApplyUpTo(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, uint64(3), rt.AppliedLSN())
	_, ok := eng.getDRAM("k2")
	require.True(t, ok, "LSN 2 committed during replay is missing from engine memory")
	_, ok = eng.getDRAM("k3")
	require.True(t, ok)
}

// TestRebuildFromWALCommitBeforeStagingResetKeepsApplying checks that a commit
// published just before the staging reset is not lost.  without it the staging
// commit point stays at 1 and apply stops below C.
func TestRebuildFromWALCommitBeforeStagingResetKeepsApplying(t *testing.T) {
	ctx := context.Background()
	rt, eng := openRebuildRaceFollower(t, 9102)
	eng.st.beforeReset = func(uint64) {
		rt.AdvanceCommit(3)
	}
	require.NoError(t, rt.RebuildFromWALAll(ctx, func(recs []wal.Record, _ uint64) error {
		return eng.resetAndReplay(recs)
	}))
	require.Equal(t, uint64(3), rt.CommittedLSN())
	require.Equal(t, uint64(3), eng.staging.CommittedLSN(), "staging commit point below runtime commit point")
	rt.AdvanceCommit(3)
	_, _, err := rt.StepApplyUpTo(ctx, 3)
	require.NoError(t, err)
	require.Equal(t, uint64(3), rt.AppliedLSN(), "apply must reach the commit point")
}

func stageAppliedPreCommit(rt *Runtime) error {
	_, err := rt.StageWithHook(encodeMapOps(mapOp{Key: "p", Val: "v"}), func(id RecordID) error {
		rt.AdvancePrimaryAppliedLSN(id.LSN)
		return nil
	})
	return err
}

// TestUnfenceFromFollowerWaitsForStagedRecords checks that a follower promoted
// with Unfence blocks new writes until staged LSN 2..3 are applied.  a write
// before that moves A past them, and the applier never applies them.
func TestUnfenceFromFollowerWaitsForStagedRecords(t *testing.T) {
	rt, _ := openRebuildRaceFollower(t, 9201)
	require.True(t, rt.ReplicaOnly())
	require.False(t, rt.Fenced())
	require.NoError(t, rt.Unfence(2))
	require.Error(t, stageAppliedPreCommit(rt), "write accepted over staged LSN 2..3")
	require.Equal(t, uint64(1), rt.AppliedLSN())
}

// TestRedundantUnfenceKeepsFloor checks that a second Unfence on an open
// primary keeps the write floor that the first Unfence set.
func TestRedundantUnfenceKeepsFloor(t *testing.T) {
	rt, _ := openRebuildRaceFollower(t, 9202)
	_, _, _, err := rt.Fence()
	require.NoError(t, err)
	require.NoError(t, rt.Unfence(2))
	require.Error(t, stageAppliedPreCommit(rt))
	require.NoError(t, rt.Unfence(2))
	require.Error(t, stageAppliedPreCommit(rt), "second Unfence opened writes over staged LSN 2..3")
	require.Equal(t, uint64(1), rt.AppliedLSN())
}

// TestSetTermWakesApplyWaiter checks that a writer that waits for apply
// returns ErrFenced when the term changes.  without the wake it waits until
// its context ends.
func TestSetTermWakesApplyWaiter(t *testing.T) {
	env := newTestRuntimeEnv(t, 7, mapEngineConfig{Mode: VisibilityApplied}, nil)
	rt := env.rt
	rt.PauseAndDrainApply()
	defer rt.ResumeApply()

	st, err := env.eng.StageOnly(rt, mapOp{Key: "k", Val: "v"})
	require.NoError(t, err)
	require.NoError(t, env.w.WaitDurable(st.Append))
	rt.AdvanceCommit(st.ID.LSN)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.Finish(ctx, st) }()

	require.Eventually(t, func() bool {
		rt.commitWaitMu.Lock()
		defer rt.commitWaitMu.Unlock()
		return rt.applyWaitTaken
	}, 2*time.Second, time.Millisecond, "writer did not park on the apply wait channel")

	rt.SetTerm(st.ID.Term + 1)
	select {
	case err := <-done:
		require.True(t, errors.Is(err, ErrFenced), "got %v", err)
	case <-time.After(time.Second):
		t.Fatal("term change did not wake the apply waiter")
	}
}

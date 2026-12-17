package shard

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

const reproShard = 41

func reproRecord(term, lsn, prev uint64, value string) wal.Record {
	p := encodeMapOps(mapOp{Key: "k", Val: value})
	return wal.Record{
		Type:       wal.RecKVOp,
		ShardID:    reproShard,
		Term:       term,
		LSN:        lsn,
		Payload:    p,
		PrefixHash: wal.NextPrefixHash(prev, term, lsn, wal.RecKVOp, p),
	}
}

func reproFollower(t *testing.T) *testRuntimeEnv {
	t.Helper()
	env := newTestRuntimeEnv(t, reproShard, mapEngineConfig{Mode: VisibilityApplied}, func(c *RuntimeConfig) {
		c.DisableBackgroundApplier = true
		c.StartFenced = true
	})
	require.NoError(t, env.rt.UnfenceFollower(1))
	require.NoError(t, env.rt.AppendReplicated([]wal.Record{reproRecord(1, 1, 0, "old")}))
	env.rt.AdvanceCommit(1)
	require.NoError(t, env.rt.DrainApply(t.Context()))
	return env
}

func reproReopen(t *testing.T, env *testRuntimeEnv) (*Runtime, *mapEngine, error) {
	t.Helper()
	env.walFS.Crash(sim.PowerLossDropAll)
	env.engFS.Crash(sim.PowerLossDropAll)
	w, err := wal.Open(env.walFS, wal.WithClock(env.clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	eng := newMapEngine(mapEngineConfig{FS: env.engFS, Mode: VisibilityApplied})
	rt, err := OpenRuntime(t.Context(), RuntimeConfig{
		ShardID:                  reproShard,
		RecordType:               wal.RecKVOp,
		Engine:                   eng,
		Clock:                    env.clk,
		WAL:                      w,
		WALCoord:                 wal.NewNodeWALCoordinator(w, env.clk),
		VisibilityMode:           VisibilityApplied,
		CommitTracking:           true,
		DisableBackgroundApplier: true,
		StartFenced:              true,
	})
	if rt != nil {
		t.Cleanup(func() { _ = rt.Close() })
	}
	return rt, eng, err
}

func TestReproC1(t *testing.T) {
	for name, syncFn := range map[string]func(*testRuntimeEnv){
		"none":                   func(*testRuntimeEnv) {},
		"SyncDurableCommitToWAL": func(e *testRuntimeEnv) { e.rt.SyncDurableCommitToWAL() },
		"NotifyPersistedCommit":  func(e *testRuntimeEnv) { e.rt.NotifyPersistedCommit() },
		"PersistCommit":          func(e *testRuntimeEnv) { _ = e.rt.PersistCommit(1) },
		"Fence":                  func(e *testRuntimeEnv) { _, _, _, _ = e.rt.Fence() },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				env := reproFollower(t)
				hit := false
				sim.SetPointHook(func(p string) {
					if p != "shard.follower.before_apply_reset" || hit {
						return
					}
					hit = true
					done := make(chan struct{})
					go func() { defer close(done); syncFn(env) }()
					synctest.Wait()
					select {
					case <-done:
					default:
						t.Log("the commit call waits for the reset")
					}
					// the node commit loop does this after the per shard call.
					require.NoError(t, env.w.PersistCommittedAll())
				})
				defer sim.SetPointHook(nil)
				err := env.rt.AppendReplicated([]wal.Record{
					{Type: wal.RecShardReset, ShardID: reproShard, Term: 2},
					reproRecord(2, 1, 0, "uncommitted"),
				})
				sim.SetPointHook(nil)
				require.NoError(t, err)
				require.True(t, hit)
				synctest.Wait()
				t.Logf("live: C=%d walC=%d walP=%d", env.rt.CommittedLSN(), env.w.CommittedLSN(reproShard), env.w.PersistedCommittedLSN(reproShard))
				rt, eng, err := reproReopen(t, env)
				require.NoError(t, err)
				v, ok := eng.Get("k")
				require.Zero(t, rt.CommittedLSN(), "value %q present %v", v, ok)
				require.False(t, ok)
			})
		})
	}
}

func TestReproH2(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "reset"}[reset], func(t *testing.T) {
			env := reproFollower(t)
			bad := reproRecord(2, 1, 0, "new")
			var recs []wal.Record
			if reset {
				recs = append(recs, wal.Record{Type: wal.RecShardReset, ShardID: reproShard, Term: 2})
			} else {
				bad = reproRecord(2, 2, 0, "new")
			}
			bad.PrefixHash ^= 1
			err := env.rt.AppendReplicated(append(recs, bad))
			require.Error(t, err)
			w := env.rt.Watermarks()
			t.Logf("err=%v C=%d D=%d A=%d unhealthy=%v", err, env.rt.CommittedLSN(), env.rt.DurableLSN(), env.rt.AppliedLSN(), env.rt.UnhealthyError())
			require.NoError(t, w.CheckLSNOrder())
			require.LessOrEqual(t, env.rt.CommittedLSN(), env.rt.DurableLSN())
			require.LessOrEqual(t, env.rt.AppliedLSN(), env.rt.DurableLSN())
		})
	}
}

func TestReproH1(t *testing.T) {
	type call = func(*testRuntimeEnv) error
	reclaim := func(e *testRuntimeEnv) error { return e.rt.ReclaimWAL(context.Background()) }
	checkpoint := func(e *testRuntimeEnv) error {
		k, err := e.rt.Checkpoint(context.Background(), true)
		t.Logf("Checkpoint returned %d, %v", k, err)
		return err
	}
	fence := func(e *testRuntimeEnv) error { _, _, _, err := e.rt.Fence(); return err }
	truncate := func(e *testRuntimeEnv) error {
		return e.rt.Truncate(1, 1, reproRecord(1, 1, 0, "old").PrefixHash)
	}
	for _, tc := range []struct {
		name        string
		run, during call
	}{
		{"reclaim_fence", reclaim, fence},
		{"reclaim_truncate", reclaim, truncate},
		{"checkpoint_fence", checkpoint, fence},
		{"checkpoint_truncate", checkpoint, truncate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := reproFollower(t)
			env.eng.onCheckpointHook = func() {
				env.eng.onCheckpointHook = nil
				require.NoError(t, tc.during(env))
			}
			require.NoError(t, tc.run(env))
			onDisk := env.eng.ckptLSN
			require.Equal(t, uint64(1), onDisk, "the engine did not write its checkpoint")
			t.Logf("runtime checkpoint %d, checkpoint on disk %d", env.rt.CheckpointLSN(), onDisk)
			k := env.rt.CheckpointLSN()
			_ = env.rt.UnfenceFollower(1)
			err := env.rt.AppendReplicated([]wal.Record{
				{Type: wal.RecShardReset, ShardID: reproShard, Term: 2},
				reproRecord(2, 1, 0, "uncommitted"),
			})
			t.Logf("reset to 0 returned %v", err)
			if err == nil {
				rt, eng, openErr := reproReopen(t, env)
				if openErr != nil {
					t.Logf("reopen: %v", openErr)
				} else {
					v, ok := eng.Get("k")
					t.Logf("after crash: C=%d A=%d D=%d needsCatchup=%v k=%q present=%v", rt.CommittedLSN(), rt.AppliedLSN(), rt.DurableLSN(), rt.NeedsCatchup(), v, ok)
				}
			}
			require.Equal(t, onDisk, k, "the runtime does not know about the checkpoint on disk")
			require.ErrorIs(t, err, ErrNeedsCatchup)
		})
	}
}

func TestWALPinReleasedErrorNilSafety(t *testing.T) {
	var nilErr *WALPinReleasedError
	require.Equal(t, "", nilErr.Error())
	require.Nil(t, nilErr.Unwrap())

	emptyErr := &WALPinReleasedError{}
	require.Equal(t, "", emptyErr.Error())
	require.Nil(t, emptyErr.Unwrap())

	cause := errors.New("snapshot transfer failed")
	wrapped := &WALPinReleasedError{Err: cause}
	require.Equal(t, "snapshot transfer failed", wrapped.Error())
	require.ErrorIs(t, wrapped, cause)
}

func TestResumeApplyDoesNotUnderflowApplyPaused(t *testing.T) {
	env := reproFollower(t)
	env.rt.ResumeApply()
	require.Equal(t, int32(0), env.rt.applyPaused.Load())

	env.rt.PauseAndDrainApply()
	require.Equal(t, int32(1), env.rt.applyPaused.Load())
	env.rt.ResumeApply()
	require.Equal(t, int32(0), env.rt.applyPaused.Load())
}

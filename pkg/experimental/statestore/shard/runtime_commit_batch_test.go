package shard

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

type commitBatchCase struct {
	name        string
	fail        bool
	laterCommit bool
	stall       bool
}

func TestExternalPersistJoinsCommitBatch(t *testing.T) {
	for _, tc := range []commitBatchCase{
		{name: "success"},
		{name: "failed sync", fail: true},
		{name: "later commit", laterCommit: true},
		{name: "stalled sync", stall: true},
		{name: "failed fallback", stall: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runExternalCommitBatch(t, tc)
		})
	}
}

func runExternalCommitBatch(t *testing.T, tc commitBatchCase) []conformObs {
	t.Helper()
	var obs []conformObs
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1700000000, 0))
		fs := sim.NewSimFS(sim.NewRand(303))
		gate := newSyncGateFS(fs)
		w, err := wal.Open(gate, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer w.Close()
		eng := newMapEngine(mapEngineConfig{Mode: VisibilityCommitOverlay, FS: sim.NewSimFS(sim.NewRand(404))})
		rt, err := OpenRuntime(ctx, RuntimeConfig{
			ShardID: 1, RecordType: wal.RecKVOp, VisibilityMode: VisibilityCommitOverlay,
			Engine: eng, WAL: w, Clock: clk, Term: 1, CommitTracking: true,
			ApplyMode: ApplyModeExternalPersist, LocalCommitPolicy: LocalCommitDeferred,
			ApplyNeedsPersistedCommit: true,
		})
		require.NoError(t, err)
		defer rt.Close()
		collector := &liveTraceCollector{rt: rt, eng: eng}
		rt.SetTraceSink(collector.sink())
		obs = []conformObs{{State: shardCommitStateFromRT("primary", rt)}}
		keys := []string{"k1"}
		if tc.laterCommit {
			keys = append(keys, "k2")
		}
		for _, key := range keys {
			st, err := eng.StageOnly(rt, mapOp{Key: key, Val: key})
			require.NoError(t, err)
			require.NoError(t, rt.finishWaitLocal(st))
		}
		rt.AdvanceCommit(1)
		syncs := gate.fdatasyncs.Load()
		entered, release := gate.ArmGateOnce()
		defer release()
		if tc.fail && !tc.stall {
			gate.FailNextSync(errors.New("failed batch sync"))
		}

		// the other shard writes shard 1's commit point in its batch.
		// stop the sync before the WAL publishes the saved LSN.
		appended := make(chan error, 1)
		go func() {
			_, err := w.AppendSync(wal.Record{Type: wal.RecKVOp, ShardID: 2, Term: 1, Payload: []byte("other")})
			appended <- err
		}()
		<-entered
		target := uint64(1)
		if tc.laterCommit {
			target = 2
			rt.AdvanceCommit(target)
		}
		persisted := make(chan error, 1)
		go func() { persisted <- rt.PersistCommitAndApply(ctx, target) }()
		synctest.Wait()
		if tc.laterCommit {
			// the batch lacks the later commit.  wal.ckpt must save it
			// without waiting for the other shard.
			select {
			case err := <-persisted:
				require.NoError(t, err)
			default:
				t.Fatal("waited for a batch without the requested commit")
			}
			require.Equal(t, target, rt.PersistedCommittedLSN())
			require.Equal(t, target, rt.AppliedLSN())
			release()
			require.NoError(t, <-appended)
			require.Equal(t, target, rt.PersistedCommittedLSN())
			require.Equal(t, syncs+2, gate.fdatasyncs.Load())
			return
		}
		select {
		case err := <-persisted:
			t.Fatalf("persist finished before the batch sync, err %v", err)
		default:
		}
		require.Zero(t, rt.AppliedLSN())
		require.Zero(t, rt.PersistedCommittedLSN())
		if tc.stall {
			if tc.fail {
				gate.FailNextSync(errors.New("failed checkpoint sync"))
			}
			clk.Advance(time.Millisecond)
			synctest.Wait()
			select {
			case err := <-persisted:
				if tc.fail {
					require.ErrorIs(t, err, wal.ErrWALHalted)
					require.Zero(t, rt.PersistedCommittedLSN())
					require.Zero(t, rt.AppliedLSN())
					release()
					<-appended
					return
				}
				require.NoError(t, err)
			default:
				t.Fatal("stalled batch blocked checkpoint")
			}
			require.Equal(t, syncs+2, gate.fdatasyncs.Load())
			require.Equal(t, target, rt.PersistedCommittedLSN())
			require.Equal(t, target, rt.AppliedLSN())
			release()
			require.NoError(t, <-appended)
		} else {
			release()
			if tc.fail {
				require.ErrorIs(t, <-appended, wal.ErrWALHalted)
				require.ErrorIs(t, <-persisted, wal.ErrWALHalted)
				require.Zero(t, rt.PersistedCommittedLSN())
				require.Zero(t, rt.AppliedLSN())
				return
			}
			require.NoError(t, <-appended)
			require.NoError(t, <-persisted)
			require.Equal(t, syncs+1, gate.fdatasyncs.Load())
		}
		require.Equal(t, target, rt.PersistedCommittedLSN())
		require.Equal(t, target, rt.AppliedLSN())
		require.NoError(t, rt.Watermarks().CheckLSNOrder())

		for _, rec := range collector.snapshot() {
			action := rec.ev.Action
			if action == "ApplyCompleteHead" {
				action = "EnvApply"
			}
			obs = append(obs, conformObs{Action: action, State: shardCommitStateFromRec("primary", rec)})
		}
		fs.Crash(sim.PowerLossDropAll)
		reopened, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		require.NoError(t, err)
		defer reopened.Close()
		require.Equal(t, target, reopened.PersistedCommittedLSN(1))
	})
	return obs
}

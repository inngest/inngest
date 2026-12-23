package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/pebblepool"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/stretchr/testify/require"
)

func openTestKVGroupWithTrace(
	t *testing.T,
	groupID uint32,
	usePebble bool,
	deferApply bool,
	clk *sim.SimClock,
	traceSink func(TraceEvent),
) (*KVGroup, *wal.WAL, *wal.NodeWALCoordinator) {
	t.Helper()
	wfs := sim.NewSimFS(sim.NewRand(uint64(groupID*101 + 7)))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	t.Cleanup(func() { _ = w.Close() })
	coord := wal.NewNodeWALCoordinator(w, clk)
	t.Cleanup(func() { _ = coord.Close() })

	cfg := KVGroupConfig{
		GroupID:          groupID,
		NodeID:           fmt.Sprintf("kv-stage-n%d", groupID),
		Clock:            clk,
		WAL:              w,
		WALCoord:         coord,
		MetaFS:           sim.NewSimFS(sim.NewRand(uint64(groupID*101 + 11))),
		DeferEngineApply: deferApply,
		TraceSink:        traceSink,
	}
	if usePebble {
		pfs := vfs.NewMem()
		pool, err := pebblepool.Open(pebblepool.PoolConfig{
			Dir:           "kvpool",
			FS:            pfs,
			Class:         pebblepool.ClassKV,
			NumDBs:        1,
			MemTableBytes: 1 << 20,
			Clock:         clk,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		cfg.PebbleDB = pool.DBForGroup(groupID)
		cfg.PebbleFS = pfs
		cfg.SnapshotDir = fmt.Sprintf("shard-%d/kv", groupID)
	} else {
		pool, err := pebblepool.NewMemPool(pebblepool.ClassKV, 1, 0, clk)
		require.NoError(t, err)
		t.Cleanup(func() { _ = pool.Close() })
		cfg.MemDB = pool.DBForGroup(groupID)
	}

	g, err := OpenKVGroup(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = g.Close() })
	return g, w, coord
}

// TestKVGroupStageWithApplyHookClosesUnenqueuedLSNWindow verifies:
//  1. Zero-progress clamped Apply returns WaitingOnStage=true and emits ZERO
//     phantom KV.StartApply / KV.FinishApply trace events (preserving TLA+
//     zero-stutter conformance in both kvGroupStaging.Apply and shard.Runtime).
//  2. Partial-progress clamped Apply clamps KV.StartApply target_lsn and emits
//     matching KV.FinishApply without advancing past stagingInFlightLSN.
//  3. Concurrent primary writes (stageWithApplyHook) + InstallPartitionTail
//     (stageWithApplyHook + head.ready) under DeferEngineApply=true race the
//     background applier with zero lost keys, zero skipped LSNs, and empty
//     applyQ after drain.
func TestKVGroupStageWithApplyHookClosesUnenqueuedLSNWindow(t *testing.T) {
	ctx := context.Background()

	for _, usePebble := range []bool{false, true} {
		usePebble := usePebble
		t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
			t.Run("UnitPinAndZeroPhantomTrace", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_000, 0))
				var (
					evMu   sync.Mutex
					events []TraceEvent
				)
				sink := func(ev TraceEvent) {
					evMu.Lock()
					events = append(events, ev)
					evMu.Unlock()
				}
				takeEvents := func() []TraceEvent {
					evMu.Lock()
					out := append([]TraceEvent(nil), events...)
					events = nil
					evMu.Unlock()
					return out
				}

				g, w, _ := openTestKVGroupWithTrace(t, 8101, usePebble, true, clk, sink)
				const pid partition.PartitionID = 11
				const ep1 partition.OwnershipEpoch = 1
				require.NoError(t, g.InitPartition(ctx, pid, ep1))
				g.MarkCPActivated(pid, ep1)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))

				// Pause background applier so we deterministically drive Apply.
				g.rt.PauseAndDrainApply()
				defer g.rt.ResumeApply()

				baseLSN := g.appliedGroupLSN.Load()
				_ = takeEvents()

				// Pin stagingInFlightLSN at baseLSN+1 so clampedUpTo == baseLSN <= appliedGroupLSN.
				g.stagingInFlightLSN.Store(baseLSN + 1)

				// 1) Direct staging.Apply: must return WaitingOnStage=true with ZERO KV.StartApply!
				res := g.staging.Apply(baseLSN + 3)
				require.NoError(t, res.Err)
				require.True(t, res.WaitingOnStage)
				require.Equal(t, baseLSN, res.AppliedThrough)
				for _, ev := range takeEvents() {
					require.NotEqual(t, "KV.StartApply", ev.Action, "zero-progress clamped Apply must not emit KV.StartApply")
					require.NotEqual(t, "KV.FinishApply", ev.Action, "zero-progress clamped Apply must not emit KV.FinishApply")
				}

				// 2) Drive through shard.Runtime.StepApplyUpTo to verify runtime_apply.go
				//    also suppresses ApplyCompleteHead / KV.FinishApply on zero-progress WaitingOnStage!
				// Stage + persist a real barrier at baseLSN+1, then pin stagingInFlightLSN at baseLSN+1.
				g.stagingInFlightLSN.Store(0)
				barrierLSN, err := g.AppendTermBarrier(1)
				require.NoError(t, err)
				require.Equal(t, baseLSN+1, barrierLSN)
				g.SetCommittedLSN(barrierLSN)
				require.NoError(t, w.PersistCommittedLSN(g.ShardID(), barrierLSN))
				g.rt.NotifyPersistedCommit()
				_ = takeEvents()

				g.stagingInFlightLSN.Store(barrierLSN)
				g.rt.ResumeApply()
				g.rt.PauseAndDrainApply()
				// StepApplyUpTo requires unpaused apply; run one synchronous step with pinned in-flight LSN.
				g.rt.ResumeApply()
				progressed, needRetry, stepErr := g.rt.StepApplyUpTo(ctx, barrierLSN)
				g.rt.PauseAndDrainApply()
				require.NoError(t, stepErr)
				require.False(t, progressed)
				require.False(t, needRetry)
				require.Equal(t, baseLSN, g.appliedGroupLSN.Load())
				for _, ev := range takeEvents() {
					require.NotEqual(t, "KV.StartApply", ev.Action, "StepApplyUpTo with zero-progress WaitingOnStage must not emit KV.StartApply")
					require.NotEqual(t, "KV.FinishApply", ev.Action, "StepApplyUpTo with zero-progress WaitingOnStage must not emit KV.FinishApply")
				}

				// 3) Pin stagingInFlightLSN at baseLSN+2 and apply up to baseLSN+3:
				//    clamps to baseLSN+1, advances to baseLSN+1, emits KV.StartApply(baseLSN+1) + WaitingOnStage=true.
				g.stagingInFlightLSN.Store(baseLSN + 2)
				res = g.staging.Apply(baseLSN + 3)
				require.NoError(t, res.Err)
				require.True(t, res.WaitingOnStage)
				require.Equal(t, baseLSN+1, res.AppliedThrough)
				evs := takeEvents()
				var sawStart bool
				for _, ev := range evs {
					if ev.Action == "KV.StartApply" {
						sawStart = true
						require.Equal(t, []any{baseLSN + 1}, ev.Params)
					}
				}
				require.True(t, sawStart, "partial-progress clamped Apply must emit KV.StartApply with clamped target")

				// 4) Release pin: next Apply finishes cleanly with WaitingOnStage=false.
				g.stagingInFlightLSN.Store(0)
				res = g.staging.Apply(baseLSN + 3)
				require.NoError(t, res.Err)
				require.False(t, res.WaitingOnStage)
				require.Equal(t, baseLSN+3, res.AppliedThrough)
			})

			// P1-1 regression: (a) clearing stagingInFlightLSN concurrently right
			// after KV.StartApply(clampedUpTo) still caps applyUpToTracked at
			// clampedUpTo; (b) when runtime appliedLSN < upTo <= appliedGroupLSN
			// with !clamped, KV.StartApply IS emitted to pair with KV.FinishApply.
			t.Run("StartApplyFinishApplyPairing", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_050, 0))
				var (
					evMu         sync.Mutex
					events       []TraceEvent
					onStartApply func()
				)
				sink := func(ev TraceEvent) {
					evMu.Lock()
					events = append(events, ev)
					cb := onStartApply
					evMu.Unlock()
					if ev.Action == "KV.StartApply" && cb != nil {
						cb()
					}
				}
				takeEvents := func() []TraceEvent {
					evMu.Lock()
					out := append([]TraceEvent(nil), events...)
					events = nil
					evMu.Unlock()
					return out
				}

				g, w, _ := openTestKVGroupWithTrace(t, 8103, usePebble, true, clk, sink)
				const pid partition.PartitionID = 12
				const ep1 partition.OwnershipEpoch = 1
				require.NoError(t, g.InitPartition(ctx, pid, ep1))
				g.MarkCPActivated(pid, ep1)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))

				g.rt.PauseAndDrainApply()
				defer g.rt.ResumeApply()

				baseLSN := g.appliedGroupLSN.Load()
				_ = takeEvents()

				// (a) Pin stagingInFlightLSN = baseLSN+2, so Apply(baseLSN+3)
				// computes clampedUpTo = baseLSN+1 and emits KV.StartApply(baseLSN+1).
				// Clear stagingInFlightLSN inside TraceSink right after KV.StartApply
				// and assert Apply still caps AppliedThrough at baseLSN+1 (matching
				// KV.StartApply) and reports WaitingOnStage=true.
				g.stagingInFlightLSN.Store(baseLSN + 2)
				evMu.Lock()
				onStartApply = func() {
					g.stagingInFlightLSN.Store(0)
				}
				evMu.Unlock()

				res := g.staging.Apply(baseLSN + 3)
				evMu.Lock()
				onStartApply = nil
				evMu.Unlock()

				require.NoError(t, res.Err)
				require.True(t, res.WaitingOnStage, "clamped Apply must keep WaitingOnStage=true even if pin clears mid-apply")
				require.Equal(t, baseLSN+1, res.AppliedThrough, "Apply must cap applied horizon at clampedUpTo matching KV.StartApply")
				evs := takeEvents()
				var startTargets []uint64
				for _, ev := range evs {
					if ev.Action == "KV.StartApply" {
						startTargets = append(startTargets, ev.Params[0].(uint64))
					}
				}
				require.Equal(t, []uint64{baseLSN + 1}, startTargets)

				// (b) Stage+persist a barrier at baseLSN+1; g.appliedGroupLSN is
				// ALREADY baseLSN+1 while g.rt.AppliedLSN() is still baseLSN.
				// With !clamped (stagingInFlightLSN == 0), StepApplyUpTo(barrierLSN)
				// MUST emit BOTH KV.StartApply and KV.FinishApply as a matched pair!
				barrierLSN, err := g.AppendTermBarrier(1)
				require.NoError(t, err)
				require.Equal(t, baseLSN+1, barrierLSN)
				g.SetCommittedLSN(barrierLSN)
				require.NoError(t, w.PersistCommittedLSN(g.ShardID(), barrierLSN))
				g.rt.NotifyPersistedCommit()
				require.Equal(t, baseLSN, g.rt.AppliedLSN())
				require.Equal(t, baseLSN+1, g.appliedGroupLSN.Load())
				_ = takeEvents()

				g.rt.ResumeApply()
				_, needRetry, stepErr := g.rt.StepApplyUpTo(ctx, barrierLSN)
				g.rt.PauseAndDrainApply()
				require.NoError(t, stepErr)
				require.False(t, needRetry)
				require.Equal(t, barrierLSN, g.rt.AppliedLSN())

				var sawStart, sawFinish bool
				for _, ev := range takeEvents() {
					if ev.Action == "KV.StartApply" {
						sawStart = true
						require.Equal(t, []any{barrierLSN}, ev.Params)
					}
					if ev.Action == "KV.FinishApply" {
						sawFinish = true
						require.Equal(t, []any{barrierLSN, barrierLSN}, ev.Params)
					}
				}
				require.True(t, sawStart, "unclamped Apply with r.appliedLSN < upTo <= appliedGroupLSN must emit KV.StartApply")
				require.True(t, sawFinish, "unclamped Apply with r.appliedLSN < upTo <= appliedGroupLSN must emit matching KV.FinishApply")
			})

			t.Run("ConcurrentPrimaryWritesAndInstallPartitionTailStress", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_100, 0))
				g, _, _ := openTestKVGroupWithTrace(t, 8102, usePebble, true, clk, nil)

				const (
					activePart  partition.PartitionID = 21
					stagingPart partition.PartitionID = 22
					ep1         partition.OwnershipEpoch = 1
					ep2         partition.OwnershipEpoch = 2
				)
				require.NoError(t, g.InitPartition(ctx, activePart, ep1))
				g.MarkCPActivated(activePart, ep1)
				// Install empty snapshot for stagingPart at epoch 2 so it accepts InstallPartitionTail.
				_, err := g.InstallPartitionSnapshotChunk(ctx, PartSnapInstallReq{
					PartitionID:   stagingPart,
					ExpectedEpoch: ep2,
					SnapID:        9001,
					SnapSeq:       0,
					Final:         true,
				})
				require.NoError(t, err)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))

				const (
					activeWrites = 60
					tailBatches  = 60
				)

				// Generate real production-encoded tail batches from a source KVGroup.
				src, _, _ := openTestKVGroupWithTrace(t, 8199, false, false, clk, nil)
				require.NoError(t, src.InitPartition(ctx, stagingPart, ep1))
				src.MarkCPActivated(stagingPart, ep1)
				for i := 0; i < tailBatches; i++ {
					k := makeDirKey(t, byte(stagingPart), kvstore.KindValue, "ns", "tail", fmt.Sprintf("tk-%03d", i))
					_, err = src.partition(stagingPart).tbl.Set(ctx, kvstore.SetReq{
						Key:   k,
						Value: []byte(fmt.Sprintf("tv-%03d", i)),
						TTL:   time.Hour,
					})
					require.NoError(t, err)
				}
				tailResp, err := src.FetchPartitionTail(ctx, PartTailFetchReq{
					GroupID:        8199,
					PartitionID:    stagingPart,
					OwnershipEpoch: ep1,
					AfterSeq:       0,
					MaxBytes:       4 << 20,
				})
				require.NoError(t, err)
				require.Len(t, tailResp.Batches, tailBatches)
				tailReqs := tailResp.Batches

				var (
					writerWG  sync.WaitGroup
					flusherWG sync.WaitGroup
				)
				errCh := make(chan error, 3)

				// Writer 1: live primary writes on activePart via kvGroupPartitionLog.stage (stageWithApplyHook).
				writerWG.Add(1)
				go func() {
					defer writerWG.Done()
					p := g.partition(activePart)
					for i := 0; i < activeWrites; i++ {
						k := makeDirKey(t, byte(activePart), kvstore.KindValue, "ns", "act", fmt.Sprintf("ak-%03d", i))
						if _, werr := p.tbl.Set(ctx, kvstore.SetReq{
							Key:   k,
							Value: []byte(fmt.Sprintf("av-%03d", i)),
							TTL:   time.Hour,
						}); werr != nil {
							errCh <- werr
							return
						}
					}
				}()

				// Writer 2: concurrent InstallPartitionTail on stagingPart (stageWithApplyHook + head.ready).
				writerWG.Add(1)
				go func() {
					defer writerWG.Done()
					for i := 0; i < tailBatches; i += 5 {
						end := min(i+5, tailBatches)
						if _, ierr := g.InstallPartitionTail(ctx, PartTailInstallReq{
							PartitionID:   stagingPart,
							ExpectedEpoch: ep2,
							Batches:       tailReqs[i:end],
						}); ierr != nil {
							errCh <- ierr
							return
						}
					}
				}()

				// Concurrent applier driver: continuously flushes committed records while staging is in flight.
				stopFlush := make(chan struct{})
				flusherWG.Add(1)
				go func() {
					defer flusherWG.Done()
					for {
						select {
						case <-stopFlush:
							return
						default:
							_ = g.FlushPendingReplicatedContext(ctx)
							time.Sleep(time.Millisecond)
						}
					}
				}()

				writerWG.Wait()
				close(stopFlush)
				flusherWG.Wait()
				close(errCh)
				for e := range errCh {
					require.NoError(t, e)
				}

				require.NoError(t, g.FlushPendingReplicatedContext(ctx))
				require.Equal(t, uint64(0), g.stagingInFlightLSN.Load())
				require.Equal(t, 0, g.applyQ.Len())

				// Verify every key on BOTH activePart and stagingPart landed in durable engine.
				ap := g.partition(activePart)
				require.Equal(t, partition.PartitionSeq(activeWrites), ap.rawEng.AppliedPartitionSeq())
				for i := 0; i < activeWrites; i++ {
					k := makeDirKey(t, byte(activePart), kvstore.KindValue, "ns", "act", fmt.Sprintf("ak-%03d", i))
					_, pinned, ok, gerr := ap.rawEng.Get(k)
					require.NoError(t, gerr)
					require.True(t, ok, "missing active key %d", i)
					require.Equal(t, []byte(fmt.Sprintf("av-%03d", i)), pinned.Bytes)
					pinned.Release()
				}

				sp := g.partition(stagingPart)
				require.Equal(t, partition.PartitionSeq(tailBatches), sp.rawEng.AppliedPartitionSeq())
				for i := 0; i < tailBatches; i++ {
					k := makeDirKey(t, byte(stagingPart), kvstore.KindValue, "ns", "tail", fmt.Sprintf("tk-%03d", i))
					_, pinned, ok, gerr := sp.rawEng.Get(k)
					require.NoError(t, gerr)
					require.True(t, ok, "missing tail key %d", i)
					require.Equal(t, []byte(fmt.Sprintf("tv-%03d", i)), pinned.Bytes)
					pinned.Release()
				}
			})
		})
	}
}

// TestKVGroupStagingResetterResetsLowerLSNAndFencingLatches verifies that
// kvGroupStaging implements shard.StagingResetter and that RecShardReset to a
// lower baseLSN resets MinNonTruncatableLSN() to baseLSN (allowing subsequent
// TruncateWAL), clears stuck freezeFencing / reclaimFencing latches, and
// restores live writes after Unfence.
func TestKVGroupStagingResetterResetsLowerLSNAndFencingLatches(t *testing.T) {
	ctx := context.Background()

	for _, usePebble := range []bool{false, true} {
		usePebble := usePebble
		t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
			t.Run("ResetBelowPersistedCommitAndResumeLiveWrites", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_200, 0))
				g, w, _ := openTestKVGroupWithTrace(t, 8201, usePebble, true, clk, nil)

				const (
					pid1 partition.PartitionID = 31
					pid2 partition.PartitionID = 32
					ep1  partition.OwnershipEpoch = 1
				)
				require.NoError(t, g.InitPartition(ctx, pid1, ep1))
				require.NoError(t, g.InitPartition(ctx, pid2, ep1))
				g.MarkCPActivated(pid1, ep1)
				g.MarkCPActivated(pid2, ep1)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))

				p1 := g.partition(pid1)
				p2 := g.partition(pid2)
				for i := 0; i < 3; i++ {
					k := makeDirKey(t, byte(pid1), kvstore.KindValue, "ns", "rst", fmt.Sprintf("base-%02d", i))
					_, err := p1.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Hour})
					require.NoError(t, err)
				}
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))
				baseLSN := g.appliedGroupLSN.Load()
				require.GreaterOrEqual(t, baseLSN, uint64(5))

				// Pause applier and stage+persist 5 more writes so persistedCommitLSN > baseLSN.
				g.rt.PauseAndDrainApply()
				for i := 0; i < 5; i++ {
					k := makeDirKey(t, byte(pid1), kvstore.KindValue, "ns", "rst", fmt.Sprintf("hi-%02d", i))
					_, err := p1.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("hi"), TTL: time.Hour})
					require.NoError(t, err)
				}
				highLSN := g.rt.CommittedLSN()
				require.Greater(t, highLSN, baseLSN)
				require.NoError(t, w.PersistCommittedLSN(g.ShardID(), highLSN))
				g.SetPersistedCommitLSN(highLSN)
				require.Equal(t, highLSN, g.staging.MinNonTruncatableLSN())

				// Simulate stuck uncommitted control fencing latches on both partitions.
				p1.mu.Lock()
				p1.freezeFencing = true
				p1.freezeFenceLatched = true
				p1.mu.Unlock()
				p2.mu.Lock()
				p2.reclaimFencing = true
				p2.reclaimFenceLatched = true
				p2.mu.Unlock()

				// Fence and issue a real RecShardReset back to baseLSN (< prevPersisted)
				// while apply stays paused so runApplier cannot apply 6..highLSN first.
				_, _, _, err := g.Fence()
				require.NoError(t, err)

				const newTerm uint64 = 2
				require.NoError(t, g.AppendShardReset(newTerm, baseLSN, 0))
				g.rt.ResumeApply()

				// StagingResetter.Reset(baseLSN) must have lowered MinNonTruncatableLSN
				// and cleared both stuck fencing latches!
				require.Equal(t, baseLSN, g.staging.MinNonTruncatableLSN())
				require.LessOrEqual(t, g.appliedGroupLSN.Load(), baseLSN)
				require.Equal(t, baseLSN, g.persistedCommitLSN.Load())
				require.Equal(t, baseLSN, g.committedLSN.Load())
				require.Equal(t, 0, g.applyQ.Len())

				p1.mu.RLock()
				require.False(t, p1.freezeFencing, "freezeFencing must clear on RecShardReset")
				require.False(t, p1.freezeFenceLatched, "freezeFenceLatched must clear on RecShardReset")
				p1.mu.RUnlock()
				p2.mu.RLock()
				require.False(t, p2.reclaimFencing, "reclaimFencing must clear on RecShardReset")
				require.False(t, p2.reclaimFenceLatched, "reclaimFenceLatched must clear on RecShardReset")
				p2.mu.RUnlock()

				// TruncateWAL at baseLSN MUST succeed (would fail with ErrSuffixAlreadyApplied
				// if MinNonTruncatableLSN stayed stuck at highLSN).
				_, _, _, hashAtBase := g.WALState()
				require.NoError(t, g.TruncateWAL(newTerm, baseLSN, hashAtBase))

				// Unfence at newTerm+1 and verify live client writes succeed and flush cleanly.
				g.Unfence(newTerm + 1)
				_, err = g.AppendTermBarrier(newTerm + 1)
				require.NoError(t, err)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))

				kPost1 := makeDirKey(t, byte(pid1), kvstore.KindValue, "ns", "rst", "post-reset-1")
				_, err = p1.tbl.Set(ctx, kvstore.SetReq{Key: kPost1, Value: []byte("ok1"), TTL: time.Hour})
				require.NoError(t, err)
				kPost2 := makeDirKey(t, byte(pid2), kvstore.KindValue, "ns", "rst", "post-reset-2")
				_, err = p2.tbl.Set(ctx, kvstore.SetReq{Key: kPost2, Value: []byte("ok2"), TTL: time.Hour})
				require.NoError(t, err)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))
			})

			t.Run("ResetBelowAppliedLSNLowersMinNonTruncatable", func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_250, 0))
				g, _, _ := openTestKVGroupWithTrace(t, 8202, usePebble, true, clk, nil)

				const pid partition.PartitionID = 33
				const ep1 partition.OwnershipEpoch = 1
				require.NoError(t, g.InitPartition(ctx, pid, ep1))
				g.MarkCPActivated(pid, ep1)
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))

				p := g.partition(pid)
				for i := 0; i < 8; i++ {
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "rst", fmt.Sprintf("a-%02d", i))
					_, err := p.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("v"), TTL: time.Hour})
					require.NoError(t, err)
				}
				require.NoError(t, g.FlushPendingReplicatedContext(ctx))
				prevApplied := g.appliedGroupLSN.Load()
				require.GreaterOrEqual(t, prevApplied, uint64(9))

				p.mu.Lock()
				p.freezeFencing = true
				p.freezeFenceLatched = true
				p.mu.Unlock()

				_, _, _, err := g.Fence()
				require.NoError(t, err)

				lowerLSN := prevApplied - 4
				require.NoError(t, g.AppendShardReset(2, lowerLSN, 0))
				require.Equal(t, lowerLSN, g.staging.MinNonTruncatableLSN())
				require.Equal(t, lowerLSN, g.appliedGroupLSN.Load())
				require.Equal(t, lowerLSN, g.persistedCommitLSN.Load())

				p.mu.RLock()
				require.False(t, p.freezeFencing)
				require.False(t, p.freezeFenceLatched)
				p.mu.RUnlock()

				_, _, _, hashAtLower := g.WALState()
				require.NoError(t, g.TruncateWAL(2, lowerLSN, hashAtLower))
			})
		})
	}
}

// TestResetGroupMemoryZerosPersistedCommitLSN verifies that resetGroupMemory
// zeros persistedCommitLSN (alongside appliedGroupLSN and committedLSN) on BOTH
// KVGroup and QueueGroup, both directly and across a real WipeForInstall ->
// ResetFromSnapshot(snapLSN < prevPersisted) install.
func TestResetGroupMemoryZerosPersistedCommitLSN(t *testing.T) {
	ctx := context.Background()

	t.Run("KVGroup", func(t *testing.T) {
		for _, usePebble := range []bool{false, true} {
			usePebble := usePebble
			t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_300, 0))
				src, _, _ := openTestKVGroupWithTrace(t, 8301, usePebble, true, clk, nil)
				dst, _, _ := openTestKVGroupWithTrace(t, 8301, usePebble, true, clk, nil)

				const pid partition.PartitionID = 41
				const ep1 partition.OwnershipEpoch = 1

				// Seed src to a low snapLSN (Init + 1 write).
				require.NoError(t, src.InitPartition(ctx, pid, ep1))
				src.MarkCPActivated(pid, ep1)
				k0 := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "snap", "k0")
				_, err := src.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k0, Value: []byte("v0"), TTL: time.Hour})
				require.NoError(t, err)
				require.NoError(t, src.FlushPendingReplicatedContext(ctx))
				snapLSN := src.appliedGroupLSN.Load()
				require.NoError(t, src.FlushForSnapshot(ctx, snapLSN, 0))

				// Seed dst to a strictly higher persistedCommitLSN (Init + 12 writes).
				require.NoError(t, dst.InitPartition(ctx, pid, ep1))
				dst.MarkCPActivated(pid, ep1)
				for i := 0; i < 12; i++ {
					k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "snap", fmt.Sprintf("dst-%02d", i))
					_, err = dst.partition(pid).tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("high"), TTL: time.Hour})
					require.NoError(t, err)
				}
				require.NoError(t, dst.FlushPendingReplicatedContext(ctx))
				prevPersisted := dst.persistedCommitLSN.Load()
				require.Greater(t, prevPersisted, snapLSN)

				// Real WipeForInstall -> stream snapshot -> ResetFromSnapshot(snapLSN < prevPersisted).
				pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(snapLSN)
				require.NoError(t, err)
				defer unpin()
				require.Equal(t, snapLSN, pinnedLSN)

				_, _, _, err = dst.Fence()
				require.NoError(t, err)
				require.NoError(t, dst.WipeForInstall())
				require.Equal(t, uint64(0), dst.persistedCommitLSN.Load(), "WipeForInstall must zero persistedCommitLSN via resetGroupMemory")
				require.Equal(t, uint64(0), dst.staging.MinNonTruncatableLSN())

				buf := make([]byte, 4096)
				for _, f := range files {
					var off int64
					for off < f.Size {
						n, rerr := src.ReadSnapshotChunkForPin(pinID, f.Family, f.Name, off, buf)
						if n > 0 {
							require.NoError(t, dst.WriteSnapshotChunk(f.Family, f.Name, off, buf[:n]))
							off += int64(n)
						}
						if errors.Is(rerr, io.EOF) {
							break
						}
						require.NoError(t, rerr)
					}
					require.NoError(t, dst.FinalizeSnapshotFile(f.Family, f.Name, f.Checksum))
				}

				srcTerm, _, _, srcHash := src.WALState()
				if srcTerm == 0 {
					srcTerm = 1
				}
				require.NoError(t, dst.ResetFromSnapshot(srcTerm, snapLSN, srcHash))
				require.Equal(t, snapLSN, dst.staging.MinNonTruncatableLSN(), "MinNonTruncatableLSN must equal snapLSN (< prevPersisted)")
				require.Equal(t, snapLSN, dst.persistedCommitLSN.Load())

				// Direct resetGroupMemory() check.
				dst.resetGroupMemory()
				require.Equal(t, uint64(0), dst.appliedGroupLSN.Load())
				require.Equal(t, uint64(0), dst.committedLSN.Load())
				require.Equal(t, uint64(0), dst.persistedCommitLSN.Load())
				require.Equal(t, uint64(0), dst.staging.MinNonTruncatableLSN())
			})
		}
	})

	t.Run("QueueGroup", func(t *testing.T) {
		for _, usePebble := range []bool{false, true} {
			usePebble := usePebble
			t.Run(fmt.Sprintf("pebble=%v", usePebble), func(t *testing.T) {
				clk := sim.NewSimClock(time.Unix(1_767_700_400, 0))
				srcNode := openTestQGroupNode(t, 8311, "q-src", clk, newTestQGroupBacking(83110), testQGroupOpts{
					usePebble:        usePebble,
					deferEngineApply: true,
				})
				defer srcNode.close()
				dstNode := openTestQGroupNode(t, 8311, "q-dst", clk, newTestQGroupBacking(83111), testQGroupOpts{
					usePebble:        usePebble,
					deferEngineApply: true,
				})
				defer dstNode.close()

				src := srcNode.group
				dst := dstNode.group
				const pid partition.PartitionID = 42
				const ep1 partition.OwnershipEpoch = 1
				ptr := makeTestPtr(42, 1)

				// Seed src to a low snapLSN.
				require.NoError(t, src.InitPartition(ctx, pid, ep1))
				src.MarkCPActivated(pid, ep1)
				_, err := src.Enqueue(ctx, pid, ep1, makeTestEnqueueReq(ptr, "q0", clk.NowMS(), []byte("v0")))
				require.NoError(t, err)
				require.NoError(t, src.FlushPendingReplicatedContext(ctx))
				snapLSN := src.appliedGroupLSN.Load()
				require.NoError(t, src.FlushForSnapshot(ctx, snapLSN, 0))

				// Seed dst to a strictly higher persistedCommitLSN.
				require.NoError(t, dst.InitPartition(ctx, pid, ep1))
				dst.MarkCPActivated(pid, ep1)
				for i := 0; i < 12; i++ {
					_, err = dst.Enqueue(ctx, pid, ep1, makeTestEnqueueReq(ptr, fmt.Sprintf("dst-%02d", i), clk.NowMS(), []byte("high")))
					require.NoError(t, err)
				}
				require.NoError(t, dst.FlushPendingReplicatedContext(ctx))
				prevPersisted := dst.persistedCommitLSN.Load()
				require.Greater(t, prevPersisted, snapLSN)

				// Real WipeForInstall -> stream snapshot -> ResetFromSnapshot(snapLSN < prevPersisted).
				pinID, pinnedLSN, files, unpin, err := src.PinSnapshotWithHandle(snapLSN)
				require.NoError(t, err)
				defer unpin()
				require.Equal(t, snapLSN, pinnedLSN)

				_, _, _, err = dst.Fence()
				require.NoError(t, err)
				require.NoError(t, dst.WipeForInstall())
				require.Equal(t, uint64(0), dst.persistedCommitLSN.Load(), "WipeForInstall must zero persistedCommitLSN via resetGroupMemory")
				require.Equal(t, uint64(0), dst.staging.MinNonTruncatableLSN())

				buf := make([]byte, 8<<10)
				for _, sf := range files {
					var off int64
					for {
						n, rerr := src.ReadSnapshotChunkForPin(pinID, sf.Family, sf.Name, off, buf)
						if n > 0 {
							require.NoError(t, dst.WriteSnapshotChunk(sf.Family, sf.Name, off, buf[:n]))
							off += int64(n)
						}
						if rerr != nil || n == 0 {
							break
						}
					}
					require.NoError(t, dst.FinalizeSnapshotFile(sf.Family, sf.Name, sf.Checksum))
				}

				srcTerm, _, _, srcHash := src.WALState()
				if srcTerm == 0 {
					srcTerm = 1
				}
				require.NoError(t, dst.ResetFromSnapshot(srcTerm, pinnedLSN, srcHash))
				require.Equal(t, pinnedLSN, dst.staging.MinNonTruncatableLSN(), "MinNonTruncatableLSN must equal pinnedLSN (< prevPersisted)")
				require.Equal(t, pinnedLSN, dst.persistedCommitLSN.Load())

				// Direct resetGroupMemory() check.
				dst.resetGroupMemory()
				require.Equal(t, uint64(0), dst.appliedGroupLSN.Load())
				require.Equal(t, uint64(0), dst.committedLSN.Load())
				require.Equal(t, uint64(0), dst.persistedCommitLSN.Load())
				require.Equal(t, uint64(0), dst.staging.MinNonTruncatableLSN())
			})
		}
	})
}

// TestApplyQueueCompactionAfterBurstAndDrain verifies post-drain resource
// return (Global Rule #2) on both real KVGroup and real QueueGroup:
// pausing the applier, bursting 1,050+ entries into applyQ, applying down to a
// small tail compacts backing capacity below 256, and draining to empty nils
// entries, pendingByPart, and resets Bytes() to 0.
func TestApplyQueueCompactionAfterBurstAndDrain(t *testing.T) {
	ctx := context.Background()
	const burstCount = 1050
	const keepTail = 8

	t.Run("KVGroup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_700_500, 0))
		g, w, _ := openTestKVGroupWithTrace(t, 8401, false, true, clk, nil)
		pids := []partition.PartitionID{51, 52, 53, 54}
		for _, pid := range pids {
			require.NoError(t, g.InitPartition(ctx, pid, 1))
			g.MarkCPActivated(pid, 1)
		}
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))

		g.rt.PauseAndDrainApply()
		defer g.rt.ResumeApply()

		for i := 0; i < burstCount; i++ {
			pid := pids[i%len(pids)]
			p := g.partition(pid)
			k := makeDirKey(t, byte(pid), kvstore.KindValue, "ns", "burst", fmt.Sprintf("k-%04d", i))
			_, err := p.tbl.Set(ctx, kvstore.SetReq{Key: k, Value: []byte("burst-val"), TTL: time.Hour})
			require.NoError(t, err)
		}

		require.Equal(t, burstCount, g.applyQ.Len())
		require.Greater(t, g.applyQ.Bytes(), int64(0))
		g.applyQ.Lock()
		require.GreaterOrEqual(t, cap(g.applyQ.entries), 1024)
		g.applyQ.Unlock()

		committed := g.rt.CommittedLSN()
		require.NoError(t, w.PersistCommittedLSN(g.ShardID(), committed))
		g.SetPersistedCommitLSN(committed)

		// Apply down to keepTail remaining entries and verify compaction (< 256).
		require.NoError(t, g.applyUpTo(committed-keepTail))
		require.Equal(t, keepTail, g.applyQ.Len())
		g.applyQ.Lock()
		require.Less(t, cap(g.applyQ.entries), partApplyQueueCompactMinCap, "KVGroup applyQ cap must compact < 256 after burst+partial drain")
		require.Less(t, cap(g.applyQ.entries)+g.applyQ.headDrops, partApplyQueueCompactMinCap)
		g.applyQ.Unlock()

		// Drain remaining tail to empty and verify full resource return.
		require.NoError(t, g.applyUpTo(committed))
		g.applyQ.Lock()
		require.Equal(t, 0, len(g.applyQ.entries))
		require.Nil(t, g.applyQ.entries)
		require.Equal(t, 0, cap(g.applyQ.entries))
		require.Equal(t, 0, g.applyQ.headDrops)
		require.Nil(t, g.applyQ.pendingByPart)
		require.Equal(t, int64(0), g.applyQ.bytes)
		g.applyQ.Unlock()
		require.Equal(t, int64(0), g.applyQ.Bytes())
	})

	t.Run("QueueGroup", func(t *testing.T) {
		clk := sim.NewSimClock(time.Unix(1_767_700_600, 0))
		node := openTestQGroupNode(t, 8402, "q-burst", clk, newTestQGroupBacking(84020), testQGroupOpts{
			usePebble:        false,
			deferEngineApply: true,
		})
		defer node.close()
		g := node.group

		pids := []partition.PartitionID{61, 62, 63, 64}
		for _, pid := range pids {
			require.NoError(t, g.InitPartition(ctx, pid, 1))
			g.MarkCPActivated(pid, 1)
		}
		require.NoError(t, g.FlushPendingReplicatedContext(ctx))

		g.rt.PauseAndDrainApply()
		defer g.rt.ResumeApply()

		for i := 0; i < burstCount; i++ {
			pid := pids[i%len(pids)]
			ptr := makeTestPtr(byte(pid), 1)
			_, err := g.Enqueue(ctx, pid, 1, makeTestEnqueueReq(ptr, fmt.Sprintf("q-%04d", i), clk.NowMS(), []byte("burst-val")))
			require.NoError(t, err)
		}

		require.Equal(t, burstCount, g.applyQ.Len())
		require.Greater(t, g.applyQ.Bytes(), int64(0))
		g.applyQ.Lock()
		require.GreaterOrEqual(t, cap(g.applyQ.entries), 1024)
		g.applyQ.Unlock()

		committed := g.rt.CommittedLSN()
		require.NoError(t, node.wal.PersistCommittedLSN(g.ShardID(), committed))
		g.SetPersistedCommitLSN(committed)

		// Apply down to keepTail remaining entries and verify compaction (< 256).
		require.NoError(t, g.applyUpTo(committed-keepTail))
		require.Equal(t, keepTail, g.applyQ.Len())
		g.applyQ.Lock()
		require.Less(t, cap(g.applyQ.entries), partApplyQueueCompactMinCap, "QueueGroup applyQ cap must compact < 256 after burst+partial drain")
		require.Less(t, cap(g.applyQ.entries)+g.applyQ.headDrops, partApplyQueueCompactMinCap)
		g.applyQ.Unlock()

		// Drain remaining tail to empty and verify full resource return.
		require.NoError(t, g.applyUpTo(committed))
		g.applyQ.Lock()
		require.Equal(t, 0, len(g.applyQ.entries))
		require.Nil(t, g.applyQ.entries)
		require.Equal(t, 0, cap(g.applyQ.entries))
		require.Equal(t, 0, g.applyQ.headDrops)
		require.Nil(t, g.applyQ.pendingByPart)
		require.Equal(t, int64(0), g.applyQ.bytes)
		g.applyQ.Unlock()
		require.Equal(t, int64(0), g.OverlayBytes())
	})
}

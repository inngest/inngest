package cluster_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func assertEventually(timeout, interval time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(interval)
	}
	return fn()
}

// TestGateUncommittedSuffixDivergenceUnderPartition verifies end-to-end RF=3
// uncommitted suffix divergence across cluster.Node, cluster.Controller, and
// cluster.Client:
//  1. Baseline runs commit across all 3 replicas in Term 1.
//  2. Primary is partitioned from F2 while holding a valid lease, writes
//     uncommitted mutations that reach F1's WAL only (F2 never sees them).
//  3. Primary is isolated and its lease expires; F2 is elected at Term 2 with
//     non-shrinking NewInSync = [F2, F1].
//  4. F1 truncates its stale Term 1 WAL suffix in-band without shrinking InSync
//     and without triggering full snapshot catchup, while F2 commits divergent
//     Term 2 runs.
//  5. The healed old primary truncates/catches up cleanly, rejoins InSync, and
//     all 3 replicas converge with identical WALState and zero lost committed
//     or leaked uncommitted writes.
func TestGateUncommittedSuffixDivergenceUnderPartition(t *testing.T) {
	for _, f := range allGateEngineFactories() {
		t.Run(f.Name(), func(t *testing.T) {
			if f.Kind() == cluster.ShardKindRun {
				runGateUncommittedSuffixDivergenceUnderPartitionRun(t)
				return
			}
			runGateUncommittedSuffixDivergenceUnderPartitionForFactory(t, f)
		})
	}
}

func runGateUncommittedSuffixDivergenceUnderPartitionRun(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_761_000_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:             3,
		numRunShards:   1,
		numIdemShards:  1,
		reportInterval: 300 * time.Millisecond,
		partitionable:  true,
	})

	runWithClock := func(fn func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		deadline := time.Now().Add(10 * time.Second)
		for {
			select {
			case <-done:
				return
			default:
				if time.Now().After(deadline) {
					t.Fatalf("client op timed out")
				}
				gc.advanceClock(2 * time.Millisecond)
				time.Sleep(100 * time.Microsecond)
			}
		}
	}

	initTbl := gc.coord.Table()
	runShardID := initTbl.RunShardIDs[0]
	sr1, ok := initTbl.Shard(runShardID)
	require.True(t, ok)
	require.Len(t, sr1.InSync, 3)

	prim := sr1.Primary
	var followers []string
	for _, nid := range sr1.InSync {
		if nid != prim {
			followers = append(followers, nid)
		}
	}
	require.Len(t, followers, 2)
	f1, f2 := followers[0], followers[1]

	// Commit 3 baseline runs + steps in Term 1 across all 3 replicas.
	type committedRun struct {
		id       statev2.ID
		idemKey  string
		stepKey  string
		stepBody []byte
	}
	var baselineRuns []committedRun
	var seq uint64
	for i := range 3 {
		seq++
		id := gateRunID(uint64(gc.clk.NowMS()), seq)
		idemKey := fmt.Sprintf("part-base-%d", seq)
		stepKey := fmt.Sprintf("base-step-%d", i)
		stepBody := []byte(fmt.Sprintf(`{"phase":"baseline","i":%d}`, i))
		var createErr, stepErr error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, createErr = extCreate(opCtx, gc.client, gateCreateState(id, idemKey, 128))
			if createErr == nil {
				_, stepErr = extSvc(gc.client).SaveStep(opCtx, id, stepKey, stepBody)
			}
		})
		require.NoError(t, createErr)
		require.NoError(t, stepErr)
		baselineRuns = append(baselineRuns, committedRun{
			id:       id,
			idemKey:  idemKey,
			stepKey:  stepKey,
			stepBody: stepBody,
		})
	}

	// Ensure all 3 replicas have applied through the baseline committed LSN.
	primEng := gc.nodes[prim].Engine(runShardID)
	f1Eng := gc.nodes[f1].Engine(runShardID)
	f2Eng := gc.nodes[f2].Engine(runShardID)
	baselineLSN := primEng.CommittedLSN()
	require.Greater(t, baselineLSN, uint64(1))
	waitUntil(t, 3*time.Second, "all 3 replicas apply baseline Term 1 writes", func() bool {
		return f1Eng.AppliedLSN() >= baselineLSN && f2Eng.AppliedLSN() >= baselineLSN
	})
	gc.sendAllReports(ctx)

	// Spy on MsgCatchupStartReq arriving at f2 so we prove f1 truncates its
	// stale Term 1 suffix in-band without full snapshot catchup.
	var catchupStartsBeforeHeal atomic.Int32
	var primHealed atomic.Bool
	f2Node := gc.nodes[f2]
	f2Addr := gc.nodeSpecs[f2].Addr
	gc.mt.Register(f2Addr, func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == cluster.MsgCatchupStartReq && !primHealed.Load() {
			catchupStartsBeforeHeal.Add(1)
		}
		if msgID == cluster.MsgReplBatch {
			defer gc.replClock.enter(f2Node, payload)()
		}
		return f2Node.HandleRPC(c, msgID, payload)
	})

	// Partition prim <-> f2 while keeping prim <-> f1 connected and prim's lease
	// valid. Write 2 uncommitted runs directly to prim's shard engine so they
	// replicate durably into f1's WAL only while blocking on f2.
	primAddr := gc.nodeSpecs[prim].Addr
	f1Addr := gc.nodeSpecs[f1].Addr
	gc.mt.Partition(primAddr, f2Addr)

	seq++
	uncomm1 := gateRunID(uint64(gc.clk.NowMS()), seq)
	seq++
	uncomm2 := gateRunID(uint64(gc.clk.NowMS()), seq)

	uncommCtx, cancelUncomm := context.WithCancel(ctx)
	defer cancelUncomm()
	uncommErr1 := make(chan error, 1)
	uncommErr2 := make(chan error, 1)
	go func() {
		_, err := extCreate(uncommCtx, primEng, gateCreateState(uncomm1, "part-uncomm-1", 128))
		uncommErr1 <- err
	}()
	waitUntil(t, 3*time.Second, "f1 durably persists uncommitted LSN+1", func() bool {
		return f1Eng.DurableLSN() >= baselineLSN+1
	})
	go func() {
		_, err := extCreate(uncommCtx, primEng, gateCreateState(uncomm2, "part-uncomm-2", 128))
		uncommErr2 <- err
	}()
	waitUntil(t, 3*time.Second, "f1 durably persists uncommitted LSN+2", func() bool {
		return f1Eng.DurableLSN() >= baselineLSN+2
	})

	// Confirm uncommitted writes reached f1's WAL only (never applied to f1
	// memory) and never reached f2 at all.
	require.Equal(t, baselineLSN+2, f1Eng.DurableLSN())
	require.Equal(t, baselineLSN, f1Eng.AppliedLSN())
	ex1, err := f1Eng.RecordExists(ctx, uncomm1.RunID)
	require.NoError(t, err)
	require.False(t, ex1, "uncommitted run 1 must not be applied in f1 memory")
	ex2, err := f1Eng.RecordExists(ctx, uncomm2.RunID)
	require.NoError(t, err)
	require.False(t, ex2, "uncommitted run 2 must not be applied in f1 memory")
	require.Equal(t, baselineLSN, f2Eng.DurableLSN())

	// Isolate old primary completely (both peers + coordinator) and let its
	// lease expire so the two blocked uncommitted client requests time out.
	gc.nodePart[prim].Store(true)
	gc.mt.Partition(primAddr, f1Addr)

	gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	cancelUncomm()
	require.Error(t, <-uncommErr1)
	require.Error(t, <-uncommErr2)

	// Elect f2 at Term 2 with non-shrinking NewInSync = [f2, f1].
	curSR, ok := gc.coord.Table().Shard(runShardID)
	require.True(t, ok)
	f2Row, ok := gc.coord.Table().Node(f2)
	require.True(t, ok)
	_, err = gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         runShardID,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          f2,
		CandidateBootID: f2Row.BootID,
		CandidateTerm:   1,
		NewInSync:       []string{f2, f1},
	})
	require.NoError(t, err)

	// Wait for f2 to satisfy WaitLeaseBeforeOpen, replicate Term 2 barrier to
	// f1 (triggering in-band WAL-only suffix truncation on f1), confirm the
	// barrier, and open for writes, while the controller also fails over the
	// idempotency shard off the isolated primary.
	idemShardID := initTbl.IdemShardIDs[0]
	waitUntil(t, 10*time.Second, "f2 opens at Term 2 with f1 truncated in-band", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, ok := gc.coord.Table().Shard(runShardID)
		if !ok || sr.Primary != f2 || sr.Term != 2 || sr.MinCommittedTerm != 2 || !f2Node.Replica(runShardID).IsOpen() {
			return false
		}
		isr, ok := gc.coord.Table().Shard(idemShardID)
		if !ok || isr.Primary == "" || isr.Primary == prim || isr.MinCommittedTerm < isr.Term {
			return false
		}
		idemNode := gc.nodes[isr.Primary]
		return idemNode != nil && idemNode.Replica(idemShardID) != nil && idemNode.Replica(idemShardID).IsOpen()
	})
	_, err = gc.client.RefreshTable(ctx)
	require.NoError(t, err)

	srTerm2, _ := gc.coord.Table().Shard(runShardID)
	require.Equal(t, []string{f2, f1}, srTerm2.InSync, "InSync must stay [f2, f1] without shrinking")
	require.Zero(t, catchupStartsBeforeHeal.Load(), "f1 must truncate stale Term 1 suffix in-band without full snapshot catchup")
	require.False(t, gc.nodes[f1].Replica(runShardID).NeedsCatchup(), "f1 must not latch NeedsCatchup")

	// Commit 2 divergent Term 2 runs + steps through cluster.Client.
	var term2Runs []committedRun
	for i := range 2 {
		seq++
		id := gateRunID(uint64(gc.clk.NowMS()), seq)
		idemKey := fmt.Sprintf("part-t2-%d", seq)
		stepKey := fmt.Sprintf("t2-step-%d", i)
		stepBody := []byte(fmt.Sprintf(`{"phase":"term2","i":%d}`, i))
		var createErr, stepErr error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, createErr = extCreate(opCtx, gc.client, gateCreateState(id, idemKey, 128))
			if createErr == nil {
				_, stepErr = extSvc(gc.client).SaveStep(opCtx, id, stepKey, stepBody)
			}
		})
		require.NoError(t, createErr)
		require.NoError(t, stepErr)
		term2Runs = append(term2Runs, committedRun{
			id:       id,
			idemKey:  idemKey,
			stepKey:  stepKey,
			stepBody: stepBody,
		})
	}

	term2Committed := f2Eng.CommittedLSN()
	waitUntil(t, 3*time.Second, "f1 applies Term 2 committed writes", func() bool {
		return f1Eng.AppliedLSN() >= term2Committed
	})
	ex1After, err := f1Eng.RecordExists(ctx, uncomm1.RunID)
	require.NoError(t, err)
	require.False(t, ex1After, "truncated uncommitted run 1 must stay absent on f1")
	ex2After, err := f1Eng.RecordExists(ctx, uncomm2.RunID)
	require.NoError(t, err)
	require.False(t, ex2After, "truncated uncommitted run 2 must stay absent on f1")

	// Heal the old primary (which still has uncommitted Term 1 writes in its
	// WAL & memory) and wait for it to truncate/catch up cleanly and rejoin RF=3.
	primHealed.Store(true)
	gc.nodePart[prim].Store(false)
	gc.mt.Heal(primAddr, f1Addr)
	gc.mt.Heal(primAddr, f2Addr)

	ticks := 0
	waitUntil(t, 10*time.Second, "healed old primary truncates/catches up and rejoins RF=3 InSync", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		ticks++
		if ticks%4 == 0 {
			gc.sendAllReports(ctx)
			_ = gc.ctrl.Step(ctx)
		}
		sr, ok := gc.coord.Table().Shard(runShardID)
		return ok && len(sr.InSync) == 3 && sr.MinCommittedTerm == sr.Term && f2Node.Replica(runShardID).IsOpen()
	})

	// Flush peers and verify all 3 replicas converge identically with zero lost
	// committed writes and zero leaked uncommitted writes.
	if rep := f2Node.Replica(runShardID).Replicator(); rep != nil {
		runWithClock(func() {
			fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, err = rep.FlushPeers(fCtx)
		})
		require.NoError(t, err)
	}
	finalCommitted := f2Eng.CommittedLSN()
	waitUntil(t, 3*time.Second, "all 3 replicas apply final committed LSN", func() bool {
		return f1Eng.AppliedLSN() >= finalCommitted && primEng.AppliedLSN() >= finalCommitted
	})

	f2Term, f2Dur, _, f2Hash := f2Eng.WALState()
	require.Equal(t, uint64(2), f2Term)
	for _, peerID := range []string{f1, prim} {
		pTerm, pDur, _, pHash := gc.nodes[peerID].Engine(runShardID).WALState()
		require.Equal(t, f2Term, pTerm, "replica %s WAL term mismatch", peerID)
		require.Equal(t, f2Dur, pDur, "replica %s WAL durableLSN mismatch", peerID)
		require.Equal(t, f2Hash, pHash, "replica %s WAL prefixHash mismatch", peerID)
	}

	allCommitted := append(slices.Clone(baselineRuns), term2Runs...)
	for _, nid := range []string{f2, f1, prim} {
		eng := gc.nodes[nid].Engine(runShardID)
		for _, cr := range allCommitted {
			ex, err := eng.RecordExists(ctx, cr.id.RunID)
			require.NoError(t, err)
			require.True(t, ex, "replica %s missing committed run %s", nid, cr.id.RunID)
			steps, err := extSvc(eng).LoadSteps(ctx, cr.id)
			require.NoError(t, err)
			require.Equal(t, cr.stepBody, []byte(steps[cr.stepKey]), "replica %s step mismatch on %s", nid, cr.id.RunID)
		}
		for _, uid := range []statev2.ID{uncomm1, uncomm2} {
			ex, err := eng.RecordExists(ctx, uid.RunID)
			require.NoError(t, err)
			require.False(t, ex, "replica %s leaked uncommitted run %s", nid, uid.RunID)
		}
	}
}

// TestGatePowerLossTornPageAndReorderSubsetDurability runs multi-round RF=2
// and RF=3 crash-recovery chaos exercising BOTH sim.PowerLossTornPage and
// sim.PowerLossReorderSubset across primary crashes, follower crashes, WAL
// reclamation, and simultaneous multi-node crashes while concurrent writes are
// in flight, verifying zero lost acknowledged writes, zero corrupted payloads,
// and bit-for-bit parity across run and idempotency shards.
func TestGatePowerLossTornPageAndReorderSubsetDurability(t *testing.T) {
	for _, f := range allGateEngineFactories() {
		t.Run(f.Name(), func(t *testing.T) {
			if f.Kind() == cluster.ShardKindRun {
				runGatePowerLossTornPageAndReorderSubsetDurabilityRun(t)
				return
			}
			runGatePowerLossTornPageAndReorderSubsetDurabilityForFactory(t, f)
		})
	}
}

func runGatePowerLossTornPageAndReorderSubsetDurabilityRun(t *testing.T) {
	profiles := []struct {
		name string
		rf   int
	}{
		{name: "RF2", rf: 2},
		{name: "RF3", rf: 3},
	}

	for profIdx, prof := range profiles {
		t.Run(prof.name, func(t *testing.T) {
			ctx := context.Background()
			rng := sim.NewRand(uint64(profIdx+1)*424242 + 17)

			specs := make([]gateNodeSpec, prof.rf)
			azs := []string{"az-a", "az-b", "az-c"}
			for i := range prof.rf {
				specs[i] = gateNodeSpec{
					ID: fmt.Sprintf("n%d", i+1),
					AZ: azs[i%len(azs)],
				}
			}

			gc := newGateCluster(t, gateClusterOpts{
				baseMS:          1_762_000_000_000 + int64(profIdx)*100_000,
				nodes:           specs,
				rf:              prof.rf,
				numRunShards:    1,
				numIdemShards:   1,
				walSegmentBytes: 64 << 10,
				reportInterval:  300 * time.Millisecond,
				engineOpts: []engine.Option{
					engine.WithArenaBytes(4 << 20),
					engine.WithMaxOverflowBytes(4 << 20),
					engine.WithMaxRuns(512),
				},
			})

			initTbl := gc.coord.Table()
			runShardID := initTbl.RunShardIDs[0]
			idemShardID := initTbl.IdemShardIDs[0]
			allShardIDs := []uint32{runShardID, idemShardID}

			bootGen := make(map[string]int, prof.rf)
			for _, id := range gc.nodeOrder {
				bootGen[id] = 1
			}
			nextBootID := func(nodeID string) string {
				bootGen[nodeID]++
				return fmt.Sprintf("%s-boot-%d", nodeID, bootGen[nodeID])
			}

			runWithClock := func(fn func()) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					fn()
				}()
				deadline := time.Now().Add(10 * time.Second)
				for {
					select {
					case <-done:
						return
					default:
						if time.Now().After(deadline) {
							t.Fatalf("client op timed out")
						}
						gc.advanceClock(2 * time.Millisecond)
						time.Sleep(100 * time.Microsecond)
					}
				}
			}

			waitPrimaryOpen := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
					}
					tbl := gc.coord.Table()
					for _, sid := range allShardIDs {
						sr, ok := tbl.Shard(sid)
						if !ok || sr.Primary == "" || sr.MinCommittedTerm < sr.Term {
							return false
						}
						n := gc.nodes[sr.Primary]
						if n == nil || n.Replica(sid) == nil || !n.Replica(sid).IsOpen() {
							return false
						}
					}
					return true
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			waitFullISR := func(desc string) {
				t.Helper()
				ticks := 0
				waitUntil(t, 10*time.Second, desc, func() bool {
					gc.advanceClock(20 * time.Millisecond)
					ticks++
					if ticks%5 == 0 {
						gc.sendAllReports(ctx)
						_ = gc.ctrl.Step(ctx)
					}
					tbl := gc.coord.Table()
					for _, sid := range allShardIDs {
						sr, ok := tbl.Shard(sid)
						if !ok || sr.Primary == "" || len(sr.InSync) != prof.rf || sr.MinCommittedTerm < sr.Term {
							return false
						}
						n := gc.nodes[sr.Primary]
						if n == nil || n.Replica(sid) == nil || !n.Replica(sid).IsOpen() {
							return false
						}
					}
					return true
				})
				gc.sendAllReports(ctx)
				_, _ = gc.client.RefreshTable(ctx)
			}

			var ledgerMu sync.Mutex
			ledger := make(map[ulid.ULID]*chaosRunLedger)
			var runOrder []ulid.ULID
			var seq atomic.Uint64

			// writeOneRun issues Create + 2x SaveStep (with 2 KiB incompressible
			// payloads to span multiple 512-byte sectors for torn-page testing) +
			// IncrementMetadataSize + ClaimFinalization, recording only client-
			// acknowledged mutations in the ledger.
			writeOneRun := func(opTimeout time.Duration) {
				s := seq.Add(1)
				id := gateRunID(uint64(gc.clk.NowMS()), s)
				idemKey := fmt.Sprintf("pl-%s-%d", prof.name, s)
				opCtx, cancel := context.WithTimeout(ctx, opTimeout)
				defer cancel()
				if _, err := extCreate(opCtx, gc.client, gateCreateState(id, idemKey, 2048)); err != nil {
					return
				}
				md, mdErr := extSvc(gc.client).LoadMetadata(opCtx, id)
				if mdErr != nil {
					return
				}
				ent := &chaosRunLedger{
					id:           id,
					idemKey:      idemKey,
					baseMetaSize: md.Metrics.MetadataSize,
					createdAcked: true,
					stepsAcked:   make(map[string][]byte),
				}
				ledgerMu.Lock()
				ledger[id.RunID] = ent
				runOrder = append(runOrder, id.RunID)
				ledgerMu.Unlock()

				for stepIdx := range 2 {
					stepKey := fmt.Sprintf("s%d-%d", s, stepIdx)
					body := []byte(fmt.Sprintf(`{"prof":%q,"seq":%d,"step":%d,"pad":"%0512d"}`, prof.name, s, stepIdx, s))
					if _, err := extSvc(gc.client).SaveStep(opCtx, id, stepKey, body); err == nil {
						ledgerMu.Lock()
						ent.stepsAcked[stepKey] = body
						ledgerMu.Unlock()
					}
				}
				delta := 17 + int(s%61)
				if err := extSvc(gc.client).IncrementMetadataSize(opCtx, id, delta); err == nil {
					ledgerMu.Lock()
					ent.metaDeltaAcked += delta
					ent.metaDeltaMax += delta
					ledgerMu.Unlock()
				} else if errors.Is(err, engine.ErrMutationOutcomeUnknown) {
					ledgerMu.Lock()
					ent.metaDeltaMax += delta
					ledgerMu.Unlock()
				}
				claim, claimErr := extClaim(opCtx, gc.client, md)
				ledgerMu.Lock()
				if claimErr != nil {
					ent.claimAmbiguous = true
				} else if claim.Claimed() {
					ent.claimWinners++
				}
				ledgerMu.Unlock()
			}

			runSyncBurst := func(count int, deleteOne bool) {
				for range count {
					runWithClock(func() { writeOneRun(3 * time.Second) })
				}
				if deleteOne {
					ledgerMu.Lock()
					var target *chaosRunLedger
					for _, rid := range runOrder {
						ent := ledger[rid]
						if !ent.deletedAcked && !ent.deleteAttempted {
							ent.deleteAttempted = true
							target = ent
							break
						}
					}
					ledgerMu.Unlock()
					if target != nil {
						var delErr error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							delErr = extSvc(gc.client).Delete(opCtx, target.id)
						})
						if delErr == nil {
							ledgerMu.Lock()
							target.deletedAcked = true
							ledgerMu.Unlock()
						}
					}
				}
			}

			verifyLedger := func(stage string) {
				t.Helper()
				ledgerMu.Lock()
				ids := slices.Clone(runOrder)
				ledgerMu.Unlock()
				for _, rid := range ids {
					ent := ledger[rid]
					var exists bool
					var exErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						exists, exErr = gc.client.RecordExists(opCtx, ent.id.RunID)
					})
					require.NoError(t, exErr, "%s: Exists(%s)", stage, rid)
					if ent.deletedAcked {
						require.False(t, exists, "%s: deleted run %s resurrected", stage, rid)
						dupID := gateRunID(uint64(gc.clk.NowMS()), seq.Add(1))
						var dupErr error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							_, dupErr = extCreate(opCtx, gc.client, gateCreateState(dupID, ent.idemKey, 64))
						})
						require.ErrorIs(t, dupErr, statestore.ErrTombstoned, "%s: deleted idem %q", stage, ent.idemKey)
						continue
					}
					if ent.createdAcked && !ent.deleteAttempted {
						require.True(t, exists, "%s: acknowledged run %s lost", stage, rid)
					}
					if !exists {
						continue
					}
					var md statev2.Metadata
					var mdErr error
					var steps map[string]json.RawMessage
					var stErr error
					runWithClock(func() {
						opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
						defer cancel()
						md, mdErr = extSvc(gc.client).LoadMetadata(opCtx, ent.id)
						if mdErr == nil {
							steps, stErr = extSvc(gc.client).LoadSteps(opCtx, ent.id)
						}
					})
					require.NoError(t, mdErr, "%s: LoadMetadata(%s)", stage, rid)
					require.NoError(t, stErr, "%s: LoadSteps(%s)", stage, rid)
					require.GreaterOrEqual(t, md.Metrics.MetadataSize, ent.baseMetaSize+ent.metaDeltaAcked, "%s: lost metadata increment on %s", stage, rid)
					require.LessOrEqual(t, md.Metrics.MetadataSize, ent.baseMetaSize+ent.metaDeltaMax, "%s: double-applied metadata increment on %s", stage, rid)
					for k, wantBody := range ent.stepsAcked {
						got, ok := steps[k]
						require.True(t, ok, "%s: run %s missing step %q", stage, rid, k)
						require.Equal(t, wantBody, []byte(got), "%s: run %s corrupted step %q", stage, rid, k)
					}
					if ent.claimWinners == 1 {
						var c2 statev2.FinalizationClaim
						var c2Err error
						runWithClock(func() {
							opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
							defer cancel()
							c2, c2Err = extClaim(opCtx, gc.client, md)
						})
						require.NoError(t, c2Err)
						require.True(t, c2.Claimed(), "%s: no-op ClaimFinalization on %s", stage, rid)
					}
				}
			}

			// crashWithLiveTraffic launches concurrent writes while crashing targets
			// under TornPage / ReorderSubset so pending un-fdatasynced writes and
			// directory renames are genuinely hit during crash injection.
			crashWithLiveTraffic := func(targets []string, modes []sim.PowerLossMode) {
				stopWrites := make(chan struct{})
				writerDone := make(chan struct{})
				go func() {
					defer close(writerDone)
					for {
						select {
						case <-stopWrites:
							return
						default:
							writeOneRun(400 * time.Millisecond)
						}
					}
				}()
				// Let concurrent writes start hitting SimFS before power loss.
				for range 4 {
					gc.advanceClock(2 * time.Millisecond)
					time.Sleep(1 * time.Millisecond)
				}
				for i, nid := range targets {
					gc.crashNode(nid, modes[i])
				}
				close(stopWrites)
				runWithClock(func() { <-writerDone })
			}

			// Initial baseline burst.
			runSyncBurst(4, true)

			var tornCount, reorderCount int
			for round := range 6 {
				waitFullISR(fmt.Sprintf("round %d pre-crash full ISR", round))
				sr, _ := gc.coord.Table().Shard(runShardID)
				prim := sr.Primary
				var followers []string
				for _, nid := range sr.InSync {
					if nid != prim {
						followers = append(followers, nid)
					}
				}
				foll := followers[rng.IntN(len(followers))]

				switch round {
				case 0:
					// Primary crash with PowerLossTornPage + quick restart.
					tornCount++
					crashWithLiveTraffic([]string{prim}, []sim.PowerLossMode{sim.PowerLossTornPage})
					gc.advanceClock(10 * time.Millisecond)
					gc.restartNode(prim, nextBootID(prim))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 0 torn-page primary reboot open")
					waitFullISR("round 0 torn-page primary reboot full ISR")

				case 1:
					// Follower crash with PowerLossReorderSubset + writes while down + rejoin.
					reorderCount++
					crashWithLiveTraffic([]string{foll}, []sim.PowerLossMode{sim.PowerLossReorderSubset})
					for range 8 {
						gc.advanceClock(300 * time.Millisecond)
						gc.sendAllReports(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 1 reorder follower down open")
					runSyncBurst(3, true)
					gc.restartNode(foll, nextBootID(foll))
					waitFullISR("round 1 reorder follower rejoin full ISR")

				case 2:
					// Primary crash with PowerLossReorderSubset + slow restart (> LeaseTTL).
					reorderCount++
					crashWithLiveTraffic([]string{prim}, []sim.PowerLossMode{sim.PowerLossReorderSubset})
					for range 8 {
						gc.advanceClock(300 * time.Millisecond)
						gc.sendAllReports(ctx)
					}
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 2 reorder primary failover open")
					runSyncBurst(3, false)
					gc.restartNode(prim, nextBootID(prim))
					waitFullISR("round 2 reorder primary rejoin full ISR")

				case 3:
					// Follower crash with PowerLossTornPage + WAL reclaim + restart.
					tornCount++
					for _, nid := range gc.nodeOrder {
						if n := gc.nodes[nid]; n != nil {
							_, _ = n.ReclaimSharedWAL()
						}
					}
					crashWithLiveTraffic([]string{foll}, []sim.PowerLossMode{sim.PowerLossTornPage})
					gc.advanceClock(15 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitFullISR("round 3 torn-page follower rejoin full ISR")

				case 4:
					// Simultaneous multi-node crash mixing TornPage (primary) and
					// ReorderSubset (followers) with reversed restart order.
					tornCount++
					reorderCount++
					targets := append([]string{prim}, followers...)
					modes := make([]sim.PowerLossMode, len(targets))
					modes[0] = sim.PowerLossTornPage
					for i := 1; i < len(modes); i++ {
						modes[i] = sim.PowerLossReorderSubset
					}
					crashWithLiveTraffic(targets, modes)
					gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
					slices.Reverse(targets)
					for _, nid := range targets {
						gc.restartNode(nid, nextBootID(nid))
					}
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 4 simultaneous mixed power-loss open")
					waitFullISR("round 4 simultaneous mixed power-loss full ISR")

				case 5:
					// Sequential ReorderSubset follower crash + TornPage primary crash
					// across both run and idem shards.
					tornCount++
					reorderCount++
					crashWithLiveTraffic([]string{foll}, []sim.PowerLossMode{sim.PowerLossReorderSubset})
					gc.advanceClock(10 * time.Millisecond)
					gc.restartNode(foll, nextBootID(foll))
					waitFullISR("round 5 pre-primary-torn full ISR")
					curSR, _ := gc.coord.Table().Shard(runShardID)
					crashWithLiveTraffic([]string{curSR.Primary}, []sim.PowerLossMode{sim.PowerLossTornPage})
					gc.advanceClock(10 * time.Millisecond)
					gc.restartNode(curSR.Primary, nextBootID(curSR.Primary))
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					waitPrimaryOpen("round 5 post-torn primary open")
					waitFullISR("round 5 post-torn full ISR")
				}

				require.NoError(t, gc.coord.Table().ValidateInvariants())
				runSyncBurst(2, round%2 == 0)
				verifyLedger(fmt.Sprintf("round_%d", round))
			}

			require.GreaterOrEqual(t, tornCount, 3, "must exercise PowerLossTornPage multiple times")
			require.GreaterOrEqual(t, reorderCount, 3, "must exercise PowerLossReorderSubset multiple times")

			// Final quiescence parity across ALL InSync replicas on run & idem shards.
			waitFullISR("final quiescence full ISR")
			for _, sid := range allShardIDs {
				sr, _ := gc.coord.Table().Shard(sid)
				primNode := gc.nodes[sr.Primary]
				if rep := primNode.Replica(sid).Replicator(); rep != nil {
					var fErr error
					runWithClock(func() {
						fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						_, fErr = rep.FlushPeers(fCtx)
					})
					require.NoError(t, fErr, "final FlushPeers shard %d", sid)
				}
			}
			verifyLedger("final_quiescence")

			finalSR, _ := gc.coord.Table().Shard(runShardID)
			primEng := gc.nodes[finalSR.Primary].Engine(runShardID)
			for _, rid := range runOrder {
				ent := ledger[rid]
				primEx, err := primEng.RecordExists(ctx, ent.id.RunID)
				require.NoError(t, err)
				var primSteps map[string]json.RawMessage
				if primEx {
					primSteps, err = extSvc(primEng).LoadSteps(ctx, ent.id)
					require.NoError(t, err)
				}
				for _, peerID := range finalSR.InSync {
					if peerID == finalSR.Primary {
						continue
					}
					follEng := gc.nodes[peerID].Engine(runShardID)
					follEx, err := follEng.RecordExists(ctx, ent.id.RunID)
					require.NoError(t, err)
					require.Equal(t, primEx, follEx, "parity Exists(%s) on %s", rid, peerID)
					if !primEx {
						continue
					}
					follSteps, err := extSvc(follEng).LoadSteps(ctx, ent.id)
					require.NoError(t, err)
					require.Equal(t, len(primSteps), len(follSteps), "parity step count(%s) on %s", rid, peerID)
					for k, pv := range primSteps {
						require.True(t, bytes.Equal(pv, follSteps[k]), "parity step %q mismatch(%s) on %s", k, rid, peerID)
					}
				}
			}
		})
	}
}

// TestGateClusterBackgroundMaintenanceColdTiering runs a 3-node RF=3 cluster
// with engine.WithBackgroundMaintenance enabled on every node, exercising
// automatic cold flushes, auxSpill, WAL reclamation, uncommitted suffix
// divergence + in-band truncation while maintenance ticks, cold tombstones,
// automatic defragmentation, planned transfer, and primary crash recovery —
// verifying zero maintenance errors, zero uncommitted leakage into cold /
// auxSpill / idem.snap, zero cold resurrections, and full 3-way parity.
func TestGateClusterBackgroundMaintenanceColdTiering(t *testing.T) {
	ctx := context.Background()
	var maintErrs atomic.Int64
	var lastMaintErr atomic.Value

	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_763_000_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:              3,
		numRunShards:    1,
		numIdemShards:   1,
		walSegmentBytes: 64 << 10,
		reportInterval:  300 * time.Millisecond,
		partitionable:   true,
		engineOpts: []engine.Option{
			engine.WithArenaBytes(12 << 20),
			engine.WithMaxOverflowBytes(8 << 20),
			engine.WithMaxRuns(512),
			engine.WithHighWaterMark(0.20),
			engine.WithFlushAge(2 * time.Second),
			engine.WithTombstoneTTL(2 * time.Second),
			engine.WithWALKeepReplayBytes(0),
			engine.WithBackgroundMaintenance(50 * time.Millisecond),
			engine.WithMaintenanceErrorHandler(func(err error) {
				// Ignore benign concurrent-mutation defrag aborts and simulated
				// power-loss handle invalidation during intentional crashes.
				if errors.Is(err, cold.ErrDefragAborted) || errors.Is(err, sim.ErrFileClosed) {
					return
				}
				maintErrs.Add(1)
				lastMaintErr.Store(err.Error())
			}),
		},
	})

	runWithClock := func(fn func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		deadline := time.Now().Add(15 * time.Second)
		for {
			select {
			case <-done:
				return
			default:
				if time.Now().After(deadline) {
					t.Fatalf("client op timed out")
				}
				gc.advanceClock(2 * time.Millisecond)
				time.Sleep(100 * time.Microsecond)
			}
		}
	}

	initTbl := gc.coord.Table()
	runShardID := initTbl.RunShardIDs[0]
	idemShardID := initTbl.IdemShardIDs[0]

	// Phase A: Write 75 runs with 48 KiB incompressible step payloads +
	// idempotency keys + ClaimFinalization so arena exceeds 25% of 2 MiB and
	// rolls sealed cold blocks + auxSpill claim segments + multiple WAL segments.
	rng := sim.NewRand(778899)
	payloadBuf := make([]byte, 48<<10)
	for i := range payloadBuf {
		payloadBuf[i] = 'a' + byte(rng.IntN(26))
	}
	stepPayload := []byte(fmt.Sprintf(`{"blob":"%s"}`, string(payloadBuf)))

	type trackedRun struct {
		id      statev2.ID
		idemKey string
		deleted bool
	}
	var runs []trackedRun
	var seq uint64
	for i := range 75 {
		seq++
		id := gateRunID(uint64(gc.clk.NowMS()), seq)
		idemKey := fmt.Sprintf("bg-maint-k-%d", seq)
		var createErr, stepErr, mdErr, claimErr error
		var md statev2.Metadata
		var claim statev2.FinalizationClaim
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, createErr = extCreate(opCtx, gc.client, gateCreateState(id, idemKey, 64))
			if createErr != nil {
				return
			}
			_, stepErr = extSvc(gc.client).SaveStep(opCtx, id, "big", stepPayload)
			if stepErr != nil {
				return
			}
			md, mdErr = extSvc(gc.client).LoadMetadata(opCtx, id)
			if mdErr != nil {
				return
			}
			claim, claimErr = extClaim(opCtx, gc.client, md)
		})
		require.NoError(t, createErr, "Create %d", i)
		require.NoError(t, stepErr, "SaveStep %d", i)
		require.NoError(t, mdErr, "LoadMetadata %d", i)
		require.NoError(t, claimErr, "ClaimFinalization %d", i)
		require.True(t, claim.Claimed(), "ClaimFinalization %d must succeed", i)
		runs = append(runs, trackedRun{id: id, idemKey: idemKey})

		// Keep leases fresh while advancing virtual clock slightly between writes.
		if i%10 == 9 {
			gc.advanceClock(100 * time.Millisecond)
			gc.sendAllReports(ctx)
		}
	}

	// Advance SimClock past FlushAge (keeping leases renewed!) so
	// background maintenance automatically flushes runs to cold on all 3 replicas.
	srA, _ := gc.coord.Table().Shard(runShardID)
	primA := srA.Primary
	waitUntil(t, 15*time.Second, "background maintenance flushes cold blocks", func() bool {
		gc.advanceClock(100 * time.Millisecond)
		gc.sendAllReports(ctx)
		time.Sleep(2 * time.Millisecond)
		for _, nid := range gc.nodeOrder {
			eng := gc.nodes[nid].Engine(runShardID)
			if eng.ColdStats().BytesWritten == 0 {
				return false
			}
		}
		return true
	})

	// Phase B: With background maintenance actively ticking, inject uncommitted
	// suffix divergence on f1 (primary partitioned from f2), tick maintenance
	// repeatedly + reclaim idem.snap, then elect f2 at Term 2 with [f2, f1] and
	// verify uncommitted writes NEVER leak to cold, auxSpill, or idem.snap!
	var followers []string
	for _, nid := range srA.InSync {
		if nid != primA {
			followers = append(followers, nid)
		}
	}
	f1, f2 := followers[0], followers[1]
	primEng := gc.nodes[primA].Engine(runShardID)
	f1Eng := gc.nodes[f1].Engine(runShardID)
	f2Eng := gc.nodes[f2].Engine(runShardID)
	baselineLSN := primEng.CommittedLSN()
	waitUntil(t, 5*time.Second, "followers apply Phase A committed LSN", func() bool {
		return f1Eng.AppliedLSN() >= baselineLSN && f2Eng.AppliedLSN() >= baselineLSN
	})

	gc.mt.Partition(gc.nodeSpecs[primA].Addr, gc.nodeSpecs[f2].Addr)
	seq++
	uncomm1 := gateRunID(uint64(gc.clk.NowMS()), seq)
	seq++
	uncomm2 := gateRunID(uint64(gc.clk.NowMS()), seq)
	uncommCtx, cancelUncomm := context.WithCancel(ctx)
	defer cancelUncomm()
	uncommErr1 := make(chan error, 1)
	uncommErr2 := make(chan error, 1)
	go func() {
		_, err := extCreate(uncommCtx, primEng, gateCreateState(uncomm1, "bg-uncomm-1", 4096))
		uncommErr1 <- err
	}()
	waitUntil(t, 3*time.Second, "f1 persists uncommitted run 1", func() bool {
		return f1Eng.DurableLSN() >= baselineLSN+1
	})
	go func() {
		_, err := extCreate(uncommCtx, primEng, gateCreateState(uncomm2, "bg-uncomm-2", 4096))
		uncommErr2 <- err
	}()
	waitUntil(t, 3*time.Second, "f1 persists uncommitted run 2", func() bool {
		return f1Eng.DurableLSN() >= baselineLSN+2
	})

	// Run several maintenance intervals while uncommitted records sit buffered
	// in f1's WAL (plus ReclaimSharedWAL to trigger idem.snap on all nodes).
	// Isolate primA from coordinator first so primA does not shrink f2 during
	// the maintenance ticks.
	gc.nodePart[primA].Store(true)
	for range 12 {
		gc.advanceClock(60 * time.Millisecond)
		gc.sendAllReports(ctx)
		time.Sleep(2 * time.Millisecond)
	}
	for _, nid := range gc.nodeOrder {
		_, _ = gc.nodes[nid].ReclaimSharedWAL()
	}
	exUncommF1, err := f1Eng.RecordExists(ctx, uncomm1.RunID)
	require.NoError(t, err)
	require.False(t, exUncommF1, "background maintenance must not leak uncommitted run 1 on f1")

	// Isolate primA from f1 too, let its lease expire, elect f2 at Term 2 with [f2, f1].
	gc.mt.Partition(gc.nodeSpecs[primA].Addr, gc.nodeSpecs[f1].Addr)
	gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 100*time.Millisecond)
	cancelUncomm()
	require.Error(t, <-uncommErr1)
	require.Error(t, <-uncommErr2)

	curSR, _ := gc.coord.Table().Shard(runShardID)
	f2Row, _ := gc.coord.Table().Node(f2)
	_, err = gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         runShardID,
		ExpectedEpoch:   curSR.Epoch,
		ExpectedTerm:    curSR.Term,
		NodeID:          f2,
		CandidateBootID: f2Row.BootID,
		CandidateTerm:   1,
		NewInSync:       []string{f2, f1},
	})
	require.NoError(t, err)

	waitUntil(t, 10*time.Second, "f2 opens at Term 2 with background maintenance active", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, ok := gc.coord.Table().Shard(runShardID)
		if !ok || sr.Primary != f2 || sr.Term != 2 || sr.MinCommittedTerm != 2 || !gc.nodes[f2].Replica(runShardID).IsOpen() {
			return false
		}
		isr, ok := gc.coord.Table().Shard(idemShardID)
		if !ok || isr.Primary == "" || isr.Primary == primA || isr.MinCommittedTerm < isr.Term {
			return false
		}
		in := gc.nodes[isr.Primary]
		return in != nil && in.Replica(idemShardID) != nil && in.Replica(idemShardID).IsOpen()
	})
	_, _ = gc.client.RefreshTable(ctx)

	// Heal primA and wait for full RF=3 ISR.
	gc.nodePart[primA].Store(false)
	gc.mt.Heal(gc.nodeSpecs[primA].Addr, gc.nodeSpecs[f1].Addr)
	gc.mt.Heal(gc.nodeSpecs[primA].Addr, gc.nodeSpecs[f2].Addr)
	waitUntil(t, 10*time.Second, "healed old primary rejoins RF=3 under background maintenance", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, ok := gc.coord.Table().Shard(runShardID)
		return ok && len(sr.InSync) == 3 && sr.MinCommittedTerm == sr.Term && gc.nodes[sr.Primary].Replica(runShardID).IsOpen()
	})

	// Confirm ZERO uncommitted leakage across all 3 nodes.
	for _, nid := range gc.nodeOrder {
		eng := gc.nodes[nid].Engine(runShardID)
		for _, uid := range []statev2.ID{uncomm1, uncomm2} {
			ex, err := eng.RecordExists(ctx, uid.RunID)
			require.NoError(t, err)
			require.False(t, ex, "node %s leaked uncommitted run %s into hot/cold state", nid, uid.RunID)
		}
	}

	// Phase C: Delete 65 of the 75 Phase A runs (~87%) so sealed cold blocks
	// become sparse and background maintenance automatically flushes tombstones
	// and defrags sealed cold blocks!
	for i := range 65 {
		var delErr error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			delErr = extSvc(gc.client).Delete(opCtx, runs[i].id)
		})
		require.NoError(t, delErr, "Delete %d", i)
		runs[i].deleted = true
		if i%15 == 14 {
			gc.advanceClock(100 * time.Millisecond)
			gc.sendAllReports(ctx)
		}
	}

	waitUntil(t, 15*time.Second, "background maintenance defrags sparse cold blocks", func() bool {
		gc.advanceClock(100 * time.Millisecond)
		gc.sendAllReports(ctx)
		time.Sleep(2 * time.Millisecond)
		sr, _ := gc.coord.Table().Shard(runShardID)
		return gc.nodes[sr.Primary].Engine(runShardID).ColdStats().DefraggedBlocks > 0
	})

	// Phase D: Planned TransferPrimary + primary crash/restart with cold blocks
	// and auxSpill segments on disk!
	srBeforeTx, _ := gc.coord.Table().Shard(runShardID)
	var txTarget string
	for _, nid := range srBeforeTx.InSync {
		if nid != srBeforeTx.Primary {
			txTarget = nid
			break
		}
	}
	var txErr error
	runWithClock(func() {
		opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		txErr = gc.client.TransferPrimary(opCtx, runShardID, txTarget)
	})
	require.NoError(t, txErr)

	waitUntil(t, 10*time.Second, "post-transfer primary opens", func() bool {
		gc.advanceClock(30 * time.Millisecond)
		gc.sendAllReports(ctx)
		sr, ok := gc.coord.Table().Shard(runShardID)
		return ok && sr.Primary == txTarget && sr.MinCommittedTerm == sr.Term && gc.nodes[txTarget].Replica(runShardID).IsOpen()
	})

	// Crash and restart the new primary to test cold + auxSpill + tombstone recovery.
	gc.crashNode(txTarget, sim.PowerLossDropAll)
	for range 8 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
	}
	_ = gc.ctrl.Step(ctx)
	waitUntil(t, 10*time.Second, "surviving primary opens after cold-tiered primary crash", func() bool {
		gc.advanceClock(30 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, ok := gc.coord.Table().Shard(runShardID)
		return ok && sr.Primary != "" && sr.Primary != txTarget && sr.MinCommittedTerm == sr.Term && gc.nodes[sr.Primary].Replica(runShardID).IsOpen()
	})

	gc.restartNode(txTarget, txTarget+"-boot-2")
	waitUntil(t, 15*time.Second, "restarted cold-tiered node rejoins RF=3", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		for _, sid := range []uint32{runShardID, idemShardID} {
			sr, ok := gc.coord.Table().Shard(sid)
			if !ok || len(sr.InSync) != 3 || sr.MinCommittedTerm < sr.Term {
				return false
			}
			if n := gc.nodes[sr.Primary]; n == nil || !n.Replica(sid).IsOpen() {
				return false
			}
		}
		return true
	})

	// Flush peers and verify all 10 surviving runs are intact and all 65 deleted
	// runs stay deleted across all 3 replicas, with zero maintenance errors.
	finalSR, _ := gc.coord.Table().Shard(runShardID)
	if rep := gc.nodes[finalSR.Primary].Replica(runShardID).Replicator(); rep != nil {
		var fErr error
		runWithClock(func() {
			fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, fErr = rep.FlushPeers(fCtx)
		})
		require.NoError(t, fErr)
	}
	_, _ = gc.client.RefreshTable(ctx)

	for _, r := range runs {
		for _, nid := range gc.nodeOrder {
			eng := gc.nodes[nid].Engine(runShardID)
			ex, err := eng.RecordExists(ctx, r.id.RunID)
			require.NoError(t, err)
			if r.deleted {
				require.False(t, ex, "node %s resurrected deleted cold run %s", nid, r.id.RunID)
				continue
			}
			require.True(t, ex, "node %s lost surviving cold run %s", nid, r.id.RunID)
			steps, err := extSvc(eng).LoadSteps(ctx, r.id)
			require.NoError(t, err)
			require.Equal(t, stepPayload, []byte(steps["big"]), "node %s corrupted surviving cold step on %s", nid, r.id.RunID)
		}
	}

	if maintErrs.Load() > 0 {
		t.Fatalf("expected zero background maintenance errors, got %d (last=%v)", maintErrs.Load(), lastMaintErr.Load())
	}
}

// TestGateLiveRaftCoordinatorFailoverWithStorageNodes wires 3 real HashiCorp
// Raft raftcoord.RaftCoordinator voters directly to 3 live cluster.Node storage
// nodes + cluster.Controller instances + cluster.Client under concurrent write
// load, verifies coalesced raft.Barrier() table-gated lease renewals, kills the
// active Raft leader (which is simultaneously a live storage shard primary),
// and verifies automatic Raft leader re-election, leadership grace window
// enforcement, storage primary failover, continued post-failover writes, and
// zero lost acknowledged writes.
func TestGateLiveRaftCoordinatorFailoverWithStorageNodes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	clk := sys.NewRealClock()
	mt := cluster.NewMemTransport(clk)

	const (
		leaseTTL       = 400 * time.Millisecond
		maxDrift       = 50 * time.Millisecond
		reportInterval = 60 * time.Millisecond
		nodeDeadAfter  = 600 * time.Millisecond
		stepInterval   = 50 * time.Millisecond
	)

	fastRaft := func(conf *raft.Config) {
		conf.HeartbeatTimeout = 80 * time.Millisecond
		conf.ElectionTimeout = 80 * time.Millisecond
		conf.LeaderLeaseTimeout = 80 * time.Millisecond
		conf.CommitTimeout = 5 * time.Millisecond
		conf.SnapshotThreshold = 1024
	}

	type liveVoterNode struct {
		id         string
		addr       string
		az         string
		raftAddr   string
		raftTrans  *raft.InmemTransport
		coord      *raftcoord.RaftCoordinator
		ctrl       *cluster.Controller
		disk       *gateNodeDisk
		node       *cluster.Node
		nodeCancel context.CancelFunc
		killed     atomic.Bool
	}

	specs := []struct {
		id string
		az string
	}{
		{id: "n1", az: "az-a"},
		{id: "n2", az: "az-b"},
		{id: "n3", az: "az-c"},
	}

	peers := make([]raftcoord.Peer, len(specs))
	raftTransports := make([]*raft.InmemTransport, len(specs))
	voters := make([]*liveVoterNode, len(specs))
	voterByID := make(map[string]*liveVoterNode, len(specs))

	for i, sp := range specs {
		addr := sp.id + ":9000"
		raddr := "raft-" + sp.id
		_, rt := raftcoord.NewInmemTransport(raddr)
		raftTransports[i] = rt
		peers[i] = raftcoord.Peer{
			ID:       sp.id,
			RaftAddr: raddr,
			Addr:     addr,
			Voter:    true,
		}
		v := &liveVoterNode{
			id:        sp.id,
			addr:      addr,
			az:        sp.az,
			raftAddr:  raddr,
			raftTrans: rt,
			disk:      newGateNodeDisk(uint64((i + 1) * 55_000)),
		}
		voters[i] = v
		voterByID[sp.id] = v
	}
	raftcoord.ConnectInmemTransports(raftTransports...)

	// Cleanup everything safely on test exit.
	t.Cleanup(func() {
		for _, v := range voters {
			if v.ctrl != nil {
				v.ctrl.Stop()
			}
			if v.nodeCancel != nil {
				v.nodeCancel()
			}
			if v.node != nil {
				_ = v.node.Close()
			}
			if v.coord != nil && !v.killed.Load() {
				_ = v.coord.Close()
			}
		}
	})

	// Start all 3 real RaftCoordinator voters.
	for _, v := range voters {
		coord, err := raftcoord.New(raftcoord.Config{
			ID:            v.id,
			Addr:          v.addr,
			RaftAddr:      v.raftAddr,
			Peers:         peers,
			InMemory:      true,
			Clock:         clk,
			LeaseTTL:      leaseTTL,
			MaxDrift:      maxDrift,
			RaftTransport: v.raftTrans,
			TuneRaft:      fastRaft,
			Transport:     mt.Client(v.addr),
			// the peer addresses are names of the in-memory transport, not
			// DNS names.
			Resolve: func(_ context.Context, seed string) ([]string, error) {
				return []string{seed}, nil
			},
		})
		require.NoError(t, err)
		v.coord = coord
		mt.Register(v.addr, discoveryThen(coord, nil))
	}

	waitRaftLeader := func(excludeID string) *liveVoterNode {
		t.Helper()
		var leader *liveVoterNode
		require.Eventually(t, func() bool {
			leader = nil
			for _, v := range voters {
				if v.killed.Load() || v.id == excludeID {
					continue
				}
				if v.coord.IsLeader() {
					leader = v
				}
			}
			if leader == nil {
				return false
			}
			for _, v := range voters {
				if v.killed.Load() {
					continue
				}
				if v.coord.LeaderAddr() != leader.addr {
					return false
				}
			}
			return true
		}, 10*time.Second, 20*time.Millisecond, "timed out waiting for live Raft leader")
		return leader
	}

	raftLeader1 := waitRaftLeader("")

	// Build each storage Node + co-located Controller BEFORE CmdInit so peer
	// RPC handlers are registered as soon as shards mount.
	for _, v := range voters {
		v := v
		ctrl := cluster.NewController(v.coord, cluster.ControllerConfig{
			Clock:         clk,
			LeaseTTL:      leaseTTL,
			MaxDrift:      maxDrift,
			StepInterval:  stepInterval,
			NodeDeadAfter: nodeDeadAfter,
			TransferPrimaryFunc: func(c context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
				if v.node == nil {
					return cluster.ErrPeerUnavailable
				}
				return v.node.SendTransferPrimary(c, fromNodeID, shardID, toNodeID, expectedTerm)
			},
			PrimaryShrinkFunc: func(c context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
				if v.node == nil {
					return cluster.ErrPeerUnavailable
				}
				return v.node.SendPrimaryShrink(c, primaryNodeID, shardID, targetNodeID, expectedTerm, expectedEpoch)
			},
		})
		v.ctrl = ctrl

		node, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:         v.id,
			Addr:           v.addr,
			AZ:             v.az,
			BootID:         v.id + "-boot-1",
			Voter:          true,
			WALFS:          v.disk.walFS,
			ShardFSFactory: v.disk.shardFactory(),
			Clock:          clk,
			Coordinator:    v.coord,
			Controller:     ctrl,
			Transport:      mt.Client(v.addr),
			ReportInterval: reportInterval,
			EngineOpts: []engine.Option{
				engine.WithArenaBytes(4 << 20),
				engine.WithMaxOverflowBytes(4 << 20),
				engine.WithMaxRuns(512),
			},

			KeyTTL:   24 * time.Hour,
			ClaimTTL: 24 * time.Hour,
		})
		require.NoError(t, err)
		v.node = node
		mt.Register(v.addr, discoveryThen(v.coord, node.HandleRPC))
	}

	// Propose CmdInit on the active Raft leader with 3 run shards (one primary
	// per voter node!) + 1 idem shard so killing the Raft leader simultaneously
	// kills an active storage shard primary!
	initRows := make([]cluster.NodeRow, len(voters))
	for i, v := range voters {
		initRows[i] = cluster.NodeRow{
			ID:     v.id,
			Addr:   v.addr,
			AZ:     v.az,
			BootID: v.id + "-boot-1",
			Voter:  true,
		}
	}
	initTbl, err := raftLeader1.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdInit,
		Nodes:         initRows,
		RF:            3,
		NumRunShards:  3,
		NumIdemShards: 1,
		LeaseTTLMS:    leaseTTL.Milliseconds(),
		MaxDriftMS:    maxDrift.Milliseconds(),
	})
	require.NoError(t, err)
	require.Equal(t, uint64(1), initTbl.Version)

	// Confirm the Raft leader is also primary for at least one run shard.
	var leaderOwnedShards []uint32
	for _, sid := range initTbl.RunShardIDs {
		sr, _ := initTbl.Shard(sid)
		if sr.Primary == raftLeader1.id {
			leaderOwnedShards = append(leaderOwnedShards, sid)
		}
	}
	require.NotEmpty(t, leaderOwnedShards, "3 run shards across 3 nodes must place at least one primary on the Raft leader")

	// Start all storage Nodes and co-located Controllers.
	for _, v := range voters {
		nodeCtx, nodeCancel := context.WithCancel(ctx)
		v.nodeCancel = nodeCancel
		require.NoError(t, v.node.Start(nodeCtx))
		v.ctrl.Start(nodeCtx)
	}

	// Wait until all 4 shards (3 run + 1 idem) are open with full RF=3 InSync.
	require.Eventually(t, func() bool {
		tbl := raftLeader1.coord.Table()
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || len(sr.InSync) != 3 || sr.MinCommittedTerm < sr.Term {
				return false
			}
			pv := voterByID[sr.Primary]
			if pv == nil || pv.node.Replica(sr.ShardID) == nil || !pv.node.Replica(sr.ShardID).IsOpen() {
				return false
			}
		}
		return true
	}, 10*time.Second, 25*time.Millisecond, "timed out waiting for all shards to open under live RaftCoordinator")

	// Verify coalesced raft.Barrier() table-gated lease renewals under
	// concurrent Report() calls, and confirm follower RaftCoordinator returns
	// ErrNotLeader directly.
	var raftFollower *liveVoterNode
	for _, v := range voters {
		if v != raftLeader1 {
			raftFollower = v
			break
		}
	}
	require.NotNil(t, raftFollower)
	_, err = raftFollower.coord.Report(ctx, cluster.NodeReport{
		NodeID: raftFollower.id,
		BootID: raftFollower.id + "-boot-1",
	})
	require.ErrorIs(t, err, cluster.ErrNotLeader)

	// Fire 4 rounds of simultaneous SendReport calls across all 3 distinct
	// voter nodes so concurrent reports coalesce through raft.Barrier() while
	// preserving per-node monotonic SentMono ordering.
	for range 4 {
		var barrierWG sync.WaitGroup
		barrierErrs := make(chan error, len(voters))
		for _, v := range voters {
			barrierWG.Add(1)
			go func(vn *liveVoterNode) {
				defer barrierWG.Done()
				reply, rErr := vn.node.SendReport(ctx)
				if rErr != nil {
					barrierErrs <- fmt.Errorf("SendReport(%s): %w", vn.id, rErr)
					return
				}
				if reply.LeaderID != raftLeader1.id || reply.LeaseTTL <= 0 || len(reply.GrantedShards) == 0 {
					barrierErrs <- fmt.Errorf("SendReport(%s): expected table-gated lease grant from %s, got leader=%s ttl=%v shards=%v",
						vn.id, raftLeader1.id, reply.LeaderID, reply.LeaseTTL, reply.GrantedShards)
				}
			}(v)
		}
		barrierWG.Wait()
		close(barrierErrs)
		for bErr := range barrierErrs {
			require.NoError(t, bErr)
		}
	}

	// Build a real cluster.Client seeded with all 3 voter addresses.
	seeds := make([]string, len(voters))
	for i, v := range voters {
		seeds[i] = v.addr
	}
	client, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    mt.Client("client"),
		Seeds:        seeds,
		Clock:        clk,
		MaxRetries:   12,
		RetryBackoff: 20 * time.Millisecond,
	})
	require.NoError(t, err)

	// Launch a continuous concurrent writer goroutine recording every
	// client-acknowledged Create + SaveStep in a ledger.
	type ackedRecord struct {
		id       statev2.ID
		idemKey  string
		stepKey  string
		stepBody []byte
		postFail bool
	}
	var (
		ledgerMu     sync.Mutex
		ackedRecords []ackedRecord
		preFailCount atomic.Int64
		postFailFlag atomic.Bool
		postCount    atomic.Int64
		seq          atomic.Uint64
	)

	writerCtx, stopWriter := context.WithCancel(ctx)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for {
			select {
			case <-writerCtx.Done():
				return
			default:
			}
			s := seq.Add(1)
			id := gateRunID(uint64(clk.NowMS()), s)
			idemKey := fmt.Sprintf("live-raft-%d", s)
			stepKey := fmt.Sprintf("step-%d", s)
			stepBody := []byte(fmt.Sprintf(`{"raft_test":true,"seq":%d}`, s))
			opCtx, opCancel := context.WithTimeout(writerCtx, 2*time.Second)
			_, createErr := extCreate(opCtx, client, gateCreateState(id, idemKey, 96))
			if createErr == nil {
				_, stepErr := extSvc(client).SaveStep(opCtx, id, stepKey, stepBody)
				isPost := postFailFlag.Load()
				ledgerMu.Lock()
				rec := ackedRecord{id: id, idemKey: idemKey, postFail: isPost}
				if stepErr == nil {
					rec.stepKey = stepKey
					rec.stepBody = stepBody
				}
				ackedRecords = append(ackedRecords, rec)
				ledgerMu.Unlock()
				if isPost {
					postCount.Add(1)
				} else {
					preFailCount.Add(1)
				}
			}
			opCancel()
			time.Sleep(5 * time.Millisecond)
		}
	}()

	// Wait for >= 15 acknowledged baseline writes across shards before killing
	// the active Raft leader + storage primary.
	require.Eventually(t, func() bool {
		return preFailCount.Load() >= 15
	}, 10*time.Second, 20*time.Millisecond, "timed out waiting for baseline concurrent writes")

	// Kill the active Raft leader (which is simultaneously a live storage shard
	// primary!): disconnect Raft transport, unregister MemTransport, stop its
	// Controller, crash its disk, and close both Node and RaftCoordinator.
	raftLeader1.killed.Store(true)
	for _, peer := range voters {
		if peer != raftLeader1 {
			peer.raftTrans.Disconnect(raftLeader1.raftTrans.LocalAddr())
			raftLeader1.raftTrans.Disconnect(peer.raftTrans.LocalAddr())
		}
	}
	mt.Unregister(raftLeader1.addr)
	raftLeader1.ctrl.Stop()
	raftLeader1.nodeCancel()
	raftLeader1.disk.crashAll(sim.PowerLossDropAll)
	_ = raftLeader1.node.Close()
	require.NoError(t, raftLeader1.coord.Close())

	// 1. Verify a NEW Raft leader is elected among the 2 surviving voters.
	raftLeader2 := waitRaftLeader(raftLeader1.id)
	require.NotEqual(t, raftLeader1.id, raftLeader2.id)

	// 2. Verify storage failover completes automatically on every shard that
	// was led by raftLeader1 (Term advances >= 2, MinCommittedTerm == Term, new
	// surviving primary opens, and dead raftLeader1 is removed from InSync).
	failoverOK := func() bool {
		tbl := raftLeader2.coord.Table()
		for _, sid := range leaderOwnedShards {
			sr, ok := tbl.Shard(sid)
			if !ok || sr.Primary == "" || sr.Primary == raftLeader1.id || sr.Term < 2 || sr.MinCommittedTerm < sr.Term {
				return false
			}
			if slices.Contains(sr.InSync, raftLeader1.id) {
				return false
			}
			pv := voterByID[sr.Primary]
			if pv == nil || pv.node.Replica(sid) == nil || !pv.node.Replica(sid).IsOpen() {
				return false
			}
		}
		for _, sr := range tbl.Shards {
			if sr.Primary == "" || sr.Primary == raftLeader1.id || sr.MinCommittedTerm < sr.Term {
				return false
			}
			if slices.Contains(sr.InSync, raftLeader1.id) {
				return false
			}
			pv := voterByID[sr.Primary]
			if pv == nil || pv.node.Replica(sr.ShardID) == nil || !pv.node.Replica(sr.ShardID).IsOpen() {
				return false
			}
		}
		return true
	}
	if !assertEventually(15*time.Second, 25*time.Millisecond, failoverOK) {
		tbl := raftLeader2.coord.Table()
		var diag string
		for _, sr := range tbl.Shards {
			diag += fmt.Sprintf("\n  shard %d: primary=%s term=%d minT=%d epoch=%d isr=%v", sr.ShardID, sr.Primary, sr.Term, sr.MinCommittedTerm, sr.Epoch, sr.InSync)
			if pv := voterByID[sr.Primary]; pv != nil && pv.node != nil && pv.node.Replica(sr.ShardID) != nil {
				rep := pv.node.Replica(sr.ShardID).BuildReport()
				diag += fmt.Sprintf(" open=%v mode=%s term=%d", rep.Open, rep.Role, rep.Term)
			}
		}
		t.Fatalf("timed out waiting for storage failover after Raft leader %s crash (new leader=%s, leaderOwned=%v):%s",
			raftLeader1.id, raftLeader2.id, leaderOwnedShards, diag)
	}

	// 3. Verify coalesced raft.Barrier() table-gated renewals succeed on the
	// new Raft leader raftLeader2.
	var surviving []*liveVoterNode
	for _, v := range voters {
		if !v.killed.Load() {
			surviving = append(surviving, v)
		}
	}
	require.Len(t, surviving, 2)
	for range 4 {
		var postBarrierWG sync.WaitGroup
		postBarrierErrs := make(chan error, len(surviving))
		for _, v := range surviving {
			postBarrierWG.Add(1)
			go func(vn *liveVoterNode) {
				defer postBarrierWG.Done()
				reply, rErr := vn.node.SendReport(ctx)
				if rErr != nil {
					postBarrierErrs <- rErr
					return
				}
				if reply.LeaderID != raftLeader2.id || reply.LeaseTTL <= 0 || len(reply.GrantedShards) == 0 {
					postBarrierErrs <- fmt.Errorf("unexpected post-failover ReportReply for %s: %+v", vn.id, reply)
				}
			}(v)
		}
		postBarrierWG.Wait()
		close(postBarrierErrs)
		for bErr := range postBarrierErrs {
			require.NoError(t, bErr)
		}
	}

	// 4. Verify concurrent writes continue succeeding after the dual failover!
	postFailFlag.Store(true)
	require.Eventually(t, func() bool {
		return postCount.Load() >= 15
	}, 10*time.Second, 20*time.Millisecond, "timed out waiting for post-failover concurrent writes")

	stopWriter()
	<-writerDone

	// 5. Verify ZERO lost acknowledged writes across ALL baseline, in-flight,
	// and post-failover writes, plus bit-for-bit parity between the 2 surviving
	// storage replicas on every shard!
	finalTbl := raftLeader2.coord.Table()
	require.NoError(t, finalTbl.ValidateInvariants())
	_, err = client.RefreshTable(ctx)
	require.NoError(t, err)

	for _, sr := range finalTbl.Shards {
		pv := voterByID[sr.Primary]
		if rep := pv.node.Replica(sr.ShardID).Replicator(); rep != nil {
			fCtx, fCancel := context.WithTimeout(ctx, 5*time.Second)
			_, fErr := rep.FlushPeers(fCtx)
			fCancel()
			require.NoError(t, fErr, "FlushPeers shard %d", sr.ShardID)
		}
	}

	ledgerMu.Lock()
	snapshot := slices.Clone(ackedRecords)
	ledgerMu.Unlock()
	require.GreaterOrEqual(t, len(snapshot), 30)

	for _, rec := range snapshot {
		ex, err := client.RecordExists(ctx, rec.id.RunID)
		require.NoError(t, err, "Exists(%s)", rec.id.RunID)
		require.True(t, ex, "acknowledged run %s lost after Raft leader + storage primary failover (postFail=%v)", rec.id.RunID, rec.postFail)

		sr, _, ok := finalTbl.RouteRun(rec.id.RunID)
		require.True(t, ok)
		require.Len(t, sr.InSync, 2)

		if rec.stepKey != "" {
			steps, err := extSvc(client).LoadSteps(ctx, rec.id)
			require.NoError(t, err)
			require.Equal(t, rec.stepBody, []byte(steps[rec.stepKey]), "step mismatch on %s", rec.id.RunID)
		}

		// Verify both surviving InSync replicas agree identically.
		for _, peerID := range sr.InSync {
			eng := voterByID[peerID].node.Engine(sr.ShardID)
			pEx, err := eng.RecordExists(ctx, rec.id.RunID)
			require.NoError(t, err)
			require.True(t, pEx, "surviving replica %s missing run %s", peerID, rec.id.RunID)
			if rec.stepKey != "" {
				pSteps, err := extSvc(eng).LoadSteps(ctx, rec.id)
				require.NoError(t, err)
				require.Equal(t, rec.stepBody, []byte(pSteps[rec.stepKey]), "surviving replica %s step mismatch on %s", peerID, rec.id.RunID)
			}
		}
	}
}

// discoveryThen serves the discovery RPCs of coord and passes every other RPC
// to next.  coordinators with static Peers find each other through the
// discovery RPCs before the storage nodes start.
func discoveryThen(coord *raftcoord.RaftCoordinator, next cluster.Handler) cluster.Handler {
	return func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		respID, resp, handled, err := coord.HandleDiscoveryRPC(ctx, msgID, payload)
		if handled {
			return respID, resp, err
		}
		if next == nil {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return next(ctx, msgID, payload)
	}
}

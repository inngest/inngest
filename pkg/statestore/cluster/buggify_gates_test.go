package cluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/stretchr/testify/require"
)

// TestGatePacificABuggifyChaosAndLinearizability runs a 3-node RF=3 PacificA
// cluster across multiple deterministic sim.EnableBuggify(seed) seeds while
// executing concurrent writes, linearizable reads, planned TransferPrimary,
// follower shrink + catchup + CmdBeginExpand + CmdExpandInSync, partitioned
// primary uncommitted suffix divergence + unplanned failover, and primary
// power-loss crash + restart. Verifies zero lost acknowledged writes, zero
// stale reads, zero deadlocks, and zero data races under buggify yields.
func TestGatePacificABuggifyChaosAndLinearizability(t *testing.T) {
	seeds := []uint64{20260401, 20260417, 20260433, 20260449, 20260465, 20260481, 20260497, 20260513}
	if testing.Short() {
		seeds = seeds[:2]
	}
	nodeNames := []string{"n1", "n2", "n3"}

	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			cleanup := sim.EnableBuggify(seed)
			defer cleanup()

			ctx := context.Background()
			rng := sim.NewRand(seed)
			gc := newGateCluster(t, gateClusterOpts{
				baseMS: 1_767_000_000_000 + int64(seed%10_000)*1000,
				nodes: []gateNodeSpec{
					{ID: "n1", AZ: "az-a"},
					{ID: "n2", AZ: "az-b"},
					{ID: "n3", AZ: "az-c"},
				},
				rf:            3,
				numRunShards:  1,
				numIdemShards: 1,
				commitLevel:   cluster.CommitLevelAll,
				partitionable: true,
			})

			runOp := func(fn func() error) error {
				errCh := make(chan error, 1)
				go func() {
					errCh <- fn()
				}()
				deadline := time.Now().Add(10 * time.Second)
				for {
					select {
					case err := <-errCh:
						return err
					default:
						if time.Now().After(deadline) {
							t.Fatalf("seed %d: client op timed out", seed)
						}
						gc.advanceClock(2 * time.Millisecond)
						time.Sleep(100 * time.Microsecond)
					}
				}
			}

			isolate := func(nodeID string) {
				gc.nodePart[nodeID].Store(true)
				for _, other := range nodeNames {
					if other != nodeID {
						gc.mt.Partition(gc.nodeSpecs[nodeID].Addr, gc.nodeSpecs[other].Addr)
					}
				}
			}
			reconnect := func(nodeID string) {
				gc.nodePart[nodeID].Store(false)
				for _, other := range nodeNames {
					if other != nodeID {
						gc.mt.Heal(gc.nodeSpecs[nodeID].Addr, gc.nodeSpecs[other].Addr)
					}
				}
			}

			tbl0 := gc.coord.Table()
			runSID := tbl0.RunShardIDs[0]
			idemSID := tbl0.IdemShardIDs[0]

			waitShardHealthy := func(sid uint32, minISR int, desc string) cluster.ShardRow {
				var out cluster.ShardRow
				deadline := time.Now().Add(12 * time.Second)
				for {
					gc.advanceClock(5 * time.Millisecond)
					gc.sendAllReports(ctx)
					_ = gc.ctrl.Step(ctx)
					sr, ok := gc.coord.Table().Shard(sid)
					if ok && sr.MinCommittedTerm == sr.Term && len(sr.InSync) >= minISR {
						if pNode := gc.nodes[sr.Primary]; pNode != nil {
							if pRep := pNode.Replica(sid); pRep != nil && pRep.IsOpen() {
								out = sr
								return out
							}
						}
					}
					if time.Now().After(deadline) {
						var diag string
						diag += fmt.Sprintf("shard %d=%+v", sid, sr)
						for _, nid := range nodeNames {
							n := gc.nodes[nid]
							if n == nil || n.Replica(sid) == nil {
								diag += fmt.Sprintf(" %s=nil", nid)
								continue
							}
							rep := n.Replica(sid).BuildReport()
							nd, _ := gc.coord.Table().Node(nid)
							diag += fmt.Sprintf(" %s(role=%s open=%v term=%d dur=%d app=%d comm=%d p99=%d deg=%v needC=%v canExp=%v)",
								nid, rep.Role, rep.Open, rep.Term, rep.DurableLSN, rep.AppliedLSN, rep.CommittedLSN,
								rep.LocalApplyP99US, nd.Degraded, rep.NeedsCatchup, gc.ctrl.CanExpandInSync(nid, sid, gc.clk.MonoNow()))
						}
						t.Fatalf("seed %d: timed out waiting for %s: %s", seed, desc, diag)
					}
					time.Sleep(time.Millisecond)
				}
			}

			waitShardHealthy(runSID, 3, "initial RF=3 run shard healthy")
			waitShardHealthy(idemSID, 3, "initial RF=3 idem shard healthy")

			// Track all acknowledged runs, steps, and monotonic linearizable
			// register versions for strict durability + linearizability checks.
			type ackedRun struct {
				id      statev2.ID
				idemKey string
				steps   map[string]string
			}
			var (
				stateMu          sync.Mutex
				ackedRuns        []ackedRun
				regLastAckedVer  atomic.Uint64
				regLastSeenVer   atomic.Uint64
				staleReadErr     atomic.Value
				seq              atomic.Uint64
				bootSeq          = map[string]int{"n1": 1, "n2": 1, "n3": 1}
				sawTransfer      bool
				sawBeginExpand   bool
				sawCommitExpand  bool
				sawUnplannedFail bool
			)

			gc.coord.SetOnApply(func(cmd cluster.Command, _, _ *cluster.Table) {
				if cmd.ShardID != runSID {
					return
				}
				stateMu.Lock()
				switch cmd.Type {
				case cluster.CmdTransferPrimary:
					sawTransfer = true
				case cluster.CmdBeginExpand:
					sawBeginExpand = true
				case cluster.CmdExpandInSync:
					sawCommitExpand = true
				case cluster.CmdElectPrimary:
					sawUnplannedFail = true
				}
				stateMu.Unlock()
			})

			// Create the linearizable register run.
			regID := gateRunID(uint64(gc.clk.NowMS()), seq.Add(1))
			regKey := fmt.Sprintf("buggify-%d-reg", seed)
			require.NoError(t, runOp(func() error {
				opCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				_, err := gc.client.Create(opCtx, gateCreateState(regID, regKey, 64))
				return err
			}))
			ackedRuns = append(ackedRuns, ackedRun{
				id:      regID,
				idemKey: regKey,
				steps:   map[string]string{},
			})

			recordCreate := func(prefix string) error {
				s := seq.Add(1)
				id := gateRunID(uint64(gc.clk.NowMS()), s)
				key := fmt.Sprintf("buggify-%d-%s-%d", seed, prefix, s)
				opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				st, err := gc.client.Create(opCtx, gateCreateState(id, key, 96))
				if err != nil {
					return err
				}
				if st.Metadata.ID.RunID != id.RunID {
					return fmt.Errorf("mismatched RunID: got %s want %s", st.Metadata.ID.RunID, id.RunID)
				}
				stateMu.Lock()
				ackedRuns = append(ackedRuns, ackedRun{
					id:      id,
					idemKey: key,
					steps:   map[string]string{},
				})
				stateMu.Unlock()
				return nil
			}

			writeRegVersion := func() error {
				ver := seq.Add(1)
				stepKey := fmt.Sprintf("v-%06d", ver)
				payload := fmt.Sprintf(`{"v":%d}`, ver)
				opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				_, err := gc.client.SaveStep(opCtx, regID, stepKey, []byte(payload))
				if err != nil {
					return err
				}
				// Advance monotonic acked floor.
				for {
					cur := regLastAckedVer.Load()
					if ver <= cur || regLastAckedVer.CompareAndSwap(cur, ver) {
						break
					}
				}
				stateMu.Lock()
				ackedRuns[0].steps[stepKey] = payload
				stateMu.Unlock()
				return nil
			}

			readRegLinearizable := func() {
				floorBefore := regLastAckedVer.Load()
				opCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
				defer cancel()
				steps, err := gc.client.LoadSteps(opCtx, regID)
				if err != nil {
					return
				}
				var maxVer uint64
				for _, raw := range steps {
					var obj struct {
						V uint64 `json:"v"`
					}
					if jErr := json.Unmarshal(raw, &obj); jErr == nil && obj.V > maxVer {
						maxVer = obj.V
					}
				}
				if maxVer < floorBefore {
					staleReadErr.CompareAndSwap(nil, fmt.Errorf("stale linearizable read: got maxVer=%d < ackedFloor=%d", maxVer, floorBefore))
					return
				}
				prevSeen := regLastSeenVer.Load()
				if maxVer < prevSeen {
					staleReadErr.CompareAndSwap(nil, fmt.Errorf("non-monotonic read: got maxVer=%d < prevSeen=%d", maxVer, prevSeen))
					return
				}
				for maxVer > prevSeen {
					if regLastSeenVer.CompareAndSwap(prevSeen, maxVer) {
						break
					}
					prevSeen = regLastSeenVer.Load()
				}
			}

			// Start concurrent background writer & linearizable reader goroutines
			// running continuously under sim.EnableBuggify(seed) across all chaos phases!
			stopBG := make(chan struct{})
			var (
				bgWG         sync.WaitGroup
				bgAckedTotal atomic.Int32
			)
			bgWG.Add(2)
			go func() {
				defer bgWG.Done()
				for i := 0; ; i++ {
					select {
					case <-stopBG:
						return
					default:
					}
					var err error
					if i%2 == 0 {
						err = writeRegVersion()
					} else {
						err = recordCreate("bg")
					}
					if err == nil {
						bgAckedTotal.Add(1)
					}
					time.Sleep(time.Millisecond)
				}
			}()
			go func() {
				defer bgWG.Done()
				for {
					select {
					case <-stopBG:
						return
					default:
					}
					readRegLinearizable()
					time.Sleep(time.Millisecond)
				}
			}()

			// Phase 1: Baseline writes & reads under buggify.
			for range 3 {
				require.NoError(t, runOp(func() error { return recordCreate("base") }))
				require.NoError(t, runOp(writeRegVersion))
			}

			// Phase 2: Planned TransferPrimary on runShard while concurrent traffic runs.
			sr := waitShardHealthy(runSID, 3, "pre-transfer healthy")
			var followers []string
			for _, nid := range sr.InSync {
				if nid != sr.Primary {
					followers = append(followers, nid)
				}
			}
			xferTarget := followers[rng.IntN(len(followers))]
			require.NoError(t, runOp(func() error {
				return gc.client.TransferPrimary(ctx, runSID, xferTarget)
			}))
			sr = waitShardHealthy(runSID, 3, "post-transfer healthy")
			require.Equal(t, xferTarget, sr.Primary)
			require.NoError(t, runOp(writeRegVersion))

			// Phase 3: Follower shrink + writes while shrunk + heal + catchup +
			// CmdBeginExpand + CmdExpandInSync back to RF=3.
			var shrinkTarget string
			for _, nid := range sr.InSync {
				if nid != sr.Primary {
					shrinkTarget = nid
					break
				}
			}
			// Ensure shrinkTarget is also a follower on idemSID before isolating
			// it so Create (which writes both idemSID and runSID) stays live.
			idemSR, _ := gc.coord.Table().Shard(idemSID)
			if idemSR.Primary == shrinkTarget {
				require.NoError(t, runOp(func() error {
					return gc.client.TransferPrimary(ctx, idemSID, sr.Primary)
				}))
				waitShardHealthy(idemSID, 3, "idem shard transferred off shrinkTarget")
			}
			isolate(shrinkTarget)
			for _, sid := range []uint32{runSID, idemSID} {
				sNow, _ := gc.coord.Table().Shard(sid)
				require.NoError(t, gc.nodes[sNow.Primary].Replica(sid).ProposeShrinkMember(ctx, shrinkTarget, sNow.Term, sNow.Epoch))
				require.NoError(t, gc.nodes[sNow.Primary].ReconcileTable(ctx, gc.coord.Table()))
			}
			for range 2 {
				require.NoError(t, runOp(func() error { return recordCreate("shrunk") }))
				require.NoError(t, runOp(writeRegVersion))
			}
			reconnect(shrinkTarget)
			sr = waitShardHealthy(runSID, 3, "post-expand RF=3 healthy")
			waitShardHealthy(idemSID, 3, "post-expand idem RF=3 healthy")
			require.Contains(t, sr.InSync, shrinkTarget)

			// Phase 4: Partition current primary, inject an uncommitted write on
			// the partitioned primary, drive unplanned failover (WaitLeaseBeforeOpen
			// + ConfirmTermBarrier), then heal old primary and verify reconciliation.
			oldPrim := sr.Primary
			isolate(oldPrim)
			uncommID := gateRunID(uint64(gc.clk.NowMS()), seq.Add(1))
			uncommDone := make(chan error, 1)
			go func() {
				wCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
				defer cancel()
				_, wErr := gc.nodes[oldPrim].Engine(runSID).Create(wCtx, gateCreateState(uncommID, fmt.Sprintf("buggify-%d-uncomm", seed), 64))
				uncommDone <- wErr
			}()
			for range 12 {
				gc.advanceClock(300 * time.Millisecond)
				gc.sendAllReports(ctx)
				_ = gc.ctrl.Step(ctx)
			}
			require.Error(t, <-uncommDone, "partitioned primary write must not commit")
			sr = waitShardHealthy(runSID, 2, "post-unplanned-failover healthy")
			require.NotEqual(t, oldPrim, sr.Primary)
			require.NoError(t, runOp(writeRegVersion))

			// Verify deposed partitioned primary rejects stale reads.
			_, staleErr := gc.nodes[oldPrim].Replica(runSID).CheckPrimaryRead(), error(nil)
			_ = staleErr
			require.Error(t, gc.nodes[oldPrim].Replica(runSID).CheckPrimaryRead(), "partitioned deposed primary must reject reads")

			reconnect(oldPrim)
			sr = waitShardHealthy(runSID, 3, "post-heal RF=3 healthy")
			require.Contains(t, sr.InSync, oldPrim)

			// Phase 5: Power-loss crash current primary, failover, restart, and
			// converge all 3 replicas back to RF=3.
			crashPrim := sr.Primary
			gc.crashNode(crashPrim, sim.PowerLossDropAll)
			for range 12 {
				gc.advanceClock(300 * time.Millisecond)
				gc.sendAllReports(ctx)
				_ = gc.ctrl.Step(ctx)
			}
			sr = waitShardHealthy(runSID, 2, "post-crash failover healthy")
			require.NotEqual(t, crashPrim, sr.Primary)

			bootSeq[crashPrim]++
			gc.clk.Advance(10 * time.Millisecond)
			gc.restartNode(crashPrim, fmt.Sprintf("%s-boot-%d", crashPrim, bootSeq[crashPrim]))
			sr = waitShardHealthy(runSID, 3, "post-restart RF=3 healthy")
			waitShardHealthy(idemSID, 3, "post-restart idem RF=3 healthy")

			// Stop background traffic cleanly and drain.
			close(stopBG)
			bgDone := make(chan struct{})
			go func() {
				bgWG.Wait()
				close(bgDone)
			}()
			waitUntil(t, 10*time.Second, "background writers/readers stop cleanly", func() bool {
				select {
				case <-bgDone:
					return true
				default:
					gc.advanceClock(10 * time.Millisecond)
					return false
				}
			})

			// Assert zero linearizability violations throughout the entire chaos run.
			if v := staleReadErr.Load(); v != nil {
				t.Fatalf("seed %d linearizability violation: %v", seed, v)
			}
			require.Greater(t, bgAckedTotal.Load(), int32(0), "expected concurrent background ops to succeed under buggify")

			stateMu.Lock()
			require.True(t, sawTransfer, "seed %d must exercise CmdTransferPrimary", seed)
			require.True(t, sawBeginExpand, "seed %d must exercise CmdBeginExpand", seed)
			require.True(t, sawCommitExpand, "seed %d must exercise CmdExpandInSync", seed)
			require.True(t, sawUnplannedFail, "seed %d must exercise unplanned CmdElectPrimary", seed)
			allRuns := slices.Clone(ackedRuns)
			stateMu.Unlock()

			// Wait for all 3 replicas to leave ModeCatchup, reconcile the final
			// RF=3 table so every follower unfences cleanly, and flush all peers.
			waitUntil(t, 5*time.Second, fmt.Sprintf("seed %d: all replicas converged and unfenced", seed), func() bool {
				gc.advanceClock(20 * time.Millisecond)
				finalTbl := gc.coord.Table()
				for _, nid := range nodeNames {
					rep := gc.nodes[nid].Replica(runSID)
					if rep == nil || (rep.Mode() != cluster.ModePrimary && rep.Mode() != cluster.ModeFollower) {
						return false
					}
					_ = gc.nodes[nid].ReconcileTable(ctx, finalTbl)
					if gc.nodes[nid].Engine(runSID).IsFenced() {
						_ = rep.ApplyTable(ctx, finalTbl)
						if gc.nodes[nid].Engine(runSID).IsFenced() {
							return false
						}
					}
				}
				return true
			})
			for _, sid := range []uint32{runSID, idemSID} {
				curSR, _ := gc.coord.Table().Shard(sid)
				if rep := gc.nodes[curSR.Primary].Replica(sid).Replicator(); rep != nil {
					require.NoError(t, runOp(func() error {
						fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
						defer cancel()
						_, fErr := rep.FlushPeers(fCtx)
						return fErr
					}))
				}
			}

			// Final verification: EVERY acknowledged run and step exists on ALL 3
			// replicas with identical state, and EVERY acknowledged idempotency key
			// returns ErrIdentifierExists with its exact original RunID!
			for _, ar := range allRuns {
				for _, nid := range nodeNames {
					eng := gc.nodes[nid].Engine(runSID)
					ex, err := eng.Exists(ctx, ar.id)
					require.NoError(t, err)
					require.True(t, ex, "seed %d: acked run %s missing on replica %s", seed, ar.id.RunID, nid)
					if len(ar.steps) > 0 {
						gotSteps, err := eng.LoadSteps(ctx, ar.id)
						require.NoError(t, err)
						for sk, wantVal := range ar.steps {
							gotRaw, ok := gotSteps[sk]
							require.True(t, ok, "seed %d: acked step %s missing on replica %s", seed, sk, nid)
							require.JSONEq(t, wantVal, string(gotRaw))
						}
					}
				}
			}

			// Refresh client table and verify idempotency deduplication on all acked runs.
			require.NoError(t, runOp(func() error {
				_, err := gc.client.RefreshTable(ctx)
				return err
			}))
			for _, ar := range allRuns {
				dupID := gateRunID(uint64(gc.clk.NowMS()), seq.Add(1))
				var gotSt statev2.State
				gotErr := runOp(func() error {
					opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					var err error
					gotSt, err = gc.client.Create(opCtx, gateCreateState(dupID, ar.idemKey, 64))
					return err
				})
				if !errors.Is(gotErr, state.ErrIdentifierExists) {
					t.Fatalf("seed %d: duplicate key %q returned err=%v, want ErrIdentifierExists", seed, ar.idemKey, gotErr)
				}
				require.Equal(t, ar.id.RunID, gotSt.Metadata.ID.RunID)
			}
		})
	}
}

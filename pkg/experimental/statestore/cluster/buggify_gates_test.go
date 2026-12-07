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

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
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
	faultHits := &faultCounter{}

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
				partitionable: true,
			})

			// runOp drives the sim clock until fn returns.  it fails after 60s of
			// sim time, not after a wall-clock deadline.
			runOp := func(fn func() error) error {
				errCh := make(chan error, 1)
				go func() {
					errCh <- fn()
				}()
				var opErr error
				waitUntilSim(t, gc.clk, 60*time.Second, fmt.Sprintf("seed %d: client op returns", seed), func() bool {
					select {
					case opErr = <-errCh:
						return true
					default:
						gc.advanceClock(2 * time.Millisecond)
						return false
					}
				})
				return opErr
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
				simStart := gc.clk.MonoNow()
				wallLimit := time.Now().Add(simWaitWallLimit)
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
					if gc.clk.MonoNow()-simStart >= 60*time.Second || time.Now().After(wallLimit) {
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
				_, err := extCreate(opCtx, gc.client, gateCreateState(regID, regKey, 64))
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
				st, err := extCreate(opCtx, gc.client, gateCreateState(id, key, 96))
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
				_, err := extSvc(gc.client).SaveStep(opCtx, regID, stepKey, []byte(payload))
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
				steps, err := extSvc(gc.client).LoadSteps(opCtx, regID)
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
					sleepSim(gc.clk, time.Millisecond, stopBG)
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
					sleepSim(gc.clk, time.Millisecond, stopBG)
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
				_, wErr := extCreate(wCtx, gc.nodes[oldPrim].Engine(runSID), gateCreateState(uncommID, fmt.Sprintf("buggify-%d-uncomm", seed), 64))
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
			require.ErrorIs(t, gc.nodes[oldPrim].Replica(runSID).CheckPrimaryRead(), cluster.ErrNotPrimary, "partitioned deposed primary must reject reads")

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

			// stageWrite writes one run straight to node's engine.  the caller
			// waits for the result with runOp, and an acknowledged run joins
			// the ledger.
			stageWrite := func(node, prefix string) (chan error, func()) {
				s := seq.Add(1)
				id := gateRunID(uint64(gc.clk.NowMS()), s)
				key := fmt.Sprintf("buggify-%d-%s-%d", seed, prefix, s)
				done := make(chan error, 1)
				go func() {
					wCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
					defer cancel()
					_, err := extCreate(wCtx, gc.nodes[node].Engine(runSID), gateCreateState(id, key, 64))
					done <- err
				}()
				record := func() {
					if runOp(func() error { return <-done }) == nil {
						stateMu.Lock()
						ackedRuns = append(ackedRuns, ackedRun{
							id:    id,
							steps: map[string]string{},
						})
						stateMu.Unlock()
					}
				}
				return done, record
			}
			// waitStaged waits until node stages a WAL record above before and
			// returns the staged LSN.
			waitStaged := func(node string, before uint64) uint64 {
				eng := gc.nodes[node].Engine(runSID)
				var staged uint64
				waitUntil(t, 20*time.Second, fmt.Sprintf("seed %d: a write is staged on %s", seed, node), func() bool {
					_, _, staged, _ = eng.WALState()
					return staged > before
				})
				return staged
			}
			stagedLSN := func(node string) uint64 {
				_, _, staged, _ := gc.nodes[node].Engine(runSID).WALState()
				return staged
			}
			moveIdemPrimaryOff := func(node, to string) {
				if idemNow, _ := gc.coord.Table().Shard(idemSID); idemNow.Primary == node {
					require.NoError(t, runOp(func() error {
						return gc.client.TransferPrimary(ctx, idemSID, to)
					}))
					waitShardHealthy(idemSID, 3, "idem shard moved off the faulted primary")
				}
			}

			// phase 6 is a transfer that the table rejects.  a staged write keeps
			// the transfer in FlushPeers, and the target leaves the in-sync set
			// before the transfer proposes.
			xferPrim := sr.Primary
			var xferFollowers []string
			for _, nid := range sr.InSync {
				if nid != xferPrim {
					xferFollowers = append(xferFollowers, nid)
				}
			}
			slices.Sort(xferFollowers)
			rejIdx := rng.IntN(len(xferFollowers))
			rejTarget, rejOther := xferFollowers[rejIdx], xferFollowers[1-rejIdx]
			gc.mt.Partition(gc.nodeSpecs[xferPrim].Addr, gc.nodeSpecs[rejTarget].Addr)
			rejBefore := stagedLSN(xferPrim)
			_, recordRejStaged := stageWrite(xferPrim, "rej-staged")
			rejLSN := waitStaged(xferPrim, rejBefore)
			// the other follower holds the staged record, so the replicator
			// has it and FlushPeers waits for the target.
			waitUntil(t, 20*time.Second, fmt.Sprintf("seed %d: the other follower holds the staged record", seed), func() bool {
				return gc.nodes[rejOther].Engine(runSID).DurableLSN() >= rejLSN
			})
			xferDone := make(chan error, 1)
			go func() {
				xferDone <- gc.nodes[xferPrim].Replica(runSID).ExecuteTransferPrimary(ctx, rejTarget, sr.Term)
			}()
			waitUntil(t, 20*time.Second, fmt.Sprintf("seed %d: the transfer prepares", seed), func() bool {
				return gc.nodes[xferPrim].Replica(runSID).HasPlannedTransfer(sr.Term) || len(xferDone) > 0
			})
			if curRow, _ := gc.coord.Table().Shard(runSID); len(xferDone) == 0 && slices.Contains(curRow.InSync, rejTarget) {
				_, err := gc.coord.Propose(ctx, cluster.Command{
					Type:          cluster.CmdShrinkInSync,
					ShardID:       runSID,
					ExpectedEpoch: curRow.Epoch,
					ExpectedTerm:  curRow.Term,
					NodeID:        rejTarget,
					Force:         true,
				})
				require.NoError(t, err)
			}
			gc.mt.Heal(gc.nodeSpecs[xferPrim].Addr, gc.nodeSpecs[rejTarget].Addr)
			if xferErr := runOp(func() error { return <-xferDone }); errors.Is(xferErr, cluster.ErrInvalidCommand) {
				faultHits.Add("transfer rejected by the table")
			} else {
				t.Logf("seed %d: transfer was not rejected by the table: %v", seed, xferErr)
			}
			recordRejStaged()
			sr = waitShardHealthy(runSID, 3, "post-rejected-transfer RF=3 healthy")

			// divergentFollower leaves follower f with a staged record that g
			// does not have, cuts the primary, and force-elects g.  with
			// restart, f power-loses and restarts with that uncommitted
			// suffix before g truncates it.  without restart, f is elected
			// again while g's barrier makes f truncate.  a step whose
			// precondition does not hold skips the rest of the fault.
			divergentFollower := func(restart bool) {
				row := waitShardHealthy(runSID, 3, "pre-divergence healthy")
				p := row.Primary
				var fols []string
				for _, nid := range row.InSync {
					if nid != p {
						fols = append(fols, nid)
					}
				}
				slices.Sort(fols)
				fi := rng.IntN(2)
				f, g := fols[fi], fols[1-fi]
				moveIdemPrimaryOff(p, g)
				row = waitShardHealthy(runSID, 3, "pre-divergence healthy after idem move")
				if row.Primary != p {
					t.Logf("seed %d: primary moved before the divergence fault", seed)
					return
				}
				gc.mt.Partition(gc.nodeSpecs[p].Addr, gc.nodeSpecs[g].Addr)
				divBefore := stagedLSN(p)
				_, recordStaged := stageWrite(p, "diverge-staged")
				divLSN := waitStaged(p, divBefore)
				fEng := gc.nodes[f].Engine(runSID)
				waitUntil(t, 20*time.Second, fmt.Sprintf("seed %d: f holds the staged record", seed), func() bool {
					return fEng.DurableLSN() >= divLSN
				})
				isolate(p)
				if restart {
					gc.crashNode(f, sim.PowerLossDropAll)
				}
				electWith := func(cand, other string) (cluster.ShardRow, bool) {
					cur, _ := gc.coord.Table().Shard(runSID)
					if !slices.Contains(cur.InSync, cand) || !slices.Contains(cur.InSync, other) {
						t.Logf("seed %d: %s or %s left the in-sync set %v", seed, cand, other, cur.InSync)
						return cur, false
					}
					_, err := gc.coord.Propose(ctx, cluster.Command{
						Type:            cluster.CmdElectPrimary,
						ShardID:         runSID,
						ExpectedEpoch:   cur.Epoch,
						ExpectedTerm:    cur.Term,
						NodeID:          cand,
						CandidateBootID: gc.coord.Table().Nodes[cand].BootID,
						CandidateTerm:   cur.Term,
						NewInSync:       []string{cand, other},
						Force:           true,
					})
					if err != nil {
						t.Logf("seed %d: force elect %s: %v", seed, cand, err)
						return cur, false
					}
					return cur, true
				}
				cur, electedG := electWith(g, f)
				switch {
				case restart:
					bootSeq[f]++
					gc.clk.Advance(10 * time.Millisecond)
					gc.restartNode(f, fmt.Sprintf("%s-boot-%d", f, bootSeq[f]))
					if electedG {
						faultHits.Add("restart with an uncommitted suffix")
					}
				case electedG:
					// elect f again once g has started its promotion, so g's
					// barrier and f's promotion meet on f.
					gRep := gc.nodes[g].Replica(runSID)
					deadline := time.Now().Add(20 * time.Second)
					for gRep.CurrentTerm() <= cur.Term && time.Now().Before(deadline) {
						time.Sleep(time.Millisecond)
					}
					if _, electedF := electWith(f, g); electedF {
						faultHits.Add("truncation overlapping a promotion")
					}
				}
				reconnect(p)
				recordStaged()
				waitShardHealthy(runSID, 3, "post-divergence RF=3 healthy")
				waitShardHealthy(idemSID, 3, "post-divergence idem RF=3 healthy")
			}

			// in phase 7 a truncation on f overlaps the promotion of f.
			divergentFollower(false)
			// in phase 8 f restarts with an uncommitted suffix and then truncates it.
			divergentFollower(true)

			// Stop background traffic cleanly and drain.
			close(stopBG)
			bgDone := make(chan struct{})
			go func() {
				bgWG.Wait()
				close(bgDone)
			}()
			waitUntilSim(t, gc.clk, 60*time.Second, "background writers/readers stop cleanly", func() bool {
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
			require.Greater(t, regLastSeenVer.Load(), uint64(0), "seed %d: no register read succeeded, so the stale-read check never ran", seed)

			stateMu.Lock()
			require.True(t, sawTransfer, "seed %d must exercise CmdTransferPrimary", seed)
			require.True(t, sawBeginExpand, "seed %d must exercise CmdBeginExpand", seed)
			require.True(t, sawCommitExpand, "seed %d must exercise CmdExpandInSync", seed)
			require.True(t, sawUnplannedFail, "seed %d must exercise unplanned CmdElectPrimary", seed)
			allRuns := slices.Clone(ackedRuns)
			stateMu.Unlock()

			// Wait for all 3 replicas to leave ModeCatchup, reconcile the final
			// RF=3 table so every follower unfences cleanly, and flush all peers.
			waitUntilSim(t, gc.clk, 50*time.Second, fmt.Sprintf("seed %d: all replicas converged and unfenced", seed), func() bool {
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
					ex, err := eng.RecordExists(ctx, ar.id.RunID)
					require.NoError(t, err)
					require.True(t, ex, "seed %d: acked run %s missing on replica %s", seed, ar.id.RunID, nid)
					if len(ar.steps) > 0 {
						gotSteps, err := extSvc(eng).LoadSteps(ctx, ar.id)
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

			// a client read after quiescence returns every acknowledged register
			// version.
			require.NoError(t, runOp(func() error {
				opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
				defer cancel()
				steps, err := extSvc(gc.client).LoadSteps(opCtx, regID)
				if err != nil {
					return err
				}
				for key, want := range allRuns[0].steps {
					got, ok := steps[key]
					if !ok || string(got) != want {
						return fmt.Errorf("seed %d: register step %s = %q, want %q", seed, key, got, want)
					}
				}
				return nil
			}))
			for _, ar := range allRuns {
				checkID := ar.id
				if ar.idemKey != "" {
					checkID = gateRunID(uint64(gc.clk.NowMS()), seq.Add(1))
				}
				var gotSt statev2.State
				gotErr := runOp(func() error {
					opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					var err error
					gotSt, err = extCreate(opCtx, gc.client, gateCreateState(checkID, ar.idemKey, 64))
					return err
				})
				if !errors.Is(gotErr, statestore.ErrAlreadyExists) {
					t.Fatalf("seed %d: duplicate key %q (run=%s) returned err=%v, want ErrAlreadyExists", seed, ar.idemKey, ar.id.RunID, gotErr)
				}
				require.Equal(t, ar.id.RunID, gotSt.Metadata.ID.RunID)
			}
		})
	}
	// each fault kind must happen in at least one seed, or the gate does not
	// test it.
	t.Logf("fault kinds hit: %v", faultHits.hits)
	for _, kind := range []string{
		"transfer rejected by the table",
		"truncation overlapping a promotion",
		"restart with an uncommitted suffix",
	} {
		require.Positive(t, faultHits.Get(kind), "no seed produced the fault %q", kind)
	}
}

// faultCounter counts how often each fault kind of a chaos gate happened.
type faultCounter struct {
	mu   sync.Mutex
	hits map[string]int
}

func (c *faultCounter) Add(kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hits == nil {
		c.hits = make(map[string]int)
	}
	c.hits[kind]++
}

func (c *faultCounter) Get(kind string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits[kind]
}

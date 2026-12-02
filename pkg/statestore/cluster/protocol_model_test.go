package cluster_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/stretchr/testify/require"
)

// modelLogRec mirrors a single replicated WAL record (Term, LSN).
type modelLogRec struct {
	term uint64
	lsn  uint64
}

// modelReplicaState captures one replica's separate durable NVMe log and
// volatile DRAM log, serving flag, lease state, partition status, and the last
// report visible to the controller (which may lag behind local crashes until
// RegisterNode / SendReport fires).
type modelReplicaState struct {
	durable      []modelLogRec
	volatile     []modelLogRec
	reported     []modelLogRec
	reportedBoot string
	serving      bool
	replicaTerm  uint64
	leaseHeld    bool
	partitioned  bool
}

func (r modelReplicaState) clone() modelReplicaState {
	r.durable = slices.Clone(r.durable)
	r.volatile = slices.Clone(r.volatile)
	r.reported = slices.Clone(r.reported)
	return r
}

func logLastTerm(log []modelLogRec) uint64 {
	if len(log) == 0 {
		return 0
	}
	return log[len(log)-1].term
}

func logLastLSN(log []modelLogRec) uint64 {
	if len(log) == 0 {
		return 0
	}
	return log[len(log)-1].lsn
}

func (r modelReplicaState) lastLSN() uint64 {
	return logLastLSN(r.volatile)
}

func (r modelReplicaState) durableLSN() uint64 {
	return logLastLSN(r.durable)
}

func logHasRec(log []modelLogRec, target modelLogRec) bool {
	return slices.Contains(log, target)
}

func logsEqual(a, b []modelLogRec) bool {
	return slices.Equal(a, b)
}

func isLogPrefix(prefix, full []modelLogRec) bool {
	if len(prefix) > len(full) {
		return false
	}
	for i := range prefix {
		if prefix[i] != full[i] {
			return false
		}
	}
	return true
}

// protocolModelState is one concrete node in the BFS state graph driven
// directly through the production cluster.Table.Apply and
// cluster.Controller.SelectElectCandidate state machines.
type protocolModelState struct {
	tbl              *cluster.Table
	replicas         [3]modelReplicaState
	boots            [3]int // local process boot generation (may exceed Table.Nodes[n].BootID between Crash and RegisterNode)
	committed        []modelLogRec
	totalVolatileLos bool
	trace            []string
}

var modelNodeIDs = [3]string{"n1", "n2", "n3"}

func modelNodeIdx(id string) int {
	for i, nid := range modelNodeIDs {
		if nid == id {
			return i
		}
	}
	return -1
}

func modelBootID(idx, gen int) string {
	return fmt.Sprintf("b%d-%d", idx+1, gen)
}

func (s *protocolModelState) localBootID(idx int) string {
	return modelBootID(idx, s.boots[idx])
}

func (s *protocolModelState) isLocalBootCurrent(sr cluster.ShardRow, idx int) bool {
	nid := modelNodeIDs[idx]
	return slices.Contains(sr.InSync, nid) && sr.InSyncBootIDs[nid] == s.localBootID(idx)
}

func (s *protocolModelState) clone(step string) *protocolModelState {
	next := &protocolModelState{
		tbl:              s.tbl.Clone(),
		boots:            s.boots,
		committed:        slices.Clone(s.committed),
		totalVolatileLos: s.totalVolatileLos,
		trace:            append(slices.Clone(s.trace), step),
	}
	for i := range s.replicas {
		next.replicas[i] = s.replicas[i].clone()
	}
	return next
}

// canonicalKey computes a collision-free deduplication key for BFS including
// shard Epoch, InSyncBootIDs, table BootID, local BootID, and controller-visible
// reported state so states differing in boot-currency or report freshness are
// never merged.
func (s *protocolModelState) canonicalKey(numNodes int) string {
	var b strings.Builder
	sr, _ := s.tbl.Shard(1)
	fmt.Fprintf(&b, "e=%d,t=%d,m=%d,p=%s,pb=%s,isr=%v,pre=%v,tvl=%v,isb=[",
		sr.Epoch, sr.Term, sr.MinCommittedTerm, sr.Primary, sr.PrimaryBootID,
		sr.InSync, sr.PreBarrierInSync, s.totalVolatileLos)
	for i := range numNodes {
		nid := modelNodeIDs[i]
		fmt.Fprintf(&b, "%s:%s,", nid, sr.InSyncBootIDs[nid])
	}
	b.WriteString("]|")
	for i := range numNodes {
		r := s.replicas[i]
		fmt.Fprintf(&b, "n%d(lb=%d,tb=%s,rb=%s,rt=%d,s=%v,l=%v,pt=%v,d=%v,v=%v,rp=%v);",
			i+1, s.boots[i], s.tbl.Nodes[modelNodeIDs[i]].BootID, r.reportedBoot,
			r.replicaTerm, r.serving, r.leaseHeld, r.partitioned, r.durable, r.volatile, r.reported)
	}
	fmt.Fprintf(&b, "c=%v", s.committed)
	return b.String()
}

func (s *protocolModelState) buildReports(numNodes int, nowMono time.Duration) map[string]cluster.NodeReportState {
	reports := make(map[string]cluster.NodeReportState, numNodes)
	for i := range numNodes {
		r := s.replicas[i]
		if r.partitioned {
			continue
		}
		nid := modelNodeIDs[i]
		reports[nid] = cluster.NodeReportState{
			ReceivedMono: nowMono,
			Report: cluster.NodeReport{
				NodeID: nid,
				BootID: r.reportedBoot,
				Shards: map[uint32]cluster.ShardReport{
					1: {
						ShardID:    1,
						LastTerm:   logLastTerm(r.reported),
						AppliedLSN: logLastLSN(r.reported),
						DurableLSN: min(logLastLSN(r.reported), r.durableLSN()),
					},
				},
			},
		}
	}
	return reports
}

func (s *protocolModelState) checkInvariants(numNodes int, walDelayEnabled bool) error {
	if err := s.tbl.ValidateInvariants(); err != nil {
		return fmt.Errorf("Table invariant violated: %v\ntrace:\n  %s", err, strings.Join(s.trace, "\n  "))
	}
	sr, ok := s.tbl.Shard(1)
	if !ok {
		return fmt.Errorf("shard 1 missing\ntrace:\n  %s", strings.Join(s.trace, "\n  "))
	}

	servingCount := 0
	for i := range numNodes {
		r := s.replicas[i]
		if !r.serving {
			continue
		}
		servingCount++
		if modelNodeIDs[i] != sr.Primary || r.replicaTerm != sr.Term || !r.leaseHeld {
			return fmt.Errorf("ServingPrimaryMatchesTable violated on %s: replicaTerm=%d lease=%v vs table primary=%s term=%d\ntrace:\n  %s",
				modelNodeIDs[i], r.replicaTerm, r.leaseHeld, sr.Primary, sr.Term, strings.Join(s.trace, "\n  "))
		}
		if !walDelayEnabled || !s.totalVolatileLos {
			for _, rec := range s.committed {
				if !logHasRec(r.volatile, rec) {
					return fmt.Errorf("NoCommittedRecordLost violated: serving primary %s missing committed %+v (volatile=%+v, durable=%+v)\ntrace:\n  %s",
						modelNodeIDs[i], rec, r.volatile, r.durable, strings.Join(s.trace, "\n  "))
				}
			}
		}
	}
	if servingCount > 1 {
		return fmt.Errorf("AtMostOneServingPrimary violated: %d serving primaries\ntrace:\n  %s",
			servingCount, strings.Join(s.trace, "\n  "))
	}
	return nil
}

// TestProtocolBoundedModelChecker runs a breadth-first state-space explorer
// mirroring spec/StateStoreProtocol.tla directly against the production
// cluster.Table.Apply and cluster.Controller.SelectElectCandidate state
// machines, with split Crash/RegisterNode, split ShrinkInSync/FlushWAL,
// partitions, and non-shrinking RF=3 elections:
//   - Durable-ack configs (WALDelayEnabled=false) must pass with zero
//     invariant violations and zero data-loss exceptions.
//   - Volatile-ack config (WALDelayEnabled=true) mechanically demonstrates
//     the async RF=1 shrink-before-flush loss window when ShrinkInSync and
//     FlushWAL are separated as in production.
func TestProtocolBoundedModelChecker(t *testing.T) {
	ctrl := cluster.NewController(nil, cluster.ControllerConfig{})
	const modelNowMono = 10 * time.Second

	cases := []struct {
		name            string
		numNodes        int
		rf              int
		walDelayEnabled bool
		maxTerm         uint64
		maxLSN          uint64
		maxBoot         int
		maxStates       int
		expectViolation bool
	}{
		{
			name:            "RF2_DurableAcks",
			numNodes:        2,
			rf:              2,
			walDelayEnabled: false,
			maxTerm:         3,
			maxLSN:          2,
			maxBoot:         2,
			maxStates:       80_000,
			expectViolation: false,
		},
		{
			name:            "RF3_DurableAcks",
			numNodes:        3,
			rf:              3,
			walDelayEnabled: false,
			maxTerm:         3,
			maxLSN:          2,
			maxBoot:         2,
			maxStates:       60_000,
			expectViolation: false,
		},
		{
			name:            "RF2_WALDelay_AsyncShrinkViolation",
			numNodes:        2,
			rf:              2,
			walDelayEnabled: true,
			maxTerm:         3,
			maxLSN:          2,
			maxBoot:         2,
			maxStates:       100_000,
			expectViolation: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			maxStates := tc.maxStates
			if testing.Short() && !tc.expectViolation && maxStates > 15_000 {
				maxStates = 15_000
			}
			initNodes := make([]cluster.NodeRow, tc.numNodes)
			for i := range tc.numNodes {
				initNodes[i] = cluster.NodeRow{
					ID:     modelNodeIDs[i],
					Addr:   modelNodeIDs[i] + ":9000",
					AZ:     fmt.Sprintf("az-%d", i),
					BootID: modelBootID(i, 1),
					Voter:  true,
				}
			}
			initTbl, err := cluster.NewTable().Apply(cluster.Command{
				Type:            cluster.CmdInit,
				Nodes:           initNodes,
				RF:              tc.rf,
				WALDelayEnabled: tc.walDelayEnabled,
				NumRunShards:    1,
			})
			require.NoError(t, err)
			sr0, _ := initTbl.Shard(1)
			p0 := modelNodeIdx(sr0.Primary)
			initTbl, err = initTbl.Apply(cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        1,
				NodeID:         sr0.Primary,
				ProposerNodeID: sr0.Primary,
				ProposerBootID: sr0.PrimaryBootID,
				Term:           1,
			})
			require.NoError(t, err)

			start := &protocolModelState{
				tbl:   initTbl,
				boots: [3]int{1, 1, 1},
				trace: []string{"Init"},
			}
			for i := range tc.numNodes {
				start.replicas[i] = modelReplicaState{
					reportedBoot: modelBootID(i, 1),
					replicaTerm:  1,
					serving:      i == p0,
					leaseHeld:    i == p0,
				}
			}
			require.NoError(t, start.checkInvariants(tc.numNodes, tc.walDelayEnabled))

			visited := make(map[string]struct{}, maxStates)
			visited[start.canonicalKey(tc.numNodes)] = struct{}{}
			queue := []*protocolModelState{start}
			explored := 0
			maxDepth := 0
			truncated := false
			var foundViolation error

			enqueue := func(next *protocolModelState) {
				if foundViolation != nil {
					return
				}
				if invErr := next.checkInvariants(tc.numNodes, tc.walDelayEnabled); invErr != nil {
					foundViolation = invErr
					return
				}
				key := next.canonicalKey(tc.numNodes)
				if _, seen := visited[key]; seen {
					return
				}
				if len(visited) >= maxStates {
					truncated = true
					return
				}
				visited[key] = struct{}{}
				queue = append(queue, next)
			}

			for len(queue) > 0 && explored < maxStates && foundViolation == nil {
				cur := queue[0]
				queue = queue[1:]
				explored++
				if d := len(cur.trace) - 1; d > maxDepth {
					maxDepth = d
				}

				sr, _ := cur.tbl.Shard(1)
				pIdx := modelNodeIdx(sr.Primary)

				// 1. ClientWrite on serving primary.
				if pIdx >= 0 {
					p := cur.replicas[pIdx]
					if p.serving && p.leaseHeld && !p.partitioned && p.replicaTerm == sr.Term && p.lastLSN() < tc.maxLSN {
						nextRec := modelLogRec{term: sr.Term, lsn: p.lastLSN() + 1}
						ns := cur.clone(fmt.Sprintf("ClientWrite(%s, t=%d, lsn=%d)", sr.Primary, nextRec.term, nextRec.lsn))
						ns.replicas[pIdx].volatile = append(ns.replicas[pIdx].volatile, nextRec)
						if !tc.walDelayEnabled || (len(sr.InSync) == 1 && tc.rf > 1) {
							ns.replicas[pIdx].durable = slices.Clone(ns.replicas[pIdx].volatile)
						}
						enqueue(ns)
					}
				}

				// 2. ReplicateRecord from primary to each locally boot-current in-sync follower.
				if pIdx >= 0 && !cur.replicas[pIdx].partitioned && cur.isLocalBootCurrent(sr, pIdx) {
					pVol := cur.replicas[pIdx].volatile
					for _, fid := range sr.InSync {
						if fid == sr.Primary {
							continue
						}
						fIdx := modelNodeIdx(fid)
						if !cur.isLocalBootCurrent(sr, fIdx) {
							continue
						}
						f := cur.replicas[fIdx]
						if f.partitioned || f.replicaTerm > sr.Term || len(f.volatile) >= len(pVol) {
							continue
						}
						if !isLogPrefix(f.volatile, pVol) {
							continue
						}
						nextRec := pVol[len(f.volatile)]
						ns := cur.clone(fmt.Sprintf("Replicate(%s->%s, t=%d, lsn=%d)", sr.Primary, fid, nextRec.term, nextRec.lsn))
						ns.replicas[fIdx].volatile = append(ns.replicas[fIdx].volatile, nextRec)
						if !tc.walDelayEnabled {
							ns.replicas[fIdx].durable = slices.Clone(ns.replicas[fIdx].volatile)
						}
						ns.replicas[fIdx].replicaTerm = sr.Term
						enqueue(ns)
					}
				}

				// 3. Background FlushWAL (separate from ShrinkInSync).
				if tc.walDelayEnabled {
					for i := range tc.numNodes {
						if len(cur.replicas[i].durable) < len(cur.replicas[i].volatile) {
							ns := cur.clone(fmt.Sprintf("FlushWAL(%s)", modelNodeIDs[i]))
							ns.replicas[i].durable = slices.Clone(ns.replicas[i].volatile)
							enqueue(ns)
						}
					}
				}

				// 3b. SendReport delivers a node's current local log & boot to the controller.
				for i := range tc.numNodes {
					r := cur.replicas[i]
					curBoot := cur.localBootID(i)
					if r.partitioned || (logsEqual(r.reported, r.volatile) && r.reportedBoot == curBoot) {
						continue
					}
					ns := cur.clone(fmt.Sprintf("SendReport(%s, boot=%s, lsn=%d)", modelNodeIDs[i], curBoot, r.lastLSN()))
					ns.replicas[i].reported = slices.Clone(r.volatile)
					ns.replicas[i].reportedBoot = curBoot
					enqueue(ns)
				}

				// 4. CommitRecord (CommitLevelAll across InSync).
				if pIdx >= 0 {
					p := cur.replicas[pIdx]
					if p.serving && p.leaseHeld && p.replicaTerm == sr.Term {
						for _, rec := range p.volatile {
							if logHasRec(cur.committed, rec) {
								continue
							}
							allHave := true
							for _, mid := range sr.InSync {
								if !logHasRec(cur.replicas[modelNodeIdx(mid)].volatile, rec) {
									allHave = false
									break
								}
							}
							if allHave {
								ns := cur.clone(fmt.Sprintf("Commit(%s, t=%d, lsn=%d)", sr.Primary, rec.term, rec.lsn))
								ns.committed = append(ns.committed, rec)
								enqueue(ns)
							}
						}
					}
				}

				// 5a. Crash (local process restart ONLY; does NOT yet commit CmdRegisterNode
				// or refresh controller-visible reports).
				for i := range tc.numNodes {
					if cur.boots[i] >= tc.maxBoot || cur.localBootID(i) != cur.tbl.Nodes[modelNodeIDs[i]].BootID {
						continue
					}
					nextBoot := cur.boots[i] + 1
					bootID := modelBootID(i, nextBoot)
					ns := cur.clone(fmt.Sprintf("Crash(%s, localBoot=%s)", modelNodeIDs[i], bootID))
					ns.boots[i] = nextBoot
					lostVol := len(ns.replicas[i].volatile) > len(ns.replicas[i].durable)
					ns.replicas[i].volatile = slices.Clone(ns.replicas[i].durable)
					ns.replicas[i].serving = false
					ns.replicas[i].leaseHeld = false
					if tc.walDelayEnabled && lostVol && len(sr.InSync) > 1 {
						for _, rec := range ns.committed {
							anyHas := false
							for m := range tc.numNodes {
								if logHasRec(ns.replicas[m].volatile, rec) {
									anyHas = true
									break
								}
							}
							if !anyHas {
								ns.totalVolatileLos = true
								break
							}
						}
					}
					enqueue(ns)
				}

				// 5b. RegisterNode (commits CmdRegisterNode in Table.Apply and refreshes report).
				for i := range tc.numNodes {
					nid := modelNodeIDs[i]
					localBoot := cur.localBootID(i)
					if localBoot == cur.tbl.Nodes[nid].BootID || cur.replicas[i].partitioned {
						continue
					}
					nextTbl, err := cur.tbl.Apply(cluster.Command{
						Type: cluster.CmdRegisterNode,
						Node: cluster.NodeRow{
							ID:     nid,
							BootID: localBoot,
						},
					})
					if err != nil {
						t.Fatalf("CmdRegisterNode failed unexpectedly: %v", err)
					}
					ns := cur.clone(fmt.Sprintf("RegisterNode(%s, %s)", nid, localBoot))
					ns.tbl = nextTbl
					ns.replicas[i].reported = slices.Clone(ns.replicas[i].volatile)
					ns.replicas[i].reportedBoot = localBoot
					enqueue(ns)
				}

				// 6. ExpireLease on any lease-holding node.
				for i := range tc.numNodes {
					if !cur.replicas[i].leaseHeld {
						continue
					}
					ns := cur.clone(fmt.Sprintf("ExpireLease(%s)", modelNodeIDs[i]))
					ns.replicas[i].leaseHeld = false
					ns.replicas[i].serving = false
					enqueue(ns)
				}

				// 6b. TogglePartition on any node (isolating/healing it from peers and coordinator).
				for i := range tc.numNodes {
					ns := cur.clone(fmt.Sprintf("TogglePartition(%s->%v)", modelNodeIDs[i], !cur.replicas[i].partitioned))
					ns.replicas[i].partitioned = !ns.replicas[i].partitioned
					enqueue(ns)
				}

				// 7. PrimaryShrinkFollower via real Table.Apply(CmdShrinkInSync).
				// Note: WAL flush is NOT performed atomically here; FlushWAL is a separate action.
				if pIdx >= 0 && len(sr.InSync) > 1 && cur.replicas[pIdx].leaseHeld && !cur.replicas[pIdx].partitioned && cur.isLocalBootCurrent(sr, pIdx) {
					for _, fid := range sr.InSync {
						if fid == sr.Primary {
							continue
						}
						nextTbl, err := cur.tbl.Apply(cluster.Command{
							Type:           cluster.CmdShrinkInSync,
							ShardID:        1,
							ExpectedEpoch:  sr.Epoch,
							ExpectedTerm:   sr.Term,
							ProposerNodeID: sr.Primary,
							ProposerBootID: cur.localBootID(pIdx),
							NodeID:         fid,
						})
						if err != nil {
							continue
						}
						ns := cur.clone(fmt.Sprintf("ShrinkInSync(%s removes %s)", sr.Primary, fid))
						ns.tbl = nextTbl
						enqueue(ns)
					}
				}

				// 8. Catchup + ExpandInSync via real Table.Apply(CmdExpandInSync).
				if pIdx >= 0 && cur.replicas[pIdx].serving && cur.replicas[pIdx].leaseHeld && !cur.replicas[pIdx].partitioned && cur.isLocalBootCurrent(sr, pIdx) {
					for i := range tc.numNodes {
						fid := modelNodeIDs[i]
						if slices.Contains(sr.InSync, fid) || cur.replicas[i].partitioned || cur.localBootID(i) != cur.tbl.Nodes[fid].BootID {
							continue
						}
						nextTbl, err := cur.tbl.Apply(cluster.Command{
							Type:            cluster.CmdExpandInSync,
							ShardID:         1,
							ExpectedEpoch:   sr.Epoch,
							ExpectedTerm:    sr.Term,
							ProposerNodeID:  sr.Primary,
							ProposerBootID:  cur.localBootID(pIdx),
							CandidateBootID: cur.localBootID(i),
							NodeID:          fid,
						})
						if err != nil {
							continue
						}
						ns := cur.clone(fmt.Sprintf("CatchupAndExpand(%s adds %s)", sr.Primary, fid))
						ns.tbl = nextTbl
						ns.replicas[i].volatile = slices.Clone(cur.replicas[pIdx].volatile)
						ns.replicas[i].durable = slices.Clone(cur.replicas[pIdx].durable)
						ns.replicas[i].replicaTerm = sr.Term
						enqueue(ns)
					}
				}

				// 9. ElectPrimary via real Controller.SelectElectCandidate + Table.Apply(CmdElectPrimary),
				// exploring both ShrinkInSyncToPrimary=true and non-shrinking RF=3 elections.
				if sr.Term < tc.maxTerm && (pIdx < 0 || (!cur.replicas[pIdx].leaseHeld && !cur.replicas[pIdx].serving)) {
					reports := cur.buildReports(tc.numNodes, modelNowMono)
					if best, ok := ctrl.SelectElectCandidate(cur.tbl, sr, reports, modelNowMono); ok {
						bestIdx := modelNodeIdx(best.NodeID)
						allReported := ctrl.AllInSyncReported(cur.tbl, sr, reports, modelNowMono)
						var maxCommitLSN uint64
						for _, rec := range cur.committed {
							if rec.lsn > maxCommitLSN {
								maxCommitLSN = rec.lsn
							}
						}
						candBootID := cur.tbl.Nodes[best.NodeID].BootID
						if rep, hasRep := reports[best.NodeID]; hasRep && rep.Report.BootID != "" {
							candBootID = rep.Report.BootID
						}
						// Match Controller.planElect: shrink to primary when no other healthy
						// un-rebooted follower remains, and also explore non-shrinking RF=3
						// failover when another live un-rebooted follower is in InSync.
						hasSurvivingFollower := false
						for _, mid := range sr.InSync {
							if mid == sr.Primary || mid == best.NodeID {
								continue
							}
							mIdx := modelNodeIdx(mid)
							if !cur.replicas[mIdx].partitioned && cur.tbl.IsInSyncBootCurrent(1, mid) {
								hasSurvivingFollower = true
								break
							}
						}
						shrinkChoices := []bool{true}
						if hasSurvivingFollower && !best.AuthoritativeRestart {
							shrinkChoices = []bool{false, true}
						}
						for _, shrinkToPrimary := range shrinkChoices {
							nextTbl, err := cur.tbl.Apply(cluster.Command{
								Type:                  cluster.CmdElectPrimary,
								ShardID:               1,
								ExpectedEpoch:         sr.Epoch,
								ExpectedTerm:          sr.Term,
								NodeID:                best.NodeID,
								CandidateBootID:       candBootID,
								CandidateTerm:         best.LastTerm,
								CandidateLSN:          max(best.AppliedLSN, best.DurableLSN),
								CandidateDurableLSN:   best.DurableLSN,
								CommittedLSNFloor:     maxCommitLSN,
								AllInSyncReported:     allReported,
								AuthoritativeRestart:  best.AuthoritativeRestart,
								ShrinkInSyncToPrimary: shrinkToPrimary,
							})
							if err != nil {
								continue
							}
							ns := cur.clone(fmt.Sprintf("ElectPrimary(%s, term=%d->%d, auth=%v, shrink=%v)",
								best.NodeID, sr.Term, sr.Term+1, best.AuthoritativeRestart, shrinkToPrimary))
							ns.tbl = nextTbl
							ns.replicas[bestIdx].replicaTerm = sr.Term + 1
							ns.replicas[bestIdx].serving = false
							ns.replicas[bestIdx].leaseHeld = true
							enqueue(ns)
						}
					}
				}

				// 10. ConfirmTermBarrier via real Table.Apply(CmdConfirmTermBarrier).
				if pIdx >= 0 && sr.MinCommittedTerm < sr.Term {
					p := cur.replicas[pIdx]
					if !p.serving && p.leaseHeld && !p.partitioned && p.replicaTerm == sr.Term {
						nextTbl, err := cur.tbl.Apply(cluster.Command{
							Type:                cluster.CmdConfirmTermBarrier,
							ShardID:             1,
							NodeID:              sr.Primary,
							ProposerNodeID:      sr.Primary,
							ProposerBootID:      cur.localBootID(pIdx),
							Term:                sr.Term,
							CandidateDurableLSN: p.lastLSN(),
							CommittedLSNFloor:   p.lastLSN(),
						})
						if err == nil {
							ns := cur.clone(fmt.Sprintf("ConfirmTermBarrier(%s, term=%d)", sr.Primary, sr.Term))
							ns.tbl = nextTbl
							ns.replicas[pIdx].durable = slices.Clone(ns.replicas[pIdx].volatile)
							ns.replicas[pIdx].serving = true
							enqueue(ns)
						}
					}
				}

				// 11. TransferPrimary via real Table.Apply(CmdTransferPrimary).
				if sr.Term < tc.maxTerm && pIdx >= 0 && cur.replicas[pIdx].serving && !cur.replicas[pIdx].partitioned && cur.isLocalBootCurrent(sr, pIdx) {
					for _, tid := range sr.InSync {
						if tid == sr.Primary {
							continue
						}
						tIdx := modelNodeIdx(tid)
						if cur.replicas[tIdx].partitioned || !cur.isLocalBootCurrent(sr, tIdx) || !logsEqual(cur.replicas[tIdx].volatile, cur.replicas[pIdx].volatile) {
							continue
						}
						nextTbl, err := cur.tbl.Apply(cluster.Command{
							Type:            cluster.CmdTransferPrimary,
							ShardID:         1,
							ExpectedEpoch:   sr.Epoch,
							ExpectedTerm:    sr.Term,
							FromNode:        sr.Primary,
							ToNode:          tid,
							CandidateBootID: cur.localBootID(tIdx),
						})
						if err != nil {
							continue
						}
						ns := cur.clone(fmt.Sprintf("TransferPrimary(%s->%s, term=%d->%d)", sr.Primary, tid, sr.Term, sr.Term+1))
						ns.tbl = nextTbl
						ns.replicas[pIdx].serving = false
						ns.replicas[pIdx].leaseHeld = false
						ns.replicas[tIdx].replicaTerm = sr.Term + 1
						ns.replicas[tIdx].serving = false
						ns.replicas[tIdx].leaseHeld = true
						enqueue(ns)
					}
				}
			}

			if tc.expectViolation {
				require.Error(t, foundViolation, "expected WALDelay async shrink violation to be detected")
				t.Logf("%s: reproduced expected WALDelay violation after exploring %d states (maxDepth=%d): %v",
					tc.name, explored, maxDepth, foundViolation)
				return
			}
			require.NoError(t, foundViolation)
			if truncated || len(queue) > 0 {
				t.Logf("%s: bounded BFS verified %d states (maxDepth=%d, truncated at cap=%d, remainingQueue=%d) with zero invariant violations",
					tc.name, explored, maxDepth, maxStates, len(queue))
			} else {
				t.Logf("%s: exhaustively verified all %d reachable states (maxDepth=%d) with zero invariant violations",
					tc.name, explored, maxDepth)
			}
			require.Greater(t, explored, 500, "model checker should explore a rich state space")
		})
	}
}

// TestTableApplyRandomCommandInvariants drives cluster.Table.Apply with 50
// seeds x 400 randomized valid and adversarial commands (20,000 steps total)
// and verifies after EVERY command that:
//   - rejected commands leave the prior Table byte-for-byte unmodified
//   - accepted commands advance Version by 1, preserve ValidateInvariants(),
//     preserve monotonic Epoch/Term/MinCommittedTerm, never resurrect a Removed
//     node without Force, never elect a stale-boot or non-ISR candidate
//     illegally, and round-trip cleanly through MarshalBinary/DecodeTable.
func TestTableApplyRandomCommandInvariants(t *testing.T) {
	nodeIDs := []string{"n1", "n2", "n3", "n4"}

	for seed := uint64(1); seed <= 50; seed++ {
		rng := sim.NewRand(seed*31337 + 7)
		rf := 2
		if seed%2 == 0 {
			rf = 3
		}
		initNodes := make([]cluster.NodeRow, len(nodeIDs))
		for i, id := range nodeIDs {
			initNodes[i] = cluster.NodeRow{
				ID:     id,
				Addr:   id + ":9000",
				AZ:     fmt.Sprintf("az-%d", i%3),
				BootID: fmt.Sprintf("%s-b1", id),
				Voter:  i < 3,
			}
		}
		tbl, err := cluster.NewTable().Apply(cluster.Command{
			Type:                cluster.CmdInit,
			Nodes:               initNodes,
			RF:                  rf,
			WALDelayEnabled:     seed%3 == 0,
			NumRunShards:        2,
			NumIdemShards:       1,
			InitialEpochStartMS: 1_000_000,
		})
		require.NoError(t, err)
		require.NoError(t, tbl.ValidateInvariants())

		bootGen := map[string]int{"n1": 1, "n2": 1, "n3": 1, "n4": 1}
		leaderNowMS := int64(2_000_000)
		accepted := 0
		rejected := 0

		for step := range 400 {
			prevBytes, err := tbl.MarshalBinary()
			require.NoError(t, err)

			allShards := append(slices.Clone(tbl.RunShardIDs), tbl.IdemShardIDs...)
			sid := allShards[rng.IntN(len(allShards))]
			sr, _ := tbl.Shard(sid)
			randNode := nodeIDs[rng.IntN(len(nodeIDs))]

			// Mix ~65% well-formed commands and ~35% adversarial/stale commands.
			adversarial := rng.IntN(100) < 35
			expEpoch := sr.Epoch
			expTerm := sr.Term
			if adversarial && rng.IntN(3) == 0 {
				expEpoch = sr.Epoch + uint64(rng.IntN(3)) - 1
			}
			if adversarial && rng.IntN(3) == 0 {
				expTerm = sr.Term + 1
			}

			var cmd cluster.Command
			switch rng.IntN(10) {
			case 0: // CmdRegisterNode (reboot or attempted resurrection of removed node)
				bootGen[randNode]++
				cmd = cluster.Command{
					Type: cluster.CmdRegisterNode,
					Node: cluster.NodeRow{
						ID:     randNode,
						Addr:   randNode + ":9000",
						AZ:     "az-0",
						BootID: fmt.Sprintf("%s-b%d", randNode, bootGen[randNode]),
					},
					Force: !adversarial && rng.IntN(5) == 0,
				}
			case 1: // CmdElectPrimary
				cand := sr.Replicas[rng.IntN(len(sr.Replicas))]
				candBoot := tbl.Nodes[cand].BootID
				candTerm := sr.Term
				if adversarial {
					switch rng.IntN(4) {
					case 0:
						candBoot = "stale-boot"
					case 1:
						if sr.MinCommittedTerm > 0 {
							candTerm = sr.MinCommittedTerm - 1
						}
					case 2:
						cand = randNode
					}
				}
				cmd = cluster.Command{
					Type:                  cluster.CmdElectPrimary,
					ShardID:               sid,
					ExpectedEpoch:         expEpoch,
					ExpectedTerm:          expTerm,
					NodeID:                cand,
					CandidateBootID:       candBoot,
					CandidateTerm:         candTerm,
					CandidateLSN:          uint64(step + 1),
					CandidateDurableLSN:   uint64(step),
					CommittedLSNFloor:     uint64(step + 1),
					AllInSyncReported:     !adversarial || rng.IntN(2) == 0,
					AuthoritativeRestart:  rng.IntN(3) == 0,
					ShrinkInSyncToPrimary: rng.IntN(2) == 0,
				}
			case 2: // CmdConfirmTermBarrier
				pNode := sr.Primary
				pBoot := sr.PrimaryBootID
				term := sr.Term
				if adversarial {
					if rng.IntN(2) == 0 {
						pNode = randNode
					} else {
						pBoot = "wrong-boot"
					}
				}
				cmd = cluster.Command{
					Type:                cluster.CmdConfirmTermBarrier,
					ShardID:             sid,
					NodeID:              pNode,
					ProposerNodeID:      pNode,
					ProposerBootID:      pBoot,
					Term:                term,
					CandidateDurableLSN: uint64(step + 1),
					CommittedLSNFloor:   uint64(step + 1),
				}
			case 3: // CmdTransferPrimary
				from := sr.Primary
				to := sr.InSync[rng.IntN(len(sr.InSync))]
				if adversarial {
					to = randNode
				}
				cmd = cluster.Command{
					Type:            cluster.CmdTransferPrimary,
					ShardID:         sid,
					ExpectedEpoch:   expEpoch,
					ExpectedTerm:    expTerm,
					FromNode:        from,
					ToNode:          to,
					CandidateBootID: tbl.Nodes[to].BootID,
				}
			case 4: // CmdShrinkInSync
				target := sr.InSync[rng.IntN(len(sr.InSync))]
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				if adversarial {
					proposer = randNode
				}
				cmd = cluster.Command{
					Type:           cluster.CmdShrinkInSync,
					ShardID:        sid,
					ExpectedEpoch:  expEpoch,
					ExpectedTerm:   expTerm,
					ProposerNodeID: proposer,
					ProposerBootID: proposerBoot,
					NodeID:         target,
				}
			case 5: // CmdExpandInSync
				target := sr.Replicas[rng.IntN(len(sr.Replicas))]
				proposer := sr.Primary
				proposerBoot := sr.PrimaryBootID
				candBoot := tbl.Nodes[target].BootID
				if adversarial {
					if rng.IntN(2) == 0 {
						candBoot = "stale-expand-boot"
					} else {
						proposer = randNode
					}
				}
				cmd = cluster.Command{
					Type:            cluster.CmdExpandInSync,
					ShardID:         sid,
					ExpectedEpoch:   expEpoch,
					ExpectedTerm:    expTerm,
					ProposerNodeID:  proposer,
					ProposerBootID:  proposerBoot,
					CandidateBootID: candBoot,
					NodeID:          target,
				}
			case 6: // CmdAddReplica
				cmd = cluster.Command{
					Type:          cluster.CmdAddReplica,
					ShardID:       sid,
					ExpectedEpoch: expEpoch,
					NodeID:        randNode,
				}
			case 7: // CmdRemoveReplica
				target := sr.Replicas[rng.IntN(len(sr.Replicas))]
				cmd = cluster.Command{
					Type:          cluster.CmdRemoveReplica,
					ShardID:       sid,
					ExpectedEpoch: expEpoch,
					NodeID:        target,
				}
			case 8: // CmdSetNodeDegraded / CmdRemoveNode
				if rng.IntN(2) == 0 {
					deg := rng.IntN(2) == 0
					cmd = cluster.Command{
						Type:     cluster.CmdSetNodeDegraded,
						NodeID:   randNode,
						Degraded: &deg,
					}
				} else {
					cmd = cluster.Command{
						Type:   cluster.CmdRemoveNode,
						NodeID: randNode,
					}
				}
			case 9: // CmdAddEpoch
				leaderNowMS += 100_000
				startMS := leaderNowMS + cluster.MinEpochLeadMS
				if adversarial {
					startMS = leaderNowMS + 1000 // violates MinEpochLeadMS
				}
				cmd = cluster.Command{
					Type:        cluster.CmdAddEpoch,
					LeaderNowMS: leaderNowMS,
					StartMS:     startMS,
					EpochShards: []cluster.WeightedShard{{ShardID: tbl.RunShardIDs[0], Weight: 100}},
				}
			}

			nextTbl, applyErr := tbl.Apply(cmd)
			if applyErr != nil {
				rejected++
				afterBytes, mErr := tbl.MarshalBinary()
				require.NoError(t, mErr)
				require.Equal(t, prevBytes, afterBytes, "seed %d step %d: rejected %s mutated receiver table", seed, step, cmd.Type)
				continue
			}

			accepted++
			require.NoError(t, nextTbl.ValidateInvariants(), "seed %d step %d after %s", seed, step, cmd.Type)
			require.Equal(t, tbl.Version+1, nextTbl.Version, "seed %d step %d: Version must increment by 1", seed, step)

			// Verify monotonic shard invariants across every shard.
			for id, prevS := range tbl.Shards {
				nextS, ok := nextTbl.Shards[id]
				require.True(t, ok, "seed %d step %d: shard %d disappeared", seed, step, id)
				require.GreaterOrEqual(t, nextS.Epoch, prevS.Epoch)
				require.GreaterOrEqual(t, nextS.Term, prevS.Term)
				require.GreaterOrEqual(t, nextS.MinCommittedTerm, prevS.MinCommittedTerm)
			}

			// Verify removed nodes are never resurrected without Force.
			if cmd.Type == cluster.CmdRegisterNode && !cmd.Force {
				if prevNode, had := tbl.Nodes[cmd.Node.ID]; had && prevNode.Removed {
					t.Fatalf("seed %d step %d: removed node %s resurrected without Force", seed, step, cmd.Node.ID)
				}
			}

			// Verify deterministic serialization round-trip.
			enc, err := nextTbl.MarshalBinary()
			require.NoError(t, err)
			dec, err := cluster.DecodeTable(enc)
			require.NoError(t, err)
			require.NoError(t, dec.ValidateInvariants())

			tbl = nextTbl
		}
		require.Greater(t, accepted, 20, "seed %d: expected meaningful accepted command coverage", seed)
		require.Greater(t, rejected, 20, "seed %d: expected meaningful rejected command coverage", seed)
	}
}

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

	"github.com/inngest/inngest/pkg/execution/state"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// TestGateInFlightWriteFaultInjection delays replication to one follower on an
// RF=3 cluster, fires concurrent Create and SaveStep writes, power-losses the
// primary while those writes are in flight, allows failover and recovery to
// converge all 3 replicas, and verifies:
//   - 100% of acknowledged writes survive on every replica, and
//   - every unacknowledged write is present on ALL replicas with identical data
//     or absent on ALL replicas (strict all-or-none consistency).
func TestGateInFlightWriteFaultInjection(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_762_000_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            3,
		numRunShards:  1,
		numIdemShards: 1,
		commitLevel:   cluster.CommitLevelAll,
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

	sid := gc.coord.Table().RunShardIDs[0]
	sr0, ok := gc.coord.Table().Shard(sid)
	require.True(t, ok)
	require.Len(t, sr0.InSync, 3)

	prim := sr0.Primary
	var followers []string
	for _, nid := range sr0.InSync {
		if nid != prim {
			followers = append(followers, nid)
		}
	}
	require.Len(t, followers, 2)
	fFast, fSlow := followers[0], followers[1]
	fSlowAddr := gc.nodeSpecs[fSlow].Addr

	// Commit 4 baseline runs before injecting faults.
	type trackedWrite struct {
		id       statev2.ID
		idemKey  string
		stepKey  string
		stepBody []byte
		acked    bool
	}
	var baseline []trackedWrite
	for i := range 4 {
		id := gateRunID(uint64(gc.clk.NowMS()), uint64(100+i))
		key := fmt.Sprintf("inflight-base-%d", i)
		body := []byte(fmt.Sprintf(`{"phase":"base","i":%d}`, i))
		var err error
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err = gc.client.Create(opCtx, gateCreateState(id, key, 64))
			if err == nil {
				_, err = gc.client.SaveStep(opCtx, id, "s0", body)
			}
		})
		require.NoError(t, err)
		baseline = append(baseline, trackedWrite{id: id, idemKey: key, stepKey: "s0", stepBody: body, acked: true})
	}

	// Delay MsgReplBatch to fSlow via MemTransport link latency (which honors
	// ctx cancellation cleanly on power-loss) so concurrent writes replicate to
	// fFast while remaining in-flight waiting on fSlow when prim crashes.
	primAddr := gc.nodeSpecs[prim].Addr
	gc.mt.SetLatency(primAddr, fSlowAddr, 500*time.Millisecond)
	var delayedHits atomic.Int32
	gc.mt.SetDropHook(func(from, to string, msgID uint8, _ []byte, _ bool) error {
		if from == primAddr && to == fSlowAddr && msgID == cluster.MsgReplBatch {
			delayedHits.Add(1)
		}
		return nil
	})

	// Launch concurrent Create + SaveStep writes against the live primary.
	const inflightCount = 10
	inflight := make([]trackedWrite, inflightCount)
	var wg sync.WaitGroup
	var mu sync.Mutex

	// First 4 write a new step onto baseline runs; next 6 create new runs.
	for i := range inflightCount {
		wg.Add(1)
		idx := i
		go func() {
			defer wg.Done()
			opCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if idx < len(baseline) {
				id := baseline[idx].id
				stepKey := fmt.Sprintf("inflight-step-%d", idx)
				body := []byte(fmt.Sprintf(`{"phase":"inflight-step","i":%d}`, idx))
				_, err := gc.client.SaveStep(opCtx, id, stepKey, body)
				mu.Lock()
				inflight[idx] = trackedWrite{id: id, stepKey: stepKey, stepBody: body, acked: err == nil}
				mu.Unlock()
				return
			}
			id := gateRunID(uint64(gc.clk.NowMS()), uint64(200+idx))
			key := fmt.Sprintf("inflight-new-%d", idx)
			body := []byte(fmt.Sprintf(`{"phase":"inflight-new","i":%d}`, idx))
			_, err := gc.client.Create(opCtx, gateCreateState(id, key, 64))
			acked := err == nil
			if acked {
				_, err = gc.client.SaveStep(opCtx, id, "s1", body)
				acked = err == nil
			}
			mu.Lock()
			inflight[idx] = trackedWrite{id: id, idemKey: key, stepKey: "s1", stepBody: body, acked: acked}
			mu.Unlock()
		}()
	}

	// Wait until writes are actively in flight and delayed at fSlow while fFast
	// has durably received staged records from the primary.
	primBeforeLSN := gc.nodes[prim].Engine(sid).CommittedLSN()
	waitUntil(t, 5*time.Second, "concurrent writes staged and delayed on fSlow", func() bool {
		gc.advanceClock(2 * time.Millisecond)
		return delayedHits.Load() > 0 && gc.nodes[fFast].Engine(sid).DurableLSN() > primBeforeLSN
	})

	// Power-loss the primary right while writes are in flight!
	gc.crashNode(prim, sim.PowerLossDropAll)

	// Clear injected latency/hook so failover and recovery run cleanly.
	gc.mt.SetLatency(primAddr, fSlowAddr, 0)
	gc.mt.SetDropHook(nil)

	// Advance clock until all in-flight client goroutines exit cleanly.
	writersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(writersDone)
	}()
	waitUntil(t, 5*time.Second, "in-flight writers exit", func() bool {
		select {
		case <-writersDone:
			return true
		default:
			gc.advanceClock(20 * time.Millisecond)
			return false
		}
	})

	// Drive failover to a surviving follower and wait for the new primary to open.
	for range 12 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
	}
	waitUntil(t, 8*time.Second, "new primary opens for run and idem shards", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		tbl := gc.coord.Table()
		for _, id := range append(slices.Clone(tbl.RunShardIDs), tbl.IdemShardIDs...) {
			sr, _ := tbl.Shard(id)
			if sr.Primary == "" || sr.Primary == prim || sr.MinCommittedTerm != sr.Term {
				return false
			}
			n := gc.nodes[sr.Primary]
			if n == nil || n.Replica(id) == nil || !n.Replica(id).IsOpen() {
				return false
			}
		}
		return true
	})

	// Restart crashed primary and let all 3 replicas rejoin InSync and converge.
	gc.restartNode(prim, "boot-after-inflight-crash")
	waitUntil(t, 10*time.Second, "all 3 replicas rejoin InSync after crash", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		return len(sr.InSync) == 3
	})

	srFinal, _ := gc.coord.Table().Shard(sid)
	if rep := gc.nodes[srFinal.Primary].Replica(sid).Replicator(); rep != nil {
		var fErr error
		runWithClock(func() {
			fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, fErr = rep.FlushPeers(fCtx)
		})
		require.NoError(t, fErr)
	}
	finalCommitted := gc.nodes[srFinal.Primary].Engine(sid).CommittedLSN()
	waitUntil(t, 5*time.Second, "all 3 replicas apply final committed LSN", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		for _, nid := range []string{"n1", "n2", "n3"} {
			if gc.nodes[nid].Engine(sid).AppliedLSN() < finalCommitted {
				return false
			}
		}
		return true
	})

	// Assert (a) 100% of acknowledged baseline writes survive on ALL 3 replicas.
	for _, bw := range baseline {
		for _, nid := range []string{"n1", "n2", "n3"} {
			steps, err := gc.nodes[nid].Engine(sid).LoadSteps(ctx, bw.id)
			require.NoError(t, err, "node %s LoadSteps baseline %s", nid, bw.id.RunID)
			require.Equal(t, string(bw.stepBody), string(steps[bw.stepKey]), "node %s baseline step mismatch", nid)
		}
	}

	// Assert (a) every acknowledged in-flight write survives on ALL 3 replicas,
	// and (b) every unacknowledged write is either present on ALL 3 replicas
	// with identical bytes OR absent on ALL 3 replicas (all-or-none).
	for i, w := range inflight {
		var existsMask []bool
		var stepMask []bool
		var stepVals [][]byte
		for _, nid := range []string{"n1", "n2", "n3"} {
			eng := gc.nodes[nid].Engine(sid)
			ex, err := eng.Exists(ctx, w.id)
			require.NoError(t, err)
			existsMask = append(existsMask, ex)
			if ex {
				steps, err := eng.LoadSteps(ctx, w.id)
				require.NoError(t, err)
				val, hasStep := steps[w.stepKey]
				stepMask = append(stepMask, hasStep)
				stepVals = append(stepVals, val)
			} else {
				stepMask = append(stepMask, false)
				stepVals = append(stepVals, nil)
			}
		}
		if w.acked {
			require.Equal(t, []bool{true, true, true}, existsMask, "acked write %d must exist on all 3 replicas", i)
			require.Equal(t, []bool{true, true, true}, stepMask, "acked write %d step must exist on all 3 replicas", i)
			for rIdx, v := range stepVals {
				require.Equal(t, string(w.stepBody), string(v), "acked write %d replica %d value mismatch", i, rIdx)
			}
		} else {
			// All-or-none across all 3 replicas.
			require.Equal(t, existsMask[0], existsMask[1], "unacked write %d run existence diverged between n1 and n2: %v", i, existsMask)
			require.Equal(t, existsMask[0], existsMask[2], "unacked write %d run existence diverged between n1 and n3: %v", i, existsMask)
			require.Equal(t, stepMask[0], stepMask[1], "unacked write %d step existence diverged between n1 and n2: %v", i, stepMask)
			require.Equal(t, stepMask[0], stepMask[2], "unacked write %d step existence diverged between n1 and n3: %v", i, stepMask)
			if stepMask[0] {
				require.True(t, bytes.Equal(stepVals[0], stepVals[1]) && bytes.Equal(stepVals[0], stepVals[2]),
					"unacked write %d step bytes diverged across replicas", i)
			}
		}
	}
}

// TestGateDeposedPrimaryRejectsStaleReads verifies two critical read/write
// fencing invariants:
//  1. A partitioned primary whose lease has expired rejects direct client reads
//     with ErrNotPrimary after failover commits newer writes on the new primary
//     (never returning stale data).
//  2. A primary that voluntarily self-fences via PrepareTransfer stays closed
//     and fenced in ModeFollower across unrelated same-term Table.Version bumps
//     and rejects direct reads and writes until either a higher term arrives or
//     AbortTransfer explicitly unwinds it.
func TestGateDeposedPrimaryRejectsStaleReads(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_762_100_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:             3,
		numRunShards:   1,
		numIdemShards:  0,
		commitLevel:    cluster.CommitLevelAll,
		partitionable:  true,
		reportInterval: 200 * time.Millisecond,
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

	sid := gc.coord.Table().RunShardIDs[0]
	sr0, _ := gc.coord.Table().Shard(sid)
	oldPrim := sr0.Primary
	oldPrimAddr := gc.nodeSpecs[oldPrim].Addr

	// Commit baseline run id1 with step s1="v1".
	id1 := gateRunID(uint64(gc.clk.NowMS()), 1)
	var err error
	runWithClock(func() {
		_, err = gc.client.Create(ctx, gateCreateState(id1, "stale-read-1", 64))
		if err == nil {
			_, err = gc.client.SaveStep(ctx, id1, "s1", []byte(`"v1"`))
		}
	})
	require.NoError(t, err)

	// Partition oldPrim from coordinator AND peer nodes while keeping a direct
	// client route ("stale-reader" -> oldPrimAddr) completely open!
	gc.nodePart[oldPrim].Store(true)
	for nid, sp := range gc.nodeSpecs {
		if nid != oldPrim {
			gc.mt.Partition(oldPrimAddr, sp.Addr)
		}
	}

	// Let failover elect a new primary and open after LeaseTTL + MaxDrift.
	for range 12 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
	}
	waitUntil(t, 8*time.Second, "new primary opens after old primary partitioned", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		return sr.Primary != "" && sr.Primary != oldPrim &&
			sr.MinCommittedTerm == sr.Term &&
			gc.nodes[sr.Primary].Replica(sid).IsOpen()
	})

	// Commit a newer write (id2 + step s2="v2") on the new primary so oldPrim's
	// local state is definitively stale.
	id2 := gateRunID(uint64(gc.clk.NowMS()), 2)
	runWithClock(func() {
		_, _ = gc.client.RefreshTable(ctx)
		_, err = gc.client.Create(ctx, gateCreateState(id2, "stale-read-2", 64))
		if err == nil {
			_, err = gc.client.SaveStep(ctx, id2, "s2", []byte(`"v2"`))
		}
	})
	require.NoError(t, err)

	// Advance clock well past oldPrim's monotonic lease and issue direct RPC
	// reads straight to oldPrimAddr over the unpartitioned client link.
	gc.advanceClock(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 200*time.Millisecond)
	directTr := gc.mt.Client("stale-reader")
	directHdr := cluster.ClientHeader{ShardID: sid, Epoch: sr0.Epoch, TableVersion: gc.coord.Table().Version}

	respID, respBytes, callErr := directTr.Call(ctx, oldPrimAddr, cluster.MsgLoadSteps,
		cluster.EncodeRunIDReq(cluster.RunIDReq{Header: directHdr, ID: id1}))
	require.NoError(t, callErr)
	require.Equal(t, cluster.MsgLoadSteps, respID)
	_, loadErr := cluster.DecodeRawMessageMapResp(respBytes)
	require.ErrorIs(t, loadErr, cluster.ErrNotPrimary, "deposed primary must reject direct LoadSteps instead of serving stale data")

	respID, respBytes, callErr = directTr.Call(ctx, oldPrimAddr, cluster.MsgExists,
		cluster.EncodeRunIDReq(cluster.RunIDReq{Header: directHdr, ID: id1}))
	require.NoError(t, callErr)
	require.Equal(t, cluster.MsgExists, respID)
	_, existsErr := cluster.DecodeBoolResp(respBytes)
	require.ErrorIs(t, existsErr, cluster.ErrNotPrimary, "deposed primary must reject direct Exists instead of serving stale data")

	// Heal oldPrim so we can test Part 2: PrepareTransfer + unrelated same-term
	// Table.Version bump must NOT re-open the relinquished primary!
	gc.nodePart[oldPrim].Store(false)
	for nid, sp := range gc.nodeSpecs {
		if nid != oldPrim {
			gc.mt.Heal(oldPrimAddr, sp.Addr)
		}
	}
	waitUntil(t, 8*time.Second, "healed oldPrim rejoins InSync", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		return len(sr.InSync) == 3
	})

	curSR, _ := gc.coord.Table().Shard(sid)
	curPrim := curSR.Primary
	curPrimAddr := gc.nodeSpecs[curPrim].Addr
	curPrimRep := gc.nodes[curPrim].Replica(sid)
	require.True(t, curPrimRep.IsOpen())
	targetFol := ""
	for _, n := range curSR.InSync {
		if n != curPrim {
			targetFol = n
			break
		}
	}
	require.NotEmpty(t, targetFol)

	// Trigger an ambiguous ErrNotLeader during primary-owned ExecuteTransferPrimary
	// so curPrim self-fences and stays in ModeFollower(plannedTransfer=true).
	gc.coord.SetLeader(false)
	runWithClock(func() {
		prepCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		err = curPrimRep.ExecuteTransferPrimary(prepCtx, targetFol, curSR.Term)
	})
	gc.coord.SetLeader(true)
	require.Error(t, err)
	require.Equal(t, cluster.ModeFollower, curPrimRep.Mode())
	require.False(t, curPrimRep.IsOpen())
	require.True(t, curPrimRep.HasPlannedTransfer(curSR.Term))

	// Bump Table.Version with an unrelated CmdSetProtocol while keeping
	// curSR.Primary == curPrim and curSR.Term unchanged, then apply to curPrim.
	bumpedTbl, err := gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdSetProtocol,
		NodeID:          curPrim,
		ProtocolKey:     "unrelated-bump",
		ProtocolVersion: 42,
	})
	require.NoError(t, err)
	require.NoError(t, curPrimRep.ApplyTable(ctx, bumpedTbl))
	require.Equal(t, cluster.ModeFollower, curPrimRep.Mode(), "unrelated same-term Table.Version bump must not re-promote planned-transfer primary")
	require.False(t, curPrimRep.IsOpen())
	require.ErrorIs(t, curPrimRep.CheckPrimaryRead(), cluster.ErrNotPrimary)
	require.ErrorIs(t, curPrimRep.CheckPrimaryWrite(), cluster.ErrNotPrimary)

	// Direct RPC read to the self-fenced primary must also be rejected.
	respID, respBytes, callErr = directTr.Call(ctx, curPrimAddr, cluster.MsgExists,
		cluster.EncodeRunIDReq(cluster.RunIDReq{
			Header: cluster.ClientHeader{ShardID: sid, Epoch: curSR.Epoch, TableVersion: bumpedTbl.Version},
			ID:     id2,
		}))
	require.NoError(t, callErr)
	require.Equal(t, cluster.MsgExists, respID)
	_, fencedReadErr := cluster.DecodeBoolResp(respBytes)
	require.ErrorIs(t, fencedReadErr, cluster.ErrNotPrimary)
}

// TestGateFullCatchupLiveWritesRestartIdempotency forces a full 3-phase
// snapshot catchup on a follower for both the run shard and the idempotency
// shard while live Create writes run concurrently, waits for the follower to
// rejoin InSync, crashes and restarts the caught-up node (PowerLossDropAll),
// promotes it to primary, and asserts every previously acknowledged idempotency
// key returns ErrIdentifierExists with its exact original RunID (zero duplicate
// runs).
func TestGateFullCatchupLiveWritesRestartIdempotency(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_762_200_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:            2,
		numRunShards:  1,
		numIdemShards: 1,
		commitLevel:   cluster.CommitLevelAll,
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

	tbl0 := gc.coord.Table()
	runSID := tbl0.RunShardIDs[0]
	idemSID := tbl0.IdemShardIDs[0]

	// Ensure both shards share the same initial primary (n1) so n2 is the
	// catching-up follower on both the run shard and the idem shard.
	for _, sid := range []uint32{runSID, idemSID} {
		sr, _ := gc.coord.Table().Shard(sid)
		if sr.Primary != "n1" {
			var err error
			runWithClock(func() {
				err = gc.client.TransferPrimary(ctx, sid, "n1")
			})
			require.NoError(t, err)
		}
	}
	waitUntil(t, 5*time.Second, "n1 is open primary on both run and idem shards", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		gc.sendAllReports(ctx)
		for _, sid := range []uint32{runSID, idemSID} {
			sr, _ := gc.coord.Table().Shard(sid)
			if sr.Primary != "n1" || sr.MinCommittedTerm != sr.Term {
				return false
			}
			if !gc.nodes["n1"].Replica(sid).IsOpen() {
				return false
			}
		}
		return true
	})

	type ackedRun struct {
		id      statev2.ID
		idemKey string
	}
	var (
		ackedMu sync.Mutex
		acked   []ackedRun
		seq     atomic.Uint64
	)
	recordCreate := func(keyPrefix string) error {
		s := seq.Add(1)
		id := gateRunID(uint64(gc.clk.NowMS()), s)
		key := fmt.Sprintf("%s-%d", keyPrefix, s)
		opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		st, err := gc.client.Create(opCtx, gateCreateState(id, key, 128))
		if err != nil {
			return err
		}
		if st.Metadata.ID.RunID != id.RunID {
			return fmt.Errorf("create returned mismatched RunID: got %s want %s", st.Metadata.ID.RunID, id.RunID)
		}
		ackedMu.Lock()
		acked = append(acked, ackedRun{id: id, idemKey: key})
		ackedMu.Unlock()
		return nil
	}

	// Commit 6 pre-catchup runs (exercising both run shard and idem shard).
	for range 6 {
		var err error
		runWithClock(func() {
			err = recordCreate("pre-catchup")
		})
		require.NoError(t, err)
	}

	// Force n2 out of InSync on both shards and latch NeedsCatchup(true) so n2
	// MUST run full snapshot catchup (cold snapshot for run shard + idem
	// snapshot for idem shard) instead of fast WAL delta!
	gc.mt.Partition(gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr)
	for _, sid := range []uint32{runSID, idemSID} {
		sr, _ := gc.coord.Table().Shard(sid)
		_, err := gc.coord.Propose(ctx, cluster.Command{
			Type:          cluster.CmdShrinkInSync,
			ShardID:       sid,
			ExpectedEpoch: sr.Epoch,
			ExpectedTerm:  sr.Term,
			NodeID:        "n2",
			Force:         true,
		})
		require.NoError(t, err)
		gc.nodes["n2"].Replica(sid).Follower().SetNeedsCatchup(true)
	}
	require.NoError(t, gc.nodes["n1"].ReconcileTable(ctx, gc.coord.Table()))
	gc.sendAllReports(ctx)

	// Commit 5 writes while n2 is out-of-sync (these go into the snapshot).
	for range 5 {
		var err error
		runWithClock(func() {
			err = recordCreate("snap-phase")
		})
		require.NoError(t, err)
	}

	// Heal partition so n2 starts full snapshot catchup on both shards while
	// concurrent live Create writes stream through Stream 0 + expanding tail!
	gc.mt.Heal(gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr)

	const liveAttempts = 12
	var (
		liveAcked int
		liveErrs  []error
	)
	liveDone := make(chan struct{})
	go func() {
		defer close(liveDone)
		for range liveAttempts {
			if err := recordCreate("live-during-catchup"); err != nil {
				liveErrs = append(liveErrs, err)
			} else {
				liveAcked++
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	waitUntil(t, 15*time.Second, "n2 completes full catchup and rejoins InSync on both shards", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		tbl := gc.coord.Table()
		srRun, _ := tbl.Shard(runSID)
		srIdem, _ := tbl.Shard(idemSID)
		return slices.Contains(srRun.InSync, "n2") && slices.Contains(srIdem.InSync, "n2")
	})

	waitUntil(t, 10*time.Second, "live writers finish", func() bool {
		select {
		case <-liveDone:
			return true
		default:
			gc.advanceClock(10 * time.Millisecond)
			return false
		}
	})
	require.Greater(t, liveAcked, liveAttempts/2,
		"strict majority of live writes during catchup must succeed (acked=%d/%d, errs=%v)",
		liveAcked, liveAttempts, liveErrs)

	// Commit 4 post-rejoin writes across both replicas and flush peers.
	for range 4 {
		var err error
		runWithClock(func() {
			err = recordCreate("post-rejoin")
		})
		require.NoError(t, err)
	}
	for _, sid := range []uint32{runSID, idemSID} {
		if rep := gc.nodes["n1"].Replica(sid).Replicator(); rep != nil {
			var fErr error
			runWithClock(func() {
				fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_, fErr = rep.FlushPeers(fCtx)
			})
			require.NoError(t, fErr)
		}
	}

	// Power-loss crash and restart the caught-up node n2!
	gc.crashNode("n2", sim.PowerLossDropAll)
	gc.clk.Advance(10 * time.Millisecond)
	gc.restartNode("n2", "boot-n2-post-catchup")
	waitUntil(t, 8*time.Second, "restarted n2 is live and in sync on both shards", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		tbl := gc.coord.Table()
		srRun, _ := tbl.Shard(runSID)
		srIdem, _ := tbl.Shard(idemSID)
		return slices.Contains(srRun.InSync, "n2") && slices.Contains(srIdem.InSync, "n2") &&
			!gc.nodes["n2"].Replica(runSID).NeedsCatchup() &&
			!gc.nodes["n2"].Replica(idemSID).NeedsCatchup()
	})

	// Promote n2 to primary on BOTH the run shard and the idem shard (by
	// crashing n1 so n2 is the sole surviving primary!).
	gc.crashNode("n1", sim.PowerLossDropAll)
	for range 12 {
		gc.advanceClock(300 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
	}
	waitUntil(t, 8*time.Second, "n2 promoted and open as primary on both run and idem shards", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		tbl := gc.coord.Table()
		for _, sid := range []uint32{runSID, idemSID} {
			sr, _ := tbl.Shard(sid)
			if sr.Primary != "n2" || sr.MinCommittedTerm != sr.Term {
				return false
			}
			if !gc.nodes["n2"].Replica(sid).IsOpen() {
				return false
			}
		}
		return true
	})

	runWithClock(func() {
		_, _ = gc.client.RefreshTable(ctx)
	})

	// Re-issue Create with a fresh RunID for EVERY previously acknowledged
	// idempotency key; EVERY SINGLE ONE must return ErrIdentifierExists with
	// the exact original RunID!
	ackedMu.Lock()
	allAcked := slices.Clone(acked)
	ackedMu.Unlock()
	require.Greater(t, liveAcked, 0, "expected positive live writes acked during catchup")
	require.GreaterOrEqual(t, len(allAcked), 15+liveAcked, "expected baseline (6) + snapshot (5) + post-rejoin (4) + live (%d) acked runs", liveAcked)

	for i, orig := range allAcked {
		dupID := gateRunID(uint64(gc.clk.NowMS()), seq.Add(1))
		var (
			gotSt  statev2.State
			gotErr error
		)
		runWithClock(func() {
			opCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			gotSt, gotErr = gc.client.Create(opCtx, gateCreateState(dupID, orig.idemKey, 64))
		})
		require.ErrorIs(t, gotErr, state.ErrIdentifierExists,
			"key #%d (%q) allowed duplicate run after full catchup + restart + promotion", i, orig.idemKey)
		require.Equal(t, orig.id.RunID, gotSt.Metadata.ID.RunID,
			"key #%d (%q) returned wrong RunID", i, orig.idemKey)
	}
}

// TestIdemStoreTruncateUnappliedSuffixCrashRecoveryAndNoSnapFSGuard verifies
// that IdemStore.TruncateUnappliedSuffix persists committed claims and
// tombstones <= anchorLSN into idem.snap before RecShardReset so an immediate
// power-loss crash and reopen never loses them, and fails closed with
// ErrNeedCatchup when SnapFS is nil and live entries exist.
func TestIdemStoreTruncateUnappliedSuffixCrashRecoveryAndNoSnapFSGuard(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_300_000, 0))

	// Generate 4 WAL records on a primary: LSN 1 (claim k1), LSN 2 (claim k2),
	// LSN 3 (tombstone k2), LSN 4 (claim k3 - uncommitted suffix).
	pFS := sim.NewSimFS(sim.NewRand(8101))
	pWAL, err := wal.Open(pFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = pWAL.Close() }()
	pStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  41,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(pWAL, clk),
	})
	require.NoError(t, err)
	defer func() { _ = pStore.Close() }()
	pStore.SetTerm(1)
	var recs []wal.Record
	pStore.SetReplicationHook(replicationHookFunc(func(_ context.Context, rec wal.Record) error {
		recs = append(recs, rec)
		pStore.SetCommittedLSN(rec.LSN)
		return nil
	}))

	run1 := ulid.MustNew(1_762_300_000_001, nil)
	run2 := ulid.MustNew(1_762_300_000_002, nil)
	run3 := ulid.MustNew(1_762_300_000_003, nil)
	_, _, err = pStore.Claim(ctx, "acct", "k1", run1, time.Hour)
	require.NoError(t, err)
	_, _, err = pStore.Claim(ctx, "acct", "k2", run2, time.Hour)
	require.NoError(t, err)
	require.NoError(t, pStore.TombstoneWithRunID(ctx, "acct", "k2", run2, clk.NowMS()+int64(time.Hour/time.Millisecond)))
	_, _, err = pStore.Claim(ctx, "acct", "k3", run3, time.Hour)
	require.NoError(t, err)
	require.Len(t, recs, 4)

	// Follower with SnapFS: replicate all 4 records with leaderCommittedLSN=1
	// (so LSN 2..3 are still pendingReplicated!), then truncate to anchor LSN 3
	// WITHOUT ever calling ReclaimWAL beforehand.
	fWALFS := sim.NewSimFS(sim.NewRand(8102))
	fSnapFS := sim.NewSimFS(sim.NewRand(8103))
	fWAL, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	fCoord := wal.NewNodeWALCoordinator(fWAL, clk)
	fStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  41,
		Clock:    clk,
		WALCoord: fCoord,
		SnapFS:   fSnapFS,
	})
	require.NoError(t, err)
	require.NoError(t, fStore.ApplyReplicatedWithCommit(recs, 1))
	require.Equal(t, uint64(4), fStore.DurableLSN())
	require.Equal(t, uint64(1), fStore.AppliedLSN())

	anchor := recs[2] // LSN 3 (tombstone k2)
	require.NoError(t, fStore.TruncateUnappliedSuffix(anchor.LSN, anchor.Term, anchor.PrefixHash))
	require.Equal(t, uint64(1), fStore.CommittedLSN(), "the anchor is not a commit point, so the leader's commit 1 stays")

	// Immediate power-loss crash & reopen right after TruncateUnappliedSuffix!
	_ = fStore.Close()
	_ = fCoord.Close()
	fWALFS.Crash(sim.PowerLossDropAll)
	fSnapFS.Crash(sim.PowerLossDropAll)

	fWAL2, err := wal.Open(fWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = fWAL2.Close() }()
	fStore2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  41,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(fWAL2, clk),
		SnapFS:   fSnapFS,
	})
	require.NoError(t, err)
	defer func() { _ = fStore2.Close() }()

	got1, st1 := fStore2.Lookup("acct", "k1")
	require.Equal(t, cluster.IdemClaimExists, st1, "committed claim k1 must survive crash right after TruncateUnappliedSuffix")
	require.Equal(t, run1, got1)
	got2, st2 := fStore2.Lookup("acct", "k2")
	require.Equal(t, cluster.IdemClaimTombstone, st2, "committed tombstone k2 must survive crash right after TruncateUnappliedSuffix")
	require.Equal(t, run2, got2)
	_, st3 := fStore2.Lookup("acct", "k3")
	require.Equal(t, cluster.IdemClaimNotFound, st3, "truncated uncommitted k3 must not survive")

	// Follower WITHOUT SnapFS must succeed via RecShardTruncate and preserve
	// committed entries <= anchorLSN across an immediate crash while discarding
	// truncated uncommitted records > anchorLSN.
	noSnapWALFS := sim.NewSimFS(sim.NewRand(8104))
	noSnapWAL, err := wal.Open(noSnapWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	noSnapCoord := wal.NewNodeWALCoordinator(noSnapWAL, clk)
	noSnapStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  41,
		Clock:    clk,
		WALCoord: noSnapCoord,
	})
	require.NoError(t, err)
	require.NoError(t, noSnapStore.ApplyReplicatedWithCommit(recs, 1))
	require.NoError(t, noSnapStore.TruncateUnappliedSuffix(anchor.LSN, anchor.Term, anchor.PrefixHash))
	require.Equal(t, uint64(1), noSnapStore.CommittedLSN(), "the anchor is not a commit point, so the leader's commit 1 stays")

	_ = noSnapStore.Close()
	_ = noSnapCoord.Close()
	noSnapWALFS.Crash(sim.PowerLossDropAll)

	noSnapWAL2, err := wal.Open(noSnapWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = noSnapWAL2.Close() }()
	noSnapStore2, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  41,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(noSnapWAL2, clk),
	})
	require.NoError(t, err)
	defer func() { _ = noSnapStore2.Close() }()

	got1, st1 = noSnapStore2.Lookup("acct", "k1")
	require.Equal(t, cluster.IdemClaimExists, st1, "committed claim k1 must survive crash without SnapFS")
	require.Equal(t, run1, got1)
	got2, st2 = noSnapStore2.Lookup("acct", "k2")
	require.Equal(t, cluster.IdemClaimTombstone, st2, "committed tombstone k2 must survive crash without SnapFS")
	require.Equal(t, run2, got2)
	_, st3 = noSnapStore2.Lookup("acct", "k3")
	require.Equal(t, cluster.IdemClaimNotFound, st3, "truncated uncommitted k3 must not survive without SnapFS")
}

// TestIdemStoreRestoreRequiresSnapFSAndOrdersCheckpointAfterReset verifies
// IdemStore.Restore rejects non-empty or non-zero-LSN restores when SnapFS is
// nil and does not mutate WALCoord checkpoints if AppendShardReset fails.
func TestIdemStoreRestoreRequiresSnapFSAndOrdersCheckpointAfterReset(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_310_000, 0))

	pFS := sim.NewSimFS(sim.NewRand(8111))
	pWAL, err := wal.Open(pFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = pWAL.Close() }()
	pStore, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  42,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(pWAL, clk),
	})
	require.NoError(t, err)
	defer func() { _ = pStore.Close() }()
	pStore.Unfence(1)
	_, _, err = pStore.Claim(ctx, "acct", "k1", ulid.Make(), time.Hour)
	require.NoError(t, err)
	snap, err := pStore.Snapshot()
	require.NoError(t, err)
	term, lsn, _, hash := pStore.WALState()

	// Without SnapFS, Restore must return an explicit error.
	fFS := sim.NewSimFS(sim.NewRand(8112))
	fWAL, err := wal.Open(fFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = fWAL.Close() }()
	noSnap, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  42,
		Clock:    clk,
		WALCoord: wal.NewNodeWALCoordinator(fWAL, clk),
	})
	require.NoError(t, err)
	defer func() { _ = noSnap.Close() }()
	require.Error(t, noSnap.Restore(snap, term, lsn, hash))

	// With SnapFS configured, an AppendShardReset I/O failure MUST NOT mutate
	// the WALCoord checkpoint or prematurely promote idem.snap.
	failWALFS := sim.NewSimFS(sim.NewRand(8113))
	failSnapFS := sim.NewSimFS(sim.NewRand(8114))
	failWAL, err := wal.Open(failWALFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = failWAL.Close() }()
	failWC := wal.NewNodeWALCoordinator(failWAL, clk)
	defer func() { _ = failWC.Close() }()
	withSnap, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  42,
		Clock:    clk,
		WALCoord: failWC,
		SnapFS:   failSnapFS,
	})
	require.NoError(t, err)
	defer func() { _ = withSnap.Close() }()

	// Establish a known prior checkpoint baseline before attempting Restore.
	const baselineCkpt = uint64(7)
	failWC.ResetShardCheckpoint(42, baselineCkpt)
	beforeSafe, registered := failWC.EffectiveSafeLSN(42)
	require.True(t, registered)
	require.Equal(t, baselineCkpt, beforeSafe)
	beforeGen := failWC.ShardResetGen(42)

	// Inject a write error on failWALFS so AppendShardReset fails after
	// idem.snap.tmp is staged.
	failWALFS.InjectWriteError(sim.ErrInjectedIO, 1)
	err = withSnap.Restore(snap, term, lsn, hash)
	require.ErrorIs(t, err, sim.ErrInjectedIO, "Restore must propagate AppendShardReset failure")

	afterSafe, registered := failWC.EffectiveSafeLSN(42)
	require.True(t, registered)
	require.Equal(t, baselineCkpt, afterSafe, "WALCoord checkpoint must not mutate when AppendShardReset fails")
	require.Equal(t, beforeGen, failWC.ShardResetGen(42), "WALCoord resetGen must not advance when AppendShardReset fails")

	snapFiles, err := failSnapFS.List()
	require.NoError(t, err)
	require.NotContains(t, snapFiles, "idem.snap", "idem.snap must not be prematurely promoted when AppendShardReset fails")
	require.NotContains(t, snapFiles, "idem.snap.tmp", "idem.snap.tmp must be cleaned up when AppendShardReset fails")

	// SnapshotUpTo must reject when committedLSN < requested minCommittedLSN.
	pStore.EnableCommitTracking(true)
	_, err = pStore.SnapshotUpTo(lsn + 10)
	require.ErrorIs(t, err, cluster.ErrCatchupAborted)
}

// TestControllerRejectsNeedsCatchupTransferAndFailsOverStuckPrimary verifies:
//   - Slow-primary TransferPrimary, PlanMoveShard, and Node.executeTransferPrimary
//     exclude peers reporting NeedsCatchup, Role=="catchup", or Role=="deposed".
//   - PlanElect marks a live primary unhealthy past 2*leaseTTL when it reports
//     NeedsCatchup==true OR sr.Term < shard.Term (refused to promote).
func TestControllerRejectsNeedsCatchupTransferAndFailsOverStuckPrimary(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_320_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(sid)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                        clk,
		AllowUnfencedTransferForTest: true,
	})

	// Report n2 with NeedsCatchup=true and n3 with Role="deposed"; PlanMoveShard
	// must refuse to transfer primary to either of them.
	for _, nid := range []string{"n1", "n2", "n3"} {
		role := "follower"
		needsCatchup := false
		if nid == sr.Primary {
			role = "primary"
		} else if nid == "n2" {
			needsCatchup = true
		} else if nid == "n3" {
			role = "deposed"
		}
		_, err := coord.Report(ctx, cluster.NodeReport{
			NodeID: nid,
			BootID: tbl.Nodes[nid].BootID,
			Shards: map[uint32]cluster.ShardReport{
				sid: {
					ShardID:      sid,
					Epoch:        sr.Epoch,
					Term:         sr.Term,
					LastTerm:     sr.Term,
					DurableLSN:   10,
					AppliedLSN:   10,
					Role:         role,
					Open:         nid == sr.Primary,
					NeedsCatchup: needsCatchup,
				},
			},
		})
		require.NoError(t, err)
	}

	_, ok := ctrl.PlanMoveShard(tbl, sid, sr.Primary, "n2")
	require.False(t, ok, "PlanMoveShard must not transfer primary to NeedsCatchup target")
	_, ok = ctrl.PlanMoveShard(tbl, sid, sr.Primary, "n3")
	require.False(t, ok, "PlanMoveShard must not transfer primary to deposed target")

	// Also verify selectElectCandidate Pass 1 excludes Role=="deposed".
	cand, found := ctrl.SelectElectCandidate(tbl, sr, coord.LatestReports(), clk.MonoNow())
	require.True(t, found, "SelectElectCandidate must return a candidate")
	require.NotEqual(t, "n3", cand.NodeID, "selectElectCandidate Pass 1 must exclude deposed peer")

	// Even when n3 reports a higher DurableLSN than a healthy follower n2,
	// Pass 1 must still exclude Role=="deposed" and choose n2.
	reportsWithHealthyN2 := coord.LatestReports()
	n2Rep := reportsWithHealthyN2["n2"]
	n2Shards := make(map[uint32]cluster.ShardReport, len(n2Rep.Report.Shards))
	for k, v := range n2Rep.Report.Shards {
		v.NeedsCatchup = false
		v.DurableLSN = 10
		v.AppliedLSN = 10
		n2Shards[k] = v
	}
	n2Rep.Report.Shards = n2Shards
	reportsWithHealthyN2["n2"] = n2Rep

	n3Rep := reportsWithHealthyN2["n3"]
	n3Shards := make(map[uint32]cluster.ShardReport, len(n3Rep.Report.Shards))
	for k, v := range n3Rep.Report.Shards {
		v.Role = "deposed"
		v.DurableLSN = 25
		v.AppliedLSN = 25
		n3Shards[k] = v
	}
	n3Rep.Report.Shards = n3Shards
	reportsWithHealthyN2["n3"] = n3Rep

	cand, found = ctrl.SelectElectCandidate(tbl, sr, reportsWithHealthyN2, clk.MonoNow())
	require.True(t, found, "SelectElectCandidate Pass 1 must find healthy follower n2")
	require.Equal(t, "n2", cand.NodeID, "selectElectCandidate Pass 1 must exclude deposed n3 despite higher LSN")

	// Now test PlanElect failing over a primary that refuses promotion:
	// report primary at sr.Term-1 (and healthy follower n2 at sr.Term).
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n1",
		CandidateBootID: "b1",
		CandidateTerm:   sr.Term,
		NewInSync:       []string{"n1", "n2", "n3"},
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(sid)
	require.Equal(t, uint64(2), sr.Term)

	sendStuckReports := func(primNeedsCatchup bool, primTerm uint64) {
		_, _ = coord.Report(ctx, cluster.NodeReport{
			NodeID: "n1",
			BootID: "b1",
			Shards: map[uint32]cluster.ShardReport{
				sid: {
					ShardID:      sid,
					Epoch:        sr.Epoch,
					Term:         primTerm,
					LastTerm:     1,
					DurableLSN:   10,
					AppliedLSN:   10,
					Role:         "follower",
					Open:         false,
					NeedsCatchup: primNeedsCatchup,
				},
			},
		})
		_, _ = coord.Report(ctx, cluster.NodeReport{
			NodeID: "n2",
			BootID: "b2",
			Shards: map[uint32]cluster.ShardReport{
				sid: {
					ShardID:    sid,
					Epoch:      sr.Epoch,
					Term:       sr.Term,
					LastTerm:   1,
					DurableLSN: 10,
					AppliedLSN: 10,
					Role:       "follower",
					Open:       false,
				},
			},
		})
	}

	// Start unhealthy timer with primary stuck at sr.Term-1 (refused promotion).
	sendStuckReports(false, sr.Term-1)
	cmds := ctrl.PlanElect(ctx, tbl, coord.LatestReports(), clk.MonoNow())
	require.Empty(t, cmds, "should wait 2*leaseTTL before deposing stuck primary")

	// Advance past 2*leaseTTL (keeping heartbeats fresh so n1 is still live).
	for range 5 {
		clk.Advance(tbl.LeaseTTL() / 2)
		sendStuckReports(false, sr.Term-1)
	}
	cmds = ctrl.PlanElect(ctx, tbl, coord.LatestReports(), clk.MonoNow())
	require.Len(t, cmds, 1, "PlanElect must fail over primary stuck at sr.Term < shard.Term past 2*leaseTTL")
	require.Equal(t, "n2", cmds[0].NodeID)
}

// TestPromotionDoesNotAdvanceStoreCommittedLSNBeforeBarrierCommits verifies
// that setupPromotionReplicator never calls store.SetCommittedLSN(baseLSN)
// before RecTermBarrier commits across InSync.
func TestPromotionDoesNotAdvanceStoreCommittedLSNBeforeBarrierCommits(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_330_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "n1", 8121, clk, coord, mt, testNodeOpts{bootID: "b1", commitLevel: cluster.CommitLevelAll})
	defer n1.close()
	n2 := newTestReplicaNode(t, "n2", 8122, clk, coord, mt, testNodeOpts{bootID: "b2", commitLevel: cluster.CommitLevelAll})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range []*testReplicaNode{n2, n1} {
		grantLease(n.replica, clk, cluster.DefaultLeaseTTL)
		require.NoError(t, n.replica.ApplyTable(ctx, tbl))
	}
	grantLease(n1.replica, clk, cluster.DefaultLeaseTTL)

	// Commit run1 across both nodes.
	id1 := makeClusterRunID(8121)
	_, err = n1.eng.Create(ctx, makeClusterCreateState(id1, "pre-barrier-1"))
	require.NoError(t, err)
	waitUntil(t, 2*time.Second, "n2 applies run1", func() bool {
		return n2.eng.AppliedLSN() >= n1.eng.CommittedLSN()
	})
	baseCommitted := n2.eng.CommittedLSN()

	// Partition n1 from n2, stage an uncommitted write on n1, and copy that
	// uncommitted WAL record onto n2 with leaderCommittedLSN=baseCommitted so
	// n2.DurableLSN > n2.CommittedLSN before promotion.
	mt.Partition(n1.addr, n2.addr)
	uncommDone := make(chan error, 1)
	go func() {
		wCtx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		defer cancel()
		_, wErr := n1.eng.Create(wCtx, makeClusterCreateState(makeClusterRunID(8122), "pre-barrier-2"))
		uncommDone <- wErr
	}()
	waitUntil(t, 2*time.Second, "uncommitted write staged in n1 tail", func() bool {
		return n1.replica.Tail().MaxLSN() >= baseCommitted+1
	})
	recs, inTail := n1.replica.Tail().Range(baseCommitted+1, 1<<20)
	require.True(t, inTail && len(recs) >= 1)
	require.NoError(t, n2.eng.ApplyReplicatedWithCommit(recs[:1], baseCommitted))
	require.Equal(t, baseCommitted+1, n2.eng.DurableLSN())
	require.Equal(t, baseCommitted, n2.eng.CommittedLSN())
	n1.replica.Stop()
	require.Error(t, <-uncommDone)
	sr, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n2",
		CandidateBootID: "b2",
		CandidateTerm:   1,
		NewInSync:       []string{"n2", "n1"},
	})
	require.NoError(t, err)

	// Apply tbl2 to n2 (starts async promotion waiting on WaitLeaseBeforeOpen
	// and RecTermBarrier replication to partitioned n1).
	require.NoError(t, n2.replica.ApplyTable(ctx, tbl2))
	waitUntil(t, 2*time.Second, "n2 appends term 2 barrier locally", func() bool {
		return n2.eng.DurableLSN() >= baseCommitted+2
	})
	// CommittedLSN MUST STILL be baseCommitted (NOT baseCommitted+1)!
	require.Equal(t, baseCommitted, n2.eng.CommittedLSN(),
		"store CommittedLSN must not advance to unconfirmed baseLSN before RecTermBarrier commits")
}

// TestExpandInSyncAmbiguousErrorsPreserveCommitHold verifies that ambiguous
// Propose(CmdExpandInSync) failures (ErrNotLeader, DeadlineExceeded, and
// ErrEpochMismatch before the committed Table proves Epoch > attemptEpoch
// without peerID) never clear the expand commit hold.
func TestExpandInSyncAmbiguousErrorsPreserveCommitHold(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_340_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	for _, tc := range []struct {
		name      string
		injectErr error
	}{
		{"ErrNotLeader", cluster.ErrNotLeader},
		{"DeadlineExceeded", context.DeadlineExceeded},
		{"ErrEpochMismatch", cluster.ErrEpochMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localCoord := cluster.NewMemCoordinator(clk)
			defer func() { _ = localCoord.Close() }()
			localMT := cluster.NewMemTransport(clk)

			var (
				blockExpand atomic.Bool
				expandCalls atomic.Int32
			)
			blockExpand.Store(true)

			n1Disk := newGateNodeDisk(8131)
			n1WAL, err := wal.Open(n1Disk.walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
			require.NoError(t, err)
			n1WC := wal.NewNodeWALCoordinator(n1WAL, clk)
			n1Rec := cluster.NewDeferredReclaimer()
			n1Eng, err := engine.New(
				engine.WithClock(clk),
				engine.WithShardID(1),
				engine.WithArenaBytes(2<<20),
				engine.WithMaxRuns(512),
				engine.WithSharedWAL(n1WC),
				engine.WithReclaimHookWithLSN(n1Rec.Hook),
			)
			require.NoError(t, err)
			n1Rep, err := cluster.NewReplica(cluster.ReplicaConfig{
				ShardID:           1,
				Kind:              cluster.ShardKindRun,
				NodeID:            "n1",
				BootID:            "b1",
				SelfAddr:          "n1:9000",
				Clock:             clk,
				WALCoord:          n1WC,
				Coordinator:       localCoord,
				Transport:         localMT.Client("n1:9000"),
				Engine:            n1Eng,
				DeferredReclaimer: n1Rec,
				CommitLevel:       cluster.CommitLevelAll,
				ProposeFunc: func(pctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
					if cmd.Type == cluster.CmdExpandInSync && blockExpand.Load() {
						expandCalls.Add(1)
						return nil, tc.injectErr
					}
					return localCoord.Propose(pctx, cmd)
				},
			})
			require.NoError(t, err)
			defer func() {
				n1Rep.Stop()
				_ = n1Eng.Close()
				_ = n1WC.Close()
			}()
			localMT.Register("n1:9000", n1Rep.HandleRPC)

			n2 := newTestReplicaNode(t, "n2", 8132, clk, localCoord, localMT, testNodeOpts{bootID: "b2", commitLevel: cluster.CommitLevelAll})
			defer n2.close()

			tbl, err := localCoord.Propose(ctx, cluster.Command{
				Type: cluster.CmdInit,
				Nodes: []cluster.NodeRow{
					{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
					{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
					{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
				},
				RF:           2,
				NumRunShards: 1,
			})
			require.NoError(t, err)
			// Ensure shard 1 is placed on n1 (primary) and n2 (follower), leaving
			// n3 outside shard 1 so CmdAddReplica(n3) can perform an unrelated
			// Epoch bump while n2 is in shard.Expanding.
			sr0, _ := tbl.Shard(1)
			if sr0.Primary != "n1" || !slices.Contains(sr0.Replicas, "n2") {
				if !slices.Contains(sr0.Replicas, "n2") {
					tbl, err = localCoord.Propose(ctx, cluster.Command{
						Type:          cluster.CmdAddReplica,
						ShardID:       1,
						ExpectedEpoch: sr0.Epoch,
						NodeID:        "n2",
					})
					require.NoError(t, err)
					sr0, _ = tbl.Shard(1)
				}
				if slices.Contains(sr0.Replicas, "n3") {
					if slices.Contains(sr0.InSync, "n3") {
						tbl, err = localCoord.Propose(ctx, cluster.Command{
							Type:          cluster.CmdShrinkInSync,
							ShardID:       1,
							ExpectedEpoch: sr0.Epoch,
							ExpectedTerm:  sr0.Term,
							NodeID:        "n3",
							Force:         true,
						})
						require.NoError(t, err)
						sr0, _ = tbl.Shard(1)
					}
					tbl, err = localCoord.Propose(ctx, cluster.Command{
						Type:          cluster.CmdRemoveReplica,
						ShardID:       1,
						ExpectedEpoch: sr0.Epoch,
						NodeID:        "n3",
					})
					require.NoError(t, err)
					sr0, _ = tbl.Shard(1)
				}
				if !slices.Contains(sr0.InSync, "n2") {
					tbl, err = localCoord.Propose(ctx, cluster.Command{
						Type:                 cluster.CmdElectPrimary,
						ShardID:              1,
						ExpectedEpoch:        sr0.Epoch,
						ExpectedTerm:         sr0.Term,
						NodeID:               "n1",
						CandidateBootID:      "b1",
						CandidateTerm:        sr0.Term,
						AuthoritativeRestart: true,
						NewInSync:            []string{"n1"},
						Force:                true,
						AllowDataLoss:        true,
					})
					require.NoError(t, err)
				}
			}
			grantLease(n2.replica, clk, 30*time.Second)
			require.NoError(t, n2.replica.ApplyTable(ctx, tbl))
			grantLease(n1Rep, clk, 30*time.Second)
			require.NoError(t, n1Rep.ApplyTable(ctx, tbl))
			grantLease(n1Rep, clk, 30*time.Second)

			// Ensure n2 is out of InSync so we can register it as expanding.
			sr, _ := localCoord.Table().Shard(1)
			if slices.Contains(sr.InSync, "n2") {
				tbl, err = localCoord.Propose(ctx, cluster.Command{
					Type:           cluster.CmdShrinkInSync,
					ShardID:        1,
					ExpectedEpoch:  sr.Epoch,
					ExpectedTerm:   sr.Term,
					ProposerNodeID: "n1",
					ProposerBootID: "b1",
					NodeID:         "n2",
				})
				require.NoError(t, err)
				require.NoError(t, n1Rep.ApplyTable(ctx, tbl))
			}

			// Register n2 as expanding at current LSN -> Step 1 (CmdBeginExpand)
			// adds n2 to shard.Expanding, then Step 2 (CmdExpandInSync) fails
			// ambiguously with tc.injectErr.
			_, curLSN, _, _ := n1Eng.WALState()
			require.True(t, n1Rep.Replicator().RegisterExpanding("n2", "b2", curLSN+1))
			waitUntil(t, 2*time.Second, "CmdBeginExpand committed and CmdExpandInSync failed ambiguously", func() bool {
				clk.Advance(20 * time.Millisecond)
				curSR, _ := localCoord.Table().Shard(1)
				return slices.Contains(curSR.Expanding, "n2") && expandCalls.Load() >= 1
			})

			// (a) While CmdExpandInSync outcome is uncertain and n2 is partitioned,
			// a new write on n1 MUST remain held (not commit without n2), AND
			// an unrelated Epoch bump (CmdAddReplica of n3) MUST keep n2 in
			// shard.Expanding and preserve the commit hold!
			localMT.Partition("n1:9000", n2.addr)
			assertWriteHeld := func(keySuffix string) {
				writeDone := make(chan error, 1)
				go func() {
					wCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
					defer cancel()
					_, wErr := n1Eng.Create(wCtx, makeClusterCreateState(makeClusterRunID(uint64(8139+expandCalls.Load())), keySuffix))
					writeDone <- wErr
				}()
				require.Error(t, <-writeDone, "write %s must stay held on ambiguous %s instead of committing without expanding peer", keySuffix, tc.name)
			}
			assertWriteHeld("hold-before-epoch-bump-" + tc.name)

			srBeforeBump, _ := localCoord.Table().Shard(1)
			require.Contains(t, srBeforeBump.Expanding, "n2")
			require.NotContains(t, srBeforeBump.InSync, "n2")
			tblBumped, err := localCoord.Propose(ctx, cluster.Command{
				Type:          cluster.CmdAddReplica,
				ShardID:       1,
				ExpectedEpoch: srBeforeBump.Epoch,
				NodeID:        "n3",
			})
			require.NoError(t, err)
			srAfterBump, _ := tblBumped.Shard(1)
			require.Greater(t, srAfterBump.Epoch, srBeforeBump.Epoch, "unrelated CmdAddReplica must bump shard Epoch")
			require.Contains(t, srAfterBump.Expanding, "n2", "unrelated Epoch bump must keep n2 in shard.Expanding")
			require.NotContains(t, srAfterBump.InSync, "n2")
			require.NoError(t, n1Rep.ApplyTable(ctx, tblBumped))
			assertWriteHeld("hold-after-epoch-bump-" + tc.name)

			// (b) CmdAbortExpand removes n2 from shard.Expanding WITHOUT adding n2
			// to InSync, and releases the commit hold cleanly even while n2 is
			// still partitioned!
			tblAborted, err := localCoord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdAbortExpand,
				ShardID:        1,
				ExpectedEpoch:  srAfterBump.Epoch,
				ExpectedTerm:   srAfterBump.Term,
				ProposerNodeID: "n1",
				ProposerBootID: "b1",
				NodeID:         "n2",
			})
			require.NoError(t, err)
			srAborted, _ := tblAborted.Shard(1)
			require.NotContains(t, srAborted.Expanding, "n2", "CmdAbortExpand must remove n2 from shard.Expanding")
			require.NotContains(t, srAborted.InSync, "n2", "CmdAbortExpand must not add n2 to InSync")
			require.NoError(t, n1Rep.ApplyTable(ctx, tblAborted))

			waitUntil(t, 2*time.Second, "commit hold releases after CmdAbortExpand while n2 remains partitioned", func() bool {
				clk.Advance(20 * time.Millisecond)
				return n1Rep.Replicator().CommittedLSN() >= n1Eng.DurableLSN()
			})
			wCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			_, err = n1Eng.Create(wCtx, makeClusterCreateState(makeClusterRunID(8199), "post-abort-"+tc.name))
			require.NoError(t, err, "new write on n1 must commit cleanly after CmdAbortExpand")
		})
	}
	_ = mt
}

// TestCatchupDoneRejectsWithoutActiveReplicatorAndWatchdogBoundsWaitCommitted
// verifies HandleCatchupDone returns OK:false when no active replicator exists
// and HandleCatchupStart bounds WaitCommitted with a watchdog timeout.
func TestCatchupDoneRejectsWithoutActiveReplicatorAndWatchdogBoundsWaitCommitted(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_350_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "n1", 8141, clk, coord, mt, testNodeOpts{
		bootID:      "b1",
		commitLevel: cluster.CommitLevelAll,
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "n2", 8142, clk, coord, mt, testNodeOpts{
		bootID:      "b2",
		commitLevel: cluster.CommitLevelAll,
	})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	for _, n := range []*testReplicaNode{n2, n1} {
		grantLease(n.replica, clk, 30*time.Second)
		require.NoError(t, n.replica.ApplyTable(ctx, tbl))
	}
	grantLease(n1.replica, clk, 30*time.Second)

	// Partition n2 and stage an uncommitted write on n1, then call
	// HandleCatchupStart with an unbounded context.Background(). The watchdog
	// must fail it with ErrCatchupStalled rather than hanging forever.
	mt.Partition(n1.addr, n2.addr)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := n1.eng.Create(ctx, makeClusterCreateState(makeClusterRunID(8145), "watchdog-stalled"))
		writeDone <- wErr
	}()
	waitUntil(t, 2*time.Second, "uncommitted write reaches tail", func() bool {
		return n1.replica.Tail().MaxLSN() > n1.eng.CommittedLSN()
	})

	startDone := make(chan cluster.CatchupStartRespMsg, 1)
	go func() {
		startDone <- n1.replica.HandleCatchupStart(context.Background(), cluster.CatchupStartReqMsg{
			ShardID:           1,
			SessionID:         77,
			FollowerID:        "n3",
			FollowerAddr:      "n3:9000",
			NeedsFullSnapshot: true,
		})
	}()
	var startResp cluster.CatchupStartRespMsg
	waitUntil(t, 3*time.Second, "HandleCatchupStart hits WaitCommitted watchdog", func() bool {
		clk.Advance(500 * time.Millisecond)
		select {
		case startResp = <-startDone:
			return true
		default:
			return false
		}
	})
	require.False(t, startResp.OK)
	require.Contains(t, startResp.ErrMsg, cluster.ErrCatchupStalled.Error())

	// Heal so in-flight write completes cleanly.
	mt.Heal(n1.addr, n2.addr)
	grantLease(n1.replica, clk, 30*time.Second)
	var writeErr error
	waitUntil(t, 3*time.Second, "in-flight write finishes", func() bool {
		clk.Advance(25 * time.Millisecond)
		select {
		case writeErr = <-writeDone:
			return true
		default:
			return false
		}
	})
	_ = writeErr

	// Start a catchup session, then demote n1 (stopping its replicator) and
	// verify HandleCatchupDone returns OK: false.
	resp2 := n1.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
		ShardID:           1,
		SessionID:         88,
		FollowerID:        "n2",
		FollowerAddr:      n2.addr,
		NeedsFullSnapshot: true,
	})
	require.True(t, resp2.OK)
	sr, _ := coord.Table().Shard(1)
	tblDemote, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n2",
		CandidateBootID: "b2",
		CandidateTerm:   sr.Term,
		NewInSync:       []string{"n2"},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	require.NoError(t, n1.replica.ApplyTable(ctx, tblDemote))
	doneResp := n1.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        1,
		SessionID:      88,
		FollowerID:     "n2",
		FollowerBootID: "b2",
		AppliedLSN:     resp2.SnapLSN,
	})
	require.False(t, doneResp.OK, "HandleCatchupDone must return OK:false when replica has no active replicator")
}

// TestForceElectRestrictsToSafeSetUnlessAllowDataLoss verifies that ForceElect
// restricts candidates to InSync ∪ PreBarrierInSync unless AllowDataLoss is
// explicitly set.
func TestForceElectRestrictsToSafeSetUnlessAllowDataLoss(t *testing.T) {
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)

	// Confirm Term 1 barrier so PreBarrierInSync is cleared, then shrink n3 out of InSync.
	tbl, err = tbl.Apply(cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(sid)
	var outPeer string
	for _, nid := range sr.InSync {
		if nid != sr.Primary {
			outPeer = nid
			break
		}
	}
	tbl, err = tbl.Apply(cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		NodeID:         outPeer,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(sid)
	require.NotContains(t, sr.InSync, outPeer)
	require.Empty(t, sr.PreBarrierInSync)

	// ForceElect of out-of-sync peer with AllowDataLoss=false MUST FAIL.
	_, err = tbl.Apply(cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          outPeer,
		CandidateBootID: tbl.Nodes[outPeer].BootID,
		NewInSync:       []string{outPeer},
		Force:           true,
		AllowDataLoss:   false,
	})
	require.ErrorIs(t, err, cluster.ErrInvalidCommand)

	// ForceElect of an InSync peer with AllowDataLoss=false MUST SUCCEED and
	// preserve the previous InSync in PreBarrierInSync.
	var inSyncPeer string
	for _, nid := range sr.InSync {
		if nid != sr.Primary {
			inSyncPeer = nid
			break
		}
	}
	tblSafe, err := tbl.Apply(cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          inSyncPeer,
		CandidateBootID: tbl.Nodes[inSyncPeer].BootID,
		NewInSync:       []string{inSyncPeer},
		Force:           true,
		AllowDataLoss:   false,
	})
	require.NoError(t, err)
	srSafe, _ := tblSafe.Shard(sid)
	require.Equal(t, inSyncPeer, srSafe.Primary)
	require.Contains(t, srSafe.PreBarrierInSync, sr.Primary)

	// ForceElect of a PreBarrierInSync member (sr.Primary) with AllowDataLoss=false MUST SUCCEED.
	tblPre, err := tblSafe.Apply(cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   srSafe.Epoch,
		ExpectedTerm:    srSafe.Term,
		NodeID:          sr.Primary,
		CandidateBootID: tblSafe.Nodes[sr.Primary].BootID,
		NewInSync:       []string{sr.Primary},
		Force:           true,
		AllowDataLoss:   false,
	})
	require.NoError(t, err)
	require.Equal(t, sr.Primary, tblPre.Shards[sid].Primary)

	// ForceElect of out-of-sync peer with AllowDataLoss=true MUST SUCCEED.
	tblLoss, err := tbl.Apply(cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          outPeer,
		CandidateBootID: tbl.Nodes[outPeer].BootID,
		NewInSync:       []string{outPeer},
		Force:           true,
		AllowDataLoss:   true,
	})
	require.NoError(t, err)
	require.Equal(t, outPeer, tblLoss.Shards[sid].Primary)
}

// TestRejectCommitLevelPrimaryAndTwo verifies that NewReplica and NewNode
// unconditionally reject CommitLevelPrimary and CommitLevelTwo.
func TestRejectCommitLevelPrimaryAndTwo(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_762_360_000, 0))
	wFS := sim.NewSimFS(sim.NewRand(8151))
	w, err := wal.Open(wFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	wc := wal.NewNodeWALCoordinator(w, clk)
	eng, err := engine.New(engine.WithClock(clk), engine.WithShardID(1), engine.WithSharedWAL(wc))
	require.NoError(t, err)
	defer func() { _ = eng.Close() }()

	for _, lvl := range []cluster.CommitLevel{cluster.CommitLevelPrimary, cluster.CommitLevelTwo} {
		_, err = cluster.NewReplica(cluster.ReplicaConfig{
			ShardID:     1,
			NodeID:      "n1",
			Engine:      eng,
			Clock:       clk,
			CommitLevel: lvl,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)

		_, err = cluster.NewNode(cluster.NodeConfig{
			NodeID:      "n1",
			Addr:        "n1:9000",
			BootID:      "b1",
			WALFS:       sim.NewSimFS(sim.NewRand(8152)),
			Clock:       clk,
			Coordinator: cluster.NewMemCoordinator(clk),
			Transport:   cluster.NewMemTransport(clk).Client("n1:9000"),
			CommitLevel: lvl,
		})
		require.ErrorIs(t, err, cluster.ErrInvalidCommand)
	}
}

// TestFlushPeersWaitsForPrimaryLocalDurableLSN verifies that FlushPeers never
// returns before the primary's own localDurableLSN >= target even if every
// in-sync follower has already acked target.
func TestFlushPeersWaitsForPrimaryLocalDurableLSN(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_370_000, 0))
	mt := cluster.NewMemTransport(clk)

	// Follower acks immediately at DurableLSN == last record LSN.
	mt.Register("n2:9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		b, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		dur := uint64(0)
		if len(b.Records) > 0 {
			dur = b.Records[len(b.Records)-1].LSN
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:    b.ShardID,
			Epoch:      b.Epoch,
			Term:       b.Term,
			OK:         true,
			LastTerm:   b.Term,
			DurableLSN: dur,
			AppliedLSN: dur,
		}), nil
	})

	tail := cluster.NewTail(0, 0)
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		CommitLevel: cluster.CommitLevelAll,
		ResolveAddr: func(id string) string { return id + ":9000" },
	})
	defer rep.Stop()

	// Stage record LSN 1 via OnMutationWithLocalSync with waitLocal blocked so
	// follower n2 acks LSN 1 while primary localDurableLSN is still 0.
	releaseLocal := make(chan struct{})
	mutDone := make(chan error, 1)
	go func() {
		mutDone <- rep.OnMutationWithLocalSync(ctx, wal.Record{
			Type:    wal.RecUpdateMeta,
			ShardID: 1,
			Term:    1,
			LSN:     1,
			Payload: []byte("x"),
		}, func() error {
			<-releaseLocal
			return nil
		})
	}()

	waitUntil(t, 2*time.Second, "follower n2 acks LSN 1 while primary local sync is still blocked", func() bool {
		return rep.PeerAckedLSN("n2") >= 1
	})

	// FlushPeers with a short timeout MUST NOT return nil while localDurableLSN < 1!
	shortCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	_, flushErr := rep.FlushPeers(shortCtx)
	cancel()
	require.ErrorIs(t, flushErr, context.DeadlineExceeded, "FlushPeers must wait for primary localDurableLSN >= target")

	// Unblock primary local sync -> both mutation and FlushPeers succeed!
	close(releaseLocal)
	require.NoError(t, <-mutDone)
	lsn, err := rep.FlushPeers(ctx)
	require.NoError(t, err)
	require.Equal(t, uint64(1), lsn)
}

// TestRecoverFromDepositionSerializedAgainstPromotion deposes n1 out of the
// in-sync set, so RecoverFromDeposition starts a full catchup from n2.  the
// catchup start RPC is blocked while the table elects n1 again.  the promotion
// must wait for the catchup to leave the task slot before it fences the store
// or appends the term barrier, and then opens n1 at term 3.
func TestRecoverFromDepositionSerializedAgainstPromotion(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_762_380_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "n1", 8161, clk, coord, mt, testNodeOpts{bootID: "b1", commitLevel: cluster.CommitLevelAll})
	defer n1.close()
	n2 := newTestReplicaNode(t, "n2", 8162, clk, coord, mt, testNodeOpts{bootID: "b2", commitLevel: cluster.CommitLevelAll})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, _ := tbl.Shard(1)
	require.Equal(t, "n1", sr.Primary)
	for _, n := range []*testReplicaNode{n2, n1} {
		grantLease(n.replica, clk, 30*time.Second)
		require.NoError(t, n.replica.ApplyTable(ctx, tbl))
	}
	grantLease(n1.replica, clk, 30*time.Second)

	// depose n1 by electing n2 at term 2 with n1 out of the in-sync set.
	sr, _ = coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         1,
		ExpectedEpoch:   sr.Epoch,
		ExpectedTerm:    sr.Term,
		NodeID:          "n2",
		CandidateBootID: "b2",
		CandidateTerm:   sr.Term,
		NewInSync:       []string{"n2"},
	})
	require.NoError(t, err)
	require.NoError(t, n1.replica.ApplyTable(ctx, tbl2))
	require.Equal(t, cluster.ModeFollower, n1.replica.Mode())
	durableBefore := n1.eng.DurableLSN()

	// block the catchup start RPC from n1 to n2 until the test releases it.
	startEntered := make(chan struct{})
	releaseStart := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseStart) })
	}
	defer release()
	mt.SetDropHook(func(from, to string, msgID uint8, _ []byte, _ bool) error {
		if from != n1.addr || to != n2.addr || msgID != cluster.MsgCatchupStartReq {
			return nil
		}
		enterOnce.Do(func() { close(startEntered) })
		<-releaseStart
		return cluster.ErrPeerUnavailable
	})

	depErrCh := make(chan error, 1)
	go func() {
		depErrCh <- n1.replica.RecoverFromDeposition(ctx, n2.addr, sim.NewSimFS(sim.NewRand(8163)))
	}()
	select {
	case <-startEntered:
	case err := <-depErrCh:
		t.Fatalf("RecoverFromDeposition returned %v before it started a catchup", err)
	case <-time.After(20 * time.Second):
		t.Fatal("RecoverFromDeposition did not start a catchup for a replica outside the in-sync set")
	}

	// n2 has not confirmed its barrier, so n1 is still in PreBarrierInSync and
	// the table can elect it again at term 3.
	sr2, _ := coord.Table().Shard(1)
	require.Equal(t, []string{"n1", "n2"}, sr2.PreBarrierInSync)
	tbl3, err := coord.Propose(ctx, cluster.Command{
		Type:                 cluster.CmdElectPrimary,
		ShardID:              1,
		ExpectedEpoch:        sr2.Epoch,
		ExpectedTerm:         sr2.Term,
		NodeID:               "n1",
		CandidateBootID:      "b1",
		CandidateTerm:        1,
		NewInSync:            []string{"n1"},
		AuthoritativeRestart: true,
	})
	require.NoError(t, err)
	applyErrCh := make(chan error, 1)
	go func() { applyErrCh <- n1.replica.ApplyTable(ctx, tbl3) }()

	// the catchup owns the task slot.  the promotion table waits in the slot,
	// and nothing has fenced the store or written to the WAL.
	waitGoroutineParked(t, "select", "awaitLoopReply[")
	require.Equal(t, cluster.ModeFollower, n1.replica.Mode())
	require.False(t, n1.replica.IsOpen())
	require.False(t, n1.eng.IsFenced())
	require.Equal(t, durableBefore, n1.eng.DurableLSN())
	select {
	case err := <-depErrCh:
		t.Fatalf("RecoverFromDeposition returned %v while its catchup start RPC was blocked", err)
	default:
	}

	release()
	select {
	case depErr := <-depErrCh:
		require.ErrorIs(t, depErr, cluster.ErrPeerUnavailable)
	case <-time.After(20 * time.Second):
		t.Fatal("RecoverFromDeposition did not return after its catchup start RPC failed")
	}

	waitUntilSim(t, clk, 30*time.Second, "n1 promotes to ModePrimary at term 3 after the catchup ends", func() bool {
		clk.Advance(100 * time.Millisecond)
		grantLease(n1.replica, clk, 30*time.Second)
		return n1.replica.Mode() == cluster.ModePrimary && n1.replica.CurrentTerm() == 3 && n1.replica.IsOpen()
	})
	require.NoError(t, <-applyErrCh)
	walTerm, walDurable, _, _ := n1.eng.WALState()
	require.Equal(t, uint64(3), walTerm)
	require.Equal(t, durableBefore+1, walDurable, "the only new WAL record is the term-3 barrier")
}

// TestDuplicateCreateOver300KiBReturnsErrIdentifierExistsOverTCP verifies over
// real tcp.Transport (which enforces MaxSmallFrameBytes=256 KiB on control
// frames) that a small duplicate Create against an existing >300 KiB run
// returns state.ErrIdentifierExists with the original RunID and never fails
// with tcp.ErrFrameTooLarge.
func TestDuplicateCreateOver300KiBReturnsErrIdentifierExistsOverTCP(t *testing.T) {
	ctx := context.Background()
	tc := newTCPTestCluster(t, 1, 1)

	id1 := makeNowRunID(uint64(time.Now().UnixMilli()), 91)
	cs1 := makeClusterCreateState(id1, "large-run-dup-key")
	// Attach a >300 KiB event payload so the run exceeds MaxSmallFrameBytes.
	largeVal := bytes.Repeat([]byte("a"), 320<<10)
	evJSON, err := json.Marshal(map[string]string{"blob": string(largeVal)})
	require.NoError(t, err)
	cs1.Events = []json.RawMessage{evJSON}

	st1, err := tc.client.Create(ctx, cs1)
	require.NoError(t, err)
	require.Equal(t, id1.RunID, st1.Metadata.ID.RunID)

	// Now issue a small (<1 KiB) duplicate Create with the same idempotency key
	// (so Client routes it over the small control lane Call!).
	id2 := makeNowRunID(uint64(time.Now().UnixMilli())+1, 92)
	csDup := makeClusterCreateState(id2, "large-run-dup-key")
	stDup, dupErr := tc.client.Create(ctx, csDup)
	require.ErrorIs(t, dupErr, state.ErrIdentifierExists)
	require.False(t, errors.Is(dupErr, tcp.ErrFrameTooLarge), "duplicate Create must not overflow MaxSmallFrameBytes")
	require.Equal(t, id1.RunID, stDup.Metadata.ID.RunID)
	require.Empty(t, stDup.Events, "duplicate Create response should omit bulk Events")
	require.Empty(t, stDup.Steps, "duplicate Create response should omit bulk Steps")
}

// TestTruncateRefusesBelowLeaderCommittedLSN verifies that Replicator refuses
// to schedule in-band truncation below r.CommittedLSN() (falling back to
// NeedCatchup), and Follower refuses TruncateToLSN < LeaderCommittedLSN.
func TestTruncateRefusesBelowLeaderCommittedLSN(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_762_390_000, 0))
	mt := cluster.NewMemTransport(clk)

	var needCatchup atomic.Int32
	tail := cluster.NewTail(0, 0)
	tail.Append(wal.Record{Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 1, PrefixHash: 0x111, Payload: []byte("a")})
	tail.Append(wal.Record{Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 2, PrefixHash: 0x222, Payload: []byte("b")})
	tail.Append(wal.Record{Type: wal.RecUpdateMeta, ShardID: 1, Term: 1, LSN: 3, PrefixHash: 0x333, Payload: []byte("c")})

	// Follower responds NeedTruncate with only anchor LSN 1 (below leader's CommittedLSN 2!).
	mt.Register("n2:9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		b, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		require.Zero(t, b.TruncateToLSN, "leader must never instruct follower to truncate below leader CommittedLSN")
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:      b.ShardID,
			Epoch:        b.Epoch,
			Term:         b.Term,
			OK:           false,
			NeedTruncate: true,
			LastTerm:     1,
			DurableLSN:   3,
			Anchors:      []cluster.LogAnchor{{LSN: 1, Term: 1, PrefixHash: 0x111}},
		}), nil
	})

	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "n1",
		Epoch:       1,
		Term:        1,
		BaseLSN:     2, // leader CommittedLSN == 2
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		CommitLevel: cluster.CommitLevelAll,
		ResolveAddr: func(id string) string { return id + ":9000" },
		OnPeerNeedCatchup: func(_ string, ack cluster.ReplAckMsg) {
			if ack.NeedCatchup {
				needCatchup.Add(1)
			}
		},
	})
	defer rep.Stop()
	rep.SetHeadLSN(3)

	waitUntil(t, 2*time.Second, "replicator falls back to NeedCatchup instead of truncating below CommittedLSN", func() bool {
		clk.Advance(20 * time.Millisecond)
		return needCatchup.Load() > 0
	})

	// Follower-side defense-in-depth: refuse TruncateToLSN < LeaderCommittedLSN.
	f := cluster.NewFollower(1, nil, clk)
	f.UpdateMembership(1, 2)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID:            1,
		Epoch:              1,
		Term:               2,
		LeaderCommittedLSN: 5,
		TruncateToLSN:      3,
		TruncateToTerm:     1,
		TruncateToHash:     0x333,
	})
	require.False(t, ack.OK)
	require.True(t, ack.NeedCatchup)
}

// TestSurvivedMutationGuards explicitly kills surviving protocol mutations:
//  1. Follower rejects MsgReplBatch from a lower term (batch.Term < f.term).
//  2. Replicator ignores a wrong-term MsgReplAck (never credits progress).
//  3. Table.Apply(CmdShrinkInSync) rejects a stale ExpectedEpoch.
func TestSurvivedMutationGuards(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_762_400_000, 0))

	// 1a. Follower rejects lower-term MsgReplBatch (batch.Term < f.term).
	f := cluster.NewFollower(1, nil, clk)
	f.UpdateMembership(1, 5)
	ack := f.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   1,
		Term:    4,
		Records: []wal.Record{{Type: wal.RecUpdateMeta, ShardID: 1, Term: 4, LSN: 1, Payload: []byte("stale")}},
	})
	require.False(t, ack.OK)
	require.Equal(t, cluster.ErrTermStale.Error(), ack.ErrMsg)
	_, dur, _, _ := f.State()
	require.Zero(t, dur)

	// 1b. Follower rejects MsgReplBatch when f.term < batch.Term < f.lastTerm
	// (e.g. follower's WAL already durably holds term 6 while membership term
	// is still 2, and a stale term-4 batch arrives).
	walFS := sim.NewSimFS(sim.NewRand(8191))
	w, err := wal.Open(walFS, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	wc := wal.NewNodeWALCoordinator(w, clk)
	defer func() { _ = wc.Close() }()
	idem, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc,
	})
	require.NoError(t, err)
	defer func() { _ = idem.Close() }()
	idem.Unfence(6)
	_, err = idem.AppendTermBarrier(6)
	require.NoError(t, err)
	require.NoError(t, idem.FlushWAL())
	_, _, _, _ = idem.Fence()

	f2 := cluster.NewFollower(1, idem, clk)
	f2.UpdateMembership(1, 2) // f.term = 2, while store WAL has lastTerm = 6
	ack2 := f2.HandleBatch(cluster.ReplBatchMsg{
		ShardID: 1,
		Epoch:   1,
		Term:    4, // f.term (2) < batch.Term (4) < f.lastTerm (6)
		Records: []wal.Record{{Type: wal.RecTermBarrier, ShardID: 1, Term: 4, LSN: 2}},
	})
	require.False(t, ack2.OK, "batch with f.term < batch.Term < f.lastTerm must be rejected")
	require.Equal(t, cluster.ErrTermStale.Error(), ack2.ErrMsg)
	require.Equal(t, uint64(6), ack2.LastTerm)
	_, dur2, _, _ := f2.State()
	require.Equal(t, uint64(1), dur2, "rejected stale batch must not advance durableLSN")

	// 2. Replicator ignores wrong-term MsgReplAck.
	mt := cluster.NewMemTransport(clk)
	var acksSent atomic.Int32
	mt.Register("n2:9000", func(_ context.Context, _ uint8, payload []byte) (uint8, []byte, error) {
		b, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		acksSent.Add(1)
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:    b.ShardID,
			Epoch:      b.Epoch,
			Term:       b.Term - 1, // wrong term!
			OK:         true,
			LastTerm:   b.Term - 1,
			DurableLSN: 1,
			AppliedLSN: 1,
		}), nil
	})
	tail := cluster.NewTail(0, 0)
	tail.Append(wal.Record{Type: wal.RecUpdateMeta, ShardID: 1, Term: 2, LSN: 1, Payload: []byte("v")})
	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:     1,
		NodeID:      "n1",
		Epoch:       1,
		Term:        2,
		Replicas:    []string{"n1", "n2"},
		InSync:      []string{"n1", "n2"},
		Clock:       clk,
		Transport:   mt.Client("n1:9000"),
		Tail:        tail,
		CommitLevel: cluster.CommitLevelAll,
		ResolveAddr: func(id string) string { return id + ":9000" },
	})
	defer rep.Stop()
	rep.SetHeadLSN(1)
	waitUntil(t, 2*time.Second, "wrong-term ack received", func() bool {
		clk.Advance(10 * time.Millisecond)
		return acksSent.Load() >= 2
	})
	require.Zero(t, rep.PeerAckedLSN("n2"), "wrong-term ReplAck must not credit peer progress")
	require.Zero(t, rep.CommittedLSN(), "wrong-term ReplAck must not advance CommittedLSN")

	// 3. Table.Apply(CmdShrinkInSync) rejects stale ExpectedEpoch.
	tbl, err := cluster.NewTable().Apply(cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sid := tbl.RunShardIDs[0]
	sr, _ := tbl.Shard(sid)
	tbl, err = tbl.Apply(cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		NodeID:         sr.Primary,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		Term:           sr.Term,
	})
	require.NoError(t, err)
	sr2, _ := tbl.Shard(sid)
	require.Greater(t, sr2.Epoch, sr.Epoch)
	var follower string
	for _, nid := range sr2.InSync {
		if nid != sr2.Primary {
			follower = nid
			break
		}
	}
	_, err = tbl.Apply(cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch, // stale epoch!
		ExpectedTerm:   sr2.Term,
		ProposerNodeID: sr2.Primary,
		ProposerBootID: sr2.PrimaryBootID,
		NodeID:         follower,
	})
	require.ErrorIs(t, err, cluster.ErrEpochMismatch)
}

var _ sys.Clock = (*sim.SimClock)(nil)

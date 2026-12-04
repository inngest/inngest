package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func TestCatchupThreePhaseConcurrentWritesAndParity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	// Start with RF=2 on node-1 and node-2; we will add node-3 as a fresh RF+1
	// replica that executes 3-phase catchup while node-1 serves concurrent writes.
	n1 := newTestReplicaNode(t, "node-1", 9001, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9002, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n2.close()
	n3 := newTestReplicaNode(t, "node-3", 9003, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n3.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
			{ID: "node-3", Addr: n3.addr, AZ: "az-c", BootID: "b3"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	// Ensure node-1 is primary; if placement chose another, map accordingly.
	row, _ := tbl.Shard(1)
	byID := map[string]*testReplicaNode{
		"node-1": n1,
		"node-2": n2,
		"node-3": n3,
	}
	primary := byID[row.Primary]
	var existingFollower, freshFollower *testReplicaNode
	for _, n := range []*testReplicaNode{n1, n2, n3} {
		if n.id == row.Primary {
			continue
		}
		if slices.Contains(row.Replicas, n.id) {
			existingFollower = n
		} else {
			freshFollower = n
		}
	}

	if err := existingFollower.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("existingFollower ApplyTable: %v", err)
	}
	if err := primary.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("primary ApplyTable: %v", err)
	}
	grantLease(primary.replica, clk, 30*time.Second)

	// Populate initial runs (some flushed to cold, some hot, plus aux claim & deleted tombstone).
	const initialRuns = 20
	initialIDs := make([]statev2.ID, 0, initialRuns)
	for i := uint64(1); i <= initialRuns; i++ {
		id := makeClusterRunID(1000 + i)
		if _, err := extCreate(ctx, primary.eng, makeClusterCreateState(id, fmt.Sprintf("init-%d", i))); err != nil {
			t.Fatalf("Create init-%d: %v", i, err)
		}
		if _, err := extSvc(primary.eng).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"init":%d}`, i))); err != nil {
			t.Fatalf("SaveStep init-%d: %v", i, err)
		}
		initialIDs = append(initialIDs, id)
	}
	// Claim finalization on run 1 and delete run 2 to exercise aux spill + cold tombstones.
	if claim, err := extClaim(ctx, primary.eng, statev2.Metadata{ID: initialIDs[0]}); err != nil || !claim.Claimed() {
		t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
	}
	if err := extSvc(primary.eng).Delete(ctx, initialIDs[1]); err != nil {
		t.Fatalf("Delete init[1]: %v", err)
	}
	// Flush first 10 runs to cold blocks ahead of catchup.
	for i := 0; i < 10; i++ {
		if i == 1 {
			continue
		}
		if err := primary.eng.FlushRun(initialIDs[i].RunID); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}

	// Add freshFollower as temporary RF+1 replica.
	curRow, _ := coord.Table().Shard(1)
	tblRF3, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       1,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        freshFollower.id,
	})
	if err != nil {
		t.Fatalf("CmdAddReplica: %v", err)
	}
	if err := primary.replica.ApplyTable(ctx, tblRF3); err != nil {
		t.Fatalf("primary ApplyTable tblRF3: %v", err)
	}
	if err := freshFollower.replica.ApplyTable(ctx, tblRF3); err != nil {
		t.Fatalf("freshFollower ApplyTable tblRF3: %v", err)
	}

	// Launch concurrent writes on primary while freshFollower executes 3-phase catchup!
	const concurrentRuns = 30
	concurrentIDs := make([]statev2.ID, concurrentRuns)
	var writeWG sync.WaitGroup
	var writeErr atomic.Value
	stopWrites := make(chan struct{})
	writeWG.Add(1)
	go func() {
		defer writeWG.Done()
		for i := range concurrentRuns {
			id := makeClusterRunID(2000 + uint64(i))
			concurrentIDs[i] = id
			if _, err := extCreate(ctx, primary.eng, makeClusterCreateState(id, fmt.Sprintf("live-%d", i))); err != nil {
				writeErr.Store(err)
				return
			}
			if _, err := extSvc(primary.eng).SaveStep(ctx, id, "live-step", []byte(fmt.Sprintf(`{"live":%d}`, i))); err != nil {
				writeErr.Store(err)
				return
			}
			// Mutate an existing cold run concurrently during catchup.
			if i == 5 {
				if _, err := extSvc(primary.eng).SaveStep(ctx, initialIDs[0], "s2-concurrent", []byte(`"updated-during-catchup"`)); err != nil {
					writeErr.Store(err)
					return
				}
			}
			// Delete one concurrent run during catchup.
			if i == 10 {
				if err := extSvc(primary.eng).Delete(ctx, concurrentIDs[3]); err != nil {
					writeErr.Store(err)
					return
				}
			}
			select {
			case <-stopWrites:
			default:
			}
		}
	}()

	catchupFS := sim.NewSimFS(sim.NewRand(9999))
	if err := freshFollower.replica.RunCatchup(ctx, primary.addr, catchupFS); err != nil {
		close(stopWrites)
		writeWG.Wait()
		t.Fatalf("RunCatchup: %v", err)
	}
	close(stopWrites)
	writeWG.Wait()
	if v := writeErr.Load(); v != nil {
		t.Fatalf("concurrent primary write failed: %v", v)
	}

	// Catchup must unpin all primary sessions and leave isolated catchupFS empty!
	if active := primary.replica.ActiveCatchupSessions(); active != 0 {
		t.Fatalf("primary ActiveCatchupSessions = %d, want 0", active)
	}
	if files, err := catchupFS.List(); err != nil || len(files) != 0 {
		t.Fatalf("catchupFS not cleaned up: files=%v err=%v", files, err)
	}

	// Primary's expanding handshake must automatically propose CmdExpandInSync!
	waitUntil(t, 3*time.Second, "freshFollower expanded into InSync", func() bool {
		r, _ := coord.Table().Shard(1)
		return slices.Contains(r.InSync, freshFollower.id)
	})

	// Wait for any trailing post-catchup writes to replicate cleanly to freshFollower.
	_, pLSN, _, pHash := primary.eng.WALState()
	waitUntil(t, 3*time.Second, "freshFollower WAL parity with primary", func() bool {
		_, fLSN, _, _ := freshFollower.eng.WALState()
		return fLSN >= pLSN
	})
	_, fLSN, _, fHash := freshFollower.eng.WALState()
	if fLSN != pLSN || fHash != pHash {
		t.Fatalf("freshFollower WAL mismatch: got (lsn=%d hash=0x%x), want (lsn=%d hash=0x%x)", fLSN, fHash, pLSN, pHash)
	}

	// Verify exact state parity for initial runs, cold-updated run, deleted runs, and live runs!
	for i, id := range initialIDs {
		exists, err := freshFollower.eng.RecordExists(ctx, id.RunID)
		if err != nil {
			t.Fatalf("Exists init[%d]: %v", i, err)
		}
		if i == 1 {
			if exists {
				t.Fatalf("deleted initialIDs[1] should not exist on caught-up follower")
			}
			continue
		}
		if !exists {
			t.Fatalf("initialIDs[%d] missing on caught-up follower", i)
		}
		steps, err := extSvc(freshFollower.eng).LoadSteps(ctx, id)
		if err != nil {
			t.Fatalf("LoadSteps init[%d]: %v", i, err)
		}
		want := fmt.Sprintf(`{"init":%d}`, i+1)
		if string(steps["s1"]) != want {
			t.Fatalf("init[%d] s1 = %s, want %s", i, string(steps["s1"]), want)
		}
	}
	steps0, err := extSvc(freshFollower.eng).LoadSteps(ctx, initialIDs[0])
	if err != nil || !bytes.Equal(steps0["s2-concurrent"], []byte(`"updated-during-catchup"`)) {
		t.Fatalf("concurrent update to cold run missing: %+v err=%v", steps0, err)
	}
	// Aux finalization claim on initialIDs[0] must be preserved on caught-up follower.
	if c, err := extClaim(ctx, freshFollower.eng, statev2.Metadata{ID: initialIDs[0]}); err != nil || c.Claimed() {
		t.Fatalf("aux finalization claim not preserved after catchup: claimed=%v err=%v", c.Claimed(), err)
	}

	for i, id := range concurrentIDs {
		exists, err := freshFollower.eng.RecordExists(ctx, id.RunID)
		if err != nil {
			t.Fatalf("Exists live[%d]: %v", i, err)
		}
		if i == 3 {
			if exists {
				t.Fatalf("deleted live[3] should not exist on caught-up follower")
			}
			continue
		}
		if !exists {
			t.Fatalf("live[%d] missing on caught-up follower", i)
		}
		steps, err := extSvc(freshFollower.eng).LoadSteps(ctx, id)
		if err != nil {
			t.Fatalf("LoadSteps live[%d]: %v", i, err)
		}
		want := fmt.Sprintf(`{"live":%d}`, i)
		if string(steps["live-step"]) != want {
			t.Fatalf("live[%d] step = %s, want %s", i, string(steps["live-step"]), want)
		}
	}

	// Verify primary's shared node WAL is NOT pinned by catchup (reclaimable after flushing).
	if _, err := primary.eng.ReclaimWAL(0); err != nil {
		t.Fatalf("primary eng.ReclaimWAL: %v", err)
	}
	if _, err := primary.walCoord.Reclaim(0); err != nil {
		t.Fatalf("primary walCoord.Reclaim: %v", err)
	}
}

func TestCatchupStalledAbortUnpinsCleanlyWithoutPinningPrimaryWAL(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 9501, clk, coord, mt, testNodeOpts{
		shardID:             1,
		catchupLiveBufSize:  4,
		catchupStallTimeout: 500 * time.Millisecond,
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9502, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	// Shrink to RF=1 on node-1 so primary writes commit even while node-2 is stalled in catchup.
	row, _ := tbl.Shard(1)
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         "node-2",
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	if err := n2.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("n2 ApplyTable: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("n1 ApplyTable: %v", err)
	}
	grantLease(n1.replica, clk, 30*time.Second)

	// Seed data on primary so cold blocks exist.
	for i := uint64(1); i <= 5; i++ {
		if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(4000+i), fmt.Sprintf("stall-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	// Case A: Follower hangs mid-catchup (never requests chunks) -> watchdog timer aborts & unpins!
	startResp := n1.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
		ShardID:      1,
		Epoch:        row.Epoch,
		Term:         1,
		SessionID:    77,
		FollowerID:   "node-2",
		FollowerAddr: n2.addr,
	})
	if !startResp.OK || len(startResp.ColdBlocks) == 0 {
		t.Fatalf("HandleCatchupStart failed: %+v", startResp)
	}
	if n1.replica.ActiveCatchupSessions() != 1 {
		t.Fatalf("expected 1 active catchup session, got %d", n1.replica.ActiveCatchupSessions())
	}

	// Advance clock past CatchupStallTimeout -> watchdog fires and unpins snapshot!
	clk.Advance(600 * time.Millisecond)
	waitUntil(t, 2*time.Second, "stalled catchup session aborted and unpinned", func() bool {
		return n1.replica.ActiveCatchupSessions() == 0
	})

	// Subsequent chunk requests for aborted session must be rejected cleanly.
	chunkResp := n1.replica.HandleCatchupBlockChunk(cluster.CatchupChunkReqMsg{
		ShardID:   1,
		SessionID: 77,
		Filename:  startResp.ColdBlocks[0].Filename,
		Offset:    0,
		Length:    4096,
	})
	if chunkResp.OK {
		t.Fatal("expected chunk read on aborted session to fail")
	}

	// Case B: Mid-transfer chunk failure on follower aborts cleanly, unpins primary, and wipes catchupFS!
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, _ bool) error {
		if to == n1.addr && msgID == cluster.MsgCatchupBlockChunkReq {
			return errors.New("injected chunk read error")
		}
		return nil
	})
	catchupFS := sim.NewSimFS(sim.NewRand(9599))
	if err := n2.replica.RunFullCatchup(ctx, n1.addr, catchupFS); err == nil {
		t.Fatal("expected RunFullCatchup to fail on injected chunk error")
	}
	waitUntil(t, 2*time.Second, "aborted catchup unpinned on primary", func() bool {
		return n1.replica.ActiveCatchupSessions() == 0
	})
	if files, err := catchupFS.List(); err != nil || len(files) != 0 {
		t.Fatalf("catchupFS not wiped after abort: files=%v err=%v", files, err)
	}
	if n2.replica.Mode() != cluster.ModeCatchup {
		t.Fatalf("follower mode after aborted catchup = %v, want catchup", n2.replica.Mode())
	}
	if !n2.replica.NeedsCatchup() {
		t.Fatal("expected NeedsCatchup() == true after aborted catchup")
	}
	if !n2.eng.IsFenced() {
		t.Fatal("expected follower engine to remain fenced after aborted catchup")
	}

	// Verify primary writes remain completely unblocked and WAL is not pinned.
	if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(4999), "after-stall")); err != nil {
		t.Fatalf("primary Create after stall: %v", err)
	}
}

func TestCatchupIdemShardSnapshotAndLiveStream(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: "node-1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: "node-2:9000", AZ: "az-b", BootID: "b2"},
		},
		RF:            2,
		NumRunShards:  1,
		NumIdemShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	idemShardID := tbl.IdemShardIDs[0]
	row, _ := tbl.Shard(idemShardID)
	primaryID := row.Primary
	followerID := row.Replicas[1]
	if followerID == primaryID {
		followerID = row.Replicas[0]
	}

	// Shrink follower out of InSync so we can catch it up from scratch.
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        idemShardID,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         followerID,
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}

	makeIdemReplica := func(nodeID string, seed uint64) (*cluster.IdemStore, *cluster.Replica, *wal.NodeWALCoordinator) {
		fs := sim.NewSimFS(sim.NewRand(seed))
		w, err := wal.Open(fs, wal.WithClock(clk), wal.WithPerShardLSN(true))
		if err != nil {
			t.Fatalf("open wal: %v", err)
		}
		wc := wal.NewNodeWALCoordinator(w, clk)
		st, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
			ShardID:  idemShardID,
			Clock:    clk,
			WALCoord: wc,
			SnapFS:   sim.NewSimFS(sim.NewRand(seed + 1000)),

			DefaultTTL: 24 * time.Hour,
		})
		if err != nil {
			t.Fatalf("NewIdemStore: %v", err)
		}
		addr := nodeID + ":9000"
		bootID := "b1"
		if nodeID == "node-2" {
			bootID = "b2"
		}
		rep, err := cluster.NewReplica(cluster.ReplicaConfig{
			ShardID:     idemShardID,
			Kind:        cluster.ShardKindIdem,
			NodeID:      nodeID,
			BootID:      bootID,
			SelfAddr:    addr,
			Clock:       clk,
			WALCoord:    wc,
			Coordinator: coord,
			Transport:   mt.Client(addr),
			IdemStore:   st,
		})
		if err != nil {
			t.Fatalf("NewReplica idem: %v", err)
		}
		mt.Register(addr, rep.HandleRPC)
		return st, rep, wc
	}

	pStore, pRep, pWC := makeIdemReplica(primaryID, 9701)
	defer func() { pRep.Stop(); _ = pStore.Close(); _ = pWC.Close() }()
	fStore, fRep, fWC := makeIdemReplica(followerID, 9702)
	defer func() { fRep.Stop(); _ = fStore.Close(); _ = fWC.Close() }()

	if err := fRep.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("fRep ApplyTable: %v", err)
	}
	if err := pRep.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("pRep ApplyTable: %v", err)
	}
	grantLease(pRep, clk, 30*time.Second)

	run1 := ulid.MustNew(1_700_000_000_101, nil)
	run2 := ulid.MustNew(1_700_000_000_102, nil)
	if _, _, err := pStore.Claim(ctx, "acct-1", "k1", run1, time.Hour); err != nil {
		t.Fatalf("Claim k1: %v", err)
	}
	if _, _, err := pStore.Claim(ctx, "acct-1", "k2", run2, time.Hour); err != nil {
		t.Fatalf("Claim k2: %v", err)
	}
	if err := pStore.TombstoneWithRunID(ctx, "acct-1", "k2", run2, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("TombstoneWithRunID k2: %v", err)
	}

	catchupFS := sim.NewSimFS(sim.NewRand(9799))
	if err := fRep.RunCatchup(ctx, primaryID+":9000", catchupFS); err != nil {
		t.Fatalf("idem RunCatchup: %v", err)
	}

	waitUntil(t, 2*time.Second, "idem follower expanded into InSync", func() bool {
		r, _ := coord.Table().Shard(idemShardID)
		return slices.Contains(r.InSync, followerID)
	})

	if id, st := fStore.Lookup("acct-1", "k1"); st != cluster.IdemClaimExists || id != run1 {
		t.Fatalf("follower idem k1 = (%v, %v), want (%v, Exists)", id, st, run1)
	}
	if _, st := fStore.Lookup("acct-1", "k2"); st != cluster.IdemClaimTombstone {
		t.Fatalf("follower idem k2 = %v, want Tombstone", st)
	}
}

func TestCatchupFastWALDeltaRejoinSkipsColdTransfer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 9801, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 9802, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n2.close()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1.addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2.addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}
	if err := n2.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("n2 ApplyTable: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("n1 ApplyTable: %v", err)
	}
	grantLease(n1.replica, clk, 30*time.Second)

	// Write initial runs replicated to both n1 and n2 so they share a matching WAL prefix.
	var initialIDs []statev2.ID
	for i := uint64(1); i <= 5; i++ {
		id := makeClusterRunID(7000 + i)
		if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(id, fmt.Sprintf("delta-init-%d", i))); err != nil {
			t.Fatalf("Create init %d: %v", i, err)
		}
		if _, err := extSvc(n1.eng).SaveStep(ctx, id, "s1", []byte(fmt.Sprintf(`{"v":%d}`, i))); err != nil {
			t.Fatalf("SaveStep init %d: %v", i, err)
		}
		initialIDs = append(initialIDs, id)
	}
	// Flush some runs to cold on primary so a full snapshot would have cold blocks.
	for i := range 3 {
		if err := n1.eng.FlushRun(initialIDs[i].RunID); err != nil {
			t.Fatalf("FlushRun %d: %v", i, err)
		}
	}

	// Shrink n2 out and partition it while n1 writes 10 more delta runs.
	row, _ := coord.Table().Shard(1)
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         "node-2",
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	mt.Partition(n1.addr, n2.addr)
	if err := n1.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("n1 ApplyTable RF1: %v", err)
	}

	var deltaIDs []statev2.ID
	for i := uint64(1); i <= 10; i++ {
		id := makeClusterRunID(8000 + i)
		if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(id, fmt.Sprintf("delta-new-%d", i))); err != nil {
			t.Fatalf("Create delta %d: %v", i, err)
		}
		if _, err := extSvc(n1.eng).SaveStep(ctx, id, "s2", []byte(fmt.Sprintf(`{"delta":%d}`, i))); err != nil {
			t.Fatalf("SaveStep delta %d: %v", i, err)
		}
		deltaIDs = append(deltaIDs, id)
	}

	// Heal partition and count any MsgCatchupBlockChunkReq / MsgCatchupAuxChunkReq RPCs.
	mt.Heal(n1.addr, n2.addr)
	var chunkRPCs atomic.Int32
	mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCatchupBlockChunkReq || msgID == cluster.MsgCatchupAuxChunkReq {
			chunkRPCs.Add(1)
		}
		return nil
	})
	defer mt.SetDropHook(nil)

	catchupFS := sim.NewSimFS(sim.NewRand(9899))
	if err := n2.replica.RunCatchup(ctx, n1.addr, catchupFS); err != nil {
		t.Fatalf("delta RunCatchup: %v", err)
	}
	if got := chunkRPCs.Load(); got != 0 {
		t.Fatalf("expected fast WAL delta rejoin to transfer 0 cold/aux chunks, got %d", got)
	}

	waitUntil(t, 3*time.Second, "n2 expanded into InSync via fast delta rejoin", func() bool {
		r, _ := coord.Table().Shard(1)
		return slices.Contains(r.InSync, "node-2")
	})

	for i, id := range deltaIDs {
		steps, err := extSvc(n2.eng).LoadSteps(ctx, id)
		if err != nil {
			t.Fatalf("LoadSteps delta[%d]: %v", i, err)
		}
		want := fmt.Sprintf(`{"delta":%d}`, i+1)
		if string(steps["s2"]) != want {
			t.Fatalf("delta[%d] step s2 = %q, want %q", i, string(steps["s2"]), want)
		}
	}
}

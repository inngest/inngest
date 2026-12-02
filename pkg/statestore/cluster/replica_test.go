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

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/statestore/cluster"
	"github.com/inngest/inngest/pkg/statestore/cold"
	"github.com/inngest/inngest/pkg/statestore/engine"
	"github.com/inngest/inngest/pkg/statestore/sim"
	"github.com/inngest/inngest/pkg/statestore/sys"
	"github.com/inngest/inngest/pkg/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func makeClusterRunID(seed uint64) statev2.ID {
	runID := ulid.MustNew(1_700_000_000_000+seed, nil)
	return statev2.ID{
		RunID:      runID,
		FunctionID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("fn-cluster")),
		Tenant: statev2.Tenant{
			AppID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("app-cluster")),
			EnvID:     uuid.NewSHA1(uuid.NameSpaceOID, []byte("env-cluster")),
			AccountID: uuid.NewSHA1(uuid.NameSpaceOID, []byte("acct-cluster")),
		},
	}
}

func makeClusterCreateState(id statev2.ID, idemKey string) statev2.CreateState {
	cfg := statev2.Config{
		FunctionVersion: 1,
		RequestVersion:  2,
		Idempotency:     idemKey,
		StartedAt:       time.Unix(1_700_000_000, 0).UTC(),
	}
	statev2.InitConfig(&cfg)
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID:     id,
			Config: cfg,
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"cluster/event","data":{"ok":true}}`)},
	}
}

type testReplicaNode struct {
	id        string
	addr      string
	walFS     *sim.SimFS
	coldFS    *sim.SimFS
	auxFS     *sim.SimFS
	walCoord  *wal.NodeWALCoordinator
	eng       *engine.Engine
	reclaimer *cluster.DeferredReclaimer
	replica   *cluster.Replica
}

func (n *testReplicaNode) close() {
	if n.replica != nil {
		n.replica.Stop()
	}
	if n.eng != nil {
		_ = n.eng.Close()
	}
	if n.walCoord != nil {
		_ = n.walCoord.Close()
	}
}

type testNodeOpts struct {
	shardID                 uint32
	arenaBytes              int
	walDelay                time.Duration
	commitLevel             cluster.CommitLevel
	controller              *cluster.Controller
	slowFollowerThresholdUS uint64
	slowFollowerDuration    time.Duration
	ackTimeout              time.Duration
	catchupLiveBufSize      int
	catchupStallTimeout     time.Duration
	onAutoSyncDrainDone     func(flushed int, err error)
	onReemitIdemTombstone   cluster.IdemTombstoneEmitter
	onSlowFollower          func(peerID string, isHardTimeout bool, p99US uint64)
}

func newTestReplicaNode(
	t *testing.T,
	nodeID string,
	seed uint64,
	clk sys.Clock,
	coord cluster.Coordinator,
	mt *cluster.MemTransport,
	opts testNodeOpts,
) *testReplicaNode {
	t.Helper()
	if opts.shardID == 0 {
		opts.shardID = 1
	}
	walFS := sim.NewSimFS(sim.NewRand(seed))
	coldFS := sim.NewSimFS(sim.NewRand(seed + 100))
	auxFS := sim.NewSimFS(sim.NewRand(seed + 200))

	w, err := wal.Open(walFS,
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithWALDelay(opts.walDelay),
		wal.WithSegmentBytes(64<<10),
	)
	if err != nil {
		t.Fatalf("open wal %s: %v", nodeID, err)
	}
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := cluster.NewDeferredReclaimer()

	arenaBytes := opts.arenaBytes
	if arenaBytes <= 0 {
		arenaBytes = 4 << 20
	}
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(opts.shardID),
		engine.WithArenaBytes(arenaBytes),
		engine.WithMaxOverflowBytes(32<<20),
		engine.WithMaxRuns(1024),
		engine.WithAuxMaxEntries(2048),
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithAuxSpillStore(auxFS),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
	)
	if err != nil {
		_ = walCoord.Close()
		t.Fatalf("new engine %s: %v", nodeID, err)
	}

	addr := nodeID + ":9000"
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:                 opts.shardID,
		Kind:                    cluster.ShardKindRun,
		NodeID:                  nodeID,
		SelfAddr:                addr,
		Clock:                   clk,
		WALCoord:                walCoord,
		Coordinator:             coord,
		Controller:              opts.controller,
		Transport:               mt.Client(addr),
		Engine:                  eng,
		DeferredReclaimer:       reclaimer,
		CommitLevel:             opts.commitLevel,
		AckTimeout:              opts.ackTimeout,
		SlowFollowerThresholdUS: opts.slowFollowerThresholdUS,
		SlowFollowerDuration:    opts.slowFollowerDuration,
		CatchupLiveBufSize:      opts.catchupLiveBufSize,
		CatchupStallTimeout:     opts.catchupStallTimeout,
		OnAutoSyncDrainDone:     opts.onAutoSyncDrainDone,
		OnReemitIdemTombstone:   opts.onReemitIdemTombstone,
		OnSlowFollower:          opts.onSlowFollower,
	})
	if err != nil {
		_ = eng.Close()
		_ = walCoord.Close()
		t.Fatalf("NewReplica %s: %v", nodeID, err)
	}

	mt.Register(addr, rep.HandleRPC)

	return &testReplicaNode{
		id:        nodeID,
		addr:      addr,
		walFS:     walFS,
		coldFS:    coldFS,
		auxFS:     auxFS,
		walCoord:  walCoord,
		eng:       eng,
		reclaimer: reclaimer,
		replica:   rep,
	}
}

func grantLease(r *cluster.Replica, clk sys.Clock, ttl time.Duration) {
	sent := r.OnReportSent()
	r.OnReportAck(sent, ttl, clk.NowMS())
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestReplicaReplicationParityCommitLevelsAndDeferReclaim(t *testing.T) {
	for _, tc := range []struct {
		name        string
		rf          int
		commitLevel cluster.CommitLevel
	}{
		{name: "RF2_CommitLevelAll", rf: 2, commitLevel: cluster.CommitLevelAll},
		{name: "RF3_CommitLevelAll", rf: 3, commitLevel: cluster.CommitLevelAll},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
			coord := cluster.NewMemCoordinator(clk)
			defer func() { _ = coord.Close() }()
			mt := cluster.NewMemTransport(clk)

			nodeRows := make([]cluster.NodeRow, tc.rf)
			nodes := make([]*testReplicaNode, tc.rf)
			for i := range tc.rf {
				id := fmt.Sprintf("node-%d", i+1)
				nodeRows[i] = cluster.NodeRow{
					ID:     id,
					Addr:   id + ":9000",
					AZ:     fmt.Sprintf("az-%d", i+1),
					BootID: fmt.Sprintf("boot-%d", i+1),
				}
				nodes[i] = newTestReplicaNode(t, id, uint64(1000+i*500), clk, coord, mt, testNodeOpts{
					shardID:     1,
					commitLevel: tc.commitLevel,
				})
				defer nodes[i].close()
			}

			tbl, err := coord.Propose(ctx, cluster.Command{
				Type:         cluster.CmdInit,
				Nodes:        nodeRows,
				RF:           tc.rf,
				NumRunShards: 1,
			})
			if err != nil {
				t.Fatalf("CmdInit: %v", err)
			}

			// Apply table to followers first, then primary.
			shard, _ := tbl.Shard(1)
			var primary *testReplicaNode
			var followers []*testReplicaNode
			for _, n := range nodes {
				if n.id == shard.Primary {
					primary = n
				} else {
					followers = append(followers, n)
					if err := n.replica.ApplyTable(ctx, tbl); err != nil {
						t.Fatalf("follower %s ApplyTable: %v", n.id, err)
					}
				}
			}
			if err := primary.replica.ApplyTable(ctx, tbl); err != nil {
				t.Fatalf("primary ApplyTable: %v", err)
			}
			grantLease(primary.replica, clk, cluster.DefaultLeaseTTL)

			// Exercise Create, SaveStep, UpdateMetadata, Defer, Inbox, FinalizationClaim, Delete.
			id1 := makeClusterRunID(1)
			if _, err := primary.eng.Create(ctx, makeClusterCreateState(id1, "idem-1")); err != nil {
				t.Fatalf("Create id1: %v", err)
			}
			if _, err := primary.eng.SaveStep(ctx, id1, "step-a", []byte(`{"result":42}`)); err != nil {
				t.Fatalf("SaveStep id1: %v", err)
			}
			if err := primary.eng.UpdateMetadata(ctx, id1, statev2.MutableConfig{
				ForceStepPlan: true,
				RequestVersion: 3,
			}); err != nil {
				t.Fatalf("UpdateMetadata id1: %v", err)
			}
			if err := primary.eng.SaveDefer(ctx, id1, statev2.Defer{
				FnSlug:   "fn-slug",
				HashedID: "defer-1",
				Input:    []byte(`{"x":1}`),
			}); err != nil {
				t.Fatalf("SaveDefer: %v", err)
			}
			if err := primary.eng.SetDeferStatus(ctx, id1, "defer-1", enums.DeferStatusScheduled); err != nil {
				t.Fatalf("SetDeferStatus: %v", err)
			}
			if _, err := primary.eng.SaveInboxMessage(ctx, id1, statev2.InboxMessage{
				Inbox:  "inbox-1",
				StepID: "msg-1",
				Value:  []byte(`"hello"`),
			}); err != nil {
				t.Fatalf("SaveInboxMessage: %v", err)
			}
			if _, err := primary.eng.RecordInboxWait(ctx, id1, statev2.InboxWait{
				Inbox: "inbox-2",
				ID:    "wait-1",
			}); err != nil {
				t.Fatalf("RecordInboxWait: %v", err)
			}
			claim, err := primary.eng.ClaimFinalization(ctx, statev2.Metadata{ID: id1})
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}

			// Create and delete a second run to verify Delete replication and deferred reclaim.
			id2 := makeClusterRunID(2)
			if _, err := primary.eng.Create(ctx, makeClusterCreateState(id2, "idem-2")); err != nil {
				t.Fatalf("Create id2: %v", err)
			}
			if _, err := primary.eng.SaveStep(ctx, id2, "step-del", []byte(`"bye"`)); err != nil {
				t.Fatalf("SaveStep id2: %v", err)
			}
			if err := primary.eng.Delete(ctx, id2); err != nil {
				t.Fatalf("Delete id2: %v", err)
			}

			// Verify all followers have identical committed state (and under CommitLevelAll,
			// every follower is already caught up synchronously!).
			_, pLSN, _, pHash := primary.eng.WALState()
			for _, f := range followers {
				waitUntil(t, 2*time.Second, "follower "+f.id+" parity", func() bool {
					_, fLSN, _, _ := f.eng.WALState()
					return fLSN >= pLSN
				})
				_, fLSN, _, fHash := f.eng.WALState()
				if fLSN != pLSN || fHash != pHash {
					t.Fatalf("follower %s WAL mismatch: got (lsn=%d hash=0x%x), want (lsn=%d hash=0x%x)", f.id, fLSN, fHash, pLSN, pHash)
				}

				steps, err := f.eng.LoadSteps(ctx, id1)
				if err != nil {
					t.Fatalf("follower %s LoadSteps: %v", f.id, err)
				}
				if !bytes.Equal(steps["step-a"], []byte(`{"result":42}`)) {
					t.Fatalf("follower %s step-a = %s, want {\"result\":42}", f.id, string(steps["step-a"]))
				}
				md, err := f.eng.LoadMetadata(ctx, id1)
				if err != nil || !md.Config.ForceStepPlan || md.Config.RequestVersion != 3 {
					t.Fatalf("follower %s metadata mismatch: %+v err=%v", f.id, md.Config, err)
				}
				defers, err := f.eng.LoadDefersMeta(ctx, id1)
				if err != nil || len(defers) != 1 || defers["defer-1"].ScheduleStatus != enums.DeferStatusScheduled {
					t.Fatalf("follower %s defers mismatch: %+v err=%v", f.id, defers, err)
				}
				waits, err := f.eng.LoadInboxWaits(ctx, id1)
				if err != nil || len(waits.Waits) != 1 {
					t.Fatalf("follower %s inbox waits mismatch: %+v err=%v", f.id, waits, err)
				}
				// Finalization claim must already be held on follower.
				c2, err := f.eng.ClaimFinalization(ctx, statev2.Metadata{ID: id1})
				if err != nil {
					t.Fatalf("follower %s ClaimFinalization: %v", f.id, err)
				}
				if c2.Claimed() {
					t.Fatalf("follower %s should see finalization already claimed", f.id)
				}
				// Deleted run id2 must not exist on follower.
				exists, err := f.eng.Exists(ctx, id2)
				if err != nil || exists {
					t.Fatalf("follower %s id2 exists=%v err=%v, want false", f.id, exists, err)
				}
			}
		})
	}
}

func TestReplicaMonotonicLeaseExpirationAndTermBarrierOrdering(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 3001, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 3002, clk, coord, mt, testNodeOpts{shardID: 1})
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

	// Before primary applies table, MinCommittedTerm must still be 0.
	rowBefore, _ := coord.Table().Shard(1)
	if rowBefore.MinCommittedTerm != 0 {
		t.Fatalf("MinCommittedTerm before barrier = %d, want 0", rowBefore.MinCommittedTerm)
	}

	// Simulate coordinator rejecting CmdConfirmTermBarrier (e.g. lost leadership) before barrier confirm.
	coord.SetLeader(false)
	if err := n1.replica.ApplyTable(ctx, tbl); !errors.Is(err, cluster.ErrNotLeader) {
		t.Fatalf("ApplyTable when coordinator not leader err = %v, want ErrNotLeader", err)
	}
	// Primary MUST stay closed and MinCommittedTerm MUST stay 0!
	if n1.replica.IsOpen() {
		t.Fatal("primary must not open when CmdConfirmTermBarrier fails")
	}
	if rowStill, _ := coord.Table().Shard(1); rowStill.MinCommittedTerm != 0 {
		t.Fatalf("MinCommittedTerm after failed confirm = %d, want 0", rowStill.MinCommittedTerm)
	}

	// Restore coordinator leadership (and advance past leadership grace window) -> promotion completes.
	coord.SetLeader(true)
	clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 10*time.Millisecond)
	if err := n2.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("n2 ApplyTable: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("n1 ApplyTable: %v", err)
	}
	rowAfter, _ := coord.Table().Shard(1)
	if rowAfter.MinCommittedTerm != 1 {
		t.Fatalf("MinCommittedTerm after barrier confirm = %d, want 1", rowAfter.MinCommittedTerm)
	}
	rep := n1.replica.BuildReport()
	if !rep.TermBarrierDurable || !rep.Open || rep.Role != "primary" {
		t.Fatalf("unexpected primary report: %+v", rep)
	}

	// Without a lease renewal, CheckPrimaryRead/Write must reject and flip open=false.
	var npErr *cluster.NotPrimaryError
	if err := n1.replica.CheckPrimaryWrite(); !errors.As(err, &npErr) {
		t.Fatalf("CheckPrimaryWrite without lease err = %v, want NotPrimaryError", err)
	}
	if n1.replica.IsOpen() {
		t.Fatal("expected open=false after lease check failure")
	}

	// Renew lease -> reads and writes succeed.
	grantLease(n1.replica, clk, cluster.DefaultLeaseTTL)
	if err := n1.replica.CheckPrimaryRead(); err != nil {
		t.Fatalf("CheckPrimaryRead with valid lease: %v", err)
	}
	if err := n1.replica.CheckPrimaryWrite(); err != nil {
		t.Fatalf("CheckPrimaryWrite with valid lease: %v", err)
	}

	// Advance monotonic clock past lease expiry -> immediately flips open=false and rejects.
	clk.Advance(cluster.DefaultLeaseTTL + time.Millisecond)
	if err := n1.replica.CheckPrimaryRead(); !errors.As(err, &npErr) {
		t.Fatalf("CheckPrimaryRead after expiry err = %v, want NotPrimaryError", err)
	}
	if n1.replica.IsOpen() {
		t.Fatal("expected open=false after monotonic lease expiry")
	}
}

func TestReplicaPlannedTransferPrimaryZeroRFDip(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 4001, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 4002, clk, coord, mt, testNodeOpts{shardID: 1})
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
	grantLease(n1.replica, clk, cluster.DefaultLeaseTTL)

	// Write runs on node-1.
	id1 := makeClusterRunID(10)
	if _, err := n1.eng.Create(ctx, makeClusterCreateState(id1, "transfer-1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	if _, err := n1.eng.SaveStep(ctx, id1, "s1", []byte(`"v1"`)); err != nil {
		t.Fatalf("SaveStep id1: %v", err)
	}

	// Step 1 of planned TransferPrimary: self-fence node-1 and flush all peers.
	committedLSN, err := n1.replica.PrepareTransfer(ctx, 1)
	if err != nil {
		t.Fatalf("PrepareTransfer: %v", err)
	}
	if n1.replica.IsOpen() || n1.replica.Mode() != cluster.ModeFollower {
		t.Fatalf("after PrepareTransfer: open=%v mode=%v, want false/follower", n1.replica.IsOpen(), n1.replica.Mode())
	}
	if _, n2LSN, _, _ := n2.eng.WALState(); n2LSN != committedLSN {
		t.Fatalf("n2 LSN after PrepareTransfer = %d, want %d", n2LSN, committedLSN)
	}

	// Step 2: Propose CmdTransferPrimary -> zero RF dip (len(InSync) remains 2).
	curShard, _ := coord.Table().Shard(1)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdTransferPrimary,
		ShardID:       1,
		ExpectedEpoch: curShard.Epoch,
		FromNode:      "node-1",
		ToNode:        "node-2",
	})
	if err != nil {
		t.Fatalf("CmdTransferPrimary: %v", err)
	}
	row2, _ := tbl2.Shard(1)
	if len(row2.InSync) != 2 || row2.Primary != "node-2" || row2.Term != 2 {
		t.Fatalf("unexpected shard after transfer: %+v", row2)
	}

	// Step 3: Apply tbl2 on node-1 and promote node-2.
	if err := n1.replica.ApplyTable(ctx, tbl2); err != nil {
		t.Fatalf("n1 ApplyTable tbl2: %v", err)
	}
	if err := n2.replica.ApplyTable(ctx, tbl2); err != nil {
		t.Fatalf("n2 ApplyTable tbl2: %v", err)
	}
	grantLease(n2.replica, clk, cluster.DefaultLeaseTTL)

	// Writes on new primary node-2 must replicate cleanly back to node-1 with zero catchup!
	if _, err := n2.eng.SaveStep(ctx, id1, "s2", []byte(`"v2-from-n2"`)); err != nil {
		t.Fatalf("SaveStep s2 on n2: %v", err)
	}
	steps, err := n1.eng.LoadSteps(ctx, id1)
	if err != nil {
		t.Fatalf("n1 LoadSteps: %v", err)
	}
	if !bytes.Equal(steps["s2"], []byte(`"v2-from-n2"`)) {
		t.Fatalf("n1 s2 = %s, want \"v2-from-n2\"", string(steps["s2"]))
	}
}

func TestReplicaDepositionRecoveryTwalZeroAndNonZero(t *testing.T) {
	t.Run("TwalZero_RebuildFromWAL", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := cluster.NewMemTransport(clk)

		n1 := newTestReplicaNode(t, "node-1", 5001, clk, coord, mt, testNodeOpts{shardID: 1, walDelay: 0})
		defer n1.close()
		n2 := newTestReplicaNode(t, "node-2", 5002, clk, coord, mt, testNodeOpts{shardID: 1, walDelay: 0})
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

		// Write one committed run.
		committedID := makeClusterRunID(100)
		if _, err := n1.eng.Create(ctx, makeClusterCreateState(committedID, "dep-committed")); err != nil {
			t.Fatalf("Create committedID: %v", err)
		}

		// Partition node-1 from node-2 so the next write is staged in node-1's local WAL/DRAM
		// but NEVER commits!
		mt.Partition(n1.addr, n2.addr)
		uncommittedID := makeClusterRunID(101)
		writeDone := make(chan error, 1)
		go func() {
			_, err := n1.eng.Create(ctx, makeClusterCreateState(uncommittedID, "dep-uncommitted"))
			writeDone <- err
		}()

		// Wait until uncommittedID is staged locally on node-1.
		waitUntil(t, 2*time.Second, "uncommitted write staged", func() bool {
			_, _, staged, _ := n1.eng.WALState()
			return staged > n1.eng.CommittedLSN()
		})

		// Fence and depose node-1 -> in-flight Create unblocks with ErrNotPrimary.
		fenceResp := n1.replica.HandleFence(cluster.FenceReqMsg{ShardID: 1, Term: 2, SenderNodeID: "coord"})
		if !fenceResp.OK {
			t.Fatalf("HandleFence failed: %+v", fenceResp)
		}
		if err := <-writeDone; !errors.Is(err, cluster.ErrNotPrimary) {
			t.Fatalf("in-flight uncommitted Create err = %v, want ErrNotPrimary", err)
		}

		// Recover node-1 under T_wal == 0: RebuildFromWAL drops uncommittedID cleanly!
		if err := n1.replica.RecoverFromDeposition(ctx, 0, "", nil); err != nil {
			t.Fatalf("RecoverFromDeposition(T_wal=0): %v", err)
		}
		if exists, _ := n1.eng.Exists(ctx, uncommittedID); exists {
			t.Fatal("uncommitted run must be discarded after T_wal=0 RebuildFromWAL")
		}
		if exists, _ := n1.eng.Exists(ctx, committedID); !exists {
			t.Fatal("committed run must remain present after T_wal=0 RebuildFromWAL")
		}

		// Heal partition, elect node-2 as term 2 primary, and verify node-1 seamlessly follows!
		mt.Heal(n1.addr, n2.addr)
		curRow, _ := coord.Table().Shard(1)
		tbl2, err := coord.Propose(ctx, cluster.Command{
			Type:          cluster.CmdElectPrimary,
			ShardID:       1,
			ExpectedEpoch: curRow.Epoch,
			NodeID:        "node-2",
			CandidateTerm: 1,
		})
		if err != nil {
			t.Fatalf("CmdElectPrimary: %v", err)
		}
		if err := n1.replica.ApplyTable(ctx, tbl2); err != nil {
			t.Fatalf("n1 ApplyTable tbl2: %v", err)
		}
		if err := n2.replica.ApplyTable(ctx, tbl2); err != nil {
			t.Fatalf("n2 ApplyTable tbl2: %v", err)
		}
		postID := makeClusterRunID(102)
		if _, err := n2.eng.Create(ctx, makeClusterCreateState(postID, "dep-post")); err != nil {
			t.Fatalf("Create postID on n2: %v", err)
		}
		if exists, _ := n1.eng.Exists(ctx, postID); !exists {
			t.Fatal("recovered node-1 must replicate post-deposition writes from node-2")
		}
	})

	t.Run("TwalNonZero_DiscardAndCatchup", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := cluster.NewMemTransport(clk)

		n1 := newTestReplicaNode(t, "node-1", 5101, clk, coord, mt, testNodeOpts{shardID: 1, walDelay: 5 * time.Second})
		defer n1.close()
		n2 := newTestReplicaNode(t, "node-2", 5102, clk, coord, mt, testNodeOpts{shardID: 1, walDelay: 5 * time.Second})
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

		// Commit a run on both nodes.
		id1 := makeClusterRunID(200)
		if _, err := n1.eng.Create(ctx, makeClusterCreateState(id1, "twal-1")); err != nil {
			t.Fatalf("Create id1: %v", err)
		}

		// Depose node-1, promote node-2 as RF=1 primary, write new runs on node-2.
		n1.replica.HandleFence(cluster.FenceReqMsg{ShardID: 1, Term: 2, SenderNodeID: "coord"})
		curRow, _ := coord.Table().Shard(1)
		tbl2, err := coord.Propose(ctx, cluster.Command{
			Type:                  cluster.CmdElectPrimary,
			ShardID:               1,
			ExpectedEpoch:         curRow.Epoch,
			NodeID:                "node-2",
			CandidateTerm:         1,
			ShrinkInSyncToPrimary: true,
		})
		if err != nil {
			t.Fatalf("CmdElectPrimary: %v", err)
		}
		if err := n2.replica.ApplyTable(ctx, tbl2); err != nil {
			t.Fatalf("n2 ApplyTable tbl2: %v", err)
		}
		id2 := makeClusterRunID(201)
		if _, err := n2.eng.Create(ctx, makeClusterCreateState(id2, "twal-2")); err != nil {
			t.Fatalf("Create id2 on n2: %v", err)
		}

		// Recover deposed node-1 under T_wal > 0 via 3-phase catchup from node-2.
		catchupFS := sim.NewSimFS(sim.NewRand(5199))
		if err := n1.replica.RecoverFromDeposition(ctx, 5*time.Second, n2.addr, catchupFS); err != nil {
			t.Fatalf("RecoverFromDeposition(T_wal>0): %v", err)
		}
		if exists, _ := n1.eng.Exists(ctx, id2); !exists {
			t.Fatal("deposed node-1 must contain id2 after T_wal>0 catchup recovery")
		}
		waitUntil(t, 2*time.Second, "node-1 expanded back into InSync", func() bool {
			row, _ := coord.Table().Shard(1)
			return slices.Contains(row.InSync, "node-1")
		})
	})
}

func TestReplicaRF1AutoSyncWALAndDrain(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	drainDone := make(chan int, 1)
	n1 := newTestReplicaNode(t, "node-1", 6001, clk, coord, mt, testNodeOpts{
		shardID:  1,
		walDelay: 30 * time.Second, // Large T_wal to prove RF=1 auto-sync bypasses it.
		onAutoSyncDrainDone: func(flushed int, _ error) {
			select {
			case drainDone <- flushed:
			default:
			}
		},
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 6002, clk, coord, mt, testNodeOpts{
		shardID:  1,
		walDelay: 30 * time.Second,
	})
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
	if n1.walCoord.IsAutoSync(1) {
		t.Fatal("RF=2 primary must not be in auto-sync mode")
	}

	// Create 3 hot runs while in RF=2 (buffered under T_wal=30s).
	for i := uint64(1); i <= 3; i++ {
		if _, err := n1.eng.Create(ctx, makeClusterCreateState(makeClusterRunID(300+i), fmt.Sprintf("as-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}

	// Shrink node-2 out of InSync -> shard drops to RF=1!
	curRow, _ := coord.Table().Shard(1)
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdShrinkInSync,
		ShardID:       1,
		ExpectedEpoch: curRow.Epoch,
		NodeID:        "node-2",
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("n1 ApplyTable RF=1: %v", err)
	}

	// Auto-Sync-WAL MUST be active immediately and buffered hot runs drained!
	if !n1.walCoord.IsAutoSync(1) {
		t.Fatal("expected walCoord.IsAutoSync(1) == true on RF=1")
	}
	select {
	case flushed := <-drainDone:
		if flushed < 3 {
			t.Fatalf("expected >= 3 buffered hot runs drained, got %d", flushed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RF=1 transition drain")
	}

	// New writes under RF=1 auto-sync must immediately be durable on disk despite T_wal=30s.
	idAfter := makeClusterRunID(399)
	if _, err := n1.eng.Create(ctx, makeClusterCreateState(idAfter, "as-after")); err != nil {
		t.Fatalf("Create under RF=1 auto-sync: %v", err)
	}
	_, durLSN, stagedLSN, _ := n1.eng.WALState()
	if durLSN != stagedLSN {
		t.Fatalf("RF=1 auto-sync write not immediately durable: durable=%d staged=%d", durLSN, stagedLSN)
	}

	// Expand node-2 back into InSync -> auto-sync clears!
	curRow2, _ := coord.Table().Shard(1)
	tblRF2, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdExpandInSync,
		ShardID:       1,
		ExpectedEpoch: curRow2.Epoch,
		NodeID:        "node-2",
	})
	if err != nil {
		t.Fatalf("CmdExpandInSync: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tblRF2); err != nil {
		t.Fatalf("n1 ApplyTable RF=2: %v", err)
	}
	if n1.walCoord.IsAutoSync(1) {
		t.Fatal("expected walCoord.IsAutoSync(1) == false after returning to RF=2")
	}
}

func TestReplicaSLAShrinkExcludesBulkWritesAndRespectsCircuitBreaker(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.10, // With 10 shards, allows 1 RF=1 shrink, blocks once >=10% are RF=1.
	})
	mt := cluster.NewMemTransport(clk)

	// Initialize 10 run shards across 2 nodes so circuit breaker (10%) permits 1 shrink and blocks the next.
	n1Addr := "node-1:9000"
	n2Addr := "node-2:9000"
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: n1Addr, AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: n2Addr, AZ: "az-b", BootID: "b2"},
		},
		RF:           2,
		NumRunShards: 10,
	})
	if err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	// Pick a shard whose primary is node-1.
	var targetShardID uint32
	for _, id := range tbl.RunShardIDs {
		row, _ := tbl.Shard(id)
		if row.Primary == "node-1" {
			targetShardID = id
			break
		}
	}
	if targetShardID == 0 {
		t.Fatal("expected at least one shard with primary node-1")
	}

	var slowEvents atomic.Int32
	n1 := newTestReplicaNode(t, "node-1", 7001, clk, coord, mt, testNodeOpts{
		shardID:                 targetShardID,
		arenaBytes:              32 << 20,
		controller:              ctrl,
		slowFollowerThresholdUS: 8000,
		slowFollowerDuration:    3 * time.Second,
		onSlowFollower: func(_ string, _ bool, _ uint64) {
			slowEvents.Add(1)
		},
	})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 7002, clk, coord, mt, testNodeOpts{
		shardID:    targetShardID,
		arenaBytes: 32 << 20,
	})
	defer n2.close()

	if err := n2.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("n2 ApplyTable: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tbl); err != nil {
		t.Fatalf("n1 ApplyTable: %v", err)
	}
	grantLease(n1.replica, clk, 30*time.Second)

	// Inject slow latency ONLY on bulk frames (> 256 KiB): 25ms per bulk call.
	var bulkCalls atomic.Int32
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, bulk bool) error {
		if to == n2Addr && msgID == cluster.MsgReplBatch && bulk {
			bulkCalls.Add(1)
			clk.Advance(25 * time.Millisecond)
		}
		return nil
	})

	id := makeClusterRunID(500)
	if _, err := n1.eng.Create(ctx, makeClusterCreateState(id, "bulk-1")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Write 300 KiB bulk steps spread across > 4 seconds of simulated clock.
	// Because bulk frames (> 256 KiB) are excluded from the P99 SLA tracker,
	// slowEvents MUST remain 0 and node-2 MUST remain in InSync!
	bulkPayload := bytes.Repeat([]byte("A"), 300<<10)
	bulkJSON := append([]byte(`"`), append(bulkPayload, '"')...)
	for i := range 6 {
		clk.Advance(time.Second)
		if _, err := n1.eng.SaveStep(ctx, id, fmt.Sprintf("bulk-%d", i), bulkJSON); err != nil {
			t.Fatalf("SaveStep bulk-%d: %v", i, err)
		}
	}
	if bulkCalls.Load() < 6 {
		t.Fatalf("expected >= 6 CallBulk replication frames, got %d", bulkCalls.Load())
	}
	if slowEvents.Load() != 0 {
		t.Fatalf("bulk writes falsely triggered %d slow-follower events", slowEvents.Load())
	}
	if row, _ := coord.Table().Shard(targetShardID); len(row.InSync) != 2 {
		t.Fatalf("bulk writes falsely shrank InSync: %+v", row.InSync)
	}

	// Now saturate the RF=1 circuit breaker by shrinking one OTHER shard to RF=1 (1/10 = 10% >= 0.10).
	for _, sid := range tbl.RunShardIDs {
		if sid == targetShardID {
			continue
		}
		row, _ := coord.Table().Shard(sid)
		otherFollower := row.InSync[1]
		if otherFollower == row.Primary {
			otherFollower = row.InSync[0]
		}
		if _, err := coord.Propose(ctx, cluster.Command{
			Type:          cluster.CmdShrinkInSync,
			ShardID:       sid,
			ExpectedEpoch: row.Epoch,
			NodeID:        otherFollower,
		}); err != nil {
			t.Fatalf("seed RF=1 shard %d: %v", sid, err)
		}
		break
	}

	// Now inject 15ms latency on SMALL frames for > 3 seconds: slow follower callback fires,
	// BUT the RF=1 circuit breaker blocks shrinking targetShardID to RF=1!
	mt.SetDropHook(func(_, to string, msgID uint8, _ []byte, bulk bool) error {
		if to == n2Addr && msgID == cluster.MsgReplBatch && !bulk {
			clk.Advance(15 * time.Millisecond)
		}
		return nil
	})
	for i := range 6 {
		clk.Advance(time.Second)
		if _, err := n1.eng.SaveStep(ctx, id, fmt.Sprintf("small-%d", i), []byte(`"tiny"`)); err != nil {
			t.Fatalf("SaveStep small-%d: %v", i, err)
		}
	}
	waitUntil(t, 2*time.Second, "slow small-frame callback fired", func() bool {
		return slowEvents.Load() > 0
	})
	// Circuit breaker must keep targetShardID at RF=2!
	if row, _ := coord.Table().Shard(targetShardID); len(row.InSync) != 2 {
		t.Fatalf("expected RF=1 circuit breaker to preserve InSync=2, got %+v", row.InSync)
	}

	// Now raise another shard back to RF=2 so circuit breaker opens -> next slow small frame shrinks targetShardID!
	for _, sid := range tbl.RunShardIDs {
		if sid == targetShardID {
			continue
		}
		row, _ := coord.Table().Shard(sid)
		if len(row.InSync) == 1 {
			missing := row.Replicas[0]
			if missing == row.InSync[0] {
				missing = row.Replicas[1]
			}
			if _, err := coord.Propose(ctx, cluster.Command{
				Type:          cluster.CmdExpandInSync,
				ShardID:       sid,
				ExpectedEpoch: row.Epoch,
				NodeID:        missing,
			}); err != nil {
				t.Fatalf("restore RF=2 shard %d: %v", sid, err)
			}
		}
	}
	clk.Advance(time.Second)
	if _, err := n1.eng.SaveStep(ctx, id, "small-trigger", []byte(`"trigger"`)); err != nil {
		t.Fatalf("SaveStep small-trigger: %v", err)
	}
	waitUntil(t, 2*time.Second, "targetShard shrunk by SLA", func() bool {
		row, _ := coord.Table().Shard(targetShardID)
		return len(row.InSync) == 1
	})
}

func TestReplicaPromotionReemitsRecentDeletedTombstones(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	var reemittedMu sync.Mutex
	var reemitted []engine.DeletedTombstoneInfo

	n1 := newTestReplicaNode(t, "node-1", 8001, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 8002, clk, coord, mt, testNodeOpts{
		shardID: 1,
		onReemitIdemTombstone: func(_ context.Context, info engine.DeletedTombstoneInfo) {
			reemittedMu.Lock()
			reemitted = append(reemitted, info)
			reemittedMu.Unlock()
		},
	})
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

	delID := makeClusterRunID(900)
	if _, err := n1.eng.Create(ctx, makeClusterCreateState(delID, "recent-del-idem")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := n1.eng.Delete(ctx, delID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Promote node-2 via planned transfer -> must re-emit the recently deleted run's idempotency tombstone.
	curRow, _ := coord.Table().Shard(1)
	if _, err := n1.replica.PrepareTransfer(ctx, curRow.Term); err != nil {
		t.Fatalf("PrepareTransfer: %v", err)
	}
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdTransferPrimary,
		ShardID:       1,
		ExpectedEpoch: curRow.Epoch,
		FromNode:      "node-1",
		ToNode:        "node-2",
	})
	if err != nil {
		t.Fatalf("CmdTransferPrimary: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tbl2); err != nil {
		t.Fatalf("n1 ApplyTable: %v", err)
	}
	if err := n2.replica.ApplyTable(ctx, tbl2); err != nil {
		t.Fatalf("n2 ApplyTable: %v", err)
	}

	waitUntil(t, 2*time.Second, "recent deleted tombstone re-emitted", func() bool {
		reemittedMu.Lock()
		defer reemittedMu.Unlock()
		return len(reemitted) > 0
	})

	reemittedMu.Lock()
	got := reemitted[0]
	reemittedMu.Unlock()
	if got.RunID != delID.RunID || got.IdemKey != "recent-del-idem" {
		t.Fatalf("unexpected re-emitted tombstone: %+v", got)
	}
}

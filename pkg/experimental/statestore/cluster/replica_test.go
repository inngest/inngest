package cluster_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/inngest/inngest/pkg/enums"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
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
	bootID                  string
	arenaBytes              int
	controller              *cluster.Controller
	slowFollowerThresholdUS uint64
	slowFollowerDuration    time.Duration
	ackTimeout              time.Duration
	catchupLiveBufSize      int
	catchupStallTimeout     time.Duration
	onReemitIdemTombstone   cluster.IdemTombstoneEmitter
	onSlowFollower          func(peerID string, isHardTimeout bool, p99US uint64)
	proposeFunc             func(ctx context.Context, cmd cluster.Command) (*cluster.Table, error)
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
		engine.WithColdStore(coldFS, cold.WithSyncIO(true)),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		// the same commit tracking and start fence as Node.openShardForMount, so a
		// restart test replays the WAL the way production does.
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),

		engine.WithKeyTTL(24*time.Hour),
	)
	if err != nil {
		_ = walCoord.Close()
		t.Fatalf("new engine %s: %v", nodeID, err)
	}

	addr := nodeID + ":9000"
	bootID := opts.bootID
	if bootID == "" {
		bootID = "b" + strings.TrimPrefix(nodeID, "node-")
	}
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:                 opts.shardID,
		Kind:                    cluster.ShardKindRun,
		NodeID:                  nodeID,
		BootID:                  bootID,
		SelfAddr:                addr,
		Clock:                   clk,
		WALCoord:                walCoord,
		Coordinator:             coord,
		Controller:              opts.controller,
		Transport:               mt.Client(addr),
		Engine:                  eng,
		DeferredReclaimer:       reclaimer,
		AckTimeout:              opts.ackTimeout,
		SlowFollowerThresholdUS: opts.slowFollowerThresholdUS,
		SlowFollowerDuration:    opts.slowFollowerDuration,
		CatchupLiveBufSize:      opts.catchupLiveBufSize,
		CatchupStallTimeout:     opts.catchupStallTimeout,
		OnReemitIdemTombstone:   opts.onReemitIdemTombstone,
		OnSlowFollower:          opts.onSlowFollower,
		ProposeFunc:             opts.proposeFunc,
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
		name string
		rf   int
	}{
		{name: "RF2_CommitLevelAll", rf: 2},
		{name: "RF3_CommitLevelAll", rf: 3},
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
					shardID: 1,
					bootID:  fmt.Sprintf("boot-%d", i+1),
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
			if _, err := extCreate(ctx, primary.eng, makeClusterCreateState(id1, "idem-1")); err != nil {
				t.Fatalf("Create id1: %v", err)
			}
			if _, err := extSvc(primary.eng).SaveStep(ctx, id1, "step-a", []byte(`{"result":42}`)); err != nil {
				t.Fatalf("SaveStep id1: %v", err)
			}
			if err := extSvc(primary.eng).UpdateMetadata(ctx, id1, statev2.MutableConfig{
				ForceStepPlan:  true,
				RequestVersion: 3,
			}); err != nil {
				t.Fatalf("UpdateMetadata id1: %v", err)
			}
			if err := primary.eng.PutSubRecord(ctx, id1.RunID, record.PutSubRecordReq{
				Record: record.SubRecord{
					Label:   "fn-slug",
					Key:     "defer-1",
					Payload: []byte(`{"x":1}`),
				},
				MaxCount: 20,
			}); err != nil {
				t.Fatalf("PutSubRecord: %v", err)
			}
			if err := primary.eng.SetSubRecordStatus(ctx, id1.RunID, "defer-1", uint8(enums.DeferStatusScheduled), false); err != nil {
				t.Fatalf("SetSubRecordStatus: %v", err)
			}
			if _, err := primary.eng.SaveMailboxItem(ctx, id1.RunID, record.MailboxAppendReq{
				Mailbox: "inbox-1",
				ItemID:  "msg-1",
				Value:   []byte(`"hello"`),
			}); err != nil {
				t.Fatalf("SaveMailboxItem: %v", err)
			}
			if _, err := primary.eng.RecordMailboxWait(ctx, id1.RunID, record.MailboxWait{
				Mailbox: "inbox-2",
				WaitID:  "wait-1",
			}); err != nil {
				t.Fatalf("RecordMailboxWait: %v", err)
			}
			claim, err := extClaim(ctx, primary.eng, statev2.Metadata{ID: id1})
			if err != nil || !claim.Claimed() {
				t.Fatalf("ClaimFinalization: claimed=%v err=%v", claim.Claimed(), err)
			}

			// Create and delete a second run to verify Delete replication and deferred reclaim.
			id2 := makeClusterRunID(2)
			if _, err := extCreate(ctx, primary.eng, makeClusterCreateState(id2, "idem-2")); err != nil {
				t.Fatalf("Create id2: %v", err)
			}
			if _, err := extSvc(primary.eng).SaveStep(ctx, id2, "step-del", []byte(`"bye"`)); err != nil {
				t.Fatalf("SaveStep id2: %v", err)
			}
			if err := extSvc(primary.eng).Delete(ctx, id2); err != nil {
				t.Fatalf("Delete id2: %v", err)
			}

			// Verify all followers have identical committed state (and under CommitLevelAll,
			// every follower is already caught up synchronously!).
			_, pLSN, _, pHash := primary.eng.WALState()
			for _, f := range followers {
				waitUntil(t, 2*time.Second, "follower "+f.id+" parity", func() bool {
					return f.eng.AppliedLSN() >= pLSN
				})
				_, fLSN, _, fHash := f.eng.WALState()
				if fLSN != pLSN || fHash != pHash {
					t.Fatalf("follower %s WAL mismatch: got (lsn=%d hash=0x%x), want (lsn=%d hash=0x%x)", f.id, fLSN, fHash, pLSN, pHash)
				}

				fSvc := extSvc(f.eng)
				steps, err := fSvc.LoadSteps(ctx, id1)
				if err != nil {
					t.Fatalf("follower %s LoadSteps: %v", f.id, err)
				}
				if !bytes.Equal(steps["step-a"], []byte(`{"result":42}`)) {
					t.Fatalf("follower %s step-a = %s, want {\"result\":42}", f.id, string(steps["step-a"]))
				}
				md, err := fSvc.LoadMetadata(ctx, id1)
				if err != nil || !md.Config.ForceStepPlan || md.Config.RequestVersion != 3 {
					t.Fatalf("follower %s metadata mismatch: %+v err=%v", f.id, md.Config, err)
				}
				sec, err := f.eng.LoadSections(ctx, id1.RunID, record.SectionSubRecordsMeta|record.SectionMailboxWaits)
				if err != nil || len(sec.SubRecordsMeta) != 1 || sec.SubRecordsMeta[0].Key != "defer-1" || sec.SubRecordsMeta[0].Status != uint8(enums.DeferStatusScheduled) {
					t.Fatalf("follower %s sub-records mismatch: %+v err=%v", f.id, sec.SubRecordsMeta, err)
				}
				if len(sec.MailboxWaits.Waits) != 1 {
					t.Fatalf("follower %s mailbox waits mismatch: %+v err=%v", f.id, sec.MailboxWaits, err)
				}
				// Deleted run id2 must not exist on follower.
				exists, err := f.eng.RecordExists(ctx, id2.RunID)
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
	if !rep.TermBarrierDurable || rep.Open || rep.Role != "primary" {
		t.Fatalf("unexpected primary report before lease grant: %+v", rep)
	}

	// Without a lease renewal, CheckPrimaryRead/Write must reject and keep open=false.
	var npErr *cluster.NotPrimaryError
	if err := n1.replica.CheckPrimaryWrite(); !errors.As(err, &npErr) {
		t.Fatalf("CheckPrimaryWrite without lease err = %v, want NotPrimaryError", err)
	}
	if n1.replica.IsOpen() {
		t.Fatal("expected open=false before lease grant")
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
	if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(id1, "transfer-1")); err != nil {
		t.Fatalf("Create id1: %v", err)
	}
	if _, err := extSvc(n1.eng).SaveStep(ctx, id1, "s1", []byte(`"v1"`)); err != nil {
		t.Fatalf("SaveStep id1: %v", err)
	}

	// Primary-owned TransferPrimary: self-fence node-1, flush peers, and
	// propose CmdTransferPrimary -> zero RF dip (len(InSync) remains 2).
	if err := n1.replica.ExecuteTransferPrimary(ctx, "node-2", 1); err != nil {
		t.Fatalf("ExecuteTransferPrimary: %v", err)
	}
	if n1.replica.IsOpen() || n1.replica.Mode() != cluster.ModeFollower {
		t.Fatalf("after ExecuteTransferPrimary: open=%v mode=%v, want false/follower", n1.replica.IsOpen(), n1.replica.Mode())
	}
	tbl2 := coord.Table()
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
	if _, err := extSvc(n2.eng).SaveStep(ctx, id1, "s2", []byte(`"v2-from-n2"`)); err != nil {
		t.Fatalf("SaveStep s2 on n2: %v", err)
	}
	waitUntil(t, 2*time.Second, "n1 applies s2", func() bool {
		return n1.eng.AppliedLSN() >= n2.eng.CommittedLSN()
	})
	steps, err := extSvc(n1.eng).LoadSteps(ctx, id1)
	if err != nil {
		t.Fatalf("n1 LoadSteps: %v", err)
	}
	if !bytes.Equal(steps["s2"], []byte(`"v2-from-n2"`)) {
		t.Fatalf("n1 s2 = %s, want \"v2-from-n2\"", string(steps["s2"]))
	}
}

func TestReplicaDepositionRecovery(t *testing.T) {
	t.Run("RebuildFromWAL", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := cluster.NewMemTransport(clk)

		n1 := newTestReplicaNode(t, "node-1", 5001, clk, coord, mt, testNodeOpts{shardID: 1})
		defer n1.close()
		n2 := newTestReplicaNode(t, "node-2", 5002, clk, coord, mt, testNodeOpts{shardID: 1})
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

		// Write one committed run.
		committedID := makeClusterRunID(100)
		if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(committedID, "dep-committed")); err != nil {
			t.Fatalf("Create committedID: %v", err)
		}

		// Partition node-1 from node-2 so the next write is staged in node-1's local WAL/DRAM
		// but NEVER commits!
		mt.Partition(n1.addr, n2.addr)
		uncommittedID := makeClusterRunID(101)
		writeDone := make(chan error, 1)
		go func() {
			_, err := extCreate(ctx, n1.eng, makeClusterCreateState(uncommittedID, "dep-uncommitted"))
			writeDone <- err
		}()

		// Wait until uncommittedID is staged locally on node-1.
		waitUntil(t, 2*time.Second, "uncommitted write staged", func() bool {
			_, _, staged, _ := n1.eng.WALState()
			return staged > n1.eng.CommittedLSN()
		})

		// Elect node-2 as term 2 primary (keeping node-1 in NewInSync for
		// RebuildFromWAL recovery) and apply tbl2 to node-1 -> node-1
		// immediately deposes and unblocks the in-flight Create with ErrNotPrimary.
		curRow, _ := coord.Table().Shard(1)
		tbl2, err := coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   curRow.Epoch,
			ExpectedTerm:    curRow.Term,
			NodeID:          "node-2",
			CandidateBootID: coord.Table().Nodes["node-2"].BootID,
			CandidateTerm:   1,
			NewInSync:       []string{"node-2", "node-1"},
		})
		if err != nil {
			t.Fatalf("CmdElectPrimary: %v", err)
		}
		if err := n1.replica.ApplyTable(ctx, tbl2); err != nil {
			t.Fatalf("n1 ApplyTable tbl2: %v", err)
		}
		if err := <-writeDone; !errors.Is(err, cluster.ErrNotPrimary) {
			t.Fatalf("in-flight uncommitted Create err = %v, want ErrNotPrimary", err)
		}

		// Pure PacificA deposition: node-1 steps down directly to ModeFollower
		// without local rollback; committed run remains visible while the
		// uncommitted run stays hidden until node-2 truncates it in-band.
		if mode := n1.replica.Mode(); mode != cluster.ModeFollower {
			t.Fatalf("deposed node-1 mode = %s, want follower", mode)
		}

		// Heal partition, promote node-2 as term 2 primary (waiting out its local
		// LeaseTTL + MaxDrift window), and verify node-2 truncates uncommittedID
		// in-band and node-1 seamlessly follows!
		mt.Heal(n1.addr, n2.addr)
		if err := n2.replica.ApplyTable(ctx, tbl2); err != nil {
			t.Fatalf("n2 ApplyTable tbl2: %v", err)
		}
		clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 10*time.Millisecond)
		waitUntil(t, 3*time.Second, "n2 opens after local lease wait", func() bool {
			grantLease(n2.replica, clk, cluster.DefaultLeaseTTL)
			return n2.replica.IsOpen()
		})
		postID := makeClusterRunID(102)
		if _, err := extCreate(ctx, n2.eng, makeClusterCreateState(postID, "dep-post")); err != nil {
			t.Fatalf("Create postID on n2: %v", err)
		}
		waitUntil(t, 2*time.Second, "n1 applies postID", func() bool {
			return n1.eng.AppliedLSN() >= n2.eng.CommittedLSN()
		})
		if exists, err := n1.eng.RecordExists(ctx, uncommittedID.RunID); err != nil || exists {
			t.Fatalf("uncommitted run must be discarded by in-band truncation: exists=%v err=%v", exists, err)
		}
		if exists, _ := n1.eng.RecordExists(ctx, postID.RunID); !exists {
			t.Fatal("recovered node-1 must replicate post-deposition writes from node-2")
		}
		if exists, _ := n1.eng.RecordExists(ctx, committedID.RunID); !exists {
			t.Fatal("committed run must remain present after deposition")
		}
	})

	t.Run("ShrunkDepositionCatchup", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		mt := cluster.NewMemTransport(clk)

		n1 := newTestReplicaNode(t, "node-1", 5101, clk, coord, mt, testNodeOpts{shardID: 1})
		defer n1.close()
		n2 := newTestReplicaNode(t, "node-2", 5102, clk, coord, mt, testNodeOpts{shardID: 1})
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

		// Commit a run on both nodes.
		id1 := makeClusterRunID(200)
		if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(id1, "dep-1")); err != nil {
			t.Fatalf("Create id1: %v", err)
		}

		// Elect node-2 as RF=1 primary, apply tbl2 on node-1 (deposes it) and node-2.
		curRow, _ := coord.Table().Shard(1)
		tbl2, err := coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         1,
			ExpectedEpoch:   curRow.Epoch,
			ExpectedTerm:    curRow.Term,
			NodeID:          "node-2",
			CandidateBootID: coord.Table().Nodes["node-2"].BootID,
			CandidateTerm:   1,
			NewInSync:       []string{"node-2"},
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
		clk.Advance(cluster.DefaultLeaseTTL + cluster.DefaultMaxLeaseDrift + 10*time.Millisecond)
		waitUntil(t, 3*time.Second, "n2 opens after local lease wait", func() bool {
			grantLease(n2.replica, clk, cluster.DefaultLeaseTTL)
			return n2.replica.IsOpen()
		})
		id2 := makeClusterRunID(201)
		if _, err := extCreate(ctx, n2.eng, makeClusterCreateState(id2, "dep-2")); err != nil {
			t.Fatalf("Create id2 on n2: %v", err)
		}

		// Recover deposed node-1 (shrunk out of InSync) via catchup from node-2.
		catchupFS := sim.NewSimFS(sim.NewRand(5199))
		if err := n1.replica.RunCatchup(ctx, n2.addr, catchupFS); err != nil {
			t.Fatalf("RunCatchup: %v", err)
		}
		if exists, _ := n1.eng.RecordExists(ctx, id2.RunID); !exists {
			t.Fatal("deposed node-1 must contain id2 after catchup recovery")
		}
		waitUntil(t, 2*time.Second, "node-1 expanded back into InSync", func() bool {
			row, _ := coord.Table().Shard(1)
			return slices.Contains(row.InSync, "node-1")
		})
	})
}

func TestReplicaRF1DurableShrinkAndExpand(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_700_000_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	n1 := newTestReplicaNode(t, "node-1", 6001, clk, coord, mt, testNodeOpts{shardID: 1})
	defer n1.close()
	n2 := newTestReplicaNode(t, "node-2", 6002, clk, coord, mt, testNodeOpts{shardID: 1})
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

	// Create 3 hot runs while in RF=2 and verify immediate WAL durability on both nodes.
	for i := uint64(1); i <= 3; i++ {
		if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(makeClusterRunID(300+i), fmt.Sprintf("dur-%d", i))); err != nil {
			t.Fatalf("Create %d: %v", i, err)
		}
	}
	_, pDur, pStaged, _ := n1.eng.WALState()
	_, fDur, fStaged, _ := n2.eng.WALState()
	if pDur != pStaged || fDur != fStaged || fDur < pDur {
		t.Fatalf("expected immediate WAL durability on RF=2: primary=(%d,%d) follower=(%d,%d)", pDur, pStaged, fDur, fStaged)
	}

	// Shrink node-2 out of InSync -> shard drops to RF=1.
	curRow, _ := coord.Table().Shard(1)
	tblRF1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        1,
		ExpectedEpoch:  curRow.Epoch,
		ExpectedTerm:   curRow.Term,
		ProposerNodeID: curRow.Primary,
		ProposerBootID: curRow.PrimaryBootID,
		NodeID:         "node-2",
	})
	if err != nil {
		t.Fatalf("CmdShrinkInSync: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tblRF1); err != nil {
		t.Fatalf("n1 ApplyTable RF=1: %v", err)
	}

	// New writes under RF=1 must be immediately durable on disk.
	idAfter := makeClusterRunID(399)
	if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(idAfter, "dur-after")); err != nil {
		t.Fatalf("Create under RF=1: %v", err)
	}
	_, durLSN, stagedLSN, _ := n1.eng.WALState()
	if durLSN != stagedLSN {
		t.Fatalf("RF=1 write not immediately durable: durable=%d staged=%d", durLSN, stagedLSN)
	}

	// Expand node-2 back into InSync via BeginExpand -> ExpandInSync.
	curRow2, _ := coord.Table().Shard(1)
	if _, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdBeginExpand,
		ShardID:         1,
		ExpectedEpoch:   curRow2.Epoch,
		ExpectedTerm:    curRow2.Term,
		ProposerNodeID:  curRow2.Primary,
		ProposerBootID:  curRow2.PrimaryBootID,
		CandidateBootID: coord.Table().Nodes["node-2"].BootID,
		NodeID:          "node-2",
	}); err != nil {
		t.Fatalf("CmdBeginExpand: %v", err)
	}
	curRow2, _ = coord.Table().Shard(1)
	tblRF2, err := coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         1,
		ExpectedEpoch:   curRow2.Epoch,
		ExpectedTerm:    curRow2.Term,
		ProposerNodeID:  curRow2.Primary,
		ProposerBootID:  curRow2.PrimaryBootID,
		CandidateBootID: coord.Table().Nodes["node-2"].BootID,
		NodeID:          "node-2",
	})
	if err != nil {
		t.Fatalf("CmdExpandInSync: %v", err)
	}
	if err := n1.replica.ApplyTable(ctx, tblRF2); err != nil {
		t.Fatalf("n1 ApplyTable RF=2: %v", err)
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
	if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(id, "bulk-1")); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Write 300 KiB bulk steps spread across > 4 seconds of simulated clock.
	// Because bulk frames (> 256 KiB) are excluded from the P99 SLA tracker,
	// slowEvents MUST remain 0 and node-2 MUST remain in InSync!
	bulkPayload := bytes.Repeat([]byte("A"), 300<<10)
	bulkJSON := append([]byte(`"`), append(bulkPayload, '"')...)
	for i := range 6 {
		clk.Advance(time.Second)
		if _, err := extSvc(n1.eng).SaveStep(ctx, id, fmt.Sprintf("bulk-%d", i), bulkJSON); err != nil {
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
		// Confirm Term 1 barrier so we can later expand this shard back to RF=2.
		if _, err := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  row.Epoch,
			ExpectedTerm:   row.Term,
			NodeID:         row.Primary,
			ProposerNodeID: row.Primary,
			ProposerBootID: row.PrimaryBootID,
			Term:           row.Term,
		}); err != nil {
			t.Fatalf("confirm barrier shard %d: %v", sid, err)
		}
		row, _ = coord.Table().Shard(sid)
		otherFollower := row.InSync[1]
		if otherFollower == row.Primary {
			otherFollower = row.InSync[0]
		}
		if _, err := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdShrinkInSync,
			ShardID:        sid,
			ExpectedEpoch:  row.Epoch,
			ExpectedTerm:   row.Term,
			ProposerNodeID: row.Primary,
			ProposerBootID: row.PrimaryBootID,
			NodeID:         otherFollower,
		}); err != nil {
			t.Fatalf("seed RF=1 shard %d: %v", sid, err)
		}
		break
	}

	// Report node-1 live with its current primary shard report so ProposeLatencyShrink accepts its primary liveness.
	reportN1 := func() {
		_, _ = coord.Report(ctx, cluster.NodeReport{
			NodeID: "node-1",
			BootID: "b1",
			Shards: map[uint32]cluster.ShardReport{
				targetShardID: n1.replica.BuildReport(),
			},
		})
	}
	reportN1()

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
		reportN1()
		if _, err := extSvc(n1.eng).SaveStep(ctx, id, fmt.Sprintf("small-%d", i), []byte(`"tiny"`)); err != nil {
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
				Type:            cluster.CmdBeginExpand,
				ShardID:         sid,
				ExpectedEpoch:   row.Epoch,
				ExpectedTerm:    row.Term,
				ProposerNodeID:  row.Primary,
				ProposerBootID:  row.PrimaryBootID,
				CandidateBootID: coord.Table().Nodes[missing].BootID,
				NodeID:          missing,
			}); err != nil {
				t.Fatalf("begin expand RF=2 shard %d: %v", sid, err)
			}
			row, _ = coord.Table().Shard(sid)
			if _, err := coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdExpandInSync,
				ShardID:         sid,
				ExpectedEpoch:   row.Epoch,
				ExpectedTerm:    row.Term,
				ProposerNodeID:  row.Primary,
				ProposerBootID:  row.PrimaryBootID,
				CandidateBootID: coord.Table().Nodes[missing].BootID,
				NodeID:          missing,
			}); err != nil {
				t.Fatalf("restore RF=2 shard %d: %v", sid, err)
			}
		}
	}
	// Even after restoring the other shard to RF=2 so the RF=1 circuit breaker
	// has headroom, latency_sla soft-shrink must NEVER shrink RF=2 down to RF=1!
	clk.Advance(time.Second)
	reportN1()
	beforeSlowEvents := slowEvents.Load()
	if _, err := extSvc(n1.eng).SaveStep(ctx, id, "small-trigger", []byte(`"trigger"`)); err != nil {
		t.Fatalf("SaveStep small-trigger: %v", err)
	}
	waitUntil(t, 2*time.Second, "slow small-frame callback fired again", func() bool {
		return slowEvents.Load() > beforeSlowEvents
	})
	if row, _ := coord.Table().Shard(targetShardID); len(row.InSync) != 2 {
		t.Fatalf("latency_sla must never shrink RF=2 down to single-copy RF=1, got %+v", row.InSync)
	}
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
	grantLease(n1.replica, clk, 30*time.Second)

	delID := makeClusterRunID(900)
	if _, err := extCreate(ctx, n1.eng, makeClusterCreateState(delID, "recent-del-idem")); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := extSvc(n1.eng).Delete(ctx, delID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	// Promote node-2 via planned transfer -> must re-emit the recently deleted run's idempotency tombstone.
	curRow, _ := coord.Table().Shard(1)
	if err := n1.replica.ExecuteTransferPrimary(ctx, "node-2", curRow.Term); err != nil {
		t.Fatalf("ExecuteTransferPrimary: %v", err)
	}
	tbl2 := coord.Table()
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
	if got.RunID != delID.RunID || got.GlobalKey.Key != "recent-del-idem" {
		t.Fatalf("unexpected re-emitted tombstone: %+v", got)
	}
}

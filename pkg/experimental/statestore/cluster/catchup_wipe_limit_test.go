package cluster_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/raftcoord"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

func boolPtr(v bool) *bool { return &v }

func makeWipeLimitRunID(seq uint64) statev2.ID {
	var id ulid.ULID
	id[0] = byte(seq >> 24)
	id[1] = byte(seq >> 16)
	id[2] = byte(seq >> 8)
	id[3] = byte(seq)
	id[15] = byte(seq)
	return statev2.ID{
		RunID:      id,
		FunctionID: [16]byte{0x22, byte(seq)},
		Tenant: statev2.Tenant{
			AccountID: [16]byte{0x33},
			EnvID:     [16]byte{0x44},
			AppID:     [16]byte{0x55},
		},
	}
}

func makeWipeLimitCreateState(id statev2.ID, label string) statev2.CreateState {
	return statev2.CreateState{
		Metadata: statev2.Metadata{
			ID: id,
			Config: statev2.Config{
				FunctionVersion: 1,
				SpanID:          label,
				Idempotency:     label,
				RequestVersion:  1,
			},
			Metrics: statev2.RunMetrics{},
		},
		Events: []json.RawMessage{json.RawMessage(`{"name":"wipe-limit/` + label + `"}`)},
	}
}

type wipeLimitReplicaNode struct {
	id       string
	bootID   string
	addr     string
	eng      *engine.Engine
	walCoord *wal.NodeWALCoordinator
	replica  *cluster.Replica
}

func (n *wipeLimitReplicaNode) close() {
	n.replica.Stop()
	_ = n.eng.Close()
	_ = n.walCoord.Close()
}

func newWipeLimitReplicaNode(
	t *testing.T,
	shardID uint32,
	nodeID string,
	seed uint64,
	clk *sim.SimClock,
	coord cluster.Coordinator,
	mt *cluster.MemTransport,
	stallTimeout time.Duration,
) *wipeLimitReplicaNode {
	t.Helper()
	w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)),
		wal.WithClock(clk),
		wal.WithPerShardLSN(true),
		wal.WithSegmentBytes(4<<20),
	)
	require.NoError(t, err)
	walCoord := wal.NewNodeWALCoordinator(w, clk)
	reclaimer := cluster.NewDeferredReclaimer()
	eng, err := engine.New(
		engine.WithClock(clk),
		engine.WithShardID(shardID),
		engine.WithArenaBytes(32<<20),
		engine.WithMaxOverflowBytes(8<<20),
		engine.WithMaxRuns(1024),
		engine.WithColdStore(sim.NewSimFS(sim.NewRand(seed+100)), cold.WithSyncIO(true)),
		engine.WithSharedWAL(walCoord),
		engine.WithReclaimHookWithLSN(reclaimer.Hook),
		engine.WithCommitTracking(true),
		engine.WithStartFenced(true),
		engine.WithKeyTTL(24*time.Hour),
	)
	require.NoError(t, err)
	addr := fmt.Sprintf("%s-wl-s%d:9000", nodeID, shardID)
	bootID := "boot-" + nodeID
	rep, err := cluster.NewReplica(cluster.ReplicaConfig{
		ShardID:             shardID,
		Kind:                cluster.ShardKindRun,
		NodeID:              nodeID,
		BootID:              bootID,
		SelfAddr:            addr,
		Clock:               clk,
		WALCoord:            walCoord,
		Coordinator:         coord,
		Transport:           mt.Client(addr),
		Engine:              eng,
		DeferredReclaimer:   reclaimer,
		CatchupStallTimeout: stallTimeout,
	})
	require.NoError(t, err)
	mt.Register(addr, rep.HandleRPC)
	return &wipeLimitReplicaNode{
		id:       nodeID,
		bootID:   bootID,
		addr:     addr,
		eng:      eng,
		walCoord: walCoord,
		replica:  rep,
	}
}

type wipeLimitCluster struct {
	t       *testing.T
	ctx     context.Context
	clk     *sim.SimClock
	coord   *cluster.MemCoordinator
	mt      *cluster.MemTransport
	shardID uint32
	primary *wipeLimitReplicaNode
	f1      *wipeLimitReplicaNode
	f2      *wipeLimitReplicaNode
	row     cluster.ShardRow
}

func newWipeLimitCluster(t *testing.T, stallTimeout time.Duration) *wipeLimitCluster {
	t.Helper()
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_700_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := cluster.NewMemTransport(clk)

	const sid uint32 = 1
	n1 := newWipeLimitReplicaNode(t, sid, "node-1", 51001, clk, coord, mt, stallTimeout)
	t.Cleanup(n1.close)
	n2 := newWipeLimitReplicaNode(t, sid, "node-2", 52001, clk, coord, mt, stallTimeout)
	t.Cleanup(n2.close)
	n3 := newWipeLimitReplicaNode(t, sid, "node-3", 53001, clk, coord, mt, stallTimeout)
	t.Cleanup(n3.close)

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: n1.id, Addr: n1.addr, AZ: "az-a", BootID: n1.bootID},
			{ID: n2.id, Addr: n2.addr, AZ: "az-b", BootID: n2.bootID},
			{ID: n3.id, Addr: n3.addr, AZ: "az-c", BootID: n3.bootID},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, ok := tbl.Shard(sid)
	require.True(t, ok)

	all := []*wipeLimitReplicaNode{n1, n2, n3}
	var primary, f1, f2 *wipeLimitReplicaNode
	for _, n := range all {
		if n.id == row.Primary {
			primary = n
		} else if f1 == nil {
			f1 = n
		} else {
			f2 = n
		}
	}
	require.NotNil(t, primary)
	require.NotNil(t, f1)
	require.NotNil(t, f2)

	// Brand-new replicas start empty before any replication or catchup.
	require.False(t, f1.replica.HasLocalData())
	require.False(t, f2.replica.HasLocalData())

	// Shrink both followers out of InSync so primary commits independently and
	// both followers can exercise catchup paths.
	tbl1, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  row.Epoch,
		ExpectedTerm:   row.Term,
		ProposerNodeID: row.Primary,
		ProposerBootID: row.PrimaryBootID,
		NodeID:         f1.id,
	})
	require.NoError(t, err)
	row1, _ := tbl1.Shard(sid)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  row1.Epoch,
		ExpectedTerm:   row1.Term,
		ProposerNodeID: row1.Primary,
		ProposerBootID: row1.PrimaryBootID,
		NodeID:         f2.id,
	})
	require.NoError(t, err)
	row2, _ := tbl2.Shard(sid)

	require.NoError(t, primary.replica.ApplyTable(ctx, tbl2))
	sent := primary.replica.OnReportSent()
	primary.replica.OnReportAckTagged(row2.Term, row2.Epoch, sent, 5*time.Minute, clk.NowMS())

	// Write several runs and flush to cold BEFORE mounting followers so f1 and
	// f2 start genuinely empty (HasLocalData == false) and snapshots have cold blocks.
	for i := uint64(1); i <= 4; i++ {
		id := makeWipeLimitRunID(i)
		_, err := extCreate(ctx, primary.eng, makeWipeLimitCreateState(id, fmt.Sprintf("wl-%d", i)))
		require.NoError(t, err)
		require.NoError(t, primary.eng.FlushRun(id.RunID))
	}

	require.NoError(t, f1.replica.ApplyTable(ctx, tbl2))
	require.NoError(t, f2.replica.ApplyTable(ctx, tbl2))

	return &wipeLimitCluster{
		t:       t,
		ctx:     ctx,
		clk:     clk,
		coord:   coord,
		mt:      mt,
		shardID: sid,
		primary: primary,
		f1:      f1,
		f2:      f2,
		row:     row2,
	}
}

func (c *wipeLimitCluster) seedBothFollowersWithData() {
	c.t.Helper()
	// Run full catchup sequentially so both followers hold durable cold+WAL
	// local data regardless of whether live replication delivered the term barrier.
	require.NoError(c.t, c.f1.replica.RunFullCatchup(c.ctx, c.primary.addr, sim.NewSimFS(sim.NewRand(60001))))
	require.NoError(c.t, c.f2.replica.RunFullCatchup(c.ctx, c.primary.addr, sim.NewSimFS(sim.NewRand(60002))))
	require.True(c.t, c.f1.replica.HasLocalData(), "f1 must hold local data after initial catchup")
	require.True(c.t, c.f2.replica.HasLocalData(), "f2 must hold local data after initial catchup")
}

// TestCatchupStartReqHasLocalDataWireCompat verifies forward- and backward-
// compatible wire encoding for CatchupStartReqMsg.HasLocalData, ReportReply
// EmptyPeerShards JSON encoding, and ShardReport.LocalDataPresent fallback.
func TestCatchupStartReqHasLocalDataWireCompat(t *testing.T) {
	// Legacy frame from before HasLocalData (ends at PacePrewarm).
	oldReq, err := hex.DecodeString("07000000020000000000000003000000000000006300000000000000020000006e32070000006e323a3930303001000000000000000a00000000000000bc0a000000000000000000")
	require.NoError(t, err)

	base := cluster.CatchupStartReqMsg{
		ShardID:         7,
		Epoch:           2,
		Term:            3,
		SessionID:       99,
		FollowerID:      "n2",
		FollowerAddr:    "n2:9000",
		LocalTerm:       1,
		LocalLSN:        10,
		LocalPrefixHash: 0xabc,
	}

	// HasLocalData=false preserves exact legacy 5-byte extension.
	for _, stream := range []bool{false, true} {
		req := base
		req.SupportsDeltaStream = stream
		req.HasLocalData = false
		wire := cluster.EncodeCatchupStartReq(req)
		flag := byte(0)
		if stream {
			flag = 1
		}
		require.Equal(t, append(append([]byte(nil), oldReq...), 1, 0, 0, 0, flag), wire)
		dec, err := cluster.DecodeCatchupStartReq(wire)
		require.NoError(t, err)
		require.Equal(t, req, dec)
	}

	// HasLocalData=true round-trips with SupportsDeltaStream false and true,
	// tolerates unknown trailing bytes, and rejects any truncation inside the
	// extension block.
	for _, stream := range []bool{false, true} {
		req := base
		req.SupportsDeltaStream = stream
		req.HasLocalData = true
		wire := cluster.EncodeCatchupStartReq(req)
		dec, err := cluster.DecodeCatchupStartReq(wire)
		require.NoError(t, err)
		require.Equal(t, req, dec)

		trailing := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x42, 0x99}
		before := cluster.CodecTrailingBytesIgnored()
		decTrail, err := cluster.DecodeCatchupStartReq(append(append([]byte(nil), wire...), trailing...))
		require.NoError(t, err)
		require.Equal(t, req, decTrail)
		require.GreaterOrEqual(t, cluster.CodecTrailingBytesIgnored(), before+uint64(len(trailing)))

		// Cutting anywhere inside the extension header or body fails cleanly.
		extStart := len(oldReq)
		for cut := extStart + 1; cut < len(wire); cut++ {
			_, err := cluster.DecodeCatchupStartReq(wire[:cut])
			require.ErrorIs(t, err, cluster.ErrInvalidMessage, "cut=%d/%d", cut, len(wire))
		}
	}

	// ReportReply JSON wire round-trip with EmptyPeerShards.
	replyIn := cluster.ReportReply{
		TableVersion:    5,
		RaftLeaderNowMS: 1_760_700_000_000,
		LeaseTTL:        1500 * time.Millisecond,
		LeaderID:        "node-1",
		GrantedShards:   map[uint32]uint64{1: 2},
		EmptyPeerShards: map[uint32][]cluster.EmptyPeerShardInfo{
			1: {{NodeID: "node-3", ReportAge: 250 * time.Millisecond, LastReportMS: 1_760_699_999_750}},
		},
	}
	wireReply, err := cluster.EncodeReportResp(replyIn, nil)
	require.NoError(t, err)
	replyOut, err := cluster.DecodeReportResp(wireReply)
	require.NoError(t, err)
	require.Equal(t, replyIn, replyOut)

	// ShardReport.LocalDataPresent honors explicit HasLocalData and falls back
	// to LSN/PrefixHash watermarks when nil (rolling upgrade compat).
	require.False(t, (cluster.ShardReport{}).LocalDataPresent())
	require.True(t, (cluster.ShardReport{DurableLSN: 1}).LocalDataPresent())
	require.True(t, (cluster.ShardReport{AppliedLSN: 1}).LocalDataPresent())
	require.True(t, (cluster.ShardReport{CommittedLSN: 1}).LocalDataPresent())
	require.True(t, (cluster.ShardReport{PrefixHash: 0x1}).LocalDataPresent())
	require.False(t, (cluster.ShardReport{DurableLSN: 10, HasLocalData: boolPtr(false)}).LocalDataPresent())
	require.True(t, (cluster.ShardReport{HasLocalData: boolPtr(true)}).LocalDataPresent())
}

// TestCatchupWipeLimit_TwoDataBearingFollowersSerialized verifies that when
// two followers with local data request full snapshots concurrently, only ONE
// is admitted and the second is refused until the first completes — and that
// registerCatchupSession checks the limit BEFORE deleting any previous session.
func TestCatchupWipeLimit_TwoDataBearingFollowersSerialized(t *testing.T) {
	cl := newWipeLimitCluster(t, 5*time.Second)
	cl.seedBothFollowersWithData()

	// Give f2 an active delta session first so we prove a refused full-snapshot
	// request from f2 does NOT delete f2's existing previous session.
	f2Term, f2Dur, _, f2Hash := cl.f2.eng.WALState()
	require.Greater(t, f2Dur, uint64(0))
	f2DeltaResp := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:         cl.shardID,
		Epoch:           cl.row.Epoch,
		Term:            cl.row.Term,
		SessionID:       100,
		FollowerID:      cl.f2.id,
		FollowerAddr:    cl.f2.addr,
		LocalTerm:       f2Term,
		LocalLSN:        f2Dur,
		LocalPrefixHash: f2Hash,
		HasLocalData:    true,
	})
	require.True(t, f2DeltaResp.OK, "delta session for f2 must succeed: %s", f2DeltaResp.ErrMsg)
	require.True(t, f2DeltaResp.DeltaMode)

	// f1 (with local data) starts a full snapshot -> admitted (f2 is in delta
	// mode, not a full snapshot).
	f1FullResp := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         101,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.True(t, f1FullResp.OK, "first data-bearing full snapshot must be admitted: %s", f1FullResp.ErrMsg)
	require.False(t, f1FullResp.DeltaMode)

	// Observability: primary exposes f1 as the blocking replica and a valid since_ms.
	blk := cl.primary.replica.FullSnapshotBlockInfo()
	require.NotNil(t, blk)
	require.Equal(t, "active_full_snapshot", blk.Reason)
	require.Equal(t, cl.f1.id, blk.BlockedBy)
	require.Equal(t, cl.clk.NowMS(), blk.SinceMS)

	// While f1's full snapshot runs, f2 (with local data) requests a full
	// snapshot -> MUST be refused, and f2's existing delta session (100) MUST
	// remain untouched!
	f2FullRefused := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         102,
		FollowerID:        cl.f2.id,
		FollowerAddr:      cl.f2.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.False(t, f2FullRefused.OK, "second concurrent data-bearing full snapshot must be refused")
	require.Contains(t, f2FullRefused.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
	require.Contains(t, f2FullRefused.ErrMsg, "blocked_by="+cl.f1.id)
	require.Equal(t, 2, cl.primary.replica.ActiveCatchupSessions(), "f2's previous delta session must not be deleted on refusal")

	// Confirm f2's previous delta session 100 is still alive by completing it.
	donePrev := cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      f2DeltaResp.SessionID,
		FollowerID:     cl.f2.id,
		FollowerBootID: cl.f2.bootID,
		AppliedLSN:     f2DeltaResp.SnapLSN,
	})
	require.True(t, donePrev.OK, "f2's previous delta session must remain completable after full-start refusal: %s", donePrev.ErrMsg)

	// f2 running RunFullCatchup while f1's full session is active is refused
	// before wiping, leaving f2's local data completely intact.
	err := cl.f2.replica.RunFullCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(60100)))
	require.Error(t, err)
	require.Contains(t, err.Error(), cluster.ErrFullSnapshotLimit.Error())
	require.True(t, cl.f2.replica.HasLocalData(), "refused follower must retain its local data")

	// Complete f1's full snapshot session cleanly.
	doneF1 := cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      f1FullResp.SessionID,
		FollowerID:     cl.f1.id,
		FollowerBootID: cl.f1.bootID,
		AppliedLSN:     f1FullResp.SnapLSN,
	})
	require.True(t, doneF1.OK, "f1 CatchupDone failed: %s", doneF1.ErrMsg)
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo())

	// Now f2's full snapshot is admitted and succeeds!
	require.NoError(t, cl.f2.replica.RunFullCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(60101))))
	require.True(t, cl.f2.replica.HasLocalData())
}

// TestCatchupWipeLimit_DeltaFallbackToFullEnforcesLimit verifies the second
// enforcement point (promoteSessionToFull / setDeltaMode(false)): a delta
// attempt from a data-bearing follower that falls back to full snapshot is
// refused while another full snapshot is active or another peer is empty, and
// two concurrent delta fallbacks race-safely admit at most one full snapshot.
func TestCatchupWipeLimit_DeltaFallbackToFullEnforcesLimit(t *testing.T) {
	cl := newWipeLimitCluster(t, 5*time.Second)
	cl.seedBothFollowersWithData()

	// f1 starts an active full snapshot session.
	f1Full := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         201,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.True(t, f1Full.OK, f1Full.ErrMsg)

	// f2 sends a delta attempt with a mismatched PrefixHash so delta collection
	// fails and HandleCatchupStart hits promoteSessionToFull (setDeltaMode(false)).
	f2Fallback := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         202,
		FollowerID:        cl.f2.id,
		FollowerAddr:      cl.f2.addr,
		LocalTerm:         cl.row.Term,
		LocalLSN:          1,
		LocalPrefixHash:   0xdeadbeefcafebabe, // forces fallback to full snapshot
		NeedsFullSnapshot: false,
		HasLocalData:      true,
	})
	require.False(t, f2Fallback.OK, "delta-to-full fallback must be refused while f1 full snapshot is active")
	require.Contains(t, f2Fallback.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
	require.Contains(t, f2Fallback.ErrMsg, "blocked_by="+cl.f1.id)
	require.Equal(t, 1, cl.primary.replica.ActiveCatchupSessions(), "refused fallback session must be cleaned up")

	// Finish f1's session cleanly.
	doneF1 := cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      f1Full.SessionID,
		FollowerID:     cl.f1.id,
		FollowerBootID: cl.f1.bootID,
		AppliedLSN:     f1Full.SnapLSN,
	})
	require.True(t, doneF1.OK, doneF1.ErrMsg)

	// Concurrent delta-fallback race: BOTH f1 and f2 send mismatched-hash delta
	// requests concurrently; exactly ONE must succeed as a full snapshot and
	// the other must be refused with ErrFullSnapshotLimit.
	startBarrier := make(chan struct{})
	resps := make([]cluster.CatchupStartRespMsg, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startBarrier
		resps[0] = cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
			ShardID:         cl.shardID,
			Epoch:           cl.row.Epoch,
			Term:            cl.row.Term,
			SessionID:       203,
			FollowerID:      cl.f1.id,
			FollowerAddr:    cl.f1.addr,
			LocalTerm:       cl.row.Term,
			LocalLSN:        1,
			LocalPrefixHash: 0xbad0001,
			HasLocalData:    true,
		})
	}()
	go func() {
		defer wg.Done()
		<-startBarrier
		resps[1] = cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
			ShardID:         cl.shardID,
			Epoch:           cl.row.Epoch,
			Term:            cl.row.Term,
			SessionID:       204,
			FollowerID:      cl.f2.id,
			FollowerAddr:    cl.f2.addr,
			LocalTerm:       cl.row.Term,
			LocalLSN:        1,
			LocalPrefixHash: 0xbad0002,
			HasLocalData:    true,
		})
	}()
	close(startBarrier)
	wg.Wait()

	okCount := 0
	limitCount := 0
	var winner cluster.CatchupStartRespMsg
	var winnerID, winnerBoot string
	for i, r := range resps {
		if r.OK {
			okCount++
			require.False(t, r.DeltaMode)
			winner = r
			if i == 0 {
				winnerID, winnerBoot = cl.f1.id, cl.f1.bootID
			} else {
				winnerID, winnerBoot = cl.f2.id, cl.f2.bootID
			}
		} else {
			require.Contains(t, r.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
			limitCount++
		}
	}
	require.Equal(t, 1, okCount, "exactly one concurrent delta-fallback must be admitted")
	require.Equal(t, 1, limitCount, "the other concurrent delta-fallback must hit ErrFullSnapshotLimit")
	require.Equal(t, 1, cl.primary.replica.ActiveCatchupSessions())

	// Clean up winner.
	doneW := cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      winner.SessionID,
		FollowerID:     winnerID,
		FollowerBootID: winnerBoot,
		AppliedLSN:     winner.SnapLSN,
	})
	require.True(t, doneW.OK, doneW.ErrMsg)
}

// TestCatchupWipeLimit_DataLessFollowerAlwaysAdmitted verifies that a follower
// without local data (!HasLocalData) is always admitted immediately, even while
// another full snapshot is active AND another peer in the table reports empty.
func TestCatchupWipeLimit_DataLessFollowerAlwaysAdmitted(t *testing.T) {
	cl := newWipeLimitCluster(t, 5*time.Second)

	// Mark f2 as empty in primary's coordinator report summary AND start an
	// active full snapshot for f1.
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, cl.clk.MonoNow(), []cluster.EmptyPeerShardInfo{
		{NodeID: cl.f2.id, ReportAge: 10 * time.Millisecond, LastReportMS: cl.clk.NowMS() - 10},
	})
	f1Full := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         301,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      false,
	})
	require.True(t, f1Full.OK, "data-less f1 must be admitted even while f2 reports empty: %s", f1Full.ErrMsg)

	// f2 is also data-less (!HasLocalData): MUST be admitted immediately even
	// while f1's full snapshot session is actively running!
	f2Full := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         302,
		FollowerID:        cl.f2.id,
		FollowerAddr:      cl.f2.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      false,
	})
	require.True(t, f2Full.OK, "data-less f2 must be admitted even while f1 full snapshot runs: %s", f2Full.ErrMsg)

	// Meanwhile, a data-bearing follower is STILL refused.
	dataBearingRefused := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         303,
		FollowerID:        "node-4",
		FollowerAddr:      "node-4:9000",
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.False(t, dataBearingRefused.OK)
	require.Contains(t, dataBearingRefused.ErrMsg, cluster.ErrFullSnapshotLimit.Error())

	// Clean up.
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f1Full.SessionID, FollowerID: cl.f1.id, Abort: true,
	})
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f2Full.SessionID, FollowerID: cl.f2.id, Abort: true,
	})
}

// TestCatchupWipeLimit_EmptyPeerReportBlocksUntilRecoverLeaveOrStallTimeout
// verifies that another table replica reporting !HasLocalData (delivered via
// Coordinator.Report -> ReportReply.EmptyPeerShards -> OnEmptyPeerReport)
// blocks a data-bearing follower's full snapshot until that peer:
//  1. recovers local data (HasLocalData = true), OR
//  2. leaves the shard's table, OR
//  3. goes silent past CatchupStallTimeout.
//
// Also verifies a stale self-report never self-blocks the requesting follower.
func TestCatchupWipeLimit_EmptyPeerReportBlocksUntilRecoverLeaveOrStallTimeout(t *testing.T) {
	const stallTimeout = 2 * time.Second
	cl := newWipeLimitCluster(t, stallTimeout)
	cl.seedBothFollowersWithData()

	reportToCoord := func(n *wipeLimitReplicaNode, hasData bool) cluster.ReportReply {
		sr := n.replica.BuildReport()
		sr.HasLocalData = boolPtr(hasData)
		reply, err := cl.coord.Report(cl.ctx, cluster.NodeReport{
			NodeID:   n.id,
			BootID:   n.bootID,
			SentMono: cl.clk.MonoNow(),
			Shards:   map[uint32]cluster.ShardReport{cl.shardID: sr},
		})
		require.NoError(t, err)
		return reply
	}

	// f2 reports !HasLocalData; primary sends its report and gets EmptyPeerShards.
	_ = reportToCoord(cl.f2, false)
	cl.clk.Advance(50 * time.Millisecond)
	pReqStart := cl.clk.MonoNow()
	pReply := reportToCoord(cl.primary, true)
	require.Len(t, pReply.EmptyPeerShards[cl.shardID], 1)
	require.Equal(t, cl.f2.id, pReply.EmptyPeerShards[cl.shardID][0].NodeID)
	require.Equal(t, 50*time.Millisecond, pReply.EmptyPeerShards[cl.shardID][0].ReportAge)
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, pReqStart, pReply.EmptyPeerShards[cl.shardID])

	// Observability exposes f2 and its since_ms timestamp.
	blk := cl.primary.replica.FullSnapshotBlockInfo()
	require.NotNil(t, blk)
	require.Equal(t, "empty_peer", blk.Reason)
	require.Equal(t, cl.f2.id, blk.BlockedBy)
	require.Greater(t, blk.SinceMS, int64(0))
	firstSinceMS := blk.SinceMS

	// f1 (with local data) is refused while f2 reports empty.
	refused := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         401,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.False(t, refused.OK)
	require.Contains(t, refused.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
	require.Contains(t, refused.ErrMsg, "reason=empty_peer")
	require.Contains(t, refused.ErrMsg, "blocked_by="+cl.f2.id)

	// Self-report check: f2 itself requesting with HasLocalData=true (stale
	// empty report from before it recovered) is NOT blocked by itself.
	selfOK := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         402,
		FollowerID:        cl.f2.id,
		FollowerAddr:      cl.f2.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.True(t, selfOK.OK, "stale self empty report must not self-block: %s", selfOK.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      selfOK.SessionID,
		FollowerID:     cl.f2.id,
		FollowerBootID: cl.f2.bootID,
		AppliedLSN:     selfOK.SnapLSN,
	})

	// Subcase 1: Silent past CatchupStallTimeout stops blocking.
	// Advance to stallTimeout - 60ms (total age = 50ms + stallTimeout - 60ms < stallTimeout):
	// f2 must STILL block f1, and consecutive ReportReplies preserve firstSinceMS.
	cl.clk.Advance(stallTimeout - 60*time.Millisecond)
	pReqStart2 := cl.clk.MonoNow()
	pReply2 := reportToCoord(cl.primary, true)
	require.Len(t, pReply2.EmptyPeerShards[cl.shardID], 1)
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, pReqStart2, pReply2.EmptyPeerShards[cl.shardID])
	blk2 := cl.primary.replica.FullSnapshotBlockInfo()
	require.NotNil(t, blk2)
	require.Equal(t, firstSinceMS, blk2.SinceMS, "since_ms must stay anchored to first empty observation")

	stillRefused := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         403,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.False(t, stillRefused.OK, "silent peer below CatchupStallTimeout must still block")

	// Advance past CatchupStallTimeout -> f2 stops blocking even before next ReportReply!
	cl.clk.Advance(20 * time.Millisecond)
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo(), "silent peer past CatchupStallTimeout must stop blocking")
	admittedAfterStall := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         404,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.True(t, admittedAfterStall.OK, "f1 must be admitted once silent peer exceeds CatchupStallTimeout: %s", admittedAfterStall.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      admittedAfterStall.SessionID,
		FollowerID:     cl.f1.id,
		FollowerBootID: cl.f1.bootID,
		AppliedLSN:     admittedAfterStall.SnapLSN,
	})

	// Subcase 2: f2 reports empty again, then recovers (reports HasLocalData=true).
	_ = reportToCoord(cl.f2, false)
	pReqStart3 := cl.clk.MonoNow()
	pReply3 := reportToCoord(cl.primary, true)
	require.Len(t, pReply3.EmptyPeerShards[cl.shardID], 1)
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, pReqStart3, pReply3.EmptyPeerShards[cl.shardID])

	refusedAgain := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 405, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.False(t, refusedAgain.OK)

	_ = reportToCoord(cl.f2, true)
	pReqStart4 := cl.clk.MonoNow()
	pReply4 := reportToCoord(cl.primary, true)
	require.Empty(t, pReply4.EmptyPeerShards[cl.shardID])
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, pReqStart4, pReply4.EmptyPeerShards[cl.shardID])

	admittedRecovered := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 406, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.True(t, admittedRecovered.OK, "f1 must be admitted once f2 recovers data: %s", admittedRecovered.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: admittedRecovered.SessionID,
		FollowerID: cl.f1.id, FollowerBootID: cl.f1.bootID, AppliedLSN: admittedRecovered.SnapLSN,
	})

	// Subcase 3: f2 reports empty, then leaves the shard's table -> stops blocking immediately.
	_ = reportToCoord(cl.f2, false)
	pReqStart5 := cl.clk.MonoNow()
	pReply5 := reportToCoord(cl.primary, true)
	require.Len(t, pReply5.EmptyPeerShards[cl.shardID], 1)
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, pReqStart5, pReply5.EmptyPeerShards[cl.shardID])

	var tblRemoved *cluster.Table
	for range 8 {
		curRow, _ := cl.coord.Table().Shard(cl.shardID)
		if slices.Contains(curRow.InSync, cl.f2.id) {
			tblShrunk, err := cl.coord.Propose(cl.ctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        cl.shardID,
				ExpectedEpoch:  curRow.Epoch,
				ExpectedTerm:   curRow.Term,
				ProposerNodeID: curRow.Primary,
				ProposerBootID: curRow.PrimaryBootID,
				NodeID:         cl.f2.id,
			})
			if errors.Is(err, cluster.ErrEpochMismatch) {
				continue
			}
			require.NoError(t, err)
			curRow, _ = tblShrunk.Shard(cl.shardID)
		}
		var err error
		tblRemoved, err = cl.coord.Propose(cl.ctx, cluster.Command{
			Type:           cluster.CmdRemoveReplica,
			ShardID:        cl.shardID,
			ExpectedEpoch:  curRow.Epoch,
			ExpectedTerm:   curRow.Term,
			ProposerNodeID: curRow.Primary,
			ProposerBootID: curRow.PrimaryBootID,
			NodeID:         cl.f2.id,
		})
		if errors.Is(err, cluster.ErrEpochMismatch) {
			continue
		}
		require.NoError(t, err)
		break
	}
	require.NotNil(t, tblRemoved)
	require.NoError(t, cl.primary.replica.ApplyTable(cl.ctx, tblRemoved))

	// Even before a new ReportReply arrives, primary's table check stops blocking f2!
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo())
	// And coordinator's next ReportReply also excludes f2 immediately.
	pReply6 := reportToCoord(cl.primary, true)
	require.Empty(t, pReply6.EmptyPeerShards[cl.shardID])

	newRow, _ := tblRemoved.Shard(cl.shardID)
	admittedLeft := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: newRow.Epoch, Term: newRow.Term,
		SessionID: 407, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.True(t, admittedLeft.OK, "f1 must be admitted immediately when empty peer leaves table: %s", admittedLeft.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: admittedLeft.SessionID,
		FollowerID: cl.f1.id, FollowerBootID: cl.f1.bootID, AppliedLSN: admittedLeft.SnapLSN,
	})
}

// TestCatchupWipeLimit_DeltaCatchupNeverBlocked verifies that delta catchup is
// never limited even while another full snapshot runs and another peer reports
// having no local data.
func TestCatchupWipeLimit_DeltaCatchupNeverBlocked(t *testing.T) {
	cl := newWipeLimitCluster(t, 5*time.Second)
	cl.seedBothFollowersWithData()

	// Write one more run on primary so f2 needs a real non-empty WAL delta.
	id := makeWipeLimitRunID(500)
	_, err := extCreate(cl.ctx, cl.primary.eng, makeWipeLimitCreateState(id, "delta-while-full"))
	require.NoError(t, err)

	// Block full snapshots via BOTH an active full snapshot on f1 AND an empty
	// peer report for a third peer.
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, cl.clk.MonoNow(), []cluster.EmptyPeerShardInfo{
		{NodeID: cl.f1.id, ReportAge: 0, LastReportMS: cl.clk.NowMS()},
	})
	f1Full := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         501,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      false,
	})
	require.True(t, f1Full.OK, f1Full.ErrMsg)

	// f2 runs delta catchup -> MUST succeed without hitting the wipe limit!
	require.NoError(t, cl.f2.replica.RunCatchup(cl.ctx, cl.primary.addr, sim.NewSimFS(sim.NewRand(60501))))
	ok, err := cl.f2.eng.RecordExists(cl.ctx, id.RunID)
	require.NoError(t, err)
	require.True(t, ok, "f2 delta catchup must deliver the new run while full snapshot is active")

	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f1Full.SessionID, FollowerID: cl.f1.id, Abort: true,
	})
}

// TestCatchupWipeLimit_PreFirstReplyAndPostAbortHoldWindows verifies the single
// primary-side hold timestamp covering:
//  1. pre-first-reply window on a newly promoted primary (cleared immediately
//     when OnEmptyPeerReport arrives or when the short hold window elapses), and
//  2. post-abort cooldown window right after a full snapshot session ends
//     without completing (so another data-bearing follower cannot wipe before
//     the aborted follower's post-wipe report reaches the coordinator).
func TestCatchupWipeLimit_PreFirstReplyAndPostAbortHoldWindows(t *testing.T) {
	cl := newWipeLimitCluster(t, 5*time.Second)
	cl.seedBothFollowersWithData()

	// Part 1: Pre-first-reply hold window.
	cl.primary.replica.ArmFullSnapshotPreReportHold()
	blk := cl.primary.replica.FullSnapshotBlockInfo()
	require.NotNil(t, blk)
	require.Equal(t, "awaiting_peer_report", blk.Reason)

	refusedPre := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 601, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.False(t, refusedPre.OK)
	require.Contains(t, refusedPre.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
	require.Contains(t, refusedPre.ErrMsg, "reason=awaiting_peer_report")

	// Data-less follower is STILL admitted immediately during pre-first-reply hold.
	emptyOK := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 602, FollowerID: cl.f2.id, FollowerAddr: cl.f2.addr,
		NeedsFullSnapshot: true, HasLocalData: false,
	})
	require.True(t, emptyOK.OK, emptyOK.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: emptyOK.SessionID,
		FollowerID: cl.f2.id, FollowerBootID: cl.f2.bootID, AppliedLSN: emptyOK.SnapLSN,
	})

	// Fresh OnEmptyPeerReport clears awaiting_peer_report immediately.
	cl.primary.replica.OnEmptyPeerReport(cl.row.Term, cl.clk.MonoNow(), nil)
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo())

	// Part 2: Post-abort hold window.
	// f1 starts a full snapshot (OK: true, startReady=true), then aborts.
	f1Start := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 603, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.True(t, f1Start.OK, f1Start.ErrMsg)
	abortResp := cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f1Start.SessionID, FollowerID: cl.f1.id, Abort: true,
	})
	require.True(t, abortResp.OK)

	// Immediately after f1 aborts (before any coordinator report), f2 (with
	// local data) MUST be blocked by recent_full_snapshot_abort.
	blkAbort := cl.primary.replica.FullSnapshotBlockInfo()
	require.NotNil(t, blkAbort)
	require.Equal(t, "recent_full_snapshot_abort", blkAbort.Reason)
	require.Equal(t, cl.f1.id, blkAbort.BlockedBy)
	require.Greater(t, blkAbort.SinceMS, int64(0))

	f2Blocked := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 604, FollowerID: cl.f2.id, FollowerAddr: cl.f2.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.False(t, f2Blocked.OK)
	require.Contains(t, f2Blocked.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
	require.Contains(t, f2Blocked.ErrMsg, "reason=recent_full_snapshot_abort")
	require.Contains(t, f2Blocked.ErrMsg, "blocked_by="+cl.f1.id)

	// f1 itself retrying is NOT blocked by its own post-abort hold, and when f1
	// completes cleanly the post-abort hold clears immediately.
	f1Retry := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 605, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.True(t, f1Retry.OK, "aborted follower retrying itself must not be self-blocked: %s", f1Retry.ErrMsg)
	doneF1Retry := cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f1Retry.SessionID,
		FollowerID: cl.f1.id, FollowerBootID: cl.f1.bootID, AppliedLSN: f1Retry.SnapLSN,
	})
	require.True(t, doneF1Retry.OK, doneF1Retry.ErrMsg)
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo(), "clean completion by aborted follower must clear post-abort hold")

	// Also verify time-based expiry when the aborted follower does not retry:
	// f1 starts and aborts again -> f2 is blocked -> advancing past hold window unblocks f2.
	f1Start2 := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 606, FollowerID: cl.f1.id, FollowerAddr: cl.f1.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.True(t, f1Start2.OK, f1Start2.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f1Start2.SessionID, FollowerID: cl.f1.id, Abort: true,
	})
	require.NotNil(t, cl.primary.replica.FullSnapshotBlockInfo())
	f2Blocked2 := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 607, FollowerID: cl.f2.id, FollowerAddr: cl.f2.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.False(t, f2Blocked2.OK)

	// Once the short post-abort hold expires (and f1 has not reported empty),
	// f2 is admitted.
	cl.clk.Advance(2 * time.Second)
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo())
	f2Admitted := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID: cl.shardID, Epoch: cl.row.Epoch, Term: cl.row.Term,
		SessionID: 608, FollowerID: cl.f2.id, FollowerAddr: cl.f2.addr,
		NeedsFullSnapshot: true, HasLocalData: true,
	})
	require.True(t, f2Admitted.OK, f2Admitted.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID: cl.shardID, SessionID: f2Admitted.SessionID,
		FollowerID: cl.f2.id, FollowerBootID: cl.f2.bootID, AppliedLSN: f2Admitted.SnapLSN,
	})
}

// TestCatchupWipeLimit_EndToEndThreeNodeSendReportAndDebug verifies the full
// production call graph end-to-end across 3 cluster.Nodes:
//   - Follower Node.SendReport advertises HasLocalData=false immediately after
//     WipeForInstall().
//   - Primary Node.SendReport receives ReportReply.EmptyPeerShards and forwards
//     it to Replica.OnEmptyPeerReport.
//   - Primary Node.ShardDebug (/debug/shards) exposes FullSnapshotBlock with
//     blocking replica and since_ms.
//   - Second data-bearing follower's full snapshot is refused without wiping
//     while the first follower is installing, and succeeds once the first
//     follower finishes and reports HasLocalData=true.
func TestCatchupWipeLimit_EndToEndThreeNodeSendReportAndDebug(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_700_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	newNode := func(id string, seed uint64) *cluster.Node {
		addr := id + "-e2e:9000"
		n, err := cluster.NewNode(cluster.NodeConfig{
			NodeID:      id,
			BootID:      "boot-" + id,
			Addr:        addr,
			AZ:          "az-" + id,
			Clock:       clk,
			Coordinator: coord,
			Transport:   mt.Client(addr),
			WALFS:       sim.NewSimFS(sim.NewRand(seed)),
			ShardFSFactory: func(uint32, cluster.ShardKind) (sys.FileStore, sys.FileStore, sys.FileStore, error) {
				// Return nil catchupFS so Node's background maybeStartCatchup is
				// disabled and this test drives RunFullCatchup deterministically.
				return sim.NewSimFS(sim.NewRand(seed + 10)), nil, nil, nil
			},
			ReportInterval:   24 * time.Hour, // driven deterministically via SendReport
			KeyTTL:           24 * time.Hour,
			RunArenaBytes:    16 << 20,
			RunMaxRuns:       1024,
			RunMaintInterval: -1,
		})
		require.NoError(t, err)
		mt.Register(addr, n.HandleRPC)
		t.Cleanup(func() { _ = n.Close() })
		return n
	}

	n1 := newNode("node-1", 71001)
	n2 := newNode("node-2", 72001)
	n3 := newNode("node-3", 73001)

	const sid uint32 = 1
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: "node-1-e2e:9000", AZ: "az-node-1", BootID: "boot-node-1"},
			{ID: "node-2", Addr: "node-2-e2e:9000", AZ: "az-node-2", BootID: "boot-node-2"},
			{ID: "node-3", Addr: "node-3-e2e:9000", AZ: "az-node-3", BootID: "boot-node-3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	row, _ := tbl.Shard(sid)

	byID := map[string]*cluster.Node{"node-1": n1, "node-2": n2, "node-3": n3}
	primNode := byID[row.Primary]
	var f1Node, f2Node *cluster.Node
	var f1ID, f2ID string
	for _, id := range []string{"node-1", "node-2", "node-3"} {
		if id == row.Primary {
			continue
		}
		if f1Node == nil {
			f1Node, f1ID = byID[id], id
		} else {
			f2Node, f2ID = byID[id], id
		}
	}

	// Mount followers first so primary's term barrier commits immediately on
	// ReconcileTable, then send reports so primary receives its lease and opens.
	for _, n := range []*cluster.Node{f1Node, f2Node, primNode} {
		require.NoError(t, n.ReconcileTable(ctx, tbl))
	}
	for _, n := range []*cluster.Node{f1Node, f2Node, primNode} {
		_, err := n.SendReport(ctx)
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		r := primNode.Replica(sid)
		return r != nil && r.IsOpen() && !primNode.Engine(sid).IsFenced()
	}, 5*time.Second, 10*time.Millisecond)

	// Write runs on primary (replicated to both in-sync followers) and flush so
	// both followers hold durable local data and primary has cold blocks.
	primRep := primNode.Replica(sid)
	require.NotNil(t, primRep)
	primEng := primNode.Engine(sid)
	require.NotNil(t, primEng)
	for i := uint64(1); i <= 4; i++ {
		id := makeWipeLimitRunID(800 + i)
		_, err := extCreate(ctx, primEng, makeWipeLimitCreateState(id, fmt.Sprintf("e2e-%d", i)))
		require.NoError(t, err)
		require.NoError(t, primEng.FlushRun(id.RunID))
	}

	// Shrink both followers out of InSync so we can trigger full snapshots.
	curRow, ok := coord.Table().Shard(sid)
	require.True(t, ok)
	tbl1, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdShrinkInSync, ShardID: sid, ExpectedEpoch: curRow.Epoch, ExpectedTerm: curRow.Term,
		ProposerNodeID: curRow.Primary, ProposerBootID: curRow.PrimaryBootID, NodeID: f1ID,
	})
	require.NoError(t, err)
	r1, _ := tbl1.Shard(sid)
	tbl2, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdShrinkInSync, ShardID: sid, ExpectedEpoch: r1.Epoch, ExpectedTerm: r1.Term,
		ProposerNodeID: r1.Primary, ProposerBootID: r1.PrimaryBootID, NodeID: f2ID,
	})
	require.NoError(t, err)
	for _, n := range []*cluster.Node{primNode, f1Node, f2Node} {
		require.NoError(t, n.ReconcileTable(ctx, tbl2))
		_, err := n.SendReport(ctx)
		require.NoError(t, err)
	}

	require.True(t, f1Node.Replica(sid).HasLocalData())
	require.True(t, f2Node.Replica(sid).HasLocalData())

	// Intercept f1's first cold-block chunk RPC so f1 pauses right AFTER
	// WipeForInstall() while its full snapshot is in progress.
	chunkEntered := make(chan struct{})
	releaseChunk := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	unblockChunk := func() { releaseOnce.Do(func() { close(releaseChunk) }) }
	defer unblockChunk()
	f1Addr := f1ID + "-e2e:9000"
	primAddr := row.Primary + "-e2e:9000"
	mt.SetDropHook(func(from, to string, msgID uint8, _ []byte, _ bool) error {
		if from == f1Addr && to == primAddr && msgID == cluster.MsgCatchupBlockChunkReq {
			enteredOnce.Do(func() { close(chunkEntered) })
			<-releaseChunk
		}
		return nil
	})

	f1Done := make(chan error, 1)
	go func() {
		f1Done <- f1Node.Replica(sid).RunFullCatchup(ctx, primAddr, sim.NewSimFS(sim.NewRand(74001)))
	}()

	select {
	case <-chunkEntered:
	case err := <-f1Done:
		t.Fatalf("f1 catchup exited before chunk transfer: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for f1 to enter chunk transfer")
	}

	// f1 has wiped its local data! Verify f1.SendReport advertises HasLocalData=false,
	// and primary.SendReport receives EmptyPeerShards[sid] containing f1.
	require.False(t, f1Node.Replica(sid).HasLocalData(), "f1 must report HasLocalData=false after WipeForInstall")
	_, err = f1Node.SendReport(ctx)
	require.NoError(t, err)
	pReply, err := primNode.SendReport(ctx)
	require.NoError(t, err)
	require.Len(t, pReply.EmptyPeerShards[sid], 1)
	require.Equal(t, f1ID, pReply.EmptyPeerShards[sid][0].NodeID)

	// /debug/shards (ShardDebug) on primary exposes the blocking replica & since_ms.
	sd, ok := primNode.ShardDebug(sid)
	require.True(t, ok)
	require.NotNil(t, sd.FullSnapshotBlock)
	require.Equal(t, f1ID, sd.FullSnapshotBlock.BlockedBy)
	require.Greater(t, sd.FullSnapshotBlock.SinceMS, int64(0))

	// f2 (which still has local data) attempts RunFullCatchup -> MUST be refused
	// with ErrFullSnapshotLimit and retain all local data!
	f2Err := f2Node.Replica(sid).RunFullCatchup(ctx, primAddr, sim.NewSimFS(sim.NewRand(74002)))
	require.Error(t, f2Err)
	require.True(t, strings.Contains(f2Err.Error(), cluster.ErrFullSnapshotLimit.Error()), "unexpected err: %v", f2Err)
	require.True(t, f2Node.Replica(sid).HasLocalData(), "f2 must keep its local data when refused")

	// Let f1 finish its full snapshot install.
	unblockChunk()
	mt.SetDropHook(nil)
	require.NoError(t, <-f1Done)
	require.True(t, f1Node.Replica(sid).HasLocalData(), "f1 must have local data after install completes")

	// Both f1 and primary send fresh reports -> EmptyPeerShards and ShardDebug block clear!
	_, err = f1Node.SendReport(ctx)
	require.NoError(t, err)
	pReplyAfter, err := primNode.SendReport(ctx)
	require.NoError(t, err)
	require.Empty(t, pReplyAfter.EmptyPeerShards[sid])

	sdAfter, ok := primNode.ShardDebug(sid)
	require.True(t, ok)
	require.Nil(t, sdAfter.FullSnapshotBlock)

	// Now f2's full snapshot succeeds!
	require.NoError(t, f2Node.Replica(sid).RunFullCatchup(ctx, primAddr, sim.NewSimFS(sim.NewRand(74003))))
	require.True(t, f2Node.Replica(sid).HasLocalData())
	_ = f2ID
}

// TestCatchupWipeLimit_RaftCoordinatorReportReply verifies that
// RaftCoordinator.Report populates ReportReply.EmptyPeerShards with report age
// and clears it when the peer recovers or leaves the table.
func TestCatchupWipeLimit_RaftCoordinatorReportReply(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_760_700_000, 0))
	_, trans := raftcoord.NewInmemTransport("raft-wl-1")
	coord, err := raftcoord.New(raftcoord.Config{
		ID:            "node-1",
		Addr:          "node-1:9000",
		RaftAddr:      "raft-wl-1",
		InMemory:      true,
		Clock:         clk,
		RaftTransport: trans,
		Peers: []raftcoord.Peer{
			{ID: "node-1", RaftAddr: "raft-wl-1", Addr: "node-1:9000", Voter: true},
		},
		TuneRaft: func(conf *raft.Config) {
			conf.HeartbeatTimeout = 50 * time.Millisecond
			conf.ElectionTimeout = 50 * time.Millisecond
			conf.LeaderLeaseTimeout = 50 * time.Millisecond
			conf.CommitTimeout = 5 * time.Millisecond
		},
	})
	require.NoError(t, err)
	defer func() { _ = coord.Close() }()

	require.Eventually(t, coord.IsLeader, 5*time.Second, 10*time.Millisecond)

	const sid uint32 = 1
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-1", Addr: "node-1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "node-2", Addr: "node-2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "node-3", Addr: "node-3:9000", AZ: "az-c", BootID: "b3"},
		},
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, ok := tbl.Shard(sid)
	require.True(t, ok)

	primID := sr.Primary
	primBoot := tbl.Nodes[primID].BootID
	var peerID, peerBoot string
	for _, id := range sr.Replicas {
		if id != primID {
			peerID = id
			peerBoot = tbl.Nodes[id].BootID
			break
		}
	}

	// Peer reports !HasLocalData.
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID:   peerID,
		BootID:   peerBoot,
		SentMono: clk.MonoNow(),
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, HasLocalData: boolPtr(false)},
		},
	})
	require.NoError(t, err)

	clk.Advance(120 * time.Millisecond)

	// Primary reports and receives peerID in ReportReply.EmptyPeerShards with ReportAge=120ms.
	reply, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   primID,
		BootID:   primBoot,
		SentMono: clk.MonoNow(),
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, DurableLSN: 5, HasLocalData: boolPtr(true)},
		},
	})
	require.NoError(t, err)
	require.Len(t, reply.EmptyPeerShards[sid], 1)
	require.Equal(t, peerID, reply.EmptyPeerShards[sid][0].NodeID)
	require.Equal(t, 120*time.Millisecond, reply.EmptyPeerShards[sid][0].ReportAge)
	require.Equal(t, clk.NowMS()-120, reply.EmptyPeerShards[sid][0].LastReportMS)

	// Peer recovers local data -> ReportReply clears EmptyPeerShards.
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID:   peerID,
		BootID:   peerBoot,
		SentMono: clk.MonoNow(),
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, DurableLSN: 5, HasLocalData: boolPtr(true)},
		},
	})
	require.NoError(t, err)

	reply2, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   primID,
		BootID:   primBoot,
		SentMono: clk.MonoNow(),
		Shards: map[uint32]cluster.ShardReport{
			sid: {ShardID: sid, DurableLSN: 5, HasLocalData: boolPtr(true)},
		},
	})
	require.NoError(t, err)
	require.Empty(t, reply2.EmptyPeerShards[sid])
}

type rejectTransferOnceCoord struct {
	cluster.Coordinator
	mu        sync.Mutex
	rejecting bool
}

func (c *rejectTransferOnceCoord) Propose(ctx context.Context, cmd cluster.Command) (*cluster.Table, error) {
	if cmd.Type == cluster.CmdTransferPrimary {
		c.mu.Lock()
		rej := c.rejecting
		c.rejecting = false
		c.mu.Unlock()
		if rej {
			return nil, fmt.Errorf("injected transfer rejection")
		}
	}
	return c.Coordinator.Propose(ctx, cmd)
}

// TestCatchupWipeLimit_SameTermAbortAllCatchupSessionsReArmsHold verifies P1-1:
// when a same-term transfer abort triggers abortAllCatchupSessions on the primary:
//  1. If f1 had an active full snapshot (startReady==true), abortAllCatchupSessions
//     arms recent_full_snapshot_abort for f1 instead of wiping the hold, so f2
//     is refused even if an early stale ReportReply with empty peers arrives.
//  2. If f1 was already reported empty (no active full session), abortAllCatchupSessions
//     resets seenTerm / reportSeenTerm / hasReportReply so the pre-report hold
//     (awaiting_peer_report) re-arms at the same term until a fresh report arrives.
func TestCatchupWipeLimit_SameTermAbortAllCatchupSessionsReArmsHold(t *testing.T) {
	setupCluster := func(t *testing.T) (*sim.SimClock, *rejectTransferOnceCoord, *cluster.MemTransport, *wipeLimitReplicaNode, *wipeLimitReplicaNode, *wipeLimitReplicaNode, uint32, *sync.Mutex, *int) {
		t.Helper()
		ctx := context.Background()
		clk := sim.NewSimClock(time.Unix(1_760_700_000, 0))
		memCoord := cluster.NewMemCoordinator(clk)
		t.Cleanup(func() { _ = memCoord.Close() })
		coord := &rejectTransferOnceCoord{Coordinator: memCoord}
		mt := cluster.NewMemTransport(clk)

		var wakeMu sync.Mutex
		wakeCalls := 0
		newNode := func(id string, seed uint64, withWake bool) *wipeLimitReplicaNode {
			w, err := wal.Open(sim.NewSimFS(sim.NewRand(seed)),
				wal.WithClock(clk),
				wal.WithPerShardLSN(true),
				wal.WithSegmentBytes(4<<20),
			)
			require.NoError(t, err)
			walCoord := wal.NewNodeWALCoordinator(w, clk)
			reclaimer := cluster.NewDeferredReclaimer()
			eng, err := engine.New(
				engine.WithClock(clk),
				engine.WithShardID(1),
				engine.WithArenaBytes(32<<20),
				engine.WithMaxOverflowBytes(8<<20),
				engine.WithMaxRuns(1024),
				engine.WithColdStore(sim.NewSimFS(sim.NewRand(seed+100)), cold.WithSyncIO(true)),
				engine.WithSharedWAL(walCoord),
				engine.WithReclaimHookWithLSN(reclaimer.Hook),
				engine.WithCommitTracking(true),
				engine.WithStartFenced(true),
				engine.WithKeyTTL(24*time.Hour),
			)
			require.NoError(t, err)
			addr := fmt.Sprintf("%s-st:9000", id)
			bootID := "boot-" + id
			cfg := cluster.ReplicaConfig{
				ShardID:             1,
				Kind:                cluster.ShardKindRun,
				NodeID:              id,
				BootID:              bootID,
				SelfAddr:            addr,
				Clock:               clk,
				WALCoord:            walCoord,
				Coordinator:         coord,
				Transport:           mt.Client(addr),
				Engine:              eng,
				DeferredReclaimer:   reclaimer,
				CatchupStallTimeout: 5 * time.Second,
			}
			if withWake {
				cfg.WakeReport = func() {
					wakeMu.Lock()
					wakeCalls++
					wakeMu.Unlock()
				}
			}
			rep, err := cluster.NewReplica(cfg)
			require.NoError(t, err)
			mt.Register(addr, rep.HandleRPC)
			node := &wipeLimitReplicaNode{
				id: id, bootID: bootID, addr: addr, eng: eng, walCoord: walCoord, replica: rep,
			}
			t.Cleanup(node.close)
			return node
		}

		n1 := newNode("node-1", 81001, true)
		n2 := newNode("node-2", 82001, true)
		n3 := newNode("node-3", 83001, true)

		tbl, err := coord.Propose(ctx, cluster.Command{
			Type: cluster.CmdInit,
			Nodes: []cluster.NodeRow{
				{ID: n1.id, Addr: n1.addr, AZ: "az-a", BootID: n1.bootID},
				{ID: n2.id, Addr: n2.addr, AZ: "az-b", BootID: n2.bootID},
				{ID: n3.id, Addr: n3.addr, AZ: "az-c", BootID: n3.bootID},
			},
			RF:           3,
			NumRunShards: 1,
		})
		require.NoError(t, err)
		row, ok := tbl.Shard(1)
		require.True(t, ok)

		all := []*wipeLimitReplicaNode{n1, n2, n3}
		var prim, f1, f2 *wipeLimitReplicaNode
		for _, n := range all {
			if n.id == row.Primary {
				prim = n
			} else if f1 == nil {
				f1 = n
			} else {
				f2 = n
			}
		}

		// Keep f2 in InSync (so ExecuteTransferPrimary targeting f2 enters
		// enterFencedTransferFollower -> abortAllCatchupSessions), and shrink f1.
		tbl1, err := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdShrinkInSync,
			ShardID:        1,
			ExpectedEpoch:  row.Epoch,
			ExpectedTerm:   row.Term,
			ProposerNodeID: row.Primary,
			ProposerBootID: row.PrimaryBootID,
			NodeID:         f1.id,
		})
		require.NoError(t, err)
		row1, _ := tbl1.Shard(1)

		require.NoError(t, f2.replica.ApplyTable(ctx, tbl1))
		require.NoError(t, prim.replica.ApplyTable(ctx, tbl1))
		sent := prim.replica.OnReportSent()
		prim.replica.OnReportAckTagged(row1.Term, row1.Epoch, sent, 5*time.Minute, clk.NowMS())
		require.Eventually(t, func() bool { return prim.replica.IsOpen() }, 5*time.Second, 5*time.Millisecond)

		for i := uint64(1); i <= 2; i++ {
			id := makeWipeLimitRunID(900 + i)
			_, err := extCreate(ctx, prim.eng, makeWipeLimitCreateState(id, fmt.Sprintf("st-%d", i)))
			require.NoError(t, err)
			require.NoError(t, prim.eng.FlushRun(id.RunID))
		}
		// Deliver an initial clean peer report at row1.Term so seenTerm == reportSeenTerm == row1.Term
		// before seeding f1 via RunFullCatchup.
		prim.replica.OnEmptyPeerReport(row1.Term, clk.MonoNow(), nil)
		require.Nil(t, prim.replica.FullSnapshotBlockInfo())

		require.NoError(t, f1.replica.ApplyTable(ctx, tbl1))
		require.NoError(t, f1.replica.RunFullCatchup(ctx, prim.addr, sim.NewSimFS(sim.NewRand(84001))))
		require.True(t, f1.replica.HasLocalData())
		require.True(t, f2.replica.HasLocalData())

		return clk, coord, mt, prim, f1, f2, 1, &wakeMu, &wakeCalls
	}

	triggerSameTermTransferAbort := func(t *testing.T, clk *sim.SimClock, coord *rejectTransferOnceCoord, prim, target *wipeLimitReplicaNode, sid uint32) cluster.ShardRow {
		t.Helper()
		ctx := context.Background()
		rowBefore, ok := coord.Table().Shard(sid)
		require.True(t, ok)

		coord.mu.Lock()
		coord.rejecting = true
		coord.mu.Unlock()

		// ExecuteTransferPrimary fences prim, calls abortAllCatchupSessions,
		// fails CmdTransferPrimary, confirms abort at the SAME term, and restores prim!
		err := prim.replica.ExecuteTransferPrimary(ctx, target.id, rowBefore.Term)
		require.Error(t, err)

		rowAfter, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		require.Equal(t, rowBefore.Term, rowAfter.Term, "aborted transfer must stay on the same term")
		require.Greater(t, rowAfter.Epoch, rowBefore.Epoch, "abort confirmation bumps epoch")

		require.NoError(t, prim.replica.ApplyTable(ctx, coord.Table()))
		clk.Advance(time.Millisecond)
		sent := prim.replica.OnReportSent()
		prim.replica.OnReportAckTagged(rowAfter.Term, rowAfter.Epoch, sent, 5*time.Minute, clk.NowMS())
		require.Eventually(t, func() bool { return prim.replica.IsOpen() }, 5*time.Second, 5*time.Millisecond)
		return rowAfter
	}

	t.Run("active_full_session_aborted_arms_post_abort_hold", func(t *testing.T) {
		clk, coord, _, prim, f1, f2, sid, _, _ := setupCluster(t)
		ctx := context.Background()
		row, _ := coord.Table().Shard(sid)

		// f1 starts an active full snapshot (startReady == true).
		f1Start := prim.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
			ShardID: sid, Epoch: row.Epoch, Term: row.Term,
			SessionID: 901, FollowerID: f1.id, FollowerAddr: f1.addr,
			NeedsFullSnapshot: true, HasLocalData: true,
		})
		require.True(t, f1Start.OK, f1Start.ErrMsg)

		// Same-term transfer abort calls abortAllCatchupSessions while f1's full
		// snapshot is in flight!
		rowAfter := triggerSameTermTransferAbort(t, clk, coord, prim, f2, sid)

		// Immediately after same-term restore, f2 MUST be blocked by
		// recent_full_snapshot_abort for f1 (NOT bypassed!).
		blk := prim.replica.FullSnapshotBlockInfo()
		require.NotNil(t, blk)
		require.Equal(t, "recent_full_snapshot_abort", blk.Reason)
		require.Equal(t, f1.id, blk.BlockedBy)

		// Even if an early stale ReportReply (peers=nil) arrives before f1 reports
		// empty, recent_full_snapshot_abort MUST remain intact and block f2!
		prim.replica.OnEmptyPeerReport(rowAfter.Term, clk.MonoNow(), nil)
		f2Refused := prim.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
			ShardID: sid, Epoch: rowAfter.Epoch, Term: rowAfter.Term,
			SessionID: 902, FollowerID: f2.id, FollowerAddr: f2.addr,
			NeedsFullSnapshot: true, HasLocalData: true,
		})
		require.False(t, f2Refused.OK, "f2 must be refused by post-abort hold after same-term abortAllCatchupSessions")
		require.Contains(t, f2Refused.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
		require.Contains(t, f2Refused.ErrMsg, "reason=recent_full_snapshot_abort")
		require.Contains(t, f2Refused.ErrMsg, "blocked_by="+f1.id)

		// f1 itself retrying is allowed and clears the hold upon clean completion.
		f1Retry := prim.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
			ShardID: sid, Epoch: rowAfter.Epoch, Term: rowAfter.Term,
			SessionID: 903, FollowerID: f1.id, FollowerAddr: f1.addr,
			NeedsFullSnapshot: true, HasLocalData: true,
		})
		require.True(t, f1Retry.OK, f1Retry.ErrMsg)
		doneF1 := prim.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
			ShardID: sid, SessionID: f1Retry.SessionID,
			FollowerID: f1.id, FollowerBootID: f1.bootID, AppliedLSN: f1Retry.SnapLSN,
		})
		require.True(t, doneF1.OK, doneF1.ErrMsg)
		require.Nil(t, prim.replica.FullSnapshotBlockInfo())
	})

	t.Run("reported_empty_peer_rearms_pre_report_hold_at_same_term", func(t *testing.T) {
		clk, coord, _, prim, f1, f2, sid, _, _ := setupCluster(t)
		ctx := context.Background()
		row, _ := coord.Table().Shard(sid)

		// f1 was already reported empty at row.Term (no active full session).
		prim.replica.OnEmptyPeerReport(row.Term, clk.MonoNow(), []cluster.EmptyPeerShardInfo{
			{NodeID: f1.id, ReportAge: 10 * time.Millisecond, LastReportMS: clk.NowMS() - 10},
		})
		blkBefore := prim.replica.FullSnapshotBlockInfo()
		require.NotNil(t, blkBefore)
		require.Equal(t, "empty_peer", blkBefore.Reason)

		// Same-term transfer abort calls abortAllCatchupSessions, clearing
		// st.emptyPeers AND resetting seenTerm/reportSeenTerm/hasReportReply.
		rowAfter := triggerSameTermTransferAbort(t, clk, coord, prim, f2, sid)

		// Before any fresh OnEmptyPeerReport arrives, f2 MUST be blocked by
		// awaiting_peer_report (not bypassed at the same term!).
		f2Refused := prim.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
			ShardID: sid, Epoch: rowAfter.Epoch, Term: rowAfter.Term,
			SessionID: 910, FollowerID: f2.id, FollowerAddr: f2.addr,
			NeedsFullSnapshot: true, HasLocalData: true,
		})
		require.False(t, f2Refused.OK, "f2 must be refused by re-armed awaiting_peer_report at same term")
		require.Contains(t, f2Refused.ErrMsg, cluster.ErrFullSnapshotLimit.Error())
		require.Contains(t, f2Refused.ErrMsg, "reason=awaiting_peer_report")

		// Fresh report re-delivers f1 as empty -> f2 stays blocked under empty_peer.
		prim.replica.OnEmptyPeerReport(rowAfter.Term, clk.MonoNow(), []cluster.EmptyPeerShardInfo{
			{NodeID: f1.id, ReportAge: 5 * time.Millisecond, LastReportMS: clk.NowMS() - 5},
		})
		f2StillBlocked := prim.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
			ShardID: sid, Epoch: rowAfter.Epoch, Term: rowAfter.Term,
			SessionID: 911, FollowerID: f2.id, FollowerAddr: f2.addr,
			NeedsFullSnapshot: true, HasLocalData: true,
		})
		require.False(t, f2StillBlocked.OK)
		require.Contains(t, f2StillBlocked.ErrMsg, "reason=empty_peer")
		require.Contains(t, f2StillBlocked.ErrMsg, "blocked_by="+f1.id)

		// Once f1 recovers and a clean report arrives, f2 is admitted.
		prim.replica.OnEmptyPeerReport(rowAfter.Term, clk.MonoNow(), nil)
		f2Admitted := prim.replica.HandleCatchupStart(ctx, cluster.CatchupStartReqMsg{
			ShardID: sid, Epoch: rowAfter.Epoch, Term: rowAfter.Term,
			SessionID: 912, FollowerID: f2.id, FollowerAddr: f2.addr,
			NeedsFullSnapshot: true, HasLocalData: true,
		})
		require.True(t, f2Admitted.OK, f2Admitted.ErrMsg)
		_ = prim.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
			ShardID: sid, SessionID: f2Admitted.SessionID,
			FollowerID: f2.id, FollowerBootID: f2.bootID, AppliedLSN: f2Admitted.SnapLSN,
		})
	})
}

// TestCatchupWipeLimit_ComputeEmptyPeerShardsOmittedShard verifies P2-2:
// when a live table replica has reported with its current BootID but omits
// sid from Report.Shards, ComputeEmptyPeerShards treats it as having no local
// data (empty peer) instead of silently skipping it.
func TestCatchupWipeLimit_ComputeEmptyPeerShardsOmittedShard(t *testing.T) {
	const sid uint32 = 7
	tbl := cluster.NewTable()
	tbl.Nodes["p"] = cluster.NodeRow{ID: "p", BootID: "boot-p"}
	tbl.Nodes["omitted"] = cluster.NodeRow{ID: "omitted", BootID: "boot-omitted"}
	tbl.Nodes["has-data"] = cluster.NodeRow{ID: "has-data", BootID: "boot-data"}
	tbl.Nodes["stale-boot"] = cluster.NodeRow{ID: "stale-boot", BootID: "boot-new"}
	tbl.Nodes["removed"] = cluster.NodeRow{ID: "removed", BootID: "boot-rem", Removed: true}
	tbl.Nodes["unreported"] = cluster.NodeRow{ID: "unreported", BootID: "boot-unrep"}
	tbl.Shards[sid] = cluster.ShardRow{
		ShardID:       sid,
		Primary:       "p",
		PrimaryBootID: "boot-p",
		Replicas:      []string{"p", "omitted", "has-data", "stale-boot", "removed", "unreported"},
	}

	nowMono := 500 * time.Millisecond
	nowMS := int64(1_760_700_000_500)
	reports := map[string]cluster.NodeReportState{
		"omitted": {
			Report:       cluster.NodeReport{NodeID: "omitted", BootID: "boot-omitted", Shards: map[uint32]cluster.ShardReport{}},
			ReceivedMono: 450 * time.Millisecond,
		},
		"has-data": {
			Report: cluster.NodeReport{
				NodeID: "has-data",
				BootID: "boot-data",
				Shards: map[uint32]cluster.ShardReport{
					sid: {ShardID: sid, DurableLSN: 3, HasLocalData: boolPtr(true)},
				},
			},
			ReceivedMono: 480 * time.Millisecond,
		},
		"stale-boot": {
			Report:       cluster.NodeReport{NodeID: "stale-boot", BootID: "boot-old", Shards: map[uint32]cluster.ShardReport{}},
			ReceivedMono: 490 * time.Millisecond,
		},
		"removed": {
			Report:       cluster.NodeReport{NodeID: "removed", BootID: "boot-rem", Shards: map[uint32]cluster.ShardReport{}},
			ReceivedMono: 490 * time.Millisecond,
		},
	}

	got := cluster.ComputeEmptyPeerShards(tbl, "p", "boot-p", nowMono, nowMS, reports)
	require.Len(t, got[sid], 1, "only live peer with matching BootID omitting sid should be reported empty")
	require.Equal(t, "omitted", got[sid][0].NodeID)
	require.Equal(t, 50*time.Millisecond, got[sid][0].ReportAge)
	require.Equal(t, nowMS-50, got[sid][0].LastReportMS)
}

// Regression test for P2-C: a live peer that cannot mount its shard keeps
// heartbeating while omitting sid from Report.Shards, refreshing ReportAge to 0
// on every report. It must block data-bearing followers only during the initial
// CatchupStallTimeout window and then expire (staying unblocked across further
// heartbeats) instead of blocking healthy followers forever.
func TestCatchupWipeLimit_LiveUnmountedPeerExpiresAfterStallTimeout(t *testing.T) {
	const stallTimeout = 2 * time.Second
	cl := newWipeLimitCluster(t, stallTimeout)
	cl.seedBothFollowersWithData()

	reportPrimary := func() cluster.ReportReply {
		sr := cl.primary.replica.BuildReport()
		sr.HasLocalData = boolPtr(true)
		reqStart := cl.clk.MonoNow()
		reply, err := cl.coord.Report(cl.ctx, cluster.NodeReport{
			NodeID:   cl.primary.id,
			BootID:   cl.primary.bootID,
			SentMono: reqStart,
			Shards:   map[uint32]cluster.ShardReport{cl.shardID: sr},
		})
		require.NoError(t, err)
		cl.primary.replica.OnEmptyPeerReport(cl.row.Term, reqStart, reply.EmptyPeerShards[cl.shardID])
		return reply
	}
	reportUnmountedF2 := func() {
		_, err := cl.coord.Report(cl.ctx, cluster.NodeReport{
			NodeID:   cl.f2.id,
			BootID:   cl.f2.bootID,
			SentMono: cl.clk.MonoNow(),
			Shards:   map[uint32]cluster.ShardReport{}, // shard failed to mount
		})
		require.NoError(t, err)
	}

	// f2 heartbeats every stallTimeout/4 omitting sid (ReportAge always ~0).
	// During the first < stallTimeout window, f1 (with data) must be blocked.
	for step := range 3 {
		reportUnmountedF2()
		pReply := reportPrimary()
		require.Len(t, pReply.EmptyPeerShards[cl.shardID], 1)
		require.Equal(t, cl.f2.id, pReply.EmptyPeerShards[cl.shardID][0].NodeID)

		refused := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
			ShardID:           cl.shardID,
			Epoch:             cl.row.Epoch,
			Term:              cl.row.Term,
			SessionID:         uint64(900 + step),
			FollowerID:        cl.f1.id,
			FollowerAddr:      cl.f1.addr,
			NeedsFullSnapshot: true,
			HasLocalData:      true,
		})
		require.False(t, refused.OK, "unmounted peer must block during initial grace window (step %d)", step)
		require.Contains(t, refused.ErrMsg, "reason=empty_peer")
		cl.clk.Advance(stallTimeout / 4)
	}

	// Cross stallTimeout while f2 STILL sends fresh heartbeats omitting sid!
	cl.clk.Advance(stallTimeout / 4)
	reportUnmountedF2()
	pReplyExpired := reportPrimary()
	require.Len(t, pReplyExpired.EmptyPeerShards[cl.shardID], 1, "coordinator still reports omitted peer")
	require.Zero(t, pReplyExpired.EmptyPeerShards[cl.shardID][0].ReportAge, "heartbeat is fresh (ReportAge==0)")

	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo(), "permanently unmounted live peer must expire after stallTimeout")
	admitted := cl.primary.replica.HandleCatchupStart(cl.ctx, cluster.CatchupStartReqMsg{
		ShardID:           cl.shardID,
		Epoch:             cl.row.Epoch,
		Term:              cl.row.Term,
		SessionID:         910,
		FollowerID:        cl.f1.id,
		FollowerAddr:      cl.f1.addr,
		NeedsFullSnapshot: true,
		HasLocalData:      true,
	})
	require.True(t, admitted.OK, "f1 must be admitted once unmounted live peer exceeds stallTimeout: %s", admitted.ErrMsg)
	_ = cl.primary.replica.HandleCatchupDone(cluster.CatchupDoneReqMsg{
		ShardID:        cl.shardID,
		SessionID:      admitted.SessionID,
		FollowerID:     cl.f1.id,
		FollowerBootID: cl.f1.bootID,
		AppliedLSN:     admitted.SnapLSN,
	})

	// Further heartbeats from the still-unmounted f2 must NOT re-arm the block.
	cl.clk.Advance(stallTimeout / 4)
	reportUnmountedF2()
	_ = reportPrimary()
	require.Nil(t, cl.primary.replica.FullSnapshotBlockInfo(), "continued unmounted heartbeats must not re-block")
}

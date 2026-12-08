package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	statev2 "github.com/inngest/inngest/pkg/execution/state/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// waitGoroutineParked waits until a goroutine is blocked in state (for
// example "select" or "chan receive") with fn as its top stack frame.  a test
// uses it to know that a background task is parked at a known wait before it
// checks that nothing past that wait happened.
func waitGoroutineParked(t *testing.T, state, fn string) {
	t.Helper()
	buf := make([]byte, 4<<20)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		n := runtime.Stack(buf, true)
		for _, g := range strings.Split(string(buf[:n]), "\n\n") {
			lines := strings.SplitN(g, "\n", 3)
			if len(lines) < 2 {
				continue
			}
			if strings.Contains(lines[0], "["+state) && strings.Contains(lines[1], fn) {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no goroutine parked in %s with top frame %s", state, fn)
}

// TestElectRejectsNewInSyncMemberOutsideInSync checks that an election
// cannot name a replica outside the in-sync set as a member of the new
// in-sync set.  that replica can miss committed records, so the new primary
// would count its acks toward commit.
func TestElectRejectsNewInSyncMemberOutsideInSync(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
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

	var cand, nonISR string
	for _, n := range sr.InSync {
		if n == sr.Primary {
			continue
		}
		if cand == "" {
			cand = n
		} else {
			nonISR = n
		}
	}
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        sid,
		ExpectedEpoch:  sr.Epoch,
		ExpectedTerm:   sr.Term,
		ProposerNodeID: sr.Primary,
		ProposerBootID: sr.PrimaryBootID,
		NodeID:         nonISR,
	})
	require.NoError(t, err)
	sr, _ = tbl.Shard(sid)
	require.Contains(t, sr.Replicas, nonISR)
	require.NotContains(t, sr.InSync, nonISR)
	require.Empty(t, sr.PreBarrierInSync)

	elect := func(newInSync []string, force bool) error {
		_, err := coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdElectPrimary,
			ShardID:         sid,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			NodeID:          cand,
			CandidateBootID: tbl.Nodes[cand].BootID,
			CandidateTerm:   sr.Term,
			NewInSync:       newInSync,
			Force:           force,
		})
		return err
	}

	require.ErrorIs(t, elect([]string{cand, nonISR}, false), cluster.ErrInvalidCommand)
	require.ErrorIs(t, elect([]string{cand, nonISR}, true), cluster.ErrInvalidCommand)
	after, _ := coord.Table().Shard(sid)
	require.Equal(t, sr.Epoch, after.Epoch, "a rejected election must not change the shard row")
	require.Equal(t, sr.Primary, after.Primary)

	// the same election with only in-sync members is valid, so the rejections
	// above come from the member outside the in-sync set.
	require.NoError(t, elect([]string{cand, sr.Primary}, false))
	after, _ = coord.Table().Shard(sid)
	require.Equal(t, cand, after.Primary)
	require.ElementsMatch(t, []string{cand, sr.Primary}, after.InSync)
}

// TestTransferSkipsNeedsCatchupTargetWithFourInSync checks PlanMoveShard,
// the slow-primary transfer in Controller.Step, and the admin transfer RPC on
// a node.  each one picks or accepts a transfer target.  the shard has four
// in-sync members and RF=3, so the RF guard in PlanMoveShard passes and only
// the NeedsCatchup check can refuse the target.
func TestTransferSkipsNeedsCatchupTargetWithFourInSync(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2"},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3"},
			{ID: "n4", Addr: "n4:9000", AZ: "az-d", BootID: "b4"},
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

	var fourth string
	for _, n := range []string{"n1", "n2", "n3", "n4"} {
		if !slices.Contains(sr.Replicas, n) {
			fourth = n
		}
	}
	require.NotEmpty(t, fourth)
	tbl, err = coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdAddReplica,
		ShardID:       sid,
		ExpectedEpoch: sr.Epoch,
		NodeID:        fourth,
	})
	require.NoError(t, err)
	for _, ct := range []cluster.CommandType{cluster.CmdBeginExpand, cluster.CmdExpandInSync} {
		sr, _ = tbl.Shard(sid)
		tbl, err = coord.Propose(ctx, cluster.Command{
			Type:            ct,
			ShardID:         sid,
			ExpectedEpoch:   sr.Epoch,
			ExpectedTerm:    sr.Term,
			ProposerNodeID:  sr.Primary,
			ProposerBootID:  sr.PrimaryBootID,
			CandidateBootID: tbl.Nodes[fourth].BootID,
			NodeID:          fourth,
		})
		require.NoError(t, err)
	}
	sr, _ = tbl.Shard(sid)
	require.Len(t, sr.InSync, 4)

	// stale has the lowest apply latency, so a target pick without the
	// NeedsCatchup check prefers it.  healthy is the best eligible target.
	var followers []string
	for _, n := range sr.InSync {
		if n != sr.Primary {
			followers = append(followers, n)
		}
	}
	slices.Sort(followers)
	stale, healthy, slower := followers[0], followers[1], followers[2]
	latency := map[string]uint64{
		sr.Primary: cluster.DefaultSlowPrimaryThresholdUS + 10_000,
		stale:      100,
		healthy:    500,
		slower:     900,
	}
	sendReports := func() {
		for _, nid := range sr.InSync {
			role := "follower"
			if nid == sr.Primary {
				role = "primary"
			}
			_, err := coord.Report(ctx, cluster.NodeReport{
				NodeID: nid,
				BootID: tbl.Nodes[nid].BootID,
				Shards: map[uint32]cluster.ShardReport{
					sid: {
						ShardID:         sid,
						Epoch:           sr.Epoch,
						Term:            sr.Term,
						LastTerm:        sr.Term,
						DurableLSN:      10,
						AppliedLSN:      10,
						CommittedLSN:    10,
						Role:            role,
						Open:            nid == sr.Primary,
						NeedsCatchup:    nid == stale,
						LocalApplyP99US: latency[nid],
					},
				},
			})
			require.NoError(t, err)
		}
	}
	sendReports()

	var (
		xferMu  sync.Mutex
		xferTos []string
	)
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: func(_ context.Context, from string, shardID uint32, to string, _ uint64) error {
			xferMu.Lock()
			xferTos = append(xferTos, to)
			xferMu.Unlock()
			return errors.New("transfer recorded by test")
		},
		PrimaryShrinkFunc: func(context.Context, string, uint32, string, uint64, uint64) error {
			return errors.New("shrink not expected")
		},
	})

	// 1. PlanMoveShard refuses the NeedsCatchup target and accepts a healthy one.
	_, ok := ctrl.PlanMoveShard(tbl, sid, sr.Primary, stale)
	require.False(t, ok, "PlanMoveShard must not transfer the primary to a NeedsCatchup target")
	cmd, ok := ctrl.PlanMoveShard(tbl, sid, sr.Primary, healthy)
	require.True(t, ok, "the RF guard must pass with four in-sync members")
	require.Equal(t, cluster.CmdTransferPrimary, cmd.Type)
	require.Equal(t, healthy, cmd.ToNode)

	// 2. the slow-primary transfer in Step picks the healthy follower.
	for range 30 {
		clk.Advance(250 * time.Millisecond)
		sendReports()
		require.NoError(t, ctrl.Step(ctx))
	}
	xferMu.Lock()
	gotTos := slices.Clone(xferTos)
	xferMu.Unlock()
	require.NotEmpty(t, gotTos, "a primary slow past SlowPrimaryDuration must be moved")
	for _, to := range gotTos {
		require.Equal(t, healthy, to, "slow-primary transfer picked %s", to)
	}

	// 3. the admin transfer RPC refuses the NeedsCatchup target before it
	// sends anything to the primary.
	mt := cluster.NewMemTransport(clk)
	var transferReqs atomic.Int32
	mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgTransferPrimaryReq {
			transferReqs.Add(1)
		}
		return nil
	})
	disk := newGateNodeDisk(47_001)
	adminNode, err := cluster.NewNode(cluster.NodeConfig{
		NodeID:         "admin",
		Addr:           "admin:9000",
		AZ:             "az-a",
		BootID:         "admin-b1",
		WALFS:          disk.walFS,
		ShardFSFactory: disk.shardFactory(),
		Clock:          clk,
		Coordinator:    coord,
		Transport:      mt.Client("admin:9000"),

		KeyTTL:   24 * time.Hour,
		ClaimTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = adminNode.Close() }()
	respID, respBytes, err := adminNode.HandleRPC(ctx, cluster.MsgAdminTransferPrimary, cluster.EncodeAdminTransferPrimaryReq(cluster.AdminTransferPrimaryReq{
		ShardID:  sid,
		ToNodeID: stale,
	}))
	require.NoError(t, err)
	require.Equal(t, cluster.MsgAdminTransferPrimary, respID)
	require.ErrorIs(t, cluster.DecodeErrorResp(respBytes), cluster.ErrInvalidCommand)
	require.Equal(t, int32(0), transferReqs.Load(), "no transfer request may reach the primary for a NeedsCatchup target")
}

// TestIdemFailClosedAndNoRetryReturnWithinTimeout checks that an idem claim
// without a commit hook fails closed, and that a client does not resend a
// non-idempotent call after the send.  every call has a deadline, so a call
// that waits on a sim-clock backoff that nothing advances fails the test and
// does not block it forever.
func TestIdemFailClosedAndNoRetryReturnWithinTimeout(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_300_000, 0))

	wfs := sim.NewSimFS(sim.NewRand(47_101))
	w, err := wal.Open(wfs, wal.WithClock(clk), wal.WithPerShardLSN(true))
	require.NoError(t, err)
	defer func() { _ = w.Close() }()
	wc := wal.NewNodeWALCoordinator(w, clk)
	idem, err := cluster.NewIdemStore(cluster.IdemStoreConfig{
		ShardID:  1,
		Clock:    clk,
		WALCoord: wc,

		DefaultTTL: 24 * time.Hour,
	})
	require.NoError(t, err)
	defer func() { _ = idem.Close() }()
	idem.EnableCommitTracking(true)
	idem.Unfence(1)
	claimCtx, cancelClaim := context.WithTimeout(ctx, 10*time.Second)
	_, _, claimErr := idem.Claim(claimCtx, "acct-1", "key-1", ulid.Make(), time.Hour)
	cancelClaim()
	require.ErrorIs(t, claimErr, engine.ErrFenced, "an idem claim with commit tracking and no commit hook must fail closed")

	gc := newGateCluster(t, gateClusterOpts{
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:            2,
		numRunShards:  1,
		numIdemShards: 1,
	})
	var createCalls atomic.Int32
	gc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgCreateRun {
			createCalls.Add(1)
			return cluster.ErrPeerUnavailable
		}
		return nil
	})
	id := gateRunID(uint64(gc.clk.NowMS()), 47_102)
	createCtx, cancelCreate := context.WithTimeout(ctx, 10*time.Second)
	_, createErr := extCreate(createCtx, gc.client, gateCreateState(id, "gap-no-retry-create", 64))
	cancelCreate()
	require.ErrorIs(t, createErr, cluster.ErrPeerUnavailable)
	require.Equal(t, int32(1), createCalls.Load(), "Client.Create must not resend after ErrPeerUnavailable on the send")

	moveClient, err := cluster.NewClient(cluster.ClientConfig{
		Transport:    gc.mt.Client("gap-move-client"),
		Seeds:        []string{gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr, gc.nodeSpecs["n3"].Addr},
		Clock:        gc.clk,
		MaxRetries:   5,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	var moveCalls atomic.Int32
	gc.mt.SetDropHook(func(_, _ string, msgID uint8, _ []byte, _ bool) error {
		if msgID == cluster.MsgAdminMoveShard {
			moveCalls.Add(1)
			return errors.New("connection reset after send")
		}
		return nil
	})
	sid := gc.coord.Table().RunShardIDs[0]
	row, _ := gc.coord.Table().Shard(sid)
	var target string
	for _, n := range gc.nodeOrder {
		if !slices.Contains(row.Replicas, n) {
			target = n
			break
		}
	}
	moveCtx, cancelMove := context.WithTimeout(ctx, 10*time.Second)
	moveErr := moveClient.MoveShard(moveCtx, sid, row.Replicas[0], target)
	cancelMove()
	require.Error(t, moveErr)
	require.NotErrorIs(t, moveErr, context.DeadlineExceeded)
	require.Equal(t, int32(1), moveCalls.Load(), "Client.MoveShard must not resend after an ambiguous transport error")
	gc.mt.SetDropHook(nil)

	// the server applies the Create and then loses its reply, so the client
	// gets ErrMutationOutcomeUnknown.  the client must return it and not send
	// the Create again.
	var outcomeCalls atomic.Int32
	for _, nid := range gc.nodeOrder {
		node := gc.nodes[nid]
		gc.mt.Register(gc.nodeSpecs[nid].Addr, func(c context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			respID, resp, err := node.HandleRPC(c, msgID, payload)
			if msgID != cluster.MsgCreateRun || err != nil {
				return respID, resp, err
			}
			outcomeCalls.Add(1)
			lost, encErr := cluster.EncodeCreateRunResp(cluster.CreateRunResp{
				Err: cluster.EncodeWireError(engine.ErrMutationOutcomeUnknown),
			})
			return respID, lost, encErr
		})
	}
	lostID := gateRunID(uint64(gc.clk.NowMS()), 47_103)
	lostCtx, cancelLost := context.WithTimeout(ctx, 10*time.Second)
	_, lostErr := extCreate(lostCtx, gc.client, gateCreateState(lostID, "gap-lost-reply-create", 64))
	cancelLost()
	require.ErrorIs(t, lostErr, engine.ErrMutationOutcomeUnknown)
	require.Equal(t, int32(1), outcomeCalls.Load(), "Client.Create must not resend after ErrMutationOutcomeUnknown")
}

// TestIdemFullCatchupKeysSurviveWithTwoRunShards runs a full idem catchup
// on n2, power-losses n2, and then makes n2 the primary of every shard.  every
// acknowledged idempotency key must still be in n2's idem store.  with two run
// shards a duplicate Create can land on a run shard that never saw the key, so
// only the idem store can return ErrIdentifierExists for it.
func TestIdemFullCatchupKeysSurviveWithTwoRunShards(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_767_400_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
		},
		rf:            2,
		numRunShards:  2,
		numIdemShards: 1,
	})

	runWithClock := func(desc string, fn func()) {
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		waitUntilSim(t, gc.clk, 60*time.Second, desc, func() bool {
			select {
			case <-done:
				return true
			default:
				gc.advanceClock(2 * time.Millisecond)
				return false
			}
		})
	}

	tbl0 := gc.coord.Table()
	idemSID := tbl0.IdemShardIDs[0]
	allSIDs := append(slices.Clone(tbl0.RunShardIDs), idemSID)
	for _, sid := range allSIDs {
		sr, _ := gc.coord.Table().Shard(sid)
		if sr.Primary != "n1" {
			var err error
			runWithClock("transfer to n1", func() {
				err = gc.client.TransferPrimary(ctx, sid, "n1")
			})
			require.NoError(t, err)
		}
	}
	waitUntilSim(t, gc.clk, 60*time.Second, "n1 is the open primary on every shard", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		gc.sendAllReports(ctx)
		for _, sid := range allSIDs {
			sr, _ := gc.coord.Table().Shard(sid)
			if sr.Primary != "n1" || sr.MinCommittedTerm != sr.Term || !gc.nodes["n1"].Replica(sid).IsOpen() {
				return false
			}
		}
		return true
	}, gc.shardDiag)

	type ackedRun struct {
		id      statev2.ID
		idemKey string
	}
	var (
		acked []ackedRun
		seq   uint64
	)
	create := func(prefix string) {
		seq++
		id := gateRunID(uint64(gc.clk.NowMS()), seq)
		key := fmt.Sprintf("%s-%d", prefix, seq)
		var err error
		runWithClock("create "+key, func() {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_, err = extCreate(opCtx, gc.client, gateCreateState(id, key, 64))
		})
		require.NoError(t, err)
		acked = append(acked, ackedRun{
			id:      id,
			idemKey: key,
		})
	}

	for range 6 {
		create("gap-pre")
	}

	// force n2 out of the idem shard's in-sync set with a latched NeedsCatchup,
	// so it rejoins through a full idem snapshot catchup.
	gc.mt.Partition(gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr)
	sr, _ := gc.coord.Table().Shard(idemSID)
	_, err := gc.coord.Propose(ctx, cluster.Command{
		Type:          cluster.CmdShrinkInSync,
		ShardID:       idemSID,
		ExpectedEpoch: sr.Epoch,
		ExpectedTerm:  sr.Term,
		NodeID:        "n2",
		Force:         true,
	})
	require.NoError(t, err)
	gc.nodes["n2"].Replica(idemSID).Follower().SetNeedsCatchup(true)
	require.NoError(t, gc.nodes["n1"].ReconcileTable(ctx, gc.coord.Table()))
	gc.mt.Heal(gc.nodeSpecs["n1"].Addr, gc.nodeSpecs["n2"].Addr)
	for range 6 {
		create("gap-snap")
	}

	waitUntilSim(t, gc.clk, 120*time.Second, "n2 finishes the full idem catchup and rejoins the in-sync set", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		for _, sid := range allSIDs {
			sr, _ := gc.coord.Table().Shard(sid)
			if !slices.Contains(sr.InSync, "n2") {
				return false
			}
		}
		return !gc.nodes["n2"].Replica(idemSID).NeedsCatchup()
	}, gc.shardDiag)
	for _, sid := range allSIDs {
		if rep := gc.nodes["n1"].Replica(sid).Replicator(); rep != nil {
			var fErr error
			runWithClock("flush peers", func() {
				fCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_, fErr = rep.FlushPeers(fCtx)
			})
			require.NoError(t, fErr)
		}
	}

	// power-loss n2.  its idem keys must come back from its own disk.
	gc.crashNode("n2", sim.PowerLossDropAll)
	gc.clk.Advance(10 * time.Millisecond)
	gc.restartNode("n2", "n2-gap-boot-2")
	waitUntilSim(t, gc.clk, 120*time.Second, "restarted n2 is in sync on every shard", func() bool {
		gc.advanceClock(25 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		for _, sid := range allSIDs {
			sr, _ := gc.coord.Table().Shard(sid)
			if !slices.Contains(sr.InSync, "n2") || gc.nodes["n2"].Replica(sid).NeedsCatchup() {
				return false
			}
		}
		return true
	}, gc.shardDiag)

	// crash n1 so n2 becomes the primary of every shard.
	gc.crashNode("n1", sim.PowerLossDropAll)
	waitUntilSim(t, gc.clk, 120*time.Second, "n2 is the open primary on every shard", func() bool {
		gc.advanceClock(50 * time.Millisecond)
		gc.sendAllReports(ctx)
		_ = gc.ctrl.Step(ctx)
		for _, sid := range allSIDs {
			sr, _ := gc.coord.Table().Shard(sid)
			if sr.Primary != "n2" || sr.MinCommittedTerm != sr.Term || !gc.nodes["n2"].Replica(sid).IsOpen() {
				return false
			}
		}
		return true
	}, gc.shardDiag)

	idemStore := gc.nodes["n2"].IdemStore(idemSID)
	require.NotNil(t, idemStore)
	for _, a := range acked {
		gotID, status := idemStore.Lookup(a.id.Tenant.AccountID.String(), a.idemKey)
		require.Equal(t, cluster.IdemClaimExists, status, "idem key %q lost on n2", a.idemKey)
		require.Equal(t, a.id.RunID, gotID, "idem key %q maps to the wrong run", a.idemKey)
	}

	runWithClock("refresh table", func() {
		_, _ = gc.client.RefreshTable(ctx)
	})
	for i, a := range acked {
		seq++
		dupID := gateRunID(uint64(gc.clk.NowMS()), seq)
		var (
			gotSt  statev2.State
			gotErr error
		)
		runWithClock("duplicate create", func() {
			opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			gotSt, gotErr = extCreate(opCtx, gc.client, gateCreateState(dupID, a.idemKey, 64))
		})
		require.ErrorIs(t, gotErr, statestore.ErrAlreadyExists, "key #%d %q allowed a duplicate run", i, a.idemKey)
		require.Equal(t, a.id.RunID, gotSt.Metadata.ID.RunID, "key #%d %q returned the wrong run", i, a.idemKey)
	}
}

// TestFollowerRefusesBoundaryBatchWithWrongPrefixHash sends a follower a
// batch that starts right after its durable LSN but names a wrong prefix hash
// for that LSN.  the follower must refuse it and keep its WAL unchanged.  the
// same batch with the right hash is accepted, so the hash is the only cause.
func TestFollowerRefusesBoundaryBatchWithWrongPrefixHash(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_767_500_000, 0))
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()
	mt := cluster.NewMemTransport(clk)

	nA := newTestReplicaNode(t, "node-a", 47_201, clk, coord, mt, testNodeOpts{bootID: "boot-a"})
	defer nA.close()
	nB := newTestReplicaNode(t, "node-b", 47_202, clk, coord, mt, testNodeOpts{bootID: "boot-b"})
	defer nB.close()
	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "node-a", Addr: nA.addr, AZ: "az-a", BootID: "boot-a"},
			{ID: "node-b", Addr: nB.addr, AZ: "az-b", BootID: "boot-b"},
		},
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)
	sr, _ := tbl.Shard(1)
	prim, fol := nA, nB
	if sr.Primary == "node-b" {
		prim, fol = nB, nA
	}
	require.NoError(t, fol.replica.ApplyTable(ctx, tbl))
	require.NoError(t, prim.replica.ApplyTable(ctx, tbl))
	grantLease(prim.replica, clk, 30*time.Second)
	waitUntilSim(t, clk, 30*time.Second, "primary opens", func() bool {
		clk.Advance(20 * time.Millisecond)
		grantLease(prim.replica, clk, 30*time.Second)
		return prim.replica.IsOpen()
	})
	_, err = extCreate(ctx, prim.eng, makeClusterCreateState(makeClusterRunID(47_210), "gap-hash-1"))
	require.NoError(t, err)
	durable := fol.eng.DurableLSN()
	require.Equal(t, prim.eng.CommittedLSN(), durable)

	// capture the next batch to the follower and keep it from the follower.
	captured := make(chan []byte, 1)
	var captureOnce sync.Once
	mt.SetDropHook(func(_, to string, msgID uint8, payload []byte, _ bool) error {
		if to != fol.addr || msgID != cluster.MsgReplBatch {
			return nil
		}
		if b, decErr := cluster.DecodeReplBatch(payload); decErr == nil && len(b.Records) > 0 {
			captureOnce.Do(func() {
				captured <- slices.Clone(payload)
			})
		}
		return cluster.ErrPeerUnavailable
	})
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := extCreate(ctx, prim.eng, makeClusterCreateState(makeClusterRunID(47_211), "gap-hash-2"))
		writeDone <- wErr
	}()
	var payload []byte
	select {
	case payload = <-captured:
	case <-time.After(20 * time.Second):
		t.Fatal("the primary did not send a batch to the follower")
	}
	batch, err := cluster.DecodeReplBatch(payload)
	require.NoError(t, err)
	require.Equal(t, durable, batch.PrevLSN, "the batch must start right after the follower's durable LSN")
	require.NotZero(t, batch.PrevPrefixHash)

	send := func(b []byte) cluster.ReplAckMsg {
		respID, resp, rpcErr := fol.replica.HandleRPC(ctx, cluster.MsgReplBatch, b)
		require.NoError(t, rpcErr)
		require.Equal(t, cluster.MsgReplAck, respID)
		ack, decErr := cluster.DecodeReplAck(resp)
		require.NoError(t, decErr)
		return ack
	}
	bad := batch
	bad.PrevPrefixHash ^= 0x5a5a_5a5a
	badAck := send(cluster.EncodeReplBatch(bad))
	require.False(t, badAck.OK, "a batch with a wrong prefix hash at the boundary must be refused")
	require.Equal(t, durable, fol.eng.DurableLSN(), "a refused batch must not reach the follower's WAL")

	goodAck := send(payload)
	require.True(t, goodAck.OK, "the same batch with the right prefix hash must be accepted: %s", goodAck.ErrMsg)
	require.Equal(t, durable+uint64(len(batch.Records)), goodAck.DurableLSN)

	mt.SetDropHook(nil)
	var wErr error
	waitUntilSim(t, clk, 30*time.Second, "the write commits once the primary resends its batch", func() bool {
		select {
		case wErr = <-writeDone:
			return true
		default:
			clk.Advance(5 * time.Millisecond)
			return false
		}
	})
	require.NoError(t, wErr)
}

// TestReplicatorDropsAckCreditAboveTruncateAnchor makes follower f ack LSN
// 3 and then ask for a truncation to LSN 1.  f will cut LSN 2 and 3, so its
// earlier acks for them must not count toward the commit point when g acks
// everything.
func TestReplicatorDropsAckCreditAboveTruncateAnchor(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1_767_600_000, 0))
	mt := cluster.NewMemTransport(clk)
	prefixHash := func(lsn uint64) uint64 {
		return 0x1000 + lsn
	}

	// f acks every batch until truncate is set.  then it answers once with
	// NeedTruncate at anchor LSN 1, and after that it is unreachable.
	var (
		fTruncate  atomic.Bool
		fAnswered  atomic.Bool
		fLaterCall atomic.Bool
		gReachable atomic.Bool
	)
	ackAll := func(b cluster.ReplBatchMsg) []byte {
		last := b.PrevLSN
		if n := len(b.Records); n > 0 {
			last = b.Records[n-1].LSN
		}
		return cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:    b.ShardID,
			Epoch:      b.Epoch,
			Term:       b.Term,
			OK:         true,
			LastTerm:   b.Term,
			DurableLSN: last,
			AppliedLSN: last,
			PrefixHash: prefixHash(last),
		})
	}
	mt.Register("f", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		b, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if !fTruncate.Load() {
			return cluster.MsgReplAck, ackAll(b), nil
		}
		if fAnswered.Swap(true) {
			fLaterCall.Store(true)
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return cluster.MsgReplAck, cluster.EncodeReplAck(cluster.ReplAckMsg{
			ShardID:      b.ShardID,
			Epoch:        b.Epoch,
			Term:         b.Term,
			OK:           false,
			NeedTruncate: true,
			LastTerm:     b.Term,
			DurableLSN:   3,
			AppliedLSN:   3,
			Anchors: []cluster.LogAnchor{
				{
					LSN:        1,
					Term:       1,
					PrefixHash: prefixHash(1),
				},
			},
		}), nil
	})
	mt.Register("g", func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		b, err := cluster.DecodeReplBatch(payload)
		if err != nil {
			return 0, nil, err
		}
		if !gReachable.Load() {
			return 0, nil, cluster.ErrPeerUnavailable
		}
		return cluster.MsgReplAck, ackAll(b), nil
	})

	rep := cluster.NewReplicator(cluster.ReplicatorConfig{
		ShardID:      1,
		NodeID:       "p",
		Epoch:        1,
		Term:         1,
		Replicas:     []string{"p", "f", "g"},
		InSync:       []string{"p", "f", "g"},
		Clock:        clk,
		Transport:    mt.Client("p"),
		RetryBackoff: time.Millisecond,
	})
	defer rep.Stop()

	write := func(lsn uint64) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = rep.OnMutationWithLocalSync(context.Background(), wal.Record{
				Type:       wal.RecUpdateMeta,
				ShardID:    1,
				Term:       1,
				LSN:        lsn,
				PrefixHash: prefixHash(lsn),
				Payload:    []byte("x"),
			}, nil)
		}()
		return done
	}
	var writes []chan struct{}
	for lsn := uint64(1); lsn <= 3; lsn++ {
		writes = append(writes, write(lsn))
	}
	waitUntil(t, 20*time.Second, "f acks LSN 3", func() bool {
		return rep.PeerAckedLSN("f") == 3
	})
	require.Equal(t, uint64(0), rep.CommittedLSN(), "g has acked nothing")

	// the next batch to f gets NeedTruncate at anchor LSN 1.  the replicator
	// handles that ack before it sends f the truncation batch.
	fTruncate.Store(true)
	writes = append(writes, write(4))
	waitUntilSim(t, clk, 30*time.Second, "the replicator sends f a batch after the NeedTruncate ack", func() bool {
		clk.Advance(time.Millisecond)
		return fLaterCall.Load()
	})
	require.Equal(t, uint64(1), rep.PeerAckedLSN("f"), "f's ack credit must drop to the truncation anchor")

	gReachable.Store(true)
	waitUntilSim(t, clk, 30*time.Second, "g acks LSN 4", func() bool {
		clk.Advance(time.Millisecond)
		return rep.PeerAckedLSN("g") == 4
	})
	require.Equal(t, uint64(1), rep.CommittedLSN(), "records f will cut must not count as committed")
	rep.Stop()
	for _, w := range writes {
		<-w
	}
}

// TestForcedElectWaitsForOldLeaseBeforeOpen partitions the primary and
// force-elects a follower at once.  the old primary keeps serving reads until
// its lease ends, so the new primary must stay closed for writes until that
// lease end plus the clock drift.  if it opened earlier, a write acknowledged
// by the new primary could be missing from a read served by the old one.
func TestForcedElectWaitsForOldLeaseBeforeOpen(t *testing.T) {
	ctx := context.Background()
	gc := newGateCluster(t, gateClusterOpts{
		baseMS: 1_767_700_000_000,
		nodes: []gateNodeSpec{
			{ID: "n1", AZ: "az-a"},
			{ID: "n2", AZ: "az-b"},
			{ID: "n3", AZ: "az-c"},
		},
		rf:             3,
		numRunShards:   1,
		numIdemShards:  0,
		partitionable:  true,
		reportInterval: 200 * time.Millisecond,
	})
	sid := gc.coord.Table().RunShardIDs[0]
	waitUntilSim(t, gc.clk, 60*time.Second, "the primary opens", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		gc.sendAllReports(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		return sr.MinCommittedTerm == sr.Term && gc.nodes[sr.Primary].Replica(sid).IsOpen()
	}, gc.shardDiag)

	tbl := gc.coord.Table()
	sr0, _ := tbl.Shard(sid)
	oldPrim := sr0.Primary
	oldRep := gc.nodes[oldPrim].Replica(sid)
	var followers []string
	for _, n := range sr0.InSync {
		if n != oldPrim {
			followers = append(followers, n)
		}
	}
	newPrim := followers[0]
	newRep := gc.nodes[newPrim].Replica(sid)

	// the last lease grant to the old primary starts now.
	gc.sendAllReports(ctx)
	leaseStart := gc.clk.MonoNow()
	leaseEnd := leaseStart + tbl.LeaseTTL()
	openBound := leaseEnd + tbl.MaxDrift()

	gc.nodePart[oldPrim].Store(true)
	for nid, spec := range gc.nodeSpecs {
		if nid != oldPrim {
			gc.mt.Partition(gc.nodeSpecs[oldPrim].Addr, spec.Addr)
		}
	}
	_, err := gc.coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         sid,
		ExpectedEpoch:   sr0.Epoch,
		ExpectedTerm:    sr0.Term,
		NodeID:          newPrim,
		CandidateBootID: tbl.Nodes[newPrim].BootID,
		CandidateTerm:   sr0.Term,
		NewInSync:       followers,
		Force:           true,
	})
	require.NoError(t, err)
	require.NoError(t, oldRep.CheckPrimaryRead(), "the old primary serves reads while its lease lasts")

	for gc.clk.MonoNow() < openBound {
		require.False(t, newRep.IsOpen(), "new primary opened at %s, before the old lease end plus drift at %s", gc.clk.MonoNow()-leaseStart, openBound-leaseStart)
		require.Error(t, newRep.CheckPrimaryWrite())
		gc.advanceClock(10 * time.Millisecond)
		gc.sendAllReports(ctx)
		time.Sleep(time.Millisecond)
	}
	require.Error(t, oldRep.CheckPrimaryRead(), "the old primary's lease has ended")
	require.Equal(t, sr0.Term+1, newRep.CurrentTerm(), "the new primary applied the election inside the window")

	waitUntilSim(t, gc.clk, 60*time.Second, "the new primary opens after the old lease ends", func() bool {
		gc.advanceClock(20 * time.Millisecond)
		gc.sendAllReports(ctx)
		sr, _ := gc.coord.Table().Shard(sid)
		return sr.Primary == newPrim && sr.MinCommittedTerm == sr.Term && newRep.IsOpen()
	}, gc.shardDiag)
	writeDone := make(chan error, 1)
	go func() {
		_, wErr := extCreate(ctx, gc.nodes[newPrim].Engine(sid), gateCreateState(gateRunID(uint64(gc.clk.NowMS()), 47_301), "gap-forced-elect-w", 64))
		writeDone <- wErr
	}()
	var wErr error
	waitUntilSim(t, gc.clk, 30*time.Second, "write W commits on the new primary", func() bool {
		select {
		case wErr = <-writeDone:
			return true
		default:
			gc.advanceClock(2 * time.Millisecond)
			return false
		}
	})
	require.NoError(t, wErr)
}

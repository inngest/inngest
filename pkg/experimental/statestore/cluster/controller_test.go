package cluster_test

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

type fakeTimer struct {
	clk      *fakeClock
	mu       sync.Mutex
	deadline time.Duration
	fn       func()
	active   bool
}

func (ft *fakeTimer) Stop() bool {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	was := ft.active
	ft.active = false
	return was
}

func (ft *fakeTimer) Reset(d time.Duration) bool {
	ft.clk.mu.Lock()
	now := ft.clk.mono
	ft.clk.mu.Unlock()

	ft.mu.Lock()
	was := ft.active
	ft.deadline = now + d
	ft.active = true
	ft.mu.Unlock()
	return was
}

type fakeClock struct {
	mu     sync.Mutex
	wall   time.Time
	mono   time.Duration
	timers []*fakeTimer
}

func newFakeClock() *fakeClock {
	return &fakeClock{
		wall: time.UnixMilli(1_700_000_000_000).UTC(),
		mono: 10 * time.Second,
	}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *fakeClock) NowMS() int64 {
	return c.Now().UnixMilli()
}

func (c *fakeClock) MonoNow() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mono
}

func (c *fakeClock) AfterFunc(d time.Duration, fn func()) sys.Timer {
	c.mu.Lock()
	ft := &fakeTimer{
		clk:      c,
		deadline: c.mono + d,
		fn:       fn,
		active:   true,
	}
	c.timers = append(c.timers, ft)
	c.mu.Unlock()
	return ft
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.mono += d
	c.wall = c.wall.Add(d)
	now := c.mono
	var ready []*fakeTimer
	remaining := c.timers[:0]
	for _, ft := range c.timers {
		ft.mu.Lock()
		if ft.active && ft.deadline <= now {
			ft.active = false
			ready = append(ready, ft)
		} else if ft.active {
			remaining = append(remaining, ft)
		}
		ft.mu.Unlock()
	}
	c.timers = remaining
	c.mu.Unlock()

	for _, ft := range ready {
		ft.fn()
	}
}

func TestMonotonicLeaseTracker(t *testing.T) {
	clk := newFakeClock()
	lt := cluster.NewLeaseTracker()
	require.False(t, lt.Valid(clk.MonoNow()))
	require.Equal(t, time.Duration(0), lt.Remaining(clk.MonoNow()))

	// Capture reqStartMono before sending RPC; ack arrives 600ms later.
	reqStart := clk.MonoNow()
	clk.Advance(600 * time.Millisecond)
	lt.RecordRenewal(reqStart, 1500*time.Millisecond)

	// Delayed ack strictly shortens remaining lease to 900ms, never extends to 1500ms.
	require.True(t, lt.Valid(clk.MonoNow()))
	require.Equal(t, 900*time.Millisecond, lt.Remaining(clk.MonoNow()))

	// Out-of-order older ack cannot shorten or corrupt a newer lease.
	lt.RecordRenewal(reqStart-200*time.Millisecond, 1500*time.Millisecond)
	require.Equal(t, 900*time.Millisecond, lt.Remaining(clk.MonoNow()))

	// Advancing to expiry invalidates the lease.
	clk.Advance(900 * time.Millisecond)
	require.False(t, lt.Valid(clk.MonoNow()))
	require.Equal(t, time.Duration(0), lt.Remaining(clk.MonoNow()))

	// Revoke immediately invalidates an active lease.
	lt.RecordRenewal(clk.MonoNow(), 1500*time.Millisecond)
	require.True(t, lt.Valid(clk.MonoNow()))
	lt.Revoke()
	require.False(t, lt.Valid(clk.MonoNow()))
}

func TestPromotionTimingFenceAndLeaderTurnoverGrace(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	oldPrimary := s.Primary
	follower := s.Replicas[1]

	// Both replicas report at t=0.
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: oldPrimary,
		BootID: "boot-p",
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 100, Open: true},
		},
	})
	require.NoError(t, err)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: follower,
		BootID: "boot-f",
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 100, Open: true},
		},
	})
	require.NoError(t, err)

	// Configure short NodeDeadAfter (500ms) < LeaseTTL (1500ms): under pure
	// PacificA lease-expiry failover, once oldPrimary is past NodeDeadAfter,
	// Controller immediately proposes CmdElectPrimary with WaitLeaseBeforeOpen=true
	// (avoiding double-waiting on top of the new primary's local LeaseTTL+MaxDrift
	// wait while the coordinator immediately stops renewing oldPrimary's shard lease).
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:         clk,
		NodeDeadAfter: 500 * time.Millisecond,
	})

	// Advance 700ms and refresh only follower: oldPrimary is past NodeDeadAfter
	// (700ms > 500ms), so Controller elects follower immediately with
	// WaitLeaseBeforeOpen=true.
	clk.Advance(700 * time.Millisecond)
	fNode, _ := coord.Table().Node(follower)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: follower,
		BootID: fNode.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 100, Open: true},
		},
	})
	require.NoError(t, err)

	require.NoError(t, ctrl.Step(ctx))
	after, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, follower, after.Primary, "controller must elect live follower once primary exceeds NodeDeadAfter")
	require.True(t, after.WaitLeaseBeforeOpen, "unplanned CmdElectPrimary over prior primary must require local lease-expiry wait")
	require.Equal(t, []string{follower}, after.InSync)

	// Now verify coordinator leader turnover enforces the full leadership grace window.
	coord.SimulateLeaderTurnover()
	graceUntil := coord.LeaderGraceUntil()
	require.Equal(t, clk.MonoNow()+cluster.DefaultLeaseTTL+cluster.DefaultMaxLeaseDrift, graceUntil)

	// Confirm term 2 barrier on follower, then expand oldPrimary back and report
	// only oldPrimary while follower goes silent.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  after.Epoch,
		ExpectedTerm:   after.Term,
		NodeID:         after.Primary,
		ProposerNodeID: after.Primary,
		ProposerBootID: after.PrimaryBootID,
		Term:           after.Term,
	})
	require.NoError(t, err)
	after, _ = coord.Table().Shard(s.ShardID)
	pNode, _ := coord.Table().Node(oldPrimary)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdBeginExpand,
		ShardID:         s.ShardID,
		ExpectedEpoch:   after.Epoch,
		ExpectedTerm:    after.Term,
		ProposerNodeID:  after.Primary,
		ProposerBootID:  after.PrimaryBootID,
		CandidateBootID: pNode.BootID,
		NodeID:          oldPrimary,
	})
	require.NoError(t, err)
	after, _ = coord.Table().Shard(s.ShardID)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         s.ShardID,
		ExpectedEpoch:   after.Epoch,
		ExpectedTerm:    after.Term,
		ProposerNodeID:  after.Primary,
		ProposerBootID:  after.PrimaryBootID,
		CandidateBootID: pNode.BootID,
		NodeID:          oldPrimary,
	})
	require.NoError(t, err)

	clk.Advance(1000 * time.Millisecond)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: oldPrimary,
		BootID: pNode.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 2, DurableLSN: 100, Open: true},
		},
	})
	require.NoError(t, err)

	// Still inside grace window (1000ms < 1520ms): must NOT elect.
	require.NoError(t, ctrl.Step(ctx))
	duringGrace, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, follower, duringGrace.Primary, "must not promote during leader turnover grace window")

	// Advance past grace window (total 1600ms > 1520ms) and refresh oldPrimary.
	clk.Advance(600 * time.Millisecond)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: oldPrimary,
		BootID: pNode.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 2, DurableLSN: 100, Open: true},
		},
	})
	require.NoError(t, err)

	require.NoError(t, ctrl.Step(ctx))
	afterGrace, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, oldPrimary, afterGrace.Primary)
}

func TestAuthoritativeRestartSelectsHighestTermLSN(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           3,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	// Confirm Term 1 barrier before voluntary TransferPrimary to Term 2.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         s.Primary,
		ProposerNodeID: s.Primary,
		ProposerBootID: s.PrimaryBootID,
		Term:           s.Term,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	// Advance shard to Term 2 and confirm MinCommittedTerm = 2.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdTransferPrimary,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		ProposerNodeID:  s.Primary,
		ProposerBootID:  s.PrimaryBootID,
		FromNode:        s.Primary,
		ToNode:          s.Replicas[1],
		CandidateBootID: coord.Table().Nodes[s.Replicas[1]].BootID,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         s.Primary,
		ProposerNodeID: s.Primary,
		ProposerBootID: s.PrimaryBootID,
		Term:           s.Term,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	require.Equal(t, uint64(2), s.MinCommittedTerm)

	// Simulate primary crashing while the two followers survive/report:
	// - replicaA has stale LastTerm=1 with high DurableLSN=9999 (MUST BE REJECTED because < MinCommittedTerm=2!)
	// - replicaB has LastTerm=2 with DurableLSN=400 (MUST WIN!)
	primary := s.Primary
	var replicaA, replicaB string
	for _, r := range s.Replicas {
		if r == primary {
			continue
		}
		if replicaA == "" {
			replicaA = r
		} else {
			replicaB = r
		}
	}

	// Advance past dead threshold so primary is dead.
	clk.Advance(3 * time.Second)
	nodeA, _ := coord.Table().Node(replicaA)
	nodeB, _ := coord.Table().Node(replicaB)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: replicaA,
		BootID: nodeA.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 9999, Open: true},
		},
	})
	require.NoError(t, err)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: replicaB,
		BootID: nodeB.BootID,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 2, DurableLSN: 400, Open: true},
		},
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: func(pctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sr, _ := coord.Table().Shard(shardID)
			_, pErr := coord.Propose(pctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  coord.Table().Nodes[fromNodeID].BootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: coord.Table().Nodes[toNodeID].BootID,
			})
			return pErr
		},
	})
	require.NoError(t, ctrl.Step(ctx))

	elected, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, replicaB, elected.Primary, "must pick replica with LastTerm >= MinCommittedTerm, never stale lower term with higher LSN")
	require.Equal(t, uint64(3), elected.Term)
	// On RF=3 failover, dead primary was removed while both surviving live replicas stayed in sync.
	require.ElementsMatch(t, []string{replicaA, replicaB}, elected.InSync)
}

func TestRF1CircuitBreakerAndAZBrownoutGuard(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 10,
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                         clk,
		RF1CircuitBreakerRatio:        0.10,
		CorrelatedAZBrownoutThreshold: 2,
	})

	// Confirm Term 1 barrier on all shards and report all 3 nodes healthy with open primary reports.
	for _, sid := range coord.Table().RunShardIDs {
		sh, _ := coord.Table().Shard(sid)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}
	reportHealthyPrimaries := func(c *cluster.MemCoordinator, extra map[string]map[uint32]cluster.ShardReport) {
		tbl := c.Table()
		for _, n := range threeAZNodes()[:3] {
			shards := map[uint32]cluster.ShardReport{}
			for _, sid := range tbl.RunShardIDs {
				sh := tbl.Shards[sid]
				if sh.Primary == n.ID {
					sr := cluster.ShardReport{
						ShardID: sid,
						Term:    sh.Term,
						Role:    "primary",
						Open:    true,
					}
					if extra != nil {
						if ov, ok := extra[n.ID][sid]; ok {
							sr.FollowerAckP99US = ov.FollowerAckP99US
						}
					}
					shards[sid] = sr
				}
			}
			_, rErr := c.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: shards})
			require.NoError(t, rErr)
		}
	}
	reportHealthyPrimaries(coord, nil)

	// Latency SLA soft-shrinks must NEVER shrink RF=2 down to single-copy RF=1.
	s1, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	err = ctrl.ProposeLatencyShrink(ctx, s1.ShardID, s1.Replicas[1], s1.Primary, s1.PrimaryBootID, s1.Term, s1.Epoch)
	require.ErrorIs(t, err, cluster.ErrCircuitBreakerOpen)
	s1, _ = coord.Table().Shard(s1.ShardID)
	require.Len(t, s1.InSync, 2)

	// Hard-timeout shrinks on a live follower still enforce the 10% RF=1 circuit
	// breaker: 1st succeeds (0/10 < 10%), 2nd is blocked (1/10 >= 10%).
	require.NoError(t, ctrl.ProposeTimeoutShrink(ctx, s1.ShardID, s1.Replicas[1], s1.Primary, s1.PrimaryBootID, s1.Term, s1.Epoch))
	s1, _ = coord.Table().Shard(s1.ShardID)
	require.Len(t, s1.InSync, 1)

	s2, _ := coord.Table().Shard(coord.Table().RunShardIDs[1])
	err = ctrl.ProposeTimeoutShrink(ctx, s2.ShardID, s2.Replicas[1], s2.Primary, s2.PrimaryBootID, s2.Term, s2.Epoch)
	require.ErrorIs(t, err, cluster.ErrCircuitBreakerOpen)
	s2, _ = coord.Table().Shard(s2.ShardID)
	require.Len(t, s2.InSync, 2)

	// Controller.Step no longer initiates dead-follower shrinks autonomously;
	// the live primary initiates hard timeout shrinks via ProposeTimeoutShrink,
	// which bypasses the latency circuit breaker when the follower is dead.
	deadFollower := s2.Replicas[1]
	clk.Advance(2500 * time.Millisecond)
	for _, n := range threeAZNodes()[:3] {
		if n.ID == deadFollower {
			continue
		}
		_, err = coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID})
		require.NoError(t, err)
	}
	require.NoError(t, ctrl.Step(ctx))
	s2, _ = coord.Table().Shard(s2.ShardID)
	require.Len(t, s2.InSync, 2, "controller Step must not autonomously shrink dead followers")
	require.NoError(t, ctrl.ProposeTimeoutShrink(ctx, s2.ShardID, deadFollower, s2.Primary, s2.PrimaryBootID, s2.Term, s2.Epoch))
	s2, _ = coord.Table().Shard(s2.ShardID)
	require.Len(t, s2.InSync, 1, "primary-initiated hard dead-node shrink must bypass latency circuit breaker")

	// Correlated cross-AZ brownout guard test on a fresh cluster (0% RF=1 initially).
	coord2 := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord2.Close() }()
	_, err = coord2.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 10,
	})
	require.NoError(t, err)

	ctrl2 := cluster.NewController(coord2, cluster.ControllerConfig{
		Clock:                         clk,
		RF1CircuitBreakerRatio:        0.50, // high ratio so only AZ brownout triggers
		CorrelatedAZBrownoutThreshold: 2,
	})

	// Pick two shards sharing the same (primaryAZ, followerAZ) pair and report
	// simultaneous high follower ack latency (> 50ms default).
	var pairShards []cluster.ShardRow
	var targetAZ0, targetAZ1 string
	tbl2 := coord2.Table()
	for _, id := range tbl2.RunShardIDs {
		sh := tbl2.Shards[id]
		pAZ := tbl2.Nodes[sh.Primary].AZ
		fAZ := tbl2.Nodes[sh.Replicas[1]].AZ
		if targetAZ0 == "" {
			targetAZ0, targetAZ1 = pAZ, fAZ
		}
		if (pAZ == targetAZ0 && fAZ == targetAZ1) || (pAZ == targetAZ1 && fAZ == targetAZ0) {
			pairShards = append(pairShards, sh)
		}
	}
	require.GreaterOrEqual(t, len(pairShards), 2)

	// Submit primary reports showing both shards spiking over the AZ link.
	for _, sid := range coord2.Table().RunShardIDs {
		sh, _ := coord2.Table().Shard(sid)
		_, err = coord2.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}
	byPrimary := map[string]map[uint32]cluster.ShardReport{}
	for _, sh := range pairShards[:2] {
		if byPrimary[sh.Primary] == nil {
			byPrimary[sh.Primary] = map[uint32]cluster.ShardReport{}
		}
		byPrimary[sh.Primary][sh.ShardID] = cluster.ShardReport{
			ShardID:          sh.ShardID,
			Term:             sh.Term,
			Role:             "primary",
			Open:             true,
			FollowerAckP99US: map[string]uint64{sh.Replicas[1]: 60_000},
		}
	}
	reportHealthyPrimaries(coord2, byPrimary)

	sh0, _ := coord2.Table().Shard(pairShards[0].ShardID)
	require.False(t, ctrl2.AllowLatencyShrink(coord2.Table(), sh0.ShardID, sh0.Replicas[1], clk.MonoNow()))
	require.ErrorIs(t, ctrl2.ProposeLatencyShrink(ctx, sh0.ShardID, sh0.Replicas[1], sh0.Primary, sh0.PrimaryBootID, sh0.Term, sh0.Epoch), cluster.ErrCircuitBreakerOpen)
	// Correlated AZ brownout guard also blocks live-peer timeout shrinks from
	// dropping to RF=1 even when RF1CircuitBreakerRatio (0.50) would allow it.
	require.ErrorIs(t, ctrl2.ProposeTimeoutShrink(ctx, sh0.ShardID, sh0.Replicas[1], sh0.Primary, sh0.PrimaryBootID, sh0.Term, sh0.Epoch), cluster.ErrCircuitBreakerOpen)
}

func TestAntiFlapQuarantineMarksNodeDegraded(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           3,
		NumRunShards: 12,
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.50,
		AntiFlapCooldown:       30 * time.Second,
		AntiFlapMaxShrinks:     3,
	})

	// Pick one shard, confirm Term 1 barrier, and repeatedly latency-shrink and re-expand its follower.
	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         s.Primary,
		ProposerNodeID: s.Primary,
		ProposerBootID: s.PrimaryBootID,
		Term:           s.Term,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	flappyNode := s.Replicas[1]
	flappyBoot := coord.Table().Nodes[flappyNode].BootID
	reportPrimary := func() {
		tbl := coord.Table()
		curShard, _ := tbl.Shard(s.ShardID)
		for _, n := range tbl.Nodes {
			if n.ID == flappyNode {
				continue
			}
			var shards map[uint32]cluster.ShardReport
			if n.ID == curShard.Primary {
				shards = map[uint32]cluster.ShardReport{
					curShard.ShardID: {ShardID: curShard.ShardID, Term: curShard.Term, Role: "primary", Open: true},
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: shards,
			})
			require.NoError(t, rErr)
		}
	}
	reportPrimary()

	// 1st shrink.
	require.NoError(t, ctrl.ProposeLatencyShrink(ctx, s.ShardID, flappyNode, s.Primary, s.PrimaryBootID, s.Term, s.Epoch))
	// Immediately after shrink, cooldown blocks expansion.
	require.False(t, ctrl.CanExpandInSync(flappyNode, s.ShardID, clk.MonoNow()))

	// Advance past cooldown (35s), but report unhealthy apply latency (>= DefaultAntiFlapHealthyLatencyUS): still blocked!
	clk.Advance(35 * time.Second)
	reportPrimary()
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: flappyNode,
		BootID: flappyBoot,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LocalApplyP99US: cluster.DefaultAntiFlapHealthyLatencyUS + 1000},
		},
	})
	require.NoError(t, err)
	require.False(t, ctrl.CanExpandInSync(flappyNode, s.ShardID, clk.MonoNow()))

	// Report healthy apply latency (< DefaultAntiFlapHealthyLatencyUS): expansion allowed!
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: flappyNode,
		BootID: flappyBoot,
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LocalApplyP99US: cluster.DefaultAntiFlapHealthyLatencyUS / 2},
		},
	})
	require.NoError(t, err)
	require.True(t, ctrl.CanExpandInSync(flappyNode, s.ShardID, clk.MonoNow()))

	// Re-expand, then trigger 2nd and 3rd shrinks within the 10m window.
	for attempt := 2; attempt <= 3; attempt++ {
		s, _ = coord.Table().Shard(s.ShardID)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdBeginExpand,
			ShardID:         s.ShardID,
			ExpectedEpoch:   s.Epoch,
			ExpectedTerm:    s.Term,
			ProposerNodeID:  s.Primary,
			ProposerBootID:  s.PrimaryBootID,
			CandidateBootID: flappyBoot,
			NodeID:          flappyNode,
		})
		require.NoError(t, err)
		s, _ = coord.Table().Shard(s.ShardID)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:            cluster.CmdExpandInSync,
			ShardID:         s.ShardID,
			ExpectedEpoch:   s.Epoch,
			ExpectedTerm:    s.Term,
			ProposerNodeID:  s.Primary,
			ProposerBootID:  s.PrimaryBootID,
			CandidateBootID: flappyBoot,
			NodeID:          flappyNode,
		})
		require.NoError(t, err)
		clk.Advance(35 * time.Second)
		reportPrimary()
		s, _ = coord.Table().Shard(s.ShardID)
		require.NoError(t, ctrl.ProposeLatencyShrink(ctx, s.ShardID, flappyNode, s.Primary, s.PrimaryBootID, s.Term, s.Epoch))
	}

	// After 3 slow shrinks within 10 minutes, node must be quarantined as Degraded.
	node, ok := coord.Table().Node(flappyNode)
	require.True(t, ok)
	require.True(t, node.Degraded, "node should be marked Degraded after 3 slow shrinks")
	require.False(t, ctrl.CanExpandInSync(flappyNode, s.ShardID, clk.MonoNow()+time.Minute))
}

func TestSlowPrimaryZeroRFDipTransfer(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	slowPrimary := s.Primary
	fastFollower := s.Replicas[1]
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         slowPrimary,
		ProposerNodeID: slowPrimary,
		ProposerBootID: s.PrimaryBootID,
		Term:           s.Term,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		SlowPrimaryThresholdUS: 8000,
		SlowPrimaryDuration:    5 * time.Second,
		TransferPrimaryFunc: func(pctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sr, _ := coord.Table().Shard(shardID)
			_, pErr := coord.Propose(pctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  coord.Table().Nodes[fromNodeID].BootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: coord.Table().Nodes[toNodeID].BootID,
			})
			return pErr
		},
	})

	pBoot := coord.Table().Nodes[slowPrimary].BootID
	fBoot := coord.Table().Nodes[fastFollower].BootID
	reportBoth := func(primaryUS, followerUS uint64) {
		_, err := coord.Report(ctx, cluster.NodeReport{
			NodeID: slowPrimary,
			BootID: pBoot,
			Shards: map[uint32]cluster.ShardReport{
				s.ShardID: {
					ShardID:         s.ShardID,
					Term:            s.Term,
					LastTerm:        s.Term,
					DurableLSN:      1,
					CommittedLSN:    1,
					LocalApplyP99US: primaryUS,
					DiskReadP99US:   500,
				},
			},
		})
		require.NoError(t, err)
		_, err = coord.Report(ctx, cluster.NodeReport{
			NodeID: fastFollower,
			BootID: fBoot,
			Shards: map[uint32]cluster.ShardReport{
				s.ShardID: {
					ShardID:         s.ShardID,
					Term:            s.Term,
					LastTerm:        s.Term,
					DurableLSN:      1,
					LocalApplyP99US: followerUS,
					DiskReadP99US:   500,
				},
			},
		})
		require.NoError(t, err)
	}

	// t=0: primary spikes to 12ms while follower is at 1ms.
	reportBoth(12_000, 1000)
	require.NoError(t, ctrl.Step(ctx))
	cur, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, slowPrimary, cur.Primary, "must not transfer before SlowPrimaryDuration")

	// Advance 4s (still < 5s) keeping both nodes alive.
	for range 4 {
		clk.Advance(time.Second)
		reportBoth(12_000, 1000)
		require.NoError(t, ctrl.Step(ctx))
	}
	cur, _ = coord.Table().Shard(s.ShardID)
	require.Equal(t, slowPrimary, cur.Primary)

	// Advance 1 more second (total 5s >= SlowPrimaryDuration) -> transfers primary with ZERO RF dip!
	clk.Advance(time.Second)
	reportBoth(12_000, 1000)
	require.NoError(t, ctrl.Step(ctx))

	cur, _ = coord.Table().Shard(s.ShardID)
	require.Equal(t, fastFollower, cur.Primary)
	require.ElementsMatch(t, []string{slowPrimary, fastFollower}, cur.InSync, "old primary must stay in InSync for zero RF dip")
}

func TestPlannedRFPlusOneDrainNeverDipsBelowRF(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:3],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	drainingPrimary := s.Primary
	keptFollower := s.Replicas[1]
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         drainingPrimary,
		ProposerNodeID: drainingPrimary,
		ProposerBootID: s.PrimaryBootID,
		Term:           s.Term,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	var replacement string
	for _, n := range coord.Table().LiveNodes() {
		if n.ID != drainingPrimary && n.ID != keptFollower {
			replacement = n.ID
			break
		}
	}
	require.NotEmpty(t, replacement)

	// Mark drainingPrimary for drain.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: drainingPrimary,
		Drain:  new(true),
	})
	require.NoError(t, err)

	reportAllLive := func() {
		for _, n := range threeAZNodes()[:3] {
			_, err := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID})
			require.NoError(t, err)
		}
	}
	reportAllLive()

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: func(pctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sr, _ := coord.Table().Shard(shardID)
			_, pErr := coord.Propose(pctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  coord.Table().Nodes[fromNodeID].BootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: coord.Table().Nodes[toNodeID].BootID,
			})
			return pErr
		},
		PrimaryShrinkFunc: func(pctx context.Context, primaryNodeID string, shardID uint32, targetNodeID string, expectedTerm, expectedEpoch uint64) error {
			_, pErr := coord.Propose(pctx, cluster.Command{
				Type:           cluster.CmdShrinkInSync,
				ShardID:        shardID,
				ExpectedEpoch:  expectedEpoch,
				ExpectedTerm:   expectedTerm,
				ProposerNodeID: primaryNodeID,
				ProposerBootID: coord.Table().Nodes[primaryNodeID].BootID,
				NodeID:         targetNodeID,
			})
			return pErr
		},
	})

	// Step 1: Controller adds replacement -> RF+1 replicas (3), InSync still 2.
	require.NoError(t, ctrl.Step(ctx))
	s, _ = coord.Table().Shard(s.ShardID)
	require.Len(t, s.Replicas, 3)
	require.Contains(t, s.Replicas, replacement)
	require.GreaterOrEqual(t, len(s.InSync), 2)

	// Step 2: Before replacement catches up, another Step MUST NOT shrink drainingPrimary.
	require.NoError(t, ctrl.Step(ctx))
	s, _ = coord.Table().Shard(s.ShardID)
	require.Len(t, s.Replicas, 3)
	require.Len(t, s.InSync, 2)
	require.Equal(t, drainingPrimary, s.Primary)

	// Replacement finishes catch-up and joins InSync -> len(InSync) == 3.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdBeginExpand,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		ProposerNodeID:  s.Primary,
		ProposerBootID:  s.PrimaryBootID,
		CandidateBootID: coord.Table().Nodes[replacement].BootID,
		NodeID:          replacement,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdExpandInSync,
		ShardID:         s.ShardID,
		ExpectedEpoch:   s.Epoch,
		ExpectedTerm:    s.Term,
		ProposerNodeID:  s.Primary,
		ProposerBootID:  s.PrimaryBootID,
		CandidateBootID: coord.Table().Nodes[replacement].BootID,
		NodeID:          replacement,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)
	require.Len(t, s.InSync, 3)

	// Step 3: TransferPrimary off drainingPrimary (InSync stays 3).
	require.NoError(t, ctrl.Step(ctx))
	s, _ = coord.Table().Shard(s.ShardID)
	require.NotEqual(t, drainingPrimary, s.Primary)
	require.Len(t, s.InSync, 3)

	// Step 4: ShrinkInSync removes drainingPrimary (InSync becomes 2 == RF).
	require.NoError(t, ctrl.Step(ctx))
	s, _ = coord.Table().Shard(s.ShardID)
	require.Len(t, s.InSync, 2)
	require.NotContains(t, s.InSync, drainingPrimary)

	// Step 5: RemoveReplica removes drainingPrimary (Replicas becomes 2 == RF, InSync stays 2 == RF).
	require.NoError(t, ctrl.Step(ctx))
	s, _ = coord.Table().Shard(s.ShardID)
	require.ElementsMatch(t, []string{keptFollower, replacement}, s.Replicas)
	require.ElementsMatch(t, []string{keptFollower, replacement}, s.InSync)
}

func TestControllerBackgroundLoopStartStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:        clk,
		StepInterval: 100 * time.Millisecond,
	})
	ctrl.Start(ctx)
	clk.Advance(100 * time.Millisecond)
	ctrl.Stop()
}

func TestNonISRReplicaBlockedFromElectionWhenSoleInSyncPrimaryCrashes(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        threeAZNodes()[:2],
		RF:           2,
		NumRunShards: 1,
	})
	require.NoError(t, err)

	s, _ := coord.Table().Shard(coord.Table().RunShardIDs[0])
	primary := s.Primary
	shrunkFollower := s.Replicas[1]

	// Confirm Term 1 barrier so MinCommittedTerm == Term == 1.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdConfirmTermBarrier,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		NodeID:         primary,
		ProposerNodeID: primary,
		ProposerBootID: s.PrimaryBootID,
		Term:           1,
	})
	require.NoError(t, err)
	s, _ = coord.Table().Shard(s.ShardID)

	// Shrink follower out of InSync during Term 1; primary now operates at RF=1.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:           cluster.CmdShrinkInSync,
		ShardID:        s.ShardID,
		ExpectedEpoch:  s.Epoch,
		ExpectedTerm:   s.Term,
		ProposerNodeID: s.Primary,
		ProposerBootID: s.PrimaryBootID,
		NodeID:         shrunkFollower,
	})
	require.NoError(t, err)

	// Sole InSync primary crashes while the out-of-sync follower reports
	// LastTerm == 1 == MinCommittedTerm. Electing shrunkFollower would lose
	// committed RF=1 writes, so Controller MUST refuse to elect it.
	clk.Advance(3 * time.Second)
	_, err = coord.Report(ctx, cluster.NodeReport{
		NodeID: shrunkFollower,
		BootID: "boot-f",
		Shards: map[uint32]cluster.ShardReport{
			s.ShardID: {ShardID: s.ShardID, LastTerm: 1, DurableLSN: 50, Open: false, Role: "follower"},
		},
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock: clk,
		TransferPrimaryFunc: func(pctx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sr, _ := coord.Table().Shard(shardID)
			_, pErr := coord.Propose(pctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sr.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  coord.Table().Nodes[fromNodeID].BootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: coord.Table().Nodes[toNodeID].BootID,
			})
			return pErr
		},
	})
	require.NoError(t, ctrl.Step(ctx))

	after, _ := coord.Table().Shard(s.ShardID)
	require.Equal(t, primary, after.Primary, "out-of-sync replica shrunk at Term T must never be elected when sole InSync primary crashes")
	require.Equal(t, uint64(1), after.Term)
}

func TestTableGatedLeaseRenewalAndReportMonotonicity(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	tbl, err := coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdInit,
		Nodes: []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "boot-1"},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "boot-2"},
		},
		RF:           2,
		NumRunShards: 4,
	})
	require.NoError(t, err)

	// Pick two shards owned by n1.
	var owned []uint32
	for _, sid := range tbl.RunShardIDs {
		if sr, _ := tbl.Shard(sid); sr.Primary == "n1" {
			owned = append(owned, sid)
		}
	}
	require.GreaterOrEqual(t, len(owned), 2)
	s1, s2 := owned[0], owned[1]

	lb := coord.LeaseBook()

	// Out-of-order report monotonicity: older SentMono with same BootID is ignored.
	r1, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   "n1",
		BootID:   "boot-1",
		SentMono: 20 * time.Second,
		Shards:   map[uint32]cluster.ShardReport{s1: {ShardID: s1, DurableLSN: 200}},
	})
	require.NoError(t, err)
	require.Equal(t, cluster.DefaultLeaseTTL, r1.LeaseTTL)
	require.Equal(t, uint64(1), r1.GrantedShards[s1])
	require.Equal(t, uint64(1), r1.GrantedShards[s2])
	granted1, ok := lb.GrantedUntil("n1")
	require.True(t, ok)

	clk.Advance(500 * time.Millisecond)
	staleReply, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   "n1",
		BootID:   "boot-1",
		SentMono: 10 * time.Second, // older than 20s!
		Shards:   map[uint32]cluster.ShardReport{s1: {ShardID: s1, DurableLSN: 100}},
	})
	require.NoError(t, err)
	require.Equal(t, time.Duration(0), staleReply.LeaseTTL, "stale out-of-order report must not grant a lease renewal")
	require.Empty(t, staleReply.GrantedShards)
	grantedAfterStale, _ := lb.GrantedUntil("n1")
	require.Equal(t, granted1, grantedAfterStale, "stale report must not extend or shrink grantedUntil")
	require.Equal(t, uint64(200), lb.LatestReports()["n1"].Report.Shards[s1].DurableLSN, "stale report must not overwrite newer telemetry")

	// Elect n2 as primary for s1 only; s2 remains owned by n1.
	sr1, _ := coord.Table().Shard(s1)
	_, err = coord.Propose(ctx, cluster.Command{
		Type:            cluster.CmdElectPrimary,
		ShardID:         s1,
		ExpectedEpoch:   sr1.Epoch,
		NodeID:          "n2",
		CandidateBootID: coord.Table().Nodes["n2"].BootID,
		CandidateTerm:   1,
	})
	require.NoError(t, err)

	// Immediately on next Report from n1, s1 MUST NOT be granted, while healthy s2 IS still granted!
	afterElect, err := coord.Report(ctx, cluster.NodeReport{
		NodeID:   "n1",
		BootID:   "boot-1",
		SentMono: 25 * time.Second,
	})
	require.NoError(t, err)
	require.Equal(t, cluster.DefaultLeaseTTL, afterElect.LeaseTTL)
	_, hasS1 := afterElect.GrantedShards[s1]
	require.False(t, hasS1, "deposed shard s1 must immediately stop receiving lease renewals")
	require.Equal(t, uint64(1), afterElect.GrantedShards[s2], "other healthy shard s2 on n1 must continue receiving lease renewals")
}

func TestKVClusterMixedLatencyDoesNotSelfQuarantine(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "n1:9001", AZ: "us-east-2c", BootID: "b1", Voter: true, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV)},
		{ID: "n2", Addr: "n2:9001", AZ: "us-east-2c", BootID: "b2", Voter: true, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV)},
		{ID: "n3", Addr: "n3:9001", AZ: "us-east-2c", BootID: "b3", Voter: true, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV)},
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		Nodes:       nodes,
		RF:          3,
		NumKVShards: 18,
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

	// Confirm term barriers on all 18 KV shards.
	for _, sid := range coord.Table().KVShardIDs {
		sh, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}

	// Simulate 60s of mixed 512B..8MiB KV traffic where every follower reports
	// 145 ms P99 small-frame ack latency (above the 8ms run-shard SLA, below the
	// 500ms KV threshold) and advancing LSNs.
	for tick := uint64(1); tick <= 60; tick++ {
		clk.Advance(time.Second)
		tbl := coord.Table()
		for _, n := range nodes {
			shards := make(map[uint32]cluster.ShardReport)
			for _, sid := range tbl.KVShardIDs {
				sh := tbl.Shards[sid]
				if sh.Primary == n.ID {
					acks := make(map[string]uint64, len(sh.InSync)-1)
					for _, peer := range sh.InSync {
						if peer != n.ID {
							acks[peer] = 145_000
						}
					}
					shards[sid] = cluster.ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 100,
						CommittedLSN:     tick * 100,
						AppliedLSN:       tick * 100,
						FollowerAckP99US: acks,
					}
				} else {
					shards[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						Role:            "follower",
						DurableLSN:      tick * 100,
						CommittedLSN:    tick * 100,
						AppliedLSN:      tick * 100,
						LocalApplyP99US: 25_000,
					}
				}
			}
			_, err = coord.Report(ctx, cluster.NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: shards,
			})
			require.NoError(t, err)
		}
		require.NoError(t, ctrl.Step(ctx))
	}

	tbl := coord.Table()
	for _, n := range nodes {
		nr, ok := tbl.Node(n.ID)
		require.True(t, ok)
		require.False(t, nr.Degraded, "healthy KV node %s must not be marked Degraded under 145ms mixed workload", n.ID)
	}
	for _, sid := range tbl.KVShardIDs {
		sh := tbl.Shards[sid]
		require.Len(t, sh.InSync, 3, "KV shard %d must remain 3/3 InSync", sid)
	}
}

func TestClusterWideLatencySpikeBlocksShrinkAndDegradeCascade(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "n1:9001", AZ: "us-east-2c", BootID: "b1", Voter: true, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV)},
		{ID: "n2", Addr: "n2:9001", AZ: "us-east-2c", BootID: "b2", Voter: true, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV)},
		{ID: "n3", Addr: "n3:9001", AZ: "us-east-2c", BootID: "b3", Voter: true, ShardKinds: cluster.NewShardKindSet(cluster.ShardKindKV)},
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		Nodes:       nodes,
		RF:          3,
		NumKVShards: 6,
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.50,
		AntiFlapMaxShrinks:     3,
	})
	for _, sid := range coord.Table().KVShardIDs {
		sh, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}

	// 1. Cluster-wide spike (> 500ms on ALL 3 nodes simultaneously) must NOT
	// shrink any follower or mark any node Degraded.
	for tick := uint64(1); tick <= 20; tick++ {
		clk.Advance(time.Second)
		tbl := coord.Table()
		for _, n := range nodes {
			shards := make(map[uint32]cluster.ShardReport)
			for _, sid := range tbl.KVShardIDs {
				sh := tbl.Shards[sid]
				if sh.Primary == n.ID {
					acks := make(map[string]uint64, len(sh.InSync)-1)
					for _, peer := range sh.InSync {
						if peer != n.ID {
							acks[peer] = 800_000 // 800ms > 500ms KV threshold on all peers
						}
					}
					shards[sid] = cluster.ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 100,
						CommittedLSN:     tick * 100,
						AppliedLSN:       tick * 100,
						FollowerAckP99US: acks,
					}
				}
			}
			_, err = coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: shards})
			require.NoError(t, err)
		}
		require.NoError(t, ctrl.Step(ctx))
	}
	for _, sid := range coord.Table().KVShardIDs {
		require.Len(t, coord.Table().Shards[sid].InSync, 3, "cluster-wide latency spike must not shrink shard %d", sid)
	}
	for _, n := range nodes {
		nr, _ := coord.Table().Node(n.ID)
		require.False(t, nr.Degraded, "cluster-wide latency spike must not degrade %s", n.ID)
	}

	// 2. A single genuine outlier node (n3 > 500ms for > 10s while n1 and n2
	// stay fast) MUST still shrink and can be quarantined, while a 2nd node on a
	// 3-node cluster must NEVER be auto-degraded (majority stays healthy).
	for tick := uint64(21); tick <= 35; tick++ {
		clk.Advance(time.Second)
		tbl := coord.Table()
		for _, n := range nodes {
			shards := make(map[uint32]cluster.ShardReport)
			for _, sid := range tbl.KVShardIDs {
				sh := tbl.Shards[sid]
				if sh.Primary == n.ID {
					acks := make(map[string]uint64, len(sh.InSync)-1)
					for _, peer := range sh.InSync {
						if peer == n.ID {
							continue
						}
						if peer == "n3" {
							acks[peer] = 800_000 // single outlier slow disk
						} else {
							acks[peer] = 5_000
						}
					}
					shards[sid] = cluster.ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 100,
						CommittedLSN:     tick * 100,
						AppliedLSN:       tick * 100,
						FollowerAckP99US: acks,
					}
				}
			}
			_, err = coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: shards})
			require.NoError(t, err)
		}
		require.NoError(t, ctrl.Step(ctx))
	}
	n3Row, _ := coord.Table().Node("n3")
	require.True(t, n3Row.Degraded, "single outlier slow node n3 should be quarantined")

	// Even if n2 subsequently gets 3 slow shrinks, majority-degrade guard must
	// refuse to mark a 2nd node Degraded on a 3-node cluster.
	for tick := uint64(36); tick <= 50; tick++ {
		clk.Advance(time.Second)
		tbl := coord.Table()
		for _, n := range nodes {
			shards := make(map[uint32]cluster.ShardReport)
			for _, sid := range tbl.KVShardIDs {
				sh := tbl.Shards[sid]
				if sh.Primary == n.ID {
					acks := make(map[string]uint64, len(sh.InSync)-1)
					for _, peer := range sh.InSync {
						if peer == n.ID {
							continue
						}
						if peer == "n2" {
							acks[peer] = 800_000
						} else {
							acks[peer] = 5_000
						}
					}
					shards[sid] = cluster.ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 100,
						CommittedLSN:     tick * 100,
						AppliedLSN:       tick * 100,
						FollowerAckP99US: acks,
					}
				}
			}
			_, err = coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: shards})
			require.NoError(t, err)
		}
		require.NoError(t, ctrl.Step(ctx))
	}
	n1Row, _ := coord.Table().Node("n1")
	n2Row, _ := coord.Table().Node("n2")
	require.False(t, n1Row.Degraded, "majority healthy nodes must be preserved")
	require.False(t, n2Row.Degraded, "2nd node on 3-node cluster must not be auto-degraded")
}

func TestCanMarkNodeDegradedPerShardKindPool(t *testing.T) {
	ctx := context.Background()
	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)

	setDegraded := func(t *testing.T, coord *cluster.MemCoordinator, nodeID string, degraded bool) {
		t.Helper()
		_, err := coord.Propose(ctx, cluster.Command{
			Type:     cluster.CmdSetNodeDegraded,
			NodeID:   nodeID,
			Degraded: &degraded,
		})
		require.NoError(t, err)
	}

	t.Run("mixed dedicated pools 5 run-only and 3 KV-only", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []cluster.NodeRow{
			{ID: "r1", Addr: "r1:9001", AZ: "az-a", BootID: "br1", Voter: true, ShardKinds: runOnly},
			{ID: "r2", Addr: "r2:9001", AZ: "az-b", BootID: "br2", Voter: true, ShardKinds: runOnly},
			{ID: "r3", Addr: "r3:9001", AZ: "az-c", BootID: "br3", Voter: true, ShardKinds: runOnly},
			{ID: "r4", Addr: "r4:9001", AZ: "az-a", BootID: "br4", Voter: true, ShardKinds: runOnly},
			{ID: "r5", Addr: "r5:9001", AZ: "az-b", BootID: "br5", Voter: true, ShardKinds: runOnly},
			{ID: "k1", Addr: "k1:9001", AZ: "az-a", BootID: "bk1", Voter: true, ShardKinds: kvOnly},
			{ID: "k2", Addr: "k2:9001", AZ: "az-b", BootID: "bk2", Voter: true, ShardKinds: kvOnly},
			{ID: "k3", Addr: "k3:9001", AZ: "az-c", BootID: "bk3", Voter: true, ShardKinds: kvOnly},
		}
		_, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 4,
			NumKVShards:  3,
		})
		require.NoError(t, err)

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

		// First KV node can be marked degraded (leaves 2/3 KV healthy, 7/8 global).
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k1"))
		setDegraded(t, coord, "k1", true)

		// Second KV node must be blocked (would leave 1/3 KV < 2 even though global is 6/8 >= 5).
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k1"), "already degraded node must return false")
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"), "second KV node must be blocked to preserve KV pool majority")
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k3"), "third KV node must be blocked to preserve KV pool majority")

		// Run-only pool (5 nodes) can still degrade up to 2 nodes (leaving 3/5 run, 2/3 KV, 5/8 global).
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r1"))
		setDegraded(t, coord, "r1", true)
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r2"))
		setDegraded(t, coord, "r2", true)

		// Third run-only node must be blocked (would leave 2/5 run < 3 and 4/8 global < 5).
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r3"))
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"))
	})

	t.Run("overlapping multi-kind node alongside dedicated pools", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		// Run pool = {r1, r2, m1} (size 3, minHealthy 2).
		// KV pool  = {k1, k2, m1} (size 3, minHealthy 2).
		nodes := []cluster.NodeRow{
			{ID: "r1", Addr: "r1:9001", AZ: "az-a", BootID: "br1", Voter: true, ShardKinds: runOnly},
			{ID: "r2", Addr: "r2:9001", AZ: "az-b", BootID: "br2", Voter: true, ShardKinds: runOnly},
			{ID: "k1", Addr: "k1:9001", AZ: "az-a", BootID: "bk1", Voter: true, ShardKinds: kvOnly},
			{ID: "k2", Addr: "k2:9001", AZ: "az-b", BootID: "bk2", Voter: true, ShardKinds: kvOnly},
			{ID: "m1", Addr: "m1:9001", AZ: "az-c", BootID: "bm1", Voter: true, ShardKinds: 0},
		}
		_, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           2,
			NumRunShards: 2,
			NumKVShards:  2,
		})
		require.NoError(t, err)

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

		// Initially m1 serves both active pools at 3/3 healthy, so degrading m1 is allowed.
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "m1"))

		// Once k1 is degraded (KV pool 2/3, Run pool 3/3, global 4/5), degrading m1 must be
		// blocked because it would drop the KV pool to 1/3 healthy.
		setDegraded(t, coord, "k1", true)
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "m1"), "multi-kind node must respect KV pool majority")
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"))

		// Run pool still has 3/3 healthy ({r1, r2, m1}), so r1 can still degrade (leaving Run 2/3, KV 2/3, global 3/5).
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r1"))
		setDegraded(t, coord, "r1", true)
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r2"))
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "m1"))

		// Recover k1 and r1, then degrade m1: both pools drop to 2/3, blocking any further degrade.
		setDegraded(t, coord, "k1", false)
		setDegraded(t, coord, "r1", false)
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "m1"))
		setDegraded(t, coord, "m1", true)
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r1"), "Run pool already at 2/3 after multi-kind node degraded")
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k1"), "KV pool already at 2/3 after multi-kind node degraded")
	})

	t.Run("unused shard kind does not falsely block multi-kind node", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		// 4 run-only nodes + 1 ShardKinds==0 node in a run-only cluster (0 KV shards, 0 Idem shards).
		nodes := []cluster.NodeRow{
			{ID: "r1", Addr: "r1:9001", AZ: "az-a", BootID: "br1", Voter: true, ShardKinds: runOnly},
			{ID: "r2", Addr: "r2:9001", AZ: "az-b", BootID: "br2", Voter: true, ShardKinds: runOnly},
			{ID: "r3", Addr: "r3:9001", AZ: "az-c", BootID: "br3", Voter: true, ShardKinds: runOnly},
			{ID: "r4", Addr: "r4:9001", AZ: "az-a", BootID: "br4", Voter: true, ShardKinds: runOnly},
			{ID: "m1", Addr: "m1:9001", AZ: "az-b", BootID: "bm1", Voter: true, ShardKinds: 0},
		}
		_, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           2,
			NumRunShards: 4,
			NumKVShards:  0,
		})
		require.NoError(t, err)

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

		// m1 is the sole node accepting KV/Idem, but 0 KV/Idem shards exist, so only the active
		// 5-node Run pool governs degradation.
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "m1"))
		setDegraded(t, coord, "m1", true)
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r1"))
		setDegraded(t, coord, "r1", true)
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r2"))
	})

	t.Run("empty shard lists fall back to accepted shard kinds", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

		// Mixed pools with no shards provisioned yet.
		tbl := cluster.NewTable()
		for _, id := range []string{"r1", "r2", "r3", "r4", "r5"} {
			tbl.Nodes[id] = cluster.NodeRow{ID: id, ShardKinds: runOnly}
		}
		for _, id := range []string{"k1", "k2", "k3"} {
			tbl.Nodes[id] = cluster.NodeRow{ID: id, ShardKinds: kvOnly}
		}
		require.True(t, ctrl.CanMarkNodeDegraded(tbl, "k1"))
		k1 := tbl.Nodes["k1"]
		k1.Degraded = true
		tbl.Nodes["k1"] = k1
		require.False(t, ctrl.CanMarkNodeDegraded(tbl, "k2"), "KV pool fallback must still protect 2/3 majority when no shards exist")
		require.True(t, ctrl.CanMarkNodeDegraded(tbl, "r1"))

		// Homogeneous 3-node ShardKinds==0 table with 0 shards.
		hom := cluster.NewTable()
		for _, id := range []string{"n1", "n2", "n3"} {
			hom.Nodes[id] = cluster.NodeRow{ID: id, ShardKinds: 0}
		}
		require.True(t, ctrl.CanMarkNodeDegraded(hom, "n1"))
		n1 := hom.Nodes["n1"]
		n1.Degraded = true
		hom.Nodes["n1"] = n1
		require.False(t, ctrl.CanMarkNodeDegraded(hom, "n2"))
	})

	t.Run("draining and removed nodes excluded from pool majority", func(t *testing.T) {
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []cluster.NodeRow{
			{ID: "r1", Addr: "r1:9001", AZ: "az-a", BootID: "br1", Voter: true, ShardKinds: runOnly},
			{ID: "r2", Addr: "r2:9001", AZ: "az-b", BootID: "br2", Voter: true, ShardKinds: runOnly},
			{ID: "r3", Addr: "r3:9001", AZ: "az-c", BootID: "br3", Voter: true, ShardKinds: runOnly},
			{ID: "r4", Addr: "r4:9001", AZ: "az-a", BootID: "br4", Voter: true, ShardKinds: runOnly},
			{ID: "r5", Addr: "r5:9001", AZ: "az-b", BootID: "br5", Voter: true, ShardKinds: runOnly},
			{ID: "k1", Addr: "k1:9001", AZ: "az-a", BootID: "bk1", Voter: true, ShardKinds: kvOnly},
			{ID: "k2", Addr: "k2:9001", AZ: "az-b", BootID: "bk2", Voter: true, ShardKinds: kvOnly},
			{ID: "k3", Addr: "k3:9001", AZ: "az-c", BootID: "bk3", Voter: true, ShardKinds: kvOnly},
		}
		_, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           2,
			NumRunShards: 4,
			NumKVShards:  3,
		})
		require.NoError(t, err)

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{Clock: clk})

		// Draining k3 leaves only 2 active KV nodes (k1, k2); neither may be auto-degraded.
		_, err = coord.Propose(ctx, cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: "k3",
			Drain:  new(true),
		})
		require.NoError(t, err)
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k1"), "draining k3 reduces active KV pool to 2")
		require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"))
		require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "r1"), "Run pool still has 5 active nodes")
	})
}

func TestMixedPoolLatencyShrinkAndStepPreservesKVMajority(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)

	nodes := []cluster.NodeRow{
		{ID: "r1", Addr: "r1:9001", AZ: "us-east-2c", BootID: "br1", Voter: true, ShardKinds: runOnly},
		{ID: "r2", Addr: "r2:9001", AZ: "us-east-2c", BootID: "br2", Voter: true, ShardKinds: runOnly},
		{ID: "r3", Addr: "r3:9001", AZ: "us-east-2c", BootID: "br3", Voter: true, ShardKinds: runOnly},
		{ID: "r4", Addr: "r4:9001", AZ: "us-east-2c", BootID: "br4", Voter: true, ShardKinds: runOnly},
		{ID: "r5", Addr: "r5:9001", AZ: "us-east-2c", BootID: "br5", Voter: true, ShardKinds: runOnly},
		{ID: "k1", Addr: "k1:9001", AZ: "us-east-2c", BootID: "bk1", Voter: true, ShardKinds: kvOnly},
		{ID: "k2", Addr: "k2:9001", AZ: "us-east-2c", BootID: "bk2", Voter: true, ShardKinds: kvOnly},
		{ID: "k3", Addr: "k3:9001", AZ: "us-east-2c", BootID: "bk3", Voter: true, ShardKinds: kvOnly},
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 10,
		NumKVShards:  9,
	})
	require.NoError(t, err)

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		RF1CircuitBreakerRatio: 0.50,
		AntiFlapMaxShrinks:     2,
		AntiFlapCooldown:       5 * time.Second,
	})

	for sid, sh := range coord.Table().Shards {
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}

	reportCluster := func(tick uint64, slowFollower string, slowAckUS uint64) {
		tbl := coord.Table()
		for _, n := range nodes {
			shards := make(map[uint32]cluster.ShardReport)
			for sid, sh := range tbl.Shards {
				if !slices.Contains(sh.Replicas, n.ID) {
					continue
				}
				if sh.Primary == n.ID {
					acks := make(map[string]uint64, len(sh.InSync)-1)
					for _, peer := range sh.InSync {
						if peer == n.ID {
							continue
						}
						if peer == slowFollower {
							acks[peer] = slowAckUS
						} else {
							acks[peer] = 2_000
						}
					}
					shards[sid] = cluster.ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 100,
						CommittedLSN:     tick * 100,
						AppliedLSN:       tick * 100,
						FollowerAckP99US: acks,
					}
				} else {
					shards[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						Role:            "follower",
						DurableLSN:      tick * 100,
						CommittedLSN:    tick * 100,
						AppliedLSN:      tick * 100,
						LocalApplyP99US: 2_000,
					}
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: shards,
			})
			require.NoError(t, rErr)
		}
	}

	// 1. Slow outlier KV node k3 is shrunk and auto-marked Degraded via Step
	//    (leaves 2/3 KV healthy: k1, k2).
	var tick uint64
	for range 15 {
		tick++
		clk.Advance(time.Second)
		reportCluster(tick, "k3", 800_000)
		require.NoError(t, ctrl.Step(ctx))
	}
	k3Row, _ := coord.Table().Node("k3")
	require.True(t, k3Row.Degraded, "first slow KV node k3 should be quarantined")

	// 2. Drive ProposeLatencyShrink directly on >=2 KV shards where k2 is an
	//    InSync follower so k2 crosses AntiFlapMaxShrinks while k3 is degraded.
	tick++
	clk.Advance(time.Second)
	reportCluster(tick, "k2", 800_000)
	shrunkK2Shards := make([]uint32, 0, 2)
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		if sh.Primary != "k2" && slices.Contains(sh.InSync, "k2") {
			pErr := ctrl.ProposeLatencyShrink(ctx, sid, "k2", sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch)
			if pErr == nil {
				shrunkK2Shards = append(shrunkK2Shards, sid)
			}
			if len(shrunkK2Shards) >= 2 {
				break
			}
		}
	}
	require.GreaterOrEqual(t, len(shrunkK2Shards), 2, "expected k2 to undergo >=2 latency shrinks to exercise quarantine guard")

	// Also run sustained Step ticks with k2 slow.
	for range 15 {
		tick++
		clk.Advance(time.Second)
		reportCluster(tick, "k2", 800_000)
		require.NoError(t, ctrl.Step(ctx))
	}

	// KV pool MUST still have >=2 healthy non-degraded nodes (k1 and k2), even
	// though all 5 run-only nodes are healthy (global healthy count = 7/8).
	k1Row, _ := coord.Table().Node("k1")
	k2Row, _ := coord.Table().Node("k2")
	require.False(t, k1Row.Degraded, "k1 must stay healthy")
	require.False(t, k2Row.Degraded, "second KV node k2 must not be auto-degraded in 5-run + 3-KV cluster")

	// After cooldown and healthy reports, k2 remains eligible for ISR expansion
	// so the KV pool is never permanently wedged.
	clk.Advance(6 * time.Second)
	tick++
	reportCluster(tick, "", 0)
	require.True(t, ctrl.CanExpandInSync("k2", shrunkK2Shards[0], clk.MonoNow()), "healthy KV node k2 must remain eligible for ISR expansion")
	require.True(t, ctrl.CanExpandInSync("k1", shrunkK2Shards[0], clk.MonoNow()), "healthy KV node k1 must remain eligible for ISR expansion")

	// 3. Verify run-only pool can still auto-degrade up to 2 of 5 nodes while
	//    blocking the 3rd run-only node and preserving >=2 healthy KV nodes.
	for _, slowRun := range []string{"r4", "r5", "r3"} {
		for range 15 {
			tick++
			clk.Advance(time.Second)
			reportCluster(tick, slowRun, 100_000) // 100ms > 50ms run threshold
			require.NoError(t, ctrl.Step(ctx))
		}
	}
	tbl := coord.Table()
	healthyKV := 0
	for _, id := range []string{"k1", "k2", "k3"} {
		if n, ok := tbl.Node(id); ok && !n.Degraded {
			healthyKV++
		}
	}
	require.GreaterOrEqual(t, healthyKV, 2, "KV pool must retain strict majority (>=2) healthy nodes")

	healthyRun := 0
	for _, id := range []string{"r1", "r2", "r3", "r4", "r5"} {
		if n, ok := tbl.Node(id); ok && !n.Degraded {
			healthyRun++
		}
	}
	require.Equal(t, 3, healthyRun, "5-node run pool should allow degrading 2 slow nodes and block the 3rd (leaving 3/5)")
}

func TestPeriodicPrimaryRebalanceConvergesToBalanced(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9101", AZ: "az-a", BootID: "b1", Voter: true, ShardKinds: kvOnly},
		{ID: "n2", Addr: "127.0.0.1:9102", AZ: "az-b", BootID: "b2", Voter: true, ShardKinds: kvOnly},
		{ID: "n3", Addr: "127.0.0.1:9103", AZ: "az-c", BootID: "b3", Voter: true, ShardKinds: kvOnly},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		RF:          3,
		NumKVShards: 18,
		Nodes:       nodes,
	})
	require.NoError(t, err)

	// Confirm initial term barriers, then consolidate all 18 KV primaries onto
	// n2 (matching post-failover state).
	initTbl := coord.Table()
	for _, sid := range initTbl.KVShardIDs {
		sh, ok := initTbl.Shard(sid)
		require.True(t, ok)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != "n2" {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          "n2",
				CandidateBootID: bootByID["n2"],
			})
			require.NoError(t, err)
			cur, _ := coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			require.NoError(t, err)
		}
	}

	var transfers int
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   30 * time.Second,
		PrimaryRebalanceInterval: 15 * time.Second,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, ok := coord.Table().Shard(shardID)
			if !ok {
				return cluster.ErrNotPrimary
			}
			next, pErr := coord.Propose(callCtx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr != nil {
				return pErr
			}
			cur, _ := next.Shard(shardID)
			_, pErr = coord.Propose(callCtx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        shardID,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			if pErr == nil {
				transfers++
			}
			return pErr
		},
	})

	reportAllHealthy := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.KVShardIDs))
			for _, sid := range tbl.KVShardIDs {
				sh, _ := tbl.Shard(sid)
				role := "follower"
				if sh.Primary == n.ID {
					role = "primary"
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            sh.Primary == n.ID,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 500,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	// 1. Inside the 30s settle window: zero transfers.
	for range 29 {
		clk.Advance(time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Equal(t, 0, transfers, "must not rebalance before PrimaryRebalanceSettle elapses")

	// 2. At 30s settled: first rebalance executes, then extra steps within the
	//    15s interval must not trigger a second transfer.
	clk.Advance(2 * time.Second)
	reportAllHealthy()
	require.NoError(t, ctrl.Step(ctx))
	require.Equal(t, 1, transfers)

	for range 5 {
		clk.Advance(time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Equal(t, 1, transfers, "must pace at most 1 transfer per PrimaryRebalanceInterval")

	// 3. Advance 11 more intervals to reach exact 6/6/6 balance (12 transfers total).
	for range 11 {
		clk.Advance(15 * time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Equal(t, 12, transfers)

	counts := map[string]int{}
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		counts[sh.Primary]++
	}
	require.Equal(t, map[string]int{"n1": 6, "n2": 6, "n3": 6}, counts)

	// 4. Once balanced, 30 further intervals produce zero oscillation transfers.
	for range 30 {
		clk.Advance(15 * time.Second)
		reportAllHealthy()
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Equal(t, 12, transfers, "balanced cluster must never oscillate")
}

func TestPeriodicPrimaryRebalanceHysteresisAndSafetyGates(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9201", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "127.0.0.1:9202", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "127.0.0.1:9203", AZ: "az-c", BootID: "b3", Voter: true},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           3,
		NumRunShards: 7, // 3/2/2 balanced (diff <= 1) -> zero transfers
		NumKVShards:  6, // will consolidate 6/0/0 on n1
		Nodes:        nodes,
	})
	require.NoError(t, err)

	// Confirm initial term barriers, then consolidate all 6 KV shards on n1.
	for sid := range coord.Table().Shards {
		sh, _ := coord.Table().Shard(sid)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		if sh.Primary != "n1" {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          "n1",
				CandidateBootID: bootByID["n1"],
			})
			require.NoError(t, err)
			cur, _ := coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			require.NoError(t, err)
		}
	}

	// Mark n3 Degraded so KV rebalance must stop at 3/3/0 on n1/n2 and never target n3.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   "n3",
		Degraded: new(true),
	})
	require.NoError(t, err)

	var movedShards []uint32
	var movedTargets []string
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   10 * time.Second,
		PrimaryRebalanceInterval: 5 * time.Second,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, _ := coord.Table().Shard(shardID)
			next, pErr := coord.Propose(callCtx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr != nil {
				return pErr
			}
			cur, _ := next.Shard(shardID)
			_, pErr = coord.Propose(callCtx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        shardID,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			if pErr == nil {
				movedShards = append(movedShards, shardID)
				movedTargets = append(movedTargets, toNodeID)
			}
			return pErr
		},
	})

	reportAll := func(n2NeedsCatchup bool) {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
			for sid, sh := range tbl.Shards {
				role := "follower"
				if sh.Primary == n.ID {
					role = "primary"
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            sh.Primary == n.ID,
					NeedsCatchup:    n.ID == "n2" && n2NeedsCatchup && role == "follower",
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 500,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	// While n2 reports NeedsCatchup and n3 is Degraded, zero transfers happen.
	for range 5 {
		clk.Advance(5 * time.Second)
		reportAll(true)
		require.NoError(t, ctrl.Step(ctx))
	}
	require.Empty(t, movedShards, "must not transfer to NeedsCatchup or Degraded followers")

	// Clear n2 NeedsCatchup -> KV shards rebalance from 6/0/0 to 3/3/0 on n1/n2 only.
	for range 10 {
		clk.Advance(5 * time.Second)
		reportAll(false)
		require.NoError(t, ctrl.Step(ctx))
	}

	kvCounts := map[string]int{}
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		kvCounts[sh.Primary]++
	}
	require.Equal(t, map[string]int{"n1": 3, "n2": 3}, kvCounts, "KV primaries should balance across healthy n1/n2 without touching degraded n3")
	require.NotContains(t, movedTargets, "n3")

	// Run shards (7 shards balanced across n1/n2/n3 with max-min <= 1) should not be rebalanced unnecessarily.
	for _, sid := range movedShards {
		sh, _ := coord.Table().Shard(sid)
		require.Equal(t, cluster.ShardKindKV, sh.Kind, "balanced odd-count Run shards must not churn")
	}

	// Verify DisablePrimaryRebalance suppresses all rebalancing.
	ctrlDisabled := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   time.Second,
		PrimaryRebalanceInterval: time.Second,
		DisablePrimaryRebalance:  true,
		TransferPrimaryFunc: func(context.Context, string, uint32, string, uint64) error {
			t.Fatal("transfer must not be called when DisablePrimaryRebalance is true")
			return nil
		},
	})
	_, err = coord.Propose(ctx, cluster.Command{
		Type:     cluster.CmdSetNodeDegraded,
		NodeID:   "n3",
		Degraded: new(false),
	})
	require.NoError(t, err)
	for range 5 {
		clk.Advance(5 * time.Second)
		reportAll(false)
		require.NoError(t, ctrlDisabled.Step(ctx))
	}
}

func TestCanMarkNodeDegradedCountsDeadNodeAsUnhealthy(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	runOnly := cluster.NewShardKindSet(cluster.ShardKindRun)
	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)

	nodes := []cluster.NodeRow{
		{ID: "r1", Addr: "r1:9001", AZ: "az-a", BootID: "br1", Voter: true, ShardKinds: runOnly},
		{ID: "r2", Addr: "r2:9001", AZ: "az-b", BootID: "br2", Voter: true, ShardKinds: runOnly},
		{ID: "r3", Addr: "r3:9001", AZ: "az-c", BootID: "br3", Voter: true, ShardKinds: runOnly},
		{ID: "r4", Addr: "r4:9001", AZ: "az-a", BootID: "br4", Voter: true, ShardKinds: runOnly},
		{ID: "r5", Addr: "r5:9001", AZ: "az-b", BootID: "br5", Voter: true, ShardKinds: runOnly},
		{ID: "k1", Addr: "k1:9001", AZ: "az-a", BootID: "bk1", Voter: true, ShardKinds: kvOnly},
		{ID: "k2", Addr: "k2:9001", AZ: "az-b", BootID: "bk2", Voter: true, ShardKinds: kvOnly},
		{ID: "k3", Addr: "k3:9001", AZ: "az-c", BootID: "bk3", Voter: true, ShardKinds: kvOnly},
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 4,
		NumKVShards:  6,
	})
	require.NoError(t, err)

	for sid, sh := range coord.Table().Shards {
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
	}

	const nodeDeadAfter = 10 * time.Second
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                  clk,
		NodeDeadAfter:          nodeDeadAfter,
		RF1CircuitBreakerRatio: 0.50,
		AntiFlapMaxShrinks:     2,
		AntiFlapCooldown:       5 * time.Second,
	})

	reportLive := func(tick uint64, deadID string, slowFollower string, slowAckUS uint64) {
		tbl := coord.Table()
		for _, n := range nodes {
			if n.ID == deadID {
				continue
			}
			shards := make(map[uint32]cluster.ShardReport)
			for sid, sh := range tbl.Shards {
				if !slices.Contains(sh.Replicas, n.ID) {
					continue
				}
				if sh.Primary == n.ID {
					acks := make(map[string]uint64, len(sh.InSync)-1)
					for _, peer := range sh.InSync {
						if peer == n.ID {
							continue
						}
						if peer == slowFollower {
							acks[peer] = slowAckUS
						} else {
							acks[peer] = 2_000
						}
					}
					shards[sid] = cluster.ShardReport{
						ShardID:          sid,
						Term:             sh.Term,
						Role:             "primary",
						Open:             true,
						DurableLSN:       tick * 100,
						CommittedLSN:     tick * 100,
						AppliedLSN:       tick * 100,
						FollowerAckP99US: acks,
					}
				} else {
					shards[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						Role:            "follower",
						DurableLSN:      tick * 100,
						CommittedLSN:    tick * 100,
						AppliedLSN:      tick * 100,
						LocalApplyP99US: 2_000,
					}
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: shards,
			})
			require.NoError(t, rErr)
		}
	}

	// All nodes report initially, then k3 goes silent past NodeDeadAfter
	// (still !Degraded, !Removed, !Drain in the table).
	reportLive(1, "", "", 0)
	require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"), "with all 3 KV nodes live, degrading k2 is allowed")

	clk.Advance(nodeDeadAfter + time.Second)
	reportLive(2, "k3", "k2", 800_000)

	k3Row, ok := coord.Table().Node("k3")
	require.True(t, ok)
	require.False(t, k3Row.Degraded)
	require.False(t, k3Row.Removed)
	require.False(t, k3Row.Drain)

	// Because k3 is dead/silent, degrading k2 (or k1) would leave only 1 live
	// healthy KV node (RF=1 wedge) and MUST be blocked.
	require.False(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"), "dead k3 must not count as healthy")
	require.False(t, ctrl.CanMarkNodeDegradedWithReports(coord.Table(), coord.LatestReports(), clk.MonoNow(), "k2"))
	require.False(t, ctrl.CanMarkNodeDegradedWithReports(coord.Table(), coord.LatestReports(), clk.MonoNow(), "k1"))
	// Marking the already-dead k3 itself degraded still leaves 2/3 live healthy KV nodes ({k1, k2}).
	require.True(t, ctrl.CanMarkNodeDegradedWithReports(coord.Table(), coord.LatestReports(), clk.MonoNow(), "k3"))

	// Even if k2 crosses AntiFlapMaxShrinks via ProposeLatencyShrink and Step
	// while k3 is dead, k2 must NOT be marked Degraded.
	shrunkK2 := 0
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		if sh.Primary == "k1" && slices.Contains(sh.InSync, "k2") {
			if err := ctrl.ProposeLatencyShrink(ctx, sid, "k2", sh.Primary, sh.PrimaryBootID, sh.Term, sh.Epoch); err == nil {
				shrunkK2++
			}
			if shrunkK2 >= 2 {
				break
			}
		}
	}
	require.GreaterOrEqual(t, shrunkK2, 2, "expected >=2 latency shrinks on k2 to cross AntiFlapMaxShrinks")

	for tick := uint64(3); tick <= 18; tick++ {
		clk.Advance(time.Second)
		reportLive(tick, "k3", "k2", 800_000)
		require.NoError(t, ctrl.Step(ctx))
	}

	k1Row, _ := coord.Table().Node("k1")
	k2Row, _ := coord.Table().Node("k2")
	require.False(t, k1Row.Degraded, "k1 must stay non-degraded")
	require.False(t, k2Row.Degraded, "k2 must NOT be auto-degraded while k3 is dead/silent")

	// Once k3 recovers and reports live again, degrading k2 is allowed again.
	clk.Advance(time.Second)
	reportLive(19, "", "", 0)
	require.True(t, ctrl.CanMarkNodeDegraded(coord.Table(), "k2"), "recovered live k3 restores 3/3 KV health")
}

func TestControllerStepBoundsStalledTransferSoPlanElectRuns(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9301", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "127.0.0.1:9302", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "127.0.0.1:9303", AZ: "az-c", BootID: "b3", Voter: true},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 16,
	})
	require.NoError(t, err)

	// Confirm term barriers and place 12 primaries on n1 and 4 primaries on n3.
	n1Shards := make([]uint32, 0, 12)
	n3Shards := make([]uint32, 0, 4)
	for i, sid := range coord.Table().RunShardIDs {
		sh, _ := coord.Table().Shard(sid)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)

		targetPrimary := "n1"
		if i >= 12 {
			targetPrimary = "n3"
			n3Shards = append(n3Shards, sid)
		} else {
			n1Shards = append(n1Shards, sid)
		}
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != targetPrimary {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          targetPrimary,
				CandidateBootID: bootByID[targetPrimary],
			})
			require.NoError(t, err)
			sh, _ = coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, err)
		}
	}
	require.Len(t, n1Shards, 12)
	require.Len(t, n3Shards, 4)

	const nodeDeadAfter = 10 * time.Second
	var stalledTransferCalls atomic.Int32
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                   clk,
		NodeDeadAfter:           nodeDeadAfter,
		SlowPrimaryDuration:     5 * time.Second,
		DisablePrimaryRebalance: true,
		TransferPrimaryFunc: func(_ context.Context, fromNodeID string, _ uint32, _ string, _ uint64) error {
			if fromNodeID == "n1" {
				stalledTransferCalls.Add(1)
				// Simulate a 5s RPC timeout against a blackholed/stalled primary.
				clk.Advance(5 * time.Second)
				return context.DeadlineExceeded
			}
			return nil
		},
	})

	reportNodes := func(includeN3 bool, n1Slow bool) {
		tbl := coord.Table()
		for _, n := range nodes {
			if n.ID == "n3" && !includeN3 {
				continue
			}
			shards := make(map[uint32]cluster.ShardReport, len(tbl.RunShardIDs))
			for _, sid := range tbl.RunShardIDs {
				sh, _ := tbl.Shard(sid)
				role := "follower"
				if sh.Primary == n.ID {
					role = "primary"
				}
				lat := uint64(500)
				if n.ID == "n1" && n1Slow && sh.Primary == "n1" {
					lat = cluster.DefaultSlowPrimaryThresholdUS + 10_000 // > DefaultSlowPrimaryThresholdUS
				}
				shards[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            sh.Primary == n.ID,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: lat,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID: n.ID,
				BootID: n.BootID,
				Shards: shards,
			})
			require.NoError(t, rErr)
		}
	}

	// Arm slowPrimarySince on all 12 n1 primaries.
	reportNodes(true, true)
	require.NoError(t, ctrl.Step(ctx))
	require.Zero(t, stalledTransferCalls.Load())

	// Cross SlowPrimaryDuration: Step must bound stalled transfers on n1 to a
	// single timed-out RPC rather than stalling across all 12 shards serially.
	clk.Advance(6 * time.Second)
	reportNodes(true, true)
	beforeMono := clk.MonoNow()
	require.NoError(t, ctrl.Step(ctx))
	require.Equal(t, int32(1), stalledTransferCalls.Load(), "Step must not serially invoke TransferPrimaryFunc across all 12 stalled shards")
	require.Equal(t, 5*time.Second, clk.MonoNow()-beforeMono, "Step must yield after the first stalled transfer exceeds the per-step budget")

	// Now kill n3 (no live reports past NodeDeadAfter) while n1 still has 12
	// stalled slow primaries. The next Step must run PlanElect first and fail
	// over all 4 n3 shards immediately while still bounding n1's stalled RPCs.
	clk.Advance(nodeDeadAfter + time.Second)
	reportNodes(false, true)
	stalledTransferCalls.Store(0)
	require.NoError(t, ctrl.Step(ctx))

	for _, sid := range n3Shards {
		sh, ok := coord.Table().Shard(sid)
		require.True(t, ok)
		require.NotEqual(t, "n3", sh.Primary, "PlanElect must fail over dead primary n3 on shard %d despite n1's stalled transfers", sid)
	}
	require.LessOrEqual(t, stalledTransferCalls.Load(), int32(1), "stalled primary transfers must remain bounded to at most 1 RPC per Step")
}

func TestPeriodicPrimaryRebalancePacesAtIntervalAcrossConfirmWindow(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9401", AZ: "az-a", BootID: "b1", Voter: true, ShardKinds: kvOnly},
		{ID: "n2", Addr: "127.0.0.1:9402", AZ: "az-b", BootID: "b2", Voter: true, ShardKinds: kvOnly},
		{ID: "n3", Addr: "127.0.0.1:9403", AZ: "az-c", BootID: "b3", Voter: true, ShardKinds: kvOnly},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	// a primary that waits for its confirm longer than LeaseTTL+MaxDrift+2s
	// is failed over.  the lease is long enough that the 7s confirm stall
	// below does not reach that bound.
	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		RF:          3,
		NumKVShards: 18,
		Nodes:       nodes,
		LeaseTTLMS:  10_000,
	})
	require.NoError(t, err)

	// Confirm initial term barriers and consolidate all 18 KV primaries onto n2.
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != "n2" {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          "n2",
				CandidateBootID: bootByID["n2"],
			})
			require.NoError(t, err)
			cur, _ := coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			require.NoError(t, err)
		}
	}

	type pendingConfirm struct {
		shardID   uint32
		confirmAt time.Duration
	}
	var (
		transferTimes []time.Duration
		pending       *pendingConfirm
		confirmDelay  = 2 * time.Second
	)
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   30 * time.Second,
		PrimaryRebalanceInterval: 15 * time.Second,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, ok := coord.Table().Shard(shardID)
			if !ok {
				return cluster.ErrNotPrimary
			}
			// Propose ONLY CmdTransferPrimary (leaving MinCommittedTerm < Term
			// until the new primary asynchronously confirms its term barrier).
			_, pErr := coord.Propose(callCtx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr == nil {
				now := clk.MonoNow()
				transferTimes = append(transferTimes, now)
				pending = &pendingConfirm{shardID: shardID, confirmAt: now + confirmDelay}
			}
			return pErr
		},
	})

	reportAll := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.KVShardIDs))
			for _, sid := range tbl.KVShardIDs {
				sh, _ := tbl.Shard(sid)
				role := "follower"
				open := false
				term := sh.Term
				if sh.Primary == n.ID {
					if sh.MinCommittedTerm < sh.Term {
						role = "init"
						open = false
					} else {
						role = "primary"
						open = true
					}
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            term,
					LastTerm:        term,
					Role:            role,
					Open:            open,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 500,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	stepOnce := func() {
		clk.Advance(time.Second)
		if pending != nil && clk.MonoNow() >= pending.confirmAt {
			sh, _ := coord.Table().Shard(pending.shardID)
			_, cErr := coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sh.ShardID,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, cErr)
			pending = nil
		}
		reportAll()
		require.NoError(t, ctrl.Step(ctx))
	}

	// Step 1s at a time across 65 seconds:
	// - First transfer happens once 30s settle elapses.
	// - Subsequent transfers happen every 15s (PrimaryRebalanceInterval) even
	//   though each transferred shard spends 2s in MinCommittedTerm < Term / init.
	for range 65 {
		stepOnce()
	}
	require.GreaterOrEqual(t, len(transferTimes), 3, "expected at least 3 rebalance transfers within 65s (got %v)", transferTimes)
	require.Equal(t, 15*time.Second, transferTimes[1]-transferTimes[0], "second transfer must pace at 15s PrimaryRebalanceInterval, not reset 30s settle")
	require.Equal(t, 15*time.Second, transferTimes[2]-transferTimes[1], "third transfer must pace at 15s PrimaryRebalanceInterval, not reset 30s settle")

	// Safety gate: if a transferred shard stays unconfirmed past the 5s grace
	// window (here 7s), the settle timer MUST reset so the next transfer waits
	// for a full 30s settle after confirmation.
	confirmDelay = 7 * time.Second
	beforeSlow := len(transferTimes)
	for range 60 {
		stepOnce()
		if len(transferTimes) >= beforeSlow+2 {
			break
		}
	}
	require.GreaterOrEqual(t, len(transferTimes), beforeSlow+2, "expected stalled-confirm transfer followed by post-reset transfer")
	gapAfterStalledConfirm := transferTimes[beforeSlow+1] - transferTimes[beforeSlow]
	require.GreaterOrEqual(t, gapAfterStalledConfirm, 30*time.Second, "exceeding confirm grace must reset the 30s settle timer")
}

// at default LeaseTTL, if failover bumps a previously
// rebalanced shard's Term while waiting for its term barrier confirmation,
// rebalancePrimaries must still reset settle timers for that shard kind.
func TestPeriodicPrimaryRebalanceResetsSettleWhenFailoverBumpsTerm(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9411", AZ: "az-a", BootID: "b1", Voter: true, ShardKinds: kvOnly},
		{ID: "n2", Addr: "127.0.0.1:9412", AZ: "az-b", BootID: "b2", Voter: true, ShardKinds: kvOnly},
		{ID: "n3", Addr: "127.0.0.1:9413", AZ: "az-c", BootID: "b3", Voter: true, ShardKinds: kvOnly},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	// Use default LeaseTTLMS so a 7s confirm stall triggers failover (Term bump)
	// before confirmation completes.
	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		RF:          3,
		NumKVShards: 18,
		Nodes:       nodes,
	})
	require.NoError(t, err)

	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != "n2" {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          "n2",
				CandidateBootID: bootByID["n2"],
			})
			require.NoError(t, err)
			cur, _ := coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  cur.Epoch,
				ExpectedTerm:   cur.Term,
				NodeID:         cur.Primary,
				ProposerNodeID: cur.Primary,
				ProposerBootID: cur.PrimaryBootID,
				Term:           cur.Term,
			})
			require.NoError(t, err)
		}
	}

	type pendingConfirm struct {
		shardID    uint32
		targetTerm uint64
		confirmAt  time.Duration
	}
	var (
		transferTimes []time.Duration
		pending       *pendingConfirm
		sawFailover   bool
	)
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   30 * time.Second,
		PrimaryRebalanceInterval: 15 * time.Second,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, ok := coord.Table().Shard(shardID)
			if !ok {
				return cluster.ErrNotPrimary
			}
			_, pErr := coord.Propose(callCtx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr == nil {
				cur, _ := coord.Table().Shard(shardID)
				now := clk.MonoNow()
				transferTimes = append(transferTimes, now)
				delay := 2 * time.Second
				if len(transferTimes) == 1 {
					// Stall long enough for PlanElect to fail over at default LeaseTTL.
					delay = 8 * time.Second
				}
				pending = &pendingConfirm{shardID: shardID, targetTerm: cur.Term, confirmAt: now + delay}
			}
			return pErr
		},
	})

	reportAll := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.KVShardIDs))
			for _, sid := range tbl.KVShardIDs {
				sh, _ := tbl.Shard(sid)
				role := "follower"
				open := false
				if sh.Primary == n.ID {
					if sh.MinCommittedTerm < sh.Term {
						role = "init"
					} else {
						role = "primary"
						open = true
					}
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            open,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 500,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	for range 90 {
		clk.Advance(time.Second)
		if pending != nil {
			sh, _ := coord.Table().Shard(pending.shardID)
			if sh.Term > pending.targetTerm {
				sawFailover = true
			}
			if clk.MonoNow() >= pending.confirmAt && sh.MinCommittedTerm < sh.Term {
				_, cErr := coord.Propose(ctx, cluster.Command{
					Type:           cluster.CmdConfirmTermBarrier,
					ShardID:        sh.ShardID,
					ExpectedEpoch:  sh.Epoch,
					ExpectedTerm:   sh.Term,
					NodeID:         sh.Primary,
					ProposerNodeID: sh.Primary,
					ProposerBootID: sh.PrimaryBootID,
					Term:           sh.Term,
				})
				require.NoError(t, cErr)
				pending = nil
			}
		}
		reportAll()
		require.NoError(t, ctrl.Step(ctx))
		if len(transferTimes) >= 2 {
			break
		}
	}

	require.True(t, sawFailover, "expected default LeaseTTL failover to bump Term during confirm stall")
	require.GreaterOrEqual(t, len(transferTimes), 2, "expected post-failover transfer after settle reset")
	require.GreaterOrEqual(t, transferTimes[1]-transferTimes[0], 30*time.Second,
		"failover bumping Term during rebalance confirm must reset the 30s settle timer")
}

func TestExecuteTransferPrimaryRespectsCallerCtxCancel(t *testing.T) {
	t.Run("canceled during propose unblocks before LeaseTTL abort restore", func(t *testing.T) {
		clk, coord, p, f, row := newTransferPair(t, 9511)

		proposeEntered := make(chan struct{})
		releaseConfirm := make(chan struct{})
		var confirmCalls atomic.Int32
		coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
			switch cmd.Type {
			case cluster.CmdTransferPrimary:
				close(proposeEntered)
				return true, nil, context.Canceled
			case cluster.CmdConfirmTermBarrier:
				confirmCalls.Add(1)
				<-releaseConfirm
				return false, nil, nil
			default:
				return false, nil, nil
			}
		})

		trCtx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- p.replica.ExecuteTransferPrimary(trCtx, f.id, row.Term)
		}()

		<-proposeEntered
		cancel()

		// ExecuteTransferPrimary must return context.Canceled promptly even while
		// confirmTransferAbort is blocked on releaseConfirm (no LeaseTTL wait!).
		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(250 * time.Millisecond):
			close(releaseConfirm)
			t.Fatal("ExecuteTransferPrimary blocked on confirmTransferAbort after caller ctx cancel")
		}

		// Releasing confirmTransferAbort allows the background restore task to
		// cleanly restore primary state under single-owner actor control.
		close(releaseConfirm)
		waitUntil(t, 3*time.Second, "background restore finishes cleanly", func() bool {
			return p.replica.Mode() == cluster.ModePrimary && !p.replica.HasPlannedTransfer(0)
		})
		require.GreaterOrEqual(t, confirmCalls.Load(), int32(1))
		clk.Advance(time.Millisecond)
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		require.True(t, p.replica.IsOpen())
	})

	t.Run("canceled mid confirmTransferAbort unblocks immediately", func(t *testing.T) {
		clk, coord, p, f, row := newTransferPair(t, 9521)

		confirmEntered := make(chan struct{})
		releaseConfirm := make(chan struct{})
		var enterOnce sync.Once
		coord.setOnPropose(func(cmd cluster.Command) (bool, *cluster.Table, error) {
			switch cmd.Type {
			case cluster.CmdTransferPrimary:
				return true, nil, cluster.ErrNotLeader
			case cluster.CmdConfirmTermBarrier:
				enterOnce.Do(func() { close(confirmEntered) })
				<-releaseConfirm
				return false, nil, nil
			default:
				return false, nil, nil
			}
		})

		trCtx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			errCh <- p.replica.ExecuteTransferPrimary(trCtx, f.id, row.Term)
		}()

		select {
		case <-confirmEntered:
		case <-time.After(2 * time.Second):
			cancel()
			close(releaseConfirm)
			t.Fatal("timed out waiting for confirmTransferAbort to enter propose")
		}

		// Cancel caller ctx while confirmTransferAbort is actively blocked.
		cancel()
		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(250 * time.Millisecond):
			close(releaseConfirm)
			t.Fatal("ExecuteTransferPrimary ignored caller ctx cancel during confirmTransferAbort")
		}

		close(releaseConfirm)
		waitUntil(t, 3*time.Second, "background restore completes after mid-confirm cancel", func() bool {
			return p.replica.Mode() == cluster.ModePrimary && !p.replica.HasPlannedTransfer(0)
		})
		clk.Advance(time.Millisecond)
		grantLease(p.replica, clk, cluster.DefaultLeaseTTL)
		require.True(t, p.replica.IsOpen())
	})
}

func TestRebalancerNeverTransfersKVPrimaryToRunOnlyNode(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9601", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "127.0.0.1:9602", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "127.0.0.1:9603", AZ: "az-c", BootID: "b3", Voter: true},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		RF:          3,
		NumKVShards: 6,
		Nodes:       nodes,
	})
	require.NoError(t, err)

	// Confirm term barriers and consolidate all 6 KV primaries onto n1.
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, err)
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != "n1" {
			_, err = coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          "n1",
				CandidateBootID: bootByID["n1"],
			})
			require.NoError(t, err)
			sh, _ = coord.Table().Shard(sid)
			_, err = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, err)
		}
	}

	// Re-register n2 as run-only while it remains an InSync follower on all 6 KV shards.
	n2Row, ok := coord.Table().Node("n2")
	require.True(t, ok)
	n2Row.ShardKinds = cluster.NewShardKindSet(cluster.ShardKindRun)
	_, err = coord.Propose(ctx, cluster.Command{
		Type: cluster.CmdRegisterNode,
		Node: n2Row,
	})
	require.NoError(t, err)

	var transferredTargets []string
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   30 * time.Second,
		PrimaryRebalanceInterval: 15 * time.Second,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			transferredTargets = append(transferredTargets, toNodeID)
			sh, _ := coord.Table().Shard(shardID)
			_, pErr := coord.Propose(callCtx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr != nil {
				return pErr
			}
			sh, _ = coord.Table().Shard(shardID)
			_, pErr = coord.Propose(callCtx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        shardID,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			return pErr
		},
	})

	reportAll := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.KVShardIDs))
			for _, sid := range tbl.KVShardIDs {
				sh, _ := tbl.Shard(sid)
				role := "follower"
				if sh.Primary == n.ID {
					role = "primary"
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            sh.Primary == n.ID,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 500,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	// Step through settle + several rebalance intervals.
	for range 120 {
		clk.Advance(time.Second)
		reportAll()
		require.NoError(t, ctrl.Step(ctx))
	}

	require.NotContains(t, transferredTargets, "n2", "rebalancer must never transfer a KV primary to a run-only node")
	counts := map[string]int{}
	for _, sid := range coord.Table().KVShardIDs {
		sh, _ := coord.Table().Shard(sid)
		counts[sh.Primary]++
	}
	require.Equal(t, 3, counts["n1"])
	require.Equal(t, 0, counts["n2"])
	require.Equal(t, 3, counts["n3"])
}

func TestPeriodicPrimaryRebalanceRF2MultiHop765To666(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	kvOnly := cluster.NewShardKindSet(cluster.ShardKindKV)
	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9701", AZ: "az-a", BootID: "b1", Voter: true, ShardKinds: kvOnly},
		{ID: "n2", Addr: "127.0.0.1:9702", AZ: "az-b", BootID: "b2", Voter: true, ShardKinds: kvOnly},
		{ID: "n3", Addr: "127.0.0.1:9703", AZ: "az-c", BootID: "b3", Voter: true, ShardKinds: kvOnly},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdInit,
		RF:          2,
		NumKVShards: 18,
		Nodes:       nodes,
	})
	require.NoError(t, err)

	confirmBarrier := func(sid uint32) {
		sh, _ := coord.Table().Shard(sid)
		if sh.MinCommittedTerm == sh.Term {
			return
		}
		_, cErr := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, cErr)
	}

	placeShardPair := func(sid uint32, wantPrimary, wantFollower string) {
		confirmBarrier(sid)
		for _, target := range []string{wantPrimary, wantFollower} {
			sh, _ := coord.Table().Shard(sid)
			if !slices.Contains(sh.Replicas, target) {
				_, pErr := coord.Propose(ctx, cluster.Command{
					Type:          cluster.CmdAddReplica,
					ShardID:       sid,
					ExpectedEpoch: sh.Epoch,
					NodeID:        target,
				})
				require.NoError(t, pErr)
				sh, _ = coord.Table().Shard(sid)
			}
			if !slices.Contains(sh.InSync, target) {
				_, pErr := coord.Propose(ctx, cluster.Command{
					Type:            cluster.CmdBeginExpand,
					ShardID:         sid,
					ExpectedEpoch:   sh.Epoch,
					ExpectedTerm:    sh.Term,
					ProposerNodeID:  sh.Primary,
					ProposerBootID:  sh.PrimaryBootID,
					CandidateBootID: bootByID[target],
					NodeID:          target,
				})
				require.NoError(t, pErr)
				sh, _ = coord.Table().Shard(sid)
				_, pErr = coord.Propose(ctx, cluster.Command{
					Type:            cluster.CmdExpandInSync,
					ShardID:         sid,
					ExpectedEpoch:   sh.Epoch,
					ExpectedTerm:    sh.Term,
					ProposerNodeID:  sh.Primary,
					ProposerBootID:  sh.PrimaryBootID,
					CandidateBootID: bootByID[target],
					NodeID:          target,
				})
				require.NoError(t, pErr)
			}
		}
		sh, _ := coord.Table().Shard(sid)
		if sh.Primary != wantPrimary {
			_, pErr := coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          wantPrimary,
				CandidateBootID: bootByID[wantPrimary],
			})
			require.NoError(t, pErr)
			confirmBarrier(sid)
		}
		sh, _ = coord.Table().Shard(sid)
		for _, r := range slices.Clone(sh.Replicas) {
			if r == wantPrimary || r == wantFollower {
				continue
			}
			sh, _ = coord.Table().Shard(sid)
			if slices.Contains(sh.InSync, r) {
				_, pErr := coord.Propose(ctx, cluster.Command{
					Type:           cluster.CmdShrinkInSync,
					ShardID:        sid,
					ExpectedEpoch:  sh.Epoch,
					ExpectedTerm:   sh.Term,
					ProposerNodeID: sh.Primary,
					ProposerBootID: sh.PrimaryBootID,
					NodeID:         r,
				})
				require.NoError(t, pErr)
				sh, _ = coord.Table().Shard(sid)
			}
			_, pErr := coord.Propose(ctx, cluster.Command{
				Type:          cluster.CmdRemoveReplica,
				ShardID:       sid,
				ExpectedEpoch: sh.Epoch,
				NodeID:        r,
			})
			require.NoError(t, pErr)
		}
		sh, _ = coord.Table().Shard(sid)
		require.Equal(t, wantPrimary, sh.Primary)
		require.ElementsMatch(t, []string{wantPrimary, wantFollower}, sh.Replicas)
		require.ElementsMatch(t, []string{wantPrimary, wantFollower}, sh.InSync)
	}

	// Arrange 18 RF=2 shards in a 7/6/5 topology where n1 ONLY shares shards
	// with n2 (no direct n1 -> n3 edge) and n2 shares shards with n3.
	sids := slices.Clone(coord.Table().KVShardIDs)
	require.Len(t, sids, 18)
	for i, sid := range sids {
		switch {
		case i < 7:
			placeShardPair(sid, "n1", "n2")
		case i < 13:
			placeShardPair(sid, "n2", "n3")
		default:
			placeShardPair(sid, "n3", "n2")
		}
	}

	countPrimaries := func() map[string]int {
		counts := map[string]int{"n1": 0, "n2": 0, "n3": 0}
		for _, sid := range coord.Table().KVShardIDs {
			sh, _ := coord.Table().Shard(sid)
			counts[sh.Primary]++
		}
		return counts
	}
	require.Equal(t, map[string]int{"n1": 7, "n2": 6, "n3": 5}, countPrimaries())

	type moveRecord struct {
		from string
		to   string
	}
	var moves []moveRecord
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		PrimaryRebalanceSettle:   30 * time.Second,
		PrimaryRebalanceInterval: 15 * time.Second,
		TransferPrimaryFunc: func(callCtx context.Context, fromNodeID string, shardID uint32, toNodeID string, expectedTerm uint64) error {
			sh, _ := coord.Table().Shard(shardID)
			_, pErr := coord.Propose(callCtx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         shardID,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    expectedTerm,
				ProposerNodeID:  fromNodeID,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        fromNodeID,
				ToNode:          toNodeID,
				CandidateBootID: bootByID[toNodeID],
			})
			if pErr != nil {
				return pErr
			}
			confirmBarrier(shardID)
			moves = append(moves, moveRecord{from: fromNodeID, to: toNodeID})
			return nil
		},
	})

	reportAll := func() {
		tbl := coord.Table()
		for _, n := range nodes {
			sr := make(map[uint32]cluster.ShardReport, len(tbl.KVShardIDs))
			for _, sid := range tbl.KVShardIDs {
				sh, _ := tbl.Shard(sid)
				if !slices.Contains(sh.Replicas, n.ID) {
					continue
				}
				role := "follower"
				if sh.Primary == n.ID {
					role = "primary"
				}
				sr[sid] = cluster.ShardReport{
					ShardID:         sid,
					Term:            sh.Term,
					LastTerm:        sh.Term,
					Role:            role,
					Open:            sh.Primary == n.ID,
					DurableLSN:      100,
					CommittedLSN:    100,
					AppliedLSN:      100,
					LocalApplyP99US: 500,
					DiskReadP99US:   500,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			require.NoError(t, rErr)
		}
	}

	// Step 1s at a time across 200 seconds (well past settle + multiple intervals).
	for range 200 {
		clk.Advance(time.Second)
		reportAll()
		require.NoError(t, ctrl.Step(ctx))
	}

	// Must execute the 2-hop augmenting path in exactly 2 transfers (n2->n3 then n1->n2)
	// and stop at 6/6/6 with zero oscillation.
	require.Equal(t, []moveRecord{
		{from: "n2", to: "n3"},
		{from: "n1", to: "n2"},
	}, moves)
	require.Equal(t, map[string]int{"n1": 6, "n2": 6, "n3": 6}, countPrimaries())
}

func TestAsyncRebalanceDoesNotBlockPlanElectInControllerLoop(t *testing.T) {
	ctx := context.Background()
	clk := sys.NewRealClock()
	coord := cluster.NewMemCoordinatorWithConfig(cluster.MemCoordinatorConfig{
		Clock:    clk,
		LeaseTTL: 100 * time.Millisecond,
		MaxDrift: 10 * time.Millisecond,
	})
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "127.0.0.1:9801", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "127.0.0.1:9802", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "127.0.0.1:9803", AZ: "az-c", BootID: "b3", Voter: true},
	}
	bootByID := map[string]string{"n1": "b1", "n2": "b2", "n3": "b3"}

	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		RF:           3,
		NumRunShards: 1,
		NumKVShards:  6,
		Nodes:        nodes,
	})
	require.NoError(t, err)

	confirmAndTransfer := func(sid uint32, target string) {
		sh, _ := coord.Table().Shard(sid)
		_, cErr := coord.Propose(ctx, cluster.Command{
			Type:           cluster.CmdConfirmTermBarrier,
			ShardID:        sid,
			ExpectedEpoch:  sh.Epoch,
			ExpectedTerm:   sh.Term,
			NodeID:         sh.Primary,
			ProposerNodeID: sh.Primary,
			ProposerBootID: sh.PrimaryBootID,
			Term:           sh.Term,
		})
		require.NoError(t, cErr)
		sh, _ = coord.Table().Shard(sid)
		if sh.Primary != target {
			_, tErr := coord.Propose(ctx, cluster.Command{
				Type:            cluster.CmdTransferPrimary,
				ShardID:         sid,
				ExpectedEpoch:   sh.Epoch,
				ExpectedTerm:    sh.Term,
				ProposerNodeID:  sh.Primary,
				ProposerBootID:  sh.PrimaryBootID,
				FromNode:        sh.Primary,
				ToNode:          target,
				CandidateBootID: bootByID[target],
			})
			require.NoError(t, tErr)
			sh, _ = coord.Table().Shard(sid)
			_, cErr = coord.Propose(ctx, cluster.Command{
				Type:           cluster.CmdConfirmTermBarrier,
				ShardID:        sid,
				ExpectedEpoch:  sh.Epoch,
				ExpectedTerm:   sh.Term,
				NodeID:         sh.Primary,
				ProposerNodeID: sh.Primary,
				ProposerBootID: sh.PrimaryBootID,
				Term:           sh.Term,
			})
			require.NoError(t, cErr)
		}
	}

	// Put all 6 KV primaries on n1 (triggers voluntary rebalance) and the Run shard primary on n3.
	for _, sid := range coord.Table().KVShardIDs {
		confirmAndTransfer(sid, "n1")
	}
	runSID := coord.Table().RunShardIDs[0]
	confirmAndTransfer(runSID, "n3")

	rebalanceStarted := make(chan struct{})
	var (
		startOnce      sync.Once
		rebalanceCalls atomic.Int32
		observedCancel atomic.Bool
	)
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:                    clk,
		LeaseTTL:                 100 * time.Millisecond,
		MaxDrift:                 10 * time.Millisecond,
		StepInterval:             15 * time.Millisecond,
		NodeDeadAfter:            120 * time.Millisecond,
		PrimaryRebalanceSettle:   40 * time.Millisecond,
		PrimaryRebalanceInterval: 40 * time.Millisecond,
		TransferPrimaryFunc: func(callCtx context.Context, _ string, _ uint32, _ string, _ uint64) error {
			rebalanceCalls.Add(1)
			startOnce.Do(func() { close(rebalanceStarted) })
			<-callCtx.Done()
			observedCancel.Store(true)
			return callCtx.Err()
		},
	})

	var killN3 atomic.Bool
	repCtx, stopReports := context.WithCancel(ctx)
	var repWG sync.WaitGroup
	repWG.Add(1)
	go func() {
		defer repWG.Done()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		send := func() {
			tbl := coord.Table()
			for _, n := range nodes {
				if n.ID == "n3" && killN3.Load() {
					continue
				}
				sr := make(map[uint32]cluster.ShardReport, len(tbl.Shards))
				for sid, sh := range tbl.Shards {
					role := "follower"
					if sh.Primary == n.ID {
						role = "primary"
					}
					sr[sid] = cluster.ShardReport{
						ShardID:         sid,
						Term:            sh.Term,
						LastTerm:        sh.Term,
						Role:            role,
						Open:            sh.Primary == n.ID,
						DurableLSN:      100,
						CommittedLSN:    100,
						AppliedLSN:      100,
						LocalApplyP99US: 500,
						DiskReadP99US:   500,
					}
				}
				_, _ = coord.Report(repCtx, cluster.NodeReport{NodeID: n.ID, BootID: n.BootID, Shards: sr})
			}
		}
		send()
		for {
			select {
			case <-repCtx.Done():
				return
			case <-ticker.C:
				send()
			}
		}
	}()
	defer func() {
		stopReports()
		repWG.Wait()
	}()

	ctrl.Start(ctx)

	select {
	case <-rebalanceStarted:
	case <-time.After(2 * time.Second):
		ctrl.Stop()
		t.Fatal("timed out waiting for async voluntary rebalance to start")
	}

	// Kill n3 while TransferPrimaryFunc is hung on an unrelated KV rebalance.
	// PlanElect on Controller.loop must fail over runSID promptly without waiting
	// for the 2s rebalance transfer timeout.
	killStart := time.Now()
	killN3.Store(true)
	require.Eventually(t, func() bool {
		sh, ok := coord.Table().Shard(runSID)
		return ok && sh.Primary != "n3"
	}, 1*time.Second, 15*time.Millisecond, "PlanElect must fail over dead primary n3 even while voluntary rebalance is hung")
	require.Less(t, time.Since(killStart), 1500*time.Millisecond)
	require.Equal(t, int32(1), rebalanceCalls.Load(), "single-flight must prevent spawning concurrent voluntary rebalances")

	// Stop must cancel the hung async rebalance goroutine and return promptly.
	stopDone := make(chan struct{})
	go func() {
		ctrl.Stop()
		close(stopDone)
	}()
	select {
	case <-stopDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Controller.Stop hung waiting on async voluntary rebalance")
	}
	require.True(t, observedCancel.Load(), "Stop must cancel the in-flight rebalance context")
}

func TestBootScopedDrainDoesNotTriggerImmediateReplicaReplacement(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4", Voter: true},
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 4,
	})
	require.NoError(t, err)

	// Confirm term barriers on all shards.
	for _, sid := range coord.Table().RunShardIDs {
		sr := coord.Table().Shards[sid]
		_, err = coord.Propose(ctx, cluster.Command{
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
	}

	// Pick a node that hosts at least one replica.
	var drainingNode string
	var drainingBoot string
	for _, n := range nodes {
		if len(coord.Table().ShardsForNode(n.ID)) > 0 {
			drainingNode = n.ID
			drainingBoot = n.BootID
			break
		}
	}
	require.NotEmpty(t, drainingNode)

	// Mark drainingNode with a boot-scoped graceful shutdown drain.
	_, err = coord.Propose(ctx, cluster.Command{
		Type:        cluster.CmdSetNodeDegraded,
		NodeID:      drainingNode,
		Drain:       new(true),
		DrainBootID: drainingBoot,
	})
	require.NoError(t, err)

	reportNodes := func(skipNode string) {
		tbl := coord.Table()
		for _, n := range nodes {
			if n.ID == skipNode {
				continue
			}
			shards := map[uint32]cluster.ShardReport{}
			for _, sr := range tbl.ShardsForNode(n.ID) {
				role := "follower"
				open := false
				if sr.Primary == n.ID {
					role = "primary"
					open = true
				}
				shards[sr.ShardID] = cluster.ShardReport{
					ShardID:            sr.ShardID,
					Epoch:              sr.Epoch,
					Term:               sr.Term,
					LastTerm:           sr.Term,
					DurableLSN:         10,
					AppliedLSN:         10,
					CommittedLSN:       10,
					Role:               role,
					Open:               open,
					TermBarrierDurable: true,
				}
			}
			_, rErr := coord.Report(ctx, cluster.NodeReport{
				NodeID:   n.ID,
				BootID:   n.BootID,
				SentMono: clk.MonoNow(),
				Shards:   shards,
			})
			require.NoError(t, rErr)
		}
	}

	replaceAfter := 30 * time.Second
	nodeDeadAfter := 5 * time.Second
	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:         clk,
		NodeDeadAfter: nodeDeadAfter,
		ReplaceAfter:  replaceAfter,
	})

	// While drainingNode is live with boot-scoped Drain=true, Step must NOT
	// start any RF+1 CmdAddReplica replacement storm.
	for range 5 {
		reportNodes("")
		require.NoError(t, ctrl.Step(ctx))
		clk.Advance(time.Second)
	}
	for _, sid := range coord.Table().RunShardIDs {
		sr := coord.Table().Shards[sid]
		require.Len(t, sr.Replicas, 3, "boot-scoped shutdown drain must not trigger RF+1 replacement on shard %d", sid)
	}

	// Simulate drainingNode stopping (no longer reporting), still within ReplaceAfter.
	clk.Advance(nodeDeadAfter + time.Second)
	reportNodes(drainingNode)
	require.NoError(t, ctrl.Step(ctx)) // records nodeDeadSince
	clk.Advance(replaceAfter / 2)
	reportNodes(drainingNode)
	require.NoError(t, ctrl.Step(ctx))
	for _, sid := range coord.Table().RunShardIDs {
		sr := coord.Table().Shards[sid]
		require.Len(t, sr.Replicas, 3, "stopped node within ReplaceAfter must not trigger RF+1 replacement on shard %d", sid)
	}

	// If the node never returns past ReplaceAfter, normal dead-node replacement
	// must kick in and add a 4th (RF+1) replica.
	clk.Advance(replaceAfter)
	reportNodes(drainingNode)
	require.NoError(t, ctrl.Step(ctx))
	replacedAny := false
	for _, sid := range coord.Table().RunShardIDs {
		sr := coord.Table().Shards[sid]
		if slices.Contains(sr.Replicas, drainingNode) {
			require.Len(t, sr.Replicas, 4, "node dead past ReplaceAfter must trigger RF+1 replacement on shard %d", sid)
			replacedAny = true
		}
	}
	require.True(t, replacedAny, "expected at least one shard on drainingNode to begin RF+1 replacement after ReplaceAfter")
}

func TestOperatorDrainWithEmptyBootIDStillEvictsReplicas(t *testing.T) {
	ctx := context.Background()
	clk := newFakeClock()
	coord := cluster.NewMemCoordinator(clk)
	defer func() { _ = coord.Close() }()

	nodes := []cluster.NodeRow{
		{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
		{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
		{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4", Voter: true},
	}
	_, err := coord.Propose(ctx, cluster.Command{
		Type:         cluster.CmdInit,
		Nodes:        nodes,
		RF:           3,
		NumRunShards: 2,
	})
	require.NoError(t, err)

	var drainingNode string
	for _, n := range nodes {
		if len(coord.Table().ShardsForNode(n.ID)) > 0 {
			drainingNode = n.ID
			break
		}
	}
	require.NotEmpty(t, drainingNode)

	// Operator permanent drain: Drain=true with DrainBootID="".
	_, err = coord.Propose(ctx, cluster.Command{
		Type:   cluster.CmdSetNodeDegraded,
		NodeID: drainingNode,
		Drain:  new(true),
	})
	require.NoError(t, err)

	for _, n := range nodes {
		_, rErr := coord.Report(ctx, cluster.NodeReport{
			NodeID:   n.ID,
			BootID:   n.BootID,
			SentMono: clk.MonoNow(),
		})
		require.NoError(t, rErr)
	}

	ctrl := cluster.NewController(coord, cluster.ControllerConfig{
		Clock:        clk,
		ReplaceAfter: 10 * time.Minute,
	})
	require.NoError(t, ctrl.Step(ctx))

	evictedAny := false
	for _, sid := range coord.Table().RunShardIDs {
		sr := coord.Table().Shards[sid]
		if slices.Contains(sr.Replicas, drainingNode) {
			require.Len(t, sr.Replicas, 4, "operator drain (empty DrainBootID) must immediately add RF+1 replica on shard %d", sid)
			evictedAny = true
		}
	}
	require.True(t, evictedAny)
}

func TestBootScopedDrainBlocksPrimaryElectionRebalanceAndPlacement(t *testing.T) {
	t.Run("election_prefers_non_draining_peer_with_fallback", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
		}
		_, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 1,
		})
		require.NoError(t, err)

		sid := coord.Table().RunShardIDs[0]
		sr := coord.Table().Shards[sid]
		require.Equal(t, "n1", sr.Primary)

		// Mark n2 with a boot-scoped shutdown drain. Without drain avoidance,
		// n2 would win tie-breaking over n3 ("n2" < "n3") and even with a
		// higher uncommitted LSN on n2.
		_, err = coord.Propose(ctx, cluster.Command{
			Type:        cluster.CmdSetNodeDegraded,
			NodeID:      "n2",
			Drain:       new(true),
			DrainBootID: "b2",
		})
		require.NoError(t, err)

		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:         clk,
			NodeDeadAfter: 5 * time.Second,
		})

		tbl := coord.Table()
		sr = tbl.Shards[sid]
		nowMono := clk.MonoNow()
		reportsBoth := map[string]cluster.NodeReportState{
			"n2": {
				ReceivedMono: nowMono,
				Report: cluster.NodeReport{
					NodeID: "n2",
					BootID: "b2",
					Shards: map[uint32]cluster.ShardReport{
						sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: sr.Term, DurableLSN: 20, AppliedLSN: 20, Role: "follower"},
					},
				},
			},
			"n3": {
				ReceivedMono: nowMono,
				Report: cluster.NodeReport{
					NodeID: "n3",
					BootID: "b3",
					Shards: map[uint32]cluster.ShardReport{
						sid: {ShardID: sid, Epoch: sr.Epoch, Term: sr.Term, LastTerm: sr.Term, DurableLSN: 15, AppliedLSN: 15, Role: "follower"},
					},
				},
			},
		}
		cand, ok := ctrl.SelectElectCandidate(tbl, sr, reportsBoth, nowMono)
		require.True(t, ok)
		require.Equal(t, "n3", cand.NodeID, "boot-scoped draining peer n2 must not be elected when healthy InSync peer n3 is available")

		// Fallback: if n3 is also dead, draining peer n2 remains eligible so
		// the shard does not lose availability.
		reportsOnlyDraining := map[string]cluster.NodeReportState{
			"n2": reportsBoth["n2"],
		}
		cand, ok = ctrl.SelectElectCandidate(tbl, sr, reportsOnlyDraining, nowMono)
		require.True(t, ok)
		require.Equal(t, "n2", cand.NodeID)
	})

	t.Run("rebalance_and_replacement_placement_block_boot_scoped_draining_node", func(t *testing.T) {
		ctx := context.Background()
		clk := newFakeClock()
		coord := cluster.NewMemCoordinator(clk)
		defer func() { _ = coord.Close() }()

		nodes := []cluster.NodeRow{
			{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
			{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
			{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
			{ID: "n4", Addr: "n4:9000", AZ: "az-a", BootID: "b4", Voter: true},
		}
		_, err := coord.Propose(ctx, cluster.Command{
			Type:         cluster.CmdInit,
			Nodes:        nodes,
			RF:           3,
			NumRunShards: 3,
		})
		require.NoError(t, err)

		for _, sid := range coord.Table().RunShardIDs {
			sr := coord.Table().Shards[sid]
			_, err = coord.Propose(ctx, cluster.Command{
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
		}

		// Find a node that is NOT a replica of shard 0 (spare node for shard 0).
		sid0 := coord.Table().RunShardIDs[0]
		sr0 := coord.Table().Shards[sid0]
		var spareNode, spareBoot string
		for _, n := range nodes {
			if !slices.Contains(sr0.Replicas, n.ID) {
				spareNode = n.ID
				spareBoot = n.BootID
				break
			}
		}
		require.NotEmpty(t, spareNode)

		// Mark spareNode as boot-scoped draining, and mark shard 0's primary
		// as operator-drained. Controller must NOT place the replacement onto
		// spareNode and must NOT transfer any primary onto spareNode.
		_, err = coord.Propose(ctx, cluster.Command{
			Type:        cluster.CmdSetNodeDegraded,
			NodeID:      spareNode,
			Drain:       new(true),
			DrainBootID: spareBoot,
		})
		require.NoError(t, err)
		_, err = coord.Propose(ctx, cluster.Command{
			Type:   cluster.CmdSetNodeDegraded,
			NodeID: sr0.Primary,
			Drain:  new(true),
		})
		require.NoError(t, err)

		var transferredTo []string
		ctrl := cluster.NewController(coord, cluster.ControllerConfig{
			Clock:                   clk,
			PrimaryRebalanceSettle:  time.Second,
			PrimaryRebalanceInterval: time.Second,
			TransferPrimaryFunc: func(_ context.Context, _ string, _ uint32, toNodeID string, _ uint64) error {
				transferredTo = append(transferredTo, toNodeID)
				return nil
			},
		})

		for range 5 {
			clk.Advance(time.Second)
			tbl := coord.Table()
			for _, n := range nodes {
				shards := map[uint32]cluster.ShardReport{}
				for _, sr := range tbl.ShardsForNode(n.ID) {
					role := "follower"
					open := false
					if sr.Primary == n.ID {
						role = "primary"
						open = true
					}
					shards[sr.ShardID] = cluster.ShardReport{
						ShardID:            sr.ShardID,
						Epoch:              sr.Epoch,
						Term:               sr.Term,
						LastTerm:           sr.Term,
						DurableLSN:         10,
						AppliedLSN:         10,
						CommittedLSN:       10,
						Role:               role,
						Open:               open,
						TermBarrierDurable: true,
					}
				}
				_, rErr := coord.Report(ctx, cluster.NodeReport{
					NodeID:   n.ID,
					BootID:   n.BootID,
					SentMono: clk.MonoNow(),
					Shards:   shards,
				})
				require.NoError(t, rErr)
			}
			require.NoError(t, ctrl.Step(ctx))
		}

		sr0After := coord.Table().Shards[sid0]
		require.NotContains(t, sr0After.Replicas, spareNode, "boot-scoped draining node must not receive new replacement replicas")
		require.NotContains(t, transferredTo, spareNode, "boot-scoped draining node must not receive primary transfers")
	})
}

package cluster

import (
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/internal/lockrank"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/telemetry/metrics"
	"github.com/stretchr/testify/require"
)

func TestPeerCommitWait(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1, 0))
	m := new(nodeMetrics)
	r := &Replicator{cfg: ReplicatorConfig{Clock: clk, metrics: m, shardKind: ShardKindQueue, BarrierLSN: 3}, peers: make(map[string]*peerState)}
	fast := r.newPeerLocked("a", true, false, false, 1)
	slow := r.newPeerLocked("b", false, true, true, 1)
	learner := r.newPeerLocked("c", false, true, false, 1)
	for _, p := range []*peerState{fast, slow, learner} {
		r.peers[p.peerID] = p
		t.Cleanup(p.cancel)
	}
	compute := func(head uint64) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.headLSN, r.localStagedLSN = head, head
		_, err := r.recomputeCommittedLocked()
		require.NoError(t, err)
	}
	compute(2)
	require.Zero(t, fast.commitWaitLSN)
	compute(3)
	clk.Advance(time.Millisecond)
	fast.ackedLSN = 3
	compute(5)
	require.Zero(t, r.committedLSN.Load())
	statuses := r.PeerStatuses()
	require.EqualValues(t, 1000, statuses[0].CommitWaitP99US)
	require.EqualValues(t, 5, statuses[0].CommitWaitLSN)
	require.EqualValues(t, 3, statuses[1].CommitWaitLSN)
	require.EqualValues(t, 1000, statuses[1].CommitWaitPendingUS)
	require.Zero(t, statuses[2].CommitWaitLSN)
	debug := r.PeerDebugStats()
	require.EqualValues(t, 1000, debug[0].CommitWaitP99US)
	require.EqualValues(t, 1, debug[0].CommitWaitSamples)
	require.EqualValues(t, 3, debug[1].CommitWaitLSN)
	require.EqualValues(t, 1000, debug[1].CommitWaitPendingUS)
	clk.Advance(5 * time.Millisecond)
	fast.ackedLSN, slow.ackedLSN = 5, 5
	compute(5)
	require.EqualValues(t, 5, r.committedLSN.Load())
	statuses = r.PeerStatuses()
	require.Equal(t, 2, statuses[0].CommitWaitSamples)
	require.EqualValues(t, 6000, statuses[1].CommitWaitP99US)
	require.Zero(t, statuses[1].CommitWaitLSN)
	var n int64
	for _, v := range m.peerCommitWaitDur[shardKindIdxQueue].Snapshot(metrics.StatestoreLatencyBoundaries) {
		n += v
	}
	require.EqualValues(t, 3, n)
	compute(6)
	slow.resetForNewBootLocked("new", 0, 0)
	require.Zero(t, slow.commitWaitLSN)
	clk.Advance(11 * time.Second)
	require.Zero(t, r.PeerStatuses()[1].CommitWaitSamples)
}

func TestCommitWaitAndHoldMetrics(t *testing.T) {
	clk := sim.NewSimClock(time.Unix(1, 0))
	n, err := NewNode(NodeConfig{NodeID: "timing", Addr: "timing:9000", Clock: clk, WALFS: sim.NewSimFS(sim.NewRand(4100)), ShardFSFactory: makeQueueSimShardFSFactory(4101), KeyTTL: time.Hour, ClaimTTL: time.Hour})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, n.Close()) })
	tags := map[string]string{"shard_kind": "queue"}
	const hist = "inngest_statestore_peer_commit_wait_duration"
	before, _ := clusterHistCount(t, hist, tags)
	n.metrics.peerCommitWaitDur[shardKindIdxQueue].Observe(metrics.StatestoreLatencyBoundaries, 456)
	var mu lockrank.TimedMutex[lockrank.QueueReady]
	mu.Lock()
	time.Sleep(time.Microsecond)
	mu.Unlock()
	n.FlushMetrics(t.Context(), true)
	after, ok := clusterHistCount(t, hist, tags)
	require.True(t, ok)
	require.Equal(t, before+1, after)
	const gauge = "inngest_statestore_lock_hold_max"
	hold, ok := clusterGaugeValue(t, gauge, map[string]string{"lock": "ready_hub"})
	require.True(t, ok)
	require.Positive(t, hold)
	n.FlushMetrics(t.Context(), false)
	hold, ok = clusterGaugeValue(t, gauge, map[string]string{"lock": "ready_hub"})
	require.True(t, ok)
	require.Zero(t, hold)
}

func TestPeerCommitWaitExpandingPeerRestart(t *testing.T) {
	for _, last := range []uint64{1, 2} {
		clk := sim.NewSimClock(time.Unix(1700000000, 0))
		r := &Replicator{cfg: ReplicatorConfig{Clock: clk, BarrierLSN: 1}, peers: make(map[string]*peerState)}
		p := r.newPeerLocked("p", false, true, true, 1)
		p.bootID = "old"
		r.peers["p"] = p
		t.Cleanup(p.cancel)
		r.headLSN, r.localStagedLSN = 1, 1
		r.mu.Lock()
		_, err := r.recomputeCommittedLocked()
		r.mu.Unlock()
		require.NoError(t, err)
		require.EqualValues(t, 1, p.commitWaitLSN)
		clk.Advance(time.Second)
		r.headLSN, r.localStagedLSN = last, last
		ack := ReplAckMsg{Term: 1, OK: true, LastTerm: 1, DurableLSN: 1, AppliedLSN: 1, BootID: "new"}
		r.handleDataBatchResult(p, &inFlightBatch{term: 1, firstLSN: 1, lastLSN: last, respID: MsgReplAck, respPayload: EncodeReplAck(ack)})
		require.Zero(t, r.PeerStatuses()[0].CommitWaitSamples)
	}
}

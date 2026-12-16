package cluster

import (
	"encoding/binary"
	"math"
	"testing"

	"github.com/google/uuid"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/stretchr/testify/require"
)

func TestQueueLatencyWire(t *testing.T) {
	scope := testQueuePointer(14).Scope
	req := QueueTelemetrySnapshotReq{Opts: stqueue.TopKOptions{
		FilterScope: &scope,
		FilterLevel: stqueue.ScopeLevelL4,
	}}
	oldReq, err := EncodeQueueTelemetrySnapshotReq(req)
	require.NoError(t, err)
	req.Opts.IncludeLatency = true
	wire, err := EncodeQueueTelemetrySnapshotReq(req)
	require.NoError(t, err)
	require.Equal(t, oldReq, wire[:len(oldReq)])
	assertWireForwardCompat(t, "queue latency request", wire, req, DecodeQueueTelemetrySnapshotReq, false)
	for i := len(oldReq) + 1; i < len(wire); i++ {
		_, err := DecodeQueueTelemetrySnapshotReq(wire[:i])
		require.ErrorIs(t, err, ErrInvalidMessage)
	}

	resp := QueueTelemetrySnapshotResp{Snapshot: stqueue.TopKSnapshot{WindowSeconds: 30}}
	oldResp, err := EncodeQueueTelemetrySnapshotResp(resp)
	require.NoError(t, err)
	missing, err := decodeQueueTelemetrySnapshotResp(oldResp, true)
	require.NoError(t, err)
	require.True(t, missing.Snapshot.LatencyPartial)
	empty, err := encodeQueueTelemetrySnapshotResp(resp, true)
	require.NoError(t, err)
	got, err := decodeQueueTelemetrySnapshotResp(empty, true)
	require.NoError(t, err)
	require.Equal(t, resp, got)

	entry := stqueue.ScopeLatency{Scope: scope, Level: stqueue.ScopeLevelL4, OldestEligibleAgeMS: 456}
	entry.SystemWait.Observe(0)
	entry.SojournWait.Observe(200_000)
	entry.QueueWait.Observe(200_000)
	entry.Execution.Observe(5_000_000_000)
	resp.Snapshot.Latency = []stqueue.ScopeLatency{entry}
	wire, err = EncodeQueueTelemetrySnapshotResp(resp)
	require.NoError(t, err)
	require.Equal(t, oldResp, wire[:len(oldResp)])
	require.Len(t, wire, len(oldResp)+queueLatencyHeaderWireSize+queueScopeLatencyWireSize)
	assertWireForwardCompat(t, "queue latency response", wire, resp, DecodeQueueTelemetrySnapshotResp, false)
	for i := len(oldResp) + 1; i < len(wire); i++ {
		_, err := DecodeQueueTelemetrySnapshotResp(wire[:i])
		require.ErrorIs(t, err, ErrInvalidMessage)
	}
	binary.LittleEndian.PutUint32(wire[len(oldResp)+queueLatencyHeaderWireSize-4:], math.MaxUint32)
	_, err = DecodeQueueTelemetrySnapshotResp(wire)
	require.ErrorIs(t, err, ErrInvalidMessage)
}

func TestQueueLatencyWireBudget(t *testing.T) {
	base := QueueTelemetrySnapshotResp{Snapshot: stqueue.TopKSnapshot{
		TopAccounts: []stqueue.AccountTrafficEntry{{AccountID: testBytes16(1)}},
	}}
	wire, err := encodeQueueTelemetrySnapshotResp(base, true)
	require.NoError(t, err)
	for _, count := range []int{0, 1, 2} {
		s := base.Snapshot
		s.Latency = []stqueue.ScopeLatency{
			{Level: stqueue.ScopeLevelL1, Scope: testQueuePointer(1).Scope},
			{Level: stqueue.ScopeLevelL2, Scope: testQueuePointer(2).Scope},
		}
		budget := len(wire) + count*queueScopeLatencyWireSize
		boundTelemetrySnapshot(&s, budget, true)
		b, err := encodeQueueTelemetrySnapshotResp(QueueTelemetrySnapshotResp{Snapshot: s}, true)
		require.NoError(t, err)
		require.Len(t, b, budget)
		got, err := decodeQueueTelemetrySnapshotResp(b, true)
		require.NoError(t, err)
		require.Len(t, got.Snapshot.Latency, count)
		require.Equal(t, count < 2, got.Snapshot.LatencyPartial)
		require.Equal(t, base.Snapshot.TopAccounts, got.Snapshot.TopAccounts)
	}
}

func TestQueueLatencyFanout(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 2, 2)
	c := tc.client
	ctx := t.Context()
	ids := c.QueueShardIDs()
	require.Len(t, ids, 2)
	var account [16]byte
	for i, sid := range ids {
		group := findQueueGroupForShard(t, tc.coord.Table(), sid, uint64(i+1))
		ptr := makeQueuePointerForGroup(group, 1, 1)
		account = ptr.Scope.L1
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr, ItemID: []byte{byte(i + 1)}, GroupID: group, AtMS: tc.clk.NowMS() - 100,
		})
		require.NoError(t, err)
		claims, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 15_000, OwnerID: testBytes16(12), ClientID: "worker",
		})
		require.NoError(t, err)
		require.Len(t, claims.Items, 1)
	}
	snap, err := c.QueueTelemetrySnapshot(ctx, tc.clk.NowMS(), stqueue.TopKOptions{IncludeLatency: true, FilterAccount: &account})
	require.NoError(t, err)
	require.False(t, snap.LatencyPartial)
	var accountSamples uint64
	for _, e := range snap.Latency {
		if e.Level == stqueue.ScopeLevelL1 {
			require.Equal(t, account, e.Scope.L1)
			accountSamples = e.QueueWait.Count
		}
	}
	require.Equal(t, uint64(2), accountSamples)
}

func TestQueueLatencyTenantAndFunction(t *testing.T) {
	tc := newQueueTCPClusterWithOpts(t, 1, 1, 1, func(cfg *NodeConfig) { cfg.TopKSampleRate = 1 })
	ctx := t.Context()
	fn, account := uuid.New(), uuid.New()
	ptr := makeQueuePointerForGroup(fn, 1, 1)
	ptr.Scope.L1 = account
	c := tc.client
	_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{Pointer: ptr, ItemID: []byte("job"), GroupID: fn, AtMS: tc.clk.NowMS() - 100})
	require.NoError(t, err)
	batch, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr, MaxItems: 1, LeaseTTLMS: 15000, OwnerID: testBytes16(12), ClientID: "worker"})
	require.NoError(t, err)
	require.Len(t, batch.Items, 1)
	job := batch.Items[0]
	require.NoError(t, c.QueueAckLease(ctx, stqueue.AckLeaseReq{ItemIDHash: job.ItemIDHash, LeaseToken: job.LeaseToken, ClientID: "worker"}))

	n := tc.nodes[tc.nodeOrder[0]]
	opts := topk.TopKOptions{Tenant: account.String(), FunctionID: fn.String(), IncludeLatency: true}
	q := n.TenantQueueLatency(opts, -1)
	require.NotNil(t, q)
	require.EqualValues(t, 1, q.QueueWait.Count)
	require.EqualValues(t, 1, q.Execution.Count)
	snap, _, err := n.TopK(opts, -1)
	require.NoError(t, err)
	ops := map[string]uint64{}
	for _, e := range snap.Latency {
		ops[e.Op] += e.Histogram.Count
	}
	require.EqualValues(t, 1, ops["queue_enqueue"])
	require.EqualValues(t, 1, ops["queue_ack_lease"])
	require.EqualValues(t, 1, ops["queue_claim_batch"])
	opts.FunctionID = uuid.NewString()
	require.Zero(t, n.TenantQueueLatency(opts, -1).QueueWait.Count)
}

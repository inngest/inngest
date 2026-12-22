package cluster

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func setBulkResponseLimit(t *testing.T, n int64) {
	t.Helper()
	queueBulkResponseMaxBytesOverride.Store(n)
	t.Cleanup(func() { queueBulkResponseMaxBytesOverride.Store(0) })
}

// TestClaimResponseBudgetMatchesWireSize encodes items that use the budget
// exactly.  the largest response must be exactly at the limit, so the budget
// counts every byte that the codec writes.
func TestClaimResponseBudgetMatchesWireSize(t *testing.T) {
	for _, clientID := range []string{"", "worker", string(bytes.Repeat([]byte{'c'}, stqueue.MaxClientIDBytes))} {
		for _, limit := range []int64{4 << 10, 1 << 20, MaxQueueBulkResponseBytes} {
			queueBulkResponseMaxBytesOverride.Store(limit)
			req := queuev2.ClaimBatchReq{ClientID: clientID}
			boundClaimResponse(&req)
			var items []stqueue.ClaimedItem
			var used int64
			for i := 0; ; i++ {
				it := stqueue.ClaimedItem{
					ItemID:              bytes.Repeat([]byte{'i'}, 1+(i*37)%stqueue.MaxItemIDBytes),
					ConstraintKeys:      bytes.Repeat([]byte{'k'}, (i*8191)%(stqueue.MaxConstraintKeysBytes+1)),
					Payload:             bytes.Repeat([]byte{'p'}, (i*65537)%(1<<20)),
					AtMS:                math.MaxInt64,
					EnqueueLSN:          math.MaxUint64,
					Flags:               math.MaxUint16,
					LeaseToken:          math.MaxUint64,
					LogicalToken:        stqueue.LogicalLeaseToken{PartitionID: math.MaxUint32, OwnershipEpoch: math.MaxUint32, Token: math.MaxUint64},
					LeaseExpiresAtMS:    math.MaxInt64,
					ClientID:            clientID,
					Provisional:         true,
					Attempt:             math.MaxUint32,
					ScavengeCount:       math.MaxUint32,
					ProvisionalExpiries: math.MaxUint32,
					SystemLatencyMS:     math.MaxInt64,
					SojournLatencyMS:    math.MaxInt64,
				}
				size := req.ItemOverheadBytes + int64(len(it.ItemID)+len(it.ConstraintKeys)+len(it.Payload))
				if used+size+req.ItemOverheadBytes+1 > req.MaxBytes {
					it.ItemID, it.ConstraintKeys = []byte{'i'}, nil
					it.Payload = make([]byte, req.MaxBytes-used-req.ItemOverheadBytes-1)
					items = append(items, it)
					used = req.MaxBytes
					break
				}
				items = append(items, it)
				used += size
			}
			queueBulkResponseMaxBytesOverride.Store(0)

			work := stqueue.ClaimWorkResp{Items: items, RemainingCount: math.MaxInt64, NextAtMS: math.MaxInt64, Priority: math.MaxUint16}
			node, err := EncodeQueueClaimWorkNodeResp(QueueClaimWorkNodeResp{Resp: stqueue.ClaimWorkNodeResp{ShardID: math.MaxUint32, Resp: work}})
			require.NoError(t, err)
			require.Equal(t, int(limit), len(node))
			shard, err := EncodeQueueClaimWorkResp(QueueClaimWorkResp{Resp: work})
			require.NoError(t, err)
			require.LessOrEqual(t, len(shard), int(limit))
			batch, err := EncodeQueueClaimBatchResp(QueueClaimBatchResp{Resp: stqueue.ClaimBatchResp{Items: items}})
			require.NoError(t, err)
			require.LessOrEqual(t, len(batch), int(limit))
		}
	}
	// the largest item that an enqueue accepts fits in one frame by itself.
	require.Less(t, queueClaimRespMaxHeaderBytes+queueClaimedItemMinWireSize+stqueue.MaxItemIDBytes+
		stqueue.MaxConstraintKeysBytes+stqueue.MaxItemPayloadBytes+stqueue.MaxClientIDBytes, MaxQueueBulkResponseBytes)
	require.Less(t, MaxQueueBulkResponseBytes, tcp.MaxBulkFrameBytes)
}

// TestQueueGroupClaimWorkByteBudgetKeepsPointerReady drains one pointer with
// claims that stop at the byte budget.  time does not move, so a pointer that
// loses its ready state or a lease that must expire first fails the test.
func TestQueueGroupClaimWorkByteBudgetKeepsPointerReady(t *testing.T) {
	const (
		limit = 32 << 10
		total = 40
	)
	setBulkResponseLimit(t, limit)
	for _, cold := range []bool{false, true} {
		t.Run(fmt.Sprintf("cold=%v", cold), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			clk := sim.NewSimClock(time.Unix(1766200000, 0))
			node := openTestQGroupNode(t, 331, "claim-budget", clk, newTestQGroupBacking(5401), testQGroupOpts{directColdLeadMS: 60_000})
			defer node.close()
			g := node.group
			require.NoError(t, g.InitPartition(ctx, 1, 1))
			g.MarkCPActivated(1, 1)
			ptr := makeTestPtr(7, 1)
			due := clk.NowMS() + 120_000
			if !cold {
				clk.Advance(119 * time.Second)
			}
			for i := range total {
				size := 7000
				if i == total-1 {
					size = 10
				}
				req := makeTestEnqueueReq(ptr, fmt.Sprintf("job-%02d", i), due+int64(i), bytes.Repeat([]byte{byte(i + 1)}, size))
				req.ConstraintKeys = bytes.Repeat([]byte{'k'}, 1000)
				res, err := g.Enqueue(ctx, 1, 1, req)
				require.NoError(t, err)
				require.Equal(t, cold, res.DirectCold)
			}
			clk.Advance(3 * time.Minute)

			for next := 0; next < total; {
				require.True(t, g.ReadyHub().HasDueWork(clk.NowMS(), 0), "pointer is not ready with %d jobs left", total-next)
				resp, err := g.ClaimWork(ctx, 1, 1, stqueue.ClaimWorkReq{
					MaxItems:    32,
					LeaseTTLMS:  60_000,
					Provisional: true,
					ClientID:    "w",
				})
				require.NoError(t, err)
				require.NotEmpty(t, resp.Items, "no job claimed with %d jobs left", total-next)
				b, err := EncodeQueueClaimWorkNodeResp(QueueClaimWorkNodeResp{Resp: stqueue.ClaimWorkNodeResp{ShardID: 1, Resp: resp}})
				require.NoError(t, err)
				require.LessOrEqual(t, len(b), limit)
				for _, it := range resp.Items {
					require.Equal(t, fmt.Sprintf("job-%02d", next), string(it.ItemID))
					require.Equal(t, byte(next+1), it.Payload[0])
					next++
				}
				require.Equal(t, int64(total-next), resp.RemainingCount)
			}
			require.Zero(t, g.ReadBufferPool().InUseBytes())
		})
	}
}

type claimBudgetCluster struct {
	*queueV2TCPCluster
	sid     uint32
	primary string
	qg      *QueueGroup
}

func newClaimBudgetCluster(t *testing.T) *claimBudgetCluster {
	t.Helper()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 1,
		queuePartCount: 1,
		rf:             3,
		clk:            newOffsetWallClock(),
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueReadPoolMaxBytes = 1 << 20
			cfg.QueueReadPoolMaxTenantBytes = 1 << 20
		},
	})
	sid := tc.coord.Table().QueueShardIDs[0]
	sr, ok := tc.coord.Table().Shard(sid)
	require.True(t, ok)
	return &claimBudgetCluster{
		queueV2TCPCluster: tc,
		sid:               sid,
		primary:           sr.Primary,
		qg:                tc.nodes[sr.Primary].QueueGroup(sid),
	}
}

func claimBudgetPtr(salt uint64) stqueue.PointerKey {
	return stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: makeQueueV2Scope16(0xB0D6, salt),
			L4: makeQueueV2Scope16(0xB0D7, salt),
		},
		BucketVer: 1,
		BucketID:  salt,
		KeyHash:   salt,
	}
}

func (c *claimBudgetCluster) enqueue(t *testing.T, ptr stqueue.PointerKey, count, size int, delay time.Duration) {
	t.Helper()
	nowMS := c.clk.NowMS()
	reqs := make([]stqueue.EnqueueReq, count)
	for i := range reqs {
		reqs[i] = stqueue.EnqueueReq{
			Pointer:        ptr,
			ItemID:         []byte(fmt.Sprintf("job-%d-%03d", ptr.BucketID, i)),
			GroupID:        makeQueueV2Scope16(uint64(nowMS), uint64(i+1)),
			AtMS:           nowMS + delay.Milliseconds() + int64(i),
			ConstraintKeys: bytes.Repeat([]byte{'k'}, 500),
			Payload:        bytes.Repeat([]byte{byte(i + 1)}, size),
		}
	}
	res, err := c.client.QueueEnqueueBatch(context.Background(), reqs)
	require.NoError(t, err)
	for _, r := range res {
		require.NoError(t, r.Err)
	}
}

// claim sends one claim RPC of the given kind.
func (c *claimBudgetCluster) claim(ctx context.Context, kind string, ptr stqueue.PointerKey, owner [16]byte, seq uint64, ttl, wait time.Duration) ([]stqueue.ClaimedItem, error) {
	switch kind {
	case "ClaimWork":
		resp, err := c.client.QueueClaimWork(ctx, c.sid, stqueue.ClaimWorkReq{OwnerID: owner, Seq: seq, ClientID: "budget", MaxItems: 32, LeaseTTLMS: ttl.Milliseconds(), MaxWait: wait})
		return resp.Items, err
	case "ClaimWorkNode":
		resp, err := c.client.QueueClaimWorkNode(ctx, c.primary, stqueue.ClaimWorkNodeReq{OwnerID: owner, Seq: seq, ClientID: "budget", MaxItems: 32, LeaseTTLMS: ttl.Milliseconds(), MaxWait: wait})
		return resp.Resp.Items, err
	default:
		resp, err := c.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{Pointer: ptr, OwnerID: owner, ClientID: "budget", MaxItems: 32, LeaseTTLMS: ttl.Milliseconds(), Provisional: kind == "ClaimBatchProvisional"})
		return resp.Items, err
	}
}

var claimBudgetKinds = []string{"ClaimBatch", "ClaimBatchProvisional", "ClaimWork", "ClaimWorkNode"}

// TestNodeQueueV2ClaimRPCsStayWithinResponseLimit drains a pointer whose due
// jobs are larger than one response through each claim RPC.  the leases outlive
// the test, so each job must arrive exactly once without an expired lease.
func TestNodeQueueV2ClaimRPCsStayWithinResponseLimit(t *testing.T) {
	c := newClaimBudgetCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	const limit = 32 << 10
	setBulkResponseLimit(t, limit)
	for n, kind := range claimBudgetKinds {
		t.Run(kind, func(t *testing.T) {
			ptr := claimBudgetPtr(uint64(n + 1))
			const total = 40
			c.enqueue(t, ptr, total, 5000, -time.Second)
			for next, seq := 0, uint64(1); next < total; seq++ {
				items, err := c.claim(ctx, kind, ptr, makeQueueV2Scope16(0xC1, uint64(n)), seq, 5*time.Minute, 5*time.Second)
				require.NoError(t, err)
				require.NotEmpty(t, items)
				b, err := EncodeQueueClaimWorkNodeResp(QueueClaimWorkNodeResp{Resp: stqueue.ClaimWorkNodeResp{Resp: stqueue.ClaimWorkResp{Items: items}}})
				require.NoError(t, err)
				require.LessOrEqual(t, len(b), limit)
				for _, it := range items {
					require.Equal(t, fmt.Sprintf("job-%d-%03d", ptr.BucketID, next), string(it.ItemID))
					require.Equal(t, bytes.Repeat([]byte{byte(next + 1)}, 5000), it.Payload)
					next++
				}
			}
			// one job larger than the limit still arrives.
			big := claimBudgetPtr(uint64(100 + n))
			c.enqueue(t, big, 2, 2*limit, -time.Second)
			for i := range 2 {
				items, err := c.claim(ctx, kind, big, makeQueueV2Scope16(0xC2, uint64(n)), uint64(i+1), 5*time.Minute, 5*time.Second)
				require.NoError(t, err)
				require.Len(t, items, 1)
				require.Len(t, items[0].Payload, 2*limit)
			}
		})
	}
}

// TestNodeQueueV2ParkedClaimsShareLargePointer parks several long polls and
// then adds more jobs than one response can carry.  each parked call must get
// a part of the pointer.
func TestNodeQueueV2ParkedClaimsShareLargePointer(t *testing.T) {
	c := newClaimBudgetCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	setBulkResponseLimit(t, 32<<10)
	const (
		pollers = 4
		total   = 60
	)
	var wg sync.WaitGroup
	results := make([][]stqueue.ClaimedItem, pollers)
	errs := make([]error, pollers)
	for i := range pollers {
		wg.Go(func() {
			results[i], errs[i] = c.claim(ctx, "ClaimWorkNode", stqueue.PointerKey{}, makeQueueV2Scope16(0xD1, uint64(i)), 1, 5*time.Minute, 14*time.Second)
		})
	}
	require.Eventually(t, func() bool { return c.nodes[c.primary].ClaimWorkNodeWaiters() == pollers }, 10*time.Second, 5*time.Millisecond)
	c.enqueue(t, claimBudgetPtr(1), total, 5000, -time.Second)
	wg.Wait()
	seen := map[string]bool{}
	for i := range pollers {
		require.NoError(t, errs[i])
		require.NotEmpty(t, results[i], "poller %d got no job while the pointer had due jobs", i)
		for _, it := range results[i] {
			require.False(t, seen[string(it.ItemID)], "job %s was leased twice", it.ItemID)
			seen[string(it.ItemID)] = true
		}
	}
	for seq := uint64(2); len(seen) < total; seq++ {
		items, err := c.claim(ctx, "ClaimWorkNode", stqueue.PointerKey{}, makeQueueV2Scope16(0xD1, 0), seq, 5*time.Minute, 5*time.Second)
		require.NoError(t, err)
		require.NotEmpty(t, items)
		for _, it := range items {
			require.False(t, seen[string(it.ItemID)], "job %s was leased twice", it.ItemID)
			seen[string(it.ItemID)] = true
		}
	}
}

// TestNodeQueueV2OversizeClaimResponseReleasesLeases lowers the response limit
// while a claim waits for read credit, so the claim is built with the old
// budget and cannot be sent.  the leases outlive the test, so the jobs are only
// claimable again if the failed call returned them.
func TestNodeQueueV2OversizeClaimResponseReleasesLeases(t *testing.T) {
	c := newClaimBudgetCluster(t)
	for n, kind := range claimBudgetKinds {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			ptr := claimBudgetPtr(uint64(n + 1))
			const total = 8
			c.enqueue(t, ptr, total, 5000, 130*time.Second)
			c.clk.AdvanceWall(131 * time.Second)

			pool := c.qg.ReadBufferPool()
			credit, err := pool.Acquire(ctx, 1, int(pool.MaxLeaseBytes()))
			require.NoError(t, err)
			defer credit.Release()
			waits := pool.Waits()
			owner := makeQueueV2Scope16(0xE1, uint64(n))
			type result struct {
				items []stqueue.ClaimedItem
				err   error
			}
			done := make(chan result, 1)
			go func() {
				items, err := c.claim(ctx, kind, ptr, owner, 1, 10*time.Minute, 5*time.Second)
				done <- result{
					items: items,
					err:   err,
				}
			}()
			require.Eventually(t, func() bool { return pool.Waits() > waits }, 10*time.Second, time.Millisecond)
			setBulkResponseLimit(t, 16<<10)
			credit.Release()
			res := <-done
			if kind == "ClaimWork" {
				// this client sends the same nonce again before it returns.
				require.NoError(t, res.err)
				require.NotEmpty(t, res.items)
				require.Less(t, len(res.items), total)
			} else {
				require.ErrorIs(t, res.err, stqueue.ErrMutationOutcomeUnknown)
			}

			// the same nonce must get new leases, not the response that failed.
			got := map[string]bool{}
			for seq := uint64(1); ; seq++ {
				for _, it := range res.items {
					require.NotContains(t, got, string(it.ItemID))
					require.Zero(t, it.ProvisionalExpiries)
					got[string(it.ItemID)] = true
					if it.Provisional {
						_, err := c.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken, LeaseTTLMS: 60_000})
						require.NoError(t, err)
					}
					require.NoError(t, c.client.QueueAckLease(ctx, stqueue.AckLeaseReq{ItemIDHash: it.ItemIDHash, LeaseToken: it.LeaseToken}))
				}
				if len(got) == total {
					break
				}
				if len(got) > 0 {
					seq = max(seq, 2)
				}
				res.items, res.err = c.claim(ctx, kind, ptr, owner, seq, 10*time.Minute, 2*time.Second)
				require.NoError(t, res.err)
				require.NotEmpty(t, res.items, "%d of %d jobs stay leased by the failed claim", total-len(got), total)
			}
			queueBulkResponseMaxBytesOverride.Store(0)
		})
	}
}

// TestNodeQueueV2ReleaseUnsentClaimKeepsOtherLeases releases one claim and
// checks that a second claim on the same pointer keeps its leases.
func TestNodeQueueV2ReleaseUnsentClaimKeepsOtherLeases(t *testing.T) {
	c := newClaimBudgetCluster(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	node := c.nodes[c.primary]
	ms := node.mountedShardFast(c.sid)
	for n, provisional := range []bool{true, false} {
		t.Run(fmt.Sprintf("provisional=%v", provisional), func(t *testing.T) {
			ptr := claimBudgetPtr(uint64(n + 1))
			c.enqueue(t, ptr, 4, 100, -time.Second)
			var pid partition.PartitionID
			for _, p := range c.qg.sortedPartitionsSnapshot() {
				pid = p.partID
			}
			epoch, active := c.qg.partition(pid).activePrimaryEpoch()
			require.True(t, active)
			claim := func(max int) []stqueue.ClaimedItem {
				resp, err := c.qg.ClaimBatch(ctx, pid, epoch, queuev2.ClaimBatchReq{Pointer: ptr, MaxItems: max, LeaseTTLMS: 600_000, Provisional: provisional, ClientID: "w"})
				require.NoError(t, err)
				return convertClaimedItems(resp.Items, c.clk.NowMS())
			}
			first, second := claim(2), claim(2)
			require.Len(t, first, 2)
			require.Len(t, second, 2)
			encodeClaimedItemsWireTokens(c.sid, first)
			node.releaseUnsentClaim(ctx, ms, queueengine.ClaimWorkNonceKey{}, ptr, first)

			again := claim(4)
			require.Len(t, again, 2, "only the released jobs are claimable")
			for i := range again {
				require.Equal(t, first[i].ItemID, again[i].ItemID)
				require.NotEqual(t, first[i].LogicalToken, again[i].LogicalToken)
			}
			// a second release of the old tokens must not touch the new leases.
			node.releaseUnsentClaim(ctx, ms, queueengine.ClaimWorkNonceKey{}, ptr, first)
			require.Empty(t, claim(4))
		})
	}
}

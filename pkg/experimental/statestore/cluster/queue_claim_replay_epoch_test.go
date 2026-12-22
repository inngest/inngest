package cluster

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

// nonceEntries counts the entries in every map of the partition that is keyed
// by a claim nonce.
func nonceEntries(p *queueGroupPartition) int {
	v := reflect.ValueOf(p).Elem()
	n := 0
	for i := range v.NumField() {
		f := v.Field(i)
		if f.Kind() == reflect.Map && f.Type().Key() == reflect.TypeFor[queueengine.ClaimWorkNonceKey]() {
			n += f.Len()
		}
	}
	return n
}

// TestClaimReplayStateEndsWithCachedResponse claims with many nonces.  after
// the leases expire, the partition must keep no state for those nonces, or a
// primary uses more memory for every claim it serves.
func TestClaimReplayStateEndsWithCachedResponse(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	node := openTestQGroupNode(t, 332, "claim-replay", clk, newTestQGroupBacking(5402), testQGroupOpts{directColdLeadMS: 60_000})
	defer node.close()
	g := node.group
	require.NoError(t, g.InitPartition(ctx, 1, 1))
	g.MarkCPActivated(1, 1)
	ptr := makeTestPtr(7, 1)
	const total = 50
	for i := range total {
		_, err := g.Enqueue(ctx, 1, 1, makeTestEnqueueReq(ptr, fmt.Sprintf("job-%02d", i), clk.NowMS(), []byte("x")))
		require.NoError(t, err)
	}
	clk.Advance(time.Second)
	claim := func(seq uint64) stqueue.ClaimWorkResp {
		resp, err := g.ClaimWork(ctx, 1, 1, stqueue.ClaimWorkReq{
			OwnerID:     [16]byte{1},
			Seq:         seq,
			MaxItems:    1,
			LeaseTTLMS:  30_000,
			Provisional: true,
			ClientID:    "w",
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		return resp
	}
	for seq := range uint64(total) {
		first := claim(seq + 1)
		// a retry gets the same lease while the response is cached.
		require.Equal(t, first.Items[0].LogicalToken, claim(seq + 1).Items[0].LogicalToken)
	}
	cache := g.ClaimWorkReplayForPartition(1)
	require.Equal(t, total, cache.Len())

	clk.Advance(time.Minute)
	g.PruneClaimReplays(clk.NowMS())
	require.Zero(t, cache.Len())
	require.Zero(t, nonceEntries(g.partition(1)), "nonces stay in memory after their responses expire")
}

// TestClaimReplayRefusesOtherEpoch puts a response from an older epoch in the
// cache.  a retry must get a new lease from the current epoch.
func TestClaimReplayRefusesOtherEpoch(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1766200000, 0))
	node := openTestQGroupNode(t, 333, "claim-replay", clk, newTestQGroupBacking(5403), testQGroupOpts{directColdLeadMS: 60_000})
	defer node.close()
	g := node.group
	require.NoError(t, g.InitPartition(ctx, 1, 2))
	g.MarkCPActivated(1, 2)
	ptr := makeTestPtr(7, 1)
	for i := range 3 {
		_, err := g.Enqueue(ctx, 1, 2, makeTestEnqueueReq(ptr, fmt.Sprintf("job-%d", i), clk.NowMS(), []byte("x")))
		require.NoError(t, err)
	}
	clk.Advance(time.Second)
	req := stqueue.ClaimWorkReq{
		OwnerID:     [16]byte{1},
		Seq:         1,
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "w",
	}
	first, err := g.ClaimWork(ctx, 1, 2, req)
	require.NoError(t, err)
	require.Len(t, first.Items, 1)
	require.EqualValues(t, 2, first.Items[0].LogicalToken.OwnershipEpoch)
	_, _, hit := g.lookupClaimReplayAcrossActivePartitions(queueengine.ClaimWorkNonceKey{OwnerID: req.OwnerID, Seq: 1}, clk.NowMS())
	require.True(t, hit)

	old := first
	old.Items = append([]stqueue.ClaimedItem(nil), first.Items...)
	old.Items[0].LogicalToken.OwnershipEpoch = 1
	cache := g.ClaimWorkReplayForPartition(1)
	for _, seq := range []uint64{1, 2} {
		req.Seq = seq
		key := queueengine.ClaimWorkNonceKey{OwnerID: req.OwnerID, Seq: seq}
		require.True(t, cache.RecordIfGen(cache.Gen(), key, old, clk.NowMS()+30_000, clk.NowMS()))
		_, _, hit := g.lookupClaimReplayAcrossActivePartitions(key, clk.NowMS())
		require.False(t, hit, "seq %d", seq)
		got, err := g.ClaimWork(ctx, 1, 2, req)
		require.NoError(t, err)
		require.Len(t, got.Items, 1)
		require.EqualValues(t, 2, got.Items[0].LogicalToken.OwnershipEpoch)
		require.NotEqual(t, first.Items[0].ItemIDHash, got.Items[0].ItemIDHash)
	}
}

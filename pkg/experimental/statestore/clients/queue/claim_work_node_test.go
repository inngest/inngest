package queueclient

import (
	"context"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestLocalBackend_ClaimWorkNode(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC))

	lb, err := OpenLocal(ctx, "", LocalOptions{
		Clock:               clk,
		MaintenanceInterval: time.Hour,
		ShardID:             7,
		LeaseTTL:            30 * time.Second,
		ProvisionalLeaseTTL: 2 * time.Second,
	})
	require.NoError(t, err)
	defer func() { _ = lb.Close() }()

	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L4: [16]byte{0x11}},
		BucketID: 1,
		KeyHash:  42,
	}
	_, err = lb.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("local-cwn-1"),
		GroupID: [16]byte{0x22},
		AtMS:    clk.NowMS(),
		Payload: []byte("hello"),
	})
	require.NoError(t, err)

	// Non-matching ShardIDs filter returns PrimaryShardCount == 0 without claiming.
	emptyResp, err := lb.ClaimWorkNode(ctx, ClaimWorkNodeReq{
		NodeID:   "local",
		ShardIDs: []uint32{99},
		MaxItems: 4,
		Timeout:  50 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Empty(t, emptyResp.Items)
	require.Zero(t, emptyResp.PrimaryShardCount)
	require.Zero(t, emptyResp.ShardID)

	// Empty ShardIDs (or matching ShardID 7) claims the item cleanly.
	got, err := lb.ClaimWorkNode(ctx, ClaimWorkNodeReq{
		NodeID:      "local",
		MaxItems:    4,
		Provisional: true,
		ClientID:    "local-worker",
		Timeout:     50 * time.Millisecond,
	})
	require.NoError(t, err)
	require.Equal(t, uint32(7), got.ShardID)
	require.Equal(t, uint32(1), got.PrimaryShardCount)
	require.Len(t, got.Items, 1)
	require.Equal(t, "local-cwn-1", string(got.Items[0].ItemID))
}

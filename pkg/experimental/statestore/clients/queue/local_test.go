package queueclient

import (
	"context"
	"fmt"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestLocalBackend_DirectColdCheckpointAndReopen(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	openLB := func() *LocalBackend {
		lb, err := OpenLocal(ctx, dir, LocalOptions{
			Clock:               clk,
			MaintenanceInterval: time.Hour,
			ShardID:             1,
			DirectColdLeadMS:    100,
		})
		require.NoError(t, err)
		return lb
	}

	lb := openLB()
	baseMS := clk.NowMS()
	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
		BucketID: 1,
		KeyHash:  1,
	}
	var gid [16]byte
	gid[15] = 1
	_, err := lb.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("cold-item"),
		AtMS:    baseMS + 500,
		Payload: []byte("payload"),
	})
	require.NoError(t, err)

	_, err = lb.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.NoError(t, lb.Close())

	// Reopen from disk, advance clock past due time, promote and claim.
	lb = openLB()
	defer func() { _ = lb.Close() }()

	clk.Advance(time.Second)
	_, err = lb.PromoteDue(ctx)
	require.NoError(t, err)

	cl, err := lb.ClaimWork(ctx, ClaimWorkReq{
		MaxItems: 1,
		Timeout:  0,
		OwnerID:  [16]byte{7},
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, "cold-item", string(cl.Items[0].ItemID))
	require.Equal(t, "payload", string(cl.Items[0].Payload))

	require.NoError(t, lb.AckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:   cl.Items[0].ItemIDHash,
		LeaseToken:   cl.Items[0].LeaseToken,
		LogicalToken: cl.Items[0].LogicalToken,
	}))
}

func TestLocalBackend_BoundedReadyHubForwardingAndDrain(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	lb, err := OpenLocal(ctx, dir, LocalOptions{
		Clock:                            clk,
		MaintenanceInterval:              time.Hour,
		ShardID:                          1,
		ReadyHubMaxEntries:               16,
		ReadyHubMaxEntriesPerScope:       4,
		ReadyHubMaxEntriesPerL1:          12,
		ReadyHubOverflowProbeInterval:    8,
		ReadyHubRotationDispatchInterval: 4,
	})
	require.NoError(t, err)
	defer func() { _ = lb.Close() }()

	require.Equal(t, 16, lb.ReadyHub().MaxEntries())
	require.Equal(t, 4, lb.ReadyHub().MaxEntriesPerScope())
	require.Equal(t, 12, lb.ReadyHub().MaxEntriesPerL1())
	require.Equal(t, uint64(8), lb.ReadyHub().OverflowProbeInterval())
	require.Equal(t, uint64(4), lb.ReadyHub().RotationDispatchInterval())
	ptrBound, scopeBound := lb.ReadyHub().HasPriorityResolvers()
	require.True(t, ptrBound)
	require.True(t, scopeBound)

	baseMS := clk.NowMS()
	var gid [16]byte
	gid[15] = 2
	const total = 48
	for i := 0; i < total; i++ {
		ptr := stqueue.PointerKey{
			Scope: stqueue.ScopePath{
				L1: [16]byte{1},
				L2: [16]byte{2},
				L3: [16]byte{3},
				L4: [16]byte{byte(i/2 + 1)},
			},
			BucketID: 1,
			KeyHash:  uint64(i + 1),
		}
		_, err = lb.Enqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			GroupID: gid,
			ItemID:  []byte(fmt.Sprintf("local-bounded-%d", i)),
			AtMS:    baseMS - 200 + int64(i),
			Payload: []byte("p"),
		})
		require.NoError(t, err)
		require.LessOrEqual(t, lb.ReadyHub().Len(), 16)
	}

	_, err = lb.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	allReady, err := lb.ReadyPointers(ctx)
	require.NoError(t, err)
	require.Len(t, allReady, total)

	claimed := make(map[string]bool, total)
	for len(claimed) < total {
		require.LessOrEqual(t, lb.ReadyHub().Len(), 16)
		cl, cErr := lb.ClaimWork(ctx, ClaimWorkReq{
			MaxItems: 1,
			Timeout:  0,
			OwnerID:  [16]byte{8},
		})
		require.NoError(t, cErr)
		require.Len(t, cl.Items, 1)
		claimed[string(cl.Items[0].ItemID)] = true
		require.NoError(t, lb.AckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash:   cl.Items[0].ItemIDHash,
			LeaseToken:   cl.Items[0].LeaseToken,
			LogicalToken: cl.Items[0].LogicalToken,
		}))
	}
	require.Len(t, claimed, total)
	require.NoError(t, lb.ReadyHub().VerifyInvariants())
	require.NoError(t, lb.Close())
	ptrBound, scopeBound = lb.ReadyHub().HasPriorityResolvers()
	require.False(t, ptrBound)
	require.False(t, scopeBound)
}

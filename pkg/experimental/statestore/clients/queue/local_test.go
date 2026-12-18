package queueclient

import (
	"context"
	"fmt"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestLocalBackend_AllowZeroMinKHotForwardingAndSyncReadyHubErr(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	dir := t.TempDir()

	// Open durable LocalBackend with AllowZeroMinKHot = true and MinKHot = 0.
	lb, err := OpenLocal(ctx, dir, LocalOptions{
		Clock:               clk,
		MaintenanceInterval: time.Hour,
		ShardID:             1,
		TableOptions: &queueengine.TableOptions{
			MaxKHot:          4,
			MinKHot:          0,
			AllowZeroMinKHot: true,
			ArenaMaxBytes:    64 << 10,
			MaxHotDRAMBytes:  256,
		},
	})
	require.NoError(t, err)
	defer func() { _ = lb.Close() }()

	// Verify AllowZeroMinKHot + MinKHot = 0 was forwarded to the durable Shard/Table
	// (AdaptiveKHot under Arena pressure can reach 0, and checkpoint spills to 0 + evicts).
	baseMS := clk.NowMS()
	ptr := stqueue.PointerKey{
		Scope:    stqueue.ScopePath{L1: [16]byte{1}, L2: [16]byte{2}, L3: [16]byte{3}, L4: [16]byte{4}},
		BucketID: 1,
		KeyHash:  1,
	}
	var gid [16]byte
	gid[15] = 1
	_, err = lb.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("zero-khot-item"),
		AtMS:    baseMS - 10,
		Payload: []byte("payload"),
	})
	require.NoError(t, err)

	// FlushAndCheckpoint triggers SpillAndCheckpoint with MinKHot == 0 -> spills and evicts pointer!
	_, err = lb.FlushAndCheckpoint(ctx)
	require.NoError(t, err)

	stats, err := lb.Stats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(0), stats.HotItemCount, "AllowZeroMinKHot must be forwarded so MinKHot=0 spills to cold")
	require.Equal(t, int64(1), stats.ColdItemCount)
	require.Equal(t, int64(1), stats.ReadyPointerCount)
	require.True(t, lb.Table().HasEvictedReadyPointers())

	// ClaimWork claims the evicted ready pointer cleanly.
	cl, err := lb.ClaimWork(ctx, ClaimWorkReq{
		MaxItems: 1,
		Timeout:  0,
		OwnerID:  [16]byte{7},
	})
	require.NoError(t, err)
	require.Len(t, cl.Items, 1)
	require.Equal(t, "zero-khot-item", string(cl.Items[0].ItemID))

	// Verify SyncReadyHubErr propagates ColdIndex read errors cleanly.
	require.NoError(t, lb.AckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: cl.Items[0].ItemIDHash,
		LeaseToken: cl.Items[0].LeaseToken,
	}))
	_, err = lb.Enqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr,
		GroupID: gid,
		ItemID:  []byte("sync-err-item"),
		AtMS:    baseMS - 5,
		Payload: []byte("payload2"),
	})
	require.NoError(t, err)
	_, err = lb.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.True(t, lb.Table().HasEvictedReadyPointers())

	// Closing the underlying ColdIndex causes SyncReadyHubErr to surface ErrColdIndexClosed.
	require.NoError(t, lb.coldIdx.Close())
	syncErr := lb.Table().SyncReadyHubErr(lb.ReadyHub())
	require.Error(t, syncErr)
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
		TableOptions: &queueengine.TableOptions{
			MaxKHot:          2,
			MinKHot:          0,
			AllowZeroMinKHot: true,
			ArenaMaxBytes:    64 << 10,
			MaxHotDRAMBytes:  256,
		},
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

	// Spill & evict all pointers to disk via checkpoint, then verify ReadyPointers is complete
	// while ReadyHub remains bounded and ClaimWork drains 100%.
	_, err = lb.FlushAndCheckpoint(ctx)
	require.NoError(t, err)
	require.True(t, lb.Table().HasEvictedReadyPointers())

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
			ItemIDHash: cl.Items[0].ItemIDHash,
			LeaseToken: cl.Items[0].LeaseToken,
		}))
	}
	require.Len(t, claimed, total)
	require.NoError(t, lb.ReadyHub().VerifyInvariants())

	// Closing LocalBackend must detach ReadyHub priority resolvers before closing the hub.
	require.NoError(t, lb.Close())
	ptrBound, scopeBound = lb.ReadyHub().HasPriorityResolvers()
	require.False(t, ptrBound)
	require.False(t, scopeBound)
}

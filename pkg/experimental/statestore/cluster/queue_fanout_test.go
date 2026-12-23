package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
	"github.com/stretchr/testify/require"
)

func TestQueueFanoutCommitLeaseAndCancelOps(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 101)
	g1 := findQueueGroupForShard(t, tbl, shardIDs[1], 202)
	g2 := findQueueGroupForShard(t, tbl, shardIDs[2], 303)

	ptr0 := makeQueuePointerForGroup(g0, 1, 10)
	ptr0Next := makeQueuePointerForGroup(g0, 2, 20)
	ptr1 := makeQueuePointerForGroup(g1, 1, 30)
	ptr2 := makeQueuePointerForGroup(g2, 1, 40)

	nowMS := tc.clk.NowMS()
	ownerID := testBytes16(0x91)
	sharedGID := testBytes16(0x61)

	// 1. CommitLease: enqueue + claim on shard 0, reject cross-shard follow-up with ErrInvalidArg,
	// then succeed with same-shard follow-up atomically.
	enq0, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0,
		ItemID:  []byte("commit-parent"),
		GroupID: sharedGID,
		AtMS:    nowMS - 100,
		Payload: []byte("parent-payload"),
	})
	require.NoError(t, err)

	claimed, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:    ptr0,
		MaxItems:   1,
		LeaseTTLMS: 15_000,
		OwnerID:    ownerID,
		ClientID:   "commit-worker",
	})
	require.NoError(t, err)
	require.Len(t, claimed.Items, 1)
	lease := claimed.Items[0]
	require.Equal(t, enq0.ItemIDHash, lease.ItemIDHash)

	// Cross-shard follow-up (ptr1 is on shard 1) MUST be rejected with ErrInvalidArg
	// without consuming the lease.
	_, crossErr := c.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
		Ack: stqueue.AckLeaseReq{
			ItemIDHash: lease.ItemIDHash,
			LeaseToken: lease.LeaseToken,
			ClientID:   "commit-worker",
		},
		Next: []stqueue.EnqueueReq{
			{
				Pointer: ptr1,
				ItemID:  []byte("cross-shard-child"),
				GroupID: sharedGID,
				AtMS:    nowMS,
				Payload: []byte("should-reject"),
			},
		},
	})
	require.ErrorIs(t, crossErr, stqueue.ErrInvalidArg)

	// Same-shard follow-up (ptr0Next is on shard 0) succeeds atomically.
	commitRes, err := c.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
		Ack: stqueue.AckLeaseReq{
			ItemIDHash: lease.ItemIDHash,
			LeaseToken: lease.LeaseToken,
			ClientID:   "commit-worker",
		},
		Next: []stqueue.EnqueueReq{
			{
				Pointer: ptr0Next,
				ItemID:  []byte("same-shard-child"),
				GroupID: sharedGID,
				AtMS:    nowMS - 50,
				Payload: []byte("child-payload"),
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, commitRes, 1)
	require.Greater(t, commitRes[0].LSN, uint64(0))
	require.Equal(t, stqueue.HashItemID([]byte("same-shard-child")), commitRes[0].ItemIDHash)

	// Parent is gone; child is live on shard 0.
	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: lease.ItemIDHash, GroupScope: g0})
	require.ErrorIs(t, err, stqueue.ErrNotFound)

	childItem, err := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: commitRes[0].ItemIDHash, GroupScope: g0})
	require.NoError(t, err)
	require.Equal(t, []byte("child-payload"), childItem.Payload)

	// 2. Authoritative hint vs fan-out for QueueItemsByGroup & QueueCancelGroup.
	// Enqueue items sharing sharedGID on shard 1 and shard 2 too.
	_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr1,
		ItemID:  []byte("group-item-s1"),
		GroupID: sharedGID,
		AtMS:    nowMS - 50,
		Payload: []byte("s1"),
	})
	require.NoError(t, err)
	_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr2,
		ItemID:  []byte("group-item-s2"),
		GroupID: sharedGID,
		AtMS:    nowMS - 50,
		Payload: []byte("s2"),
	})
	require.NoError(t, err)

	// Authoritative hint GroupScope=g0 queries ONLY shard 0 (returns 1 item).
	hintedItems, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID:    sharedGID,
		GroupScope: g0,
	})
	require.NoError(t, err)
	require.Equal(t, sharedGID, hintedItems.GroupID)
	require.Len(t, hintedItems.Items, 1)
	require.Equal(t, commitRes[0].ItemIDHash, hintedItems.Items[0].ItemIDHash)

	// Zero GroupScope fans out across ALL 3 shards (returns all 3 items).
	allGroupItems, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID: sharedGID,
	})
	require.NoError(t, err)
	require.Equal(t, sharedGID, allGroupItems.GroupID)
	require.Len(t, allGroupItems.Items, 3)

	// Authoritative hint CancelGroup with GroupScope=g0 cancels ONLY shard 0's item!
	require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
		GroupID:    sharedGID,
		GroupScope: g0,
	}))
	afterHintCancel, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: sharedGID})
	require.NoError(t, err)
	require.Len(t, afterHintCancel.Items, 2, "hinted CancelGroup must only cancel the hinted shard")

	// Zero GroupScope CancelGroup fans out to cancel the remaining items on shards 1 & 2.
	require.NoError(t, c.QueueCancelGroup(ctx, stqueue.CancelGroupReq{GroupID: sharedGID}))
	afterFanoutCancel, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: sharedGID})
	require.NoError(t, err)
	require.Empty(t, afterFanoutCancel.Items)

	// 3. CancelItem (with scope and without scope), CancelPointer, ParkBucket + WakeGroup, BulkCancel.
	gidOther := testBytes16(0x62)
	e1, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr1, ItemID: []byte("cancel-with-scope"), GroupID: gidOther, AtMS: nowMS - 10, Payload: []byte("a"),
	})
	require.NoError(t, err)
	e2, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr2, ItemID: []byte("cancel-no-scope"), GroupID: gidOther, AtMS: nowMS - 10, Payload: []byte("b"),
	})
	require.NoError(t, err)

	require.NoError(t, c.QueueCancelItem(ctx, stqueue.CancelItemReq{
		Pointer: ptr1, ItemIDHash: e1.ItemIDHash, GroupID: gidOther,
	}))
	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: e1.ItemIDHash, GroupScope: g1})
	require.ErrorIs(t, err, stqueue.ErrNotFound)

	// CancelItem without scope fans out to find and cancel e2 on shard 2.
	require.NoError(t, c.QueueCancelItem(ctx, stqueue.CancelItemReq{
		ItemIDHash: e2.ItemIDHash, GroupID: gidOther,
	}))
	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: e2.ItemIDHash, GroupScope: g2})
	require.ErrorIs(t, err, stqueue.ErrNotFound)

	// ParkBucket + WakeGroup + CancelPointer on ptr2.
	gidPark := testBytes16(0x63)
	_, err = c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr2, ItemID: []byte("park-me"), GroupID: gidPark, AtMS: nowMS - 10, Payload: []byte("p"),
	})
	require.NoError(t, err)
	require.NoError(t, c.QueueParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer: ptr2,
		TTLMS:   60_000,
	}))
	inspParked, found, err := c.QueueInspectBucket(ctx, ptr2)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, inspParked.Parked)

	require.NoError(t, c.QueueWakeGroup(ctx, stqueue.WakeGroupReq{GroupScope: g2}))
	inspAwake, found, err := c.QueueInspectBucket(ctx, ptr2)
	require.NoError(t, err)
	require.True(t, found)
	require.False(t, inspAwake.Parked)

	require.NoError(t, c.QueueCancelPointer(ctx, ptr2))
	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: stqueue.HashItemID([]byte("park-me")), GroupScope: g2})
	require.ErrorIs(t, err, stqueue.ErrNotFound)

	// BulkCancel: single-shard when GroupScope is non-zero, fan-out when zero.
	// GroupID's top 48 bits encode big-endian unix ms timestamp.
	var gidTS [16]byte
	tsMS := uint64(nowMS)
	gidTS[0] = byte(tsMS >> 40)
	gidTS[1] = byte(tsMS >> 32)
	gidTS[2] = byte(tsMS >> 24)
	gidTS[3] = byte(tsMS >> 16)
	gidTS[4] = byte(tsMS >> 8)
	gidTS[5] = byte(tsMS)
	gidTS[15] = 0x01

	bc1, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr0, ItemID: []byte("bulk-cancel-s0"), GroupID: gidTS, AtMS: nowMS + 5_000, Payload: []byte("bc0"),
	})
	require.NoError(t, err)
	bc2, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr1, ItemID: []byte("bulk-cancel-s1"), GroupID: gidTS, AtMS: nowMS + 5_000, Payload: []byte("bc1"),
	})
	require.NoError(t, err)

	// Targeted BulkCancel on g0 cancels shard 0's item while leaving shard 1's item live.
	require.NoError(t, c.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
		GroupScope: g0,
		StartMS:    nowMS - 1_000,
		EndMS:      nowMS + 1_000,
	}))
	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: bc1.ItemIDHash, GroupScope: g0})
	require.ErrorIs(t, err, stqueue.ErrNotFound)
	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: bc2.ItemIDHash, GroupScope: g1})
	require.NoError(t, err)

	// Zero-scope BulkCancel fans out to install the rule on all 3 shards.
	beforeBulkStats, err := c.QueueStats(ctx)
	require.NoError(t, err)
	require.NoError(t, c.QueueBulkCancel(ctx, stqueue.BulkCancelReq{
		StartMS: nowMS - 1_000,
		EndMS:   nowMS + 1_000,
	}))
	afterBulkStats, err := c.QueueStats(ctx)
	require.NoError(t, err)
	require.Equal(t, beforeBulkStats.BulkCancelRules+3, afterBulkStats.BulkCancelRules,
		"zero-scope BulkCancel must fan out across all 3 queue shards")
}

func TestQueueFanoutScatterGatherFallbackAndErrorPrecedence(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 111)
	g2 := findQueueGroupForShard(t, tbl, shardIDs[2], 333)
	ptr0 := makeQueuePointerForGroup(g0, 1, 1)
	ptr2 := makeQueuePointerForGroup(g2, 1, 2)

	nowMS := tc.clk.NowMS()
	enq2, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptr2,
		ItemID:  []byte("item-on-shard-2"),
		GroupID: testBytes16(0x71),
		AtMS:    nowMS + 5_000,
		Attempt: 3,
		Payload: []byte("shard2-secret"),
	})
	require.NoError(t, err)

	// 1. GetItem with WRONG hint (g0 / ptr0) falls back to scatter-gather and finds item on shard 2!
	got, err := c.QueueGetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: enq2.ItemIDHash,
		Pointer:    &ptr0,
		GroupScope: g0,
	})
	require.NoError(t, err)
	require.Equal(t, []byte("shard2-secret"), got.Payload)
	require.Equal(t, ptr2, got.Pointer)

	// 2. InspectItem with WRONG hint falls back to scatter-gather and returns full inspection!
	ins, err := c.QueueInspectItem(ctx, stqueue.InspectItemReq{
		ItemIDHash: enq2.ItemIDHash,
		GroupScope: g0,
	})
	require.NoError(t, err)
	require.Equal(t, enq2.ItemIDHash, ins.Item.ItemIDHash)
	require.Equal(t, ptr2, ins.Bucket.Pointer)
	require.Equal(t, int64(0), ins.Position)

	// 3. MutateItemByID with WRONG hint falls back to scatter-gather and mutates item on shard 2!
	newAt := nowMS + 10_000
	err = c.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash:   enq2.ItemIDHash,
		GroupScope:   g0, // wrong hint!
		HasAtMS:      true,
		NewAtMS:      newAt,
		ResetAttempt: true,
	})
	require.NoError(t, err)

	mutated, err := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: enq2.ItemIDHash})
	require.NoError(t, err)
	require.Equal(t, newAt, mutated.AtMS)
	require.Equal(t, uint32(0), mutated.Attempt)

	// 4. Delete via MutateItemByID with no hint, then verify ErrNotFound across all 3 shards.
	err = c.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: enq2.ItemIDHash,
		Delete:     true,
	})
	require.NoError(t, err)

	_, err = c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: enq2.ItemIDHash})
	require.ErrorIs(t, err, stqueue.ErrNotFound)

	// 5. scatter-gather error precedence: ErrMutationOutcomeUnknown / transport error wins over ErrNotFound.
	t.Run("error_precedence_wins_over_not_found", func(t *testing.T) {
		clk := sys.NewRealClock()
		coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
			Clock:      clk,
			LeaderID:   "mem-leader",
			LeaderAddr: "mem-leader",
		})
		t.Cleanup(func() { _ = coord.Close() })
		_, err := coord.Propose(ctx, Command{
			Type: CmdInit,
			Nodes: []NodeRow{
				{ID: "n1", Addr: "n1:9000", AZ: "az-a", BootID: "b1", Voter: true},
				{ID: "n2", Addr: "n2:9000", AZ: "az-b", BootID: "b2", Voter: true},
				{ID: "n3", Addr: "n3:9000", AZ: "az-c", BootID: "b3", Voter: true},
			},
			RF:             1,
			NumQueueShards: 3,
		})
		require.NoError(t, err)

		mt := NewMemTransport(clk)
		sids := coord.Table().QueueShardIDs
		require.Len(t, sids, 3)

		// Map each node: shard 0 & 1 return ErrNotFound; shard 2 returns ErrMutationOutcomeUnknown.
		for _, n := range coord.Table().Nodes {
			addr := n.Addr
			mt.Register(addr, func(_ context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
				switch msgID {
				case MsgQueueMutateItemByID:
					req, decErr := DecodeQueueMutateItemByIDReq(payload)
					require.NoError(t, decErr)
					if req.Header.ShardID == sids[2] {
						b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{
							Err: EncodeWireError(stqueue.ErrMutationOutcomeUnknown),
						})
						return msgID, b, encErr
					}
					b, encErr := EncodeQueueMutateItemByIDResp(QueueMutateItemByIDResp{
						Err: EncodeWireError(stqueue.ErrNotFound),
					})
					return msgID, b, encErr
				default:
					return msgID, EncodeErrorResp(ErrInvalidMessage), nil
				}
			})
		}

		mc, err := NewClient(ClientConfig{
			Transport:    mt.Client("c1"),
			Coordinator:  coord,
			Clock:        clk,
			MaxRetries:   1,
			RetryBackoff: 5 * time.Millisecond,
		})
		require.NoError(t, err)

		mutErr := mc.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
			ItemIDHash: stqueue.HashItemID([]byte("missing-or-ambig")),
			Delete:     true,
		})
		require.ErrorIs(t, mutErr, stqueue.ErrMutationOutcomeUnknown)
		require.ErrorIs(t, mutErr, engine.ErrMutationOutcomeUnknown)
		require.NotErrorIs(t, mutErr, stqueue.ErrNotFound)
	})
}

func TestQueueFanoutMergesAndScopeRouting(t *testing.T) {
	// Disable background QueueLeaderInterval auto-scavenge (set long interval) so our explicit
	// QueueScavenge test deterministically observes expired leases across shards!
	tc := newQueueTCPClusterWithOpts(t, 3, 3, 2, func(cfg *NodeConfig) {
		cfg.QueueLeaderInterval = 10 * time.Minute
	})
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 401)
	g1 := findQueueGroupForShard(t, tbl, shardIDs[1], 402)
	g2 := findQueueGroupForShard(t, tbl, shardIDs[2], 403)

	acctID := testBytes16(0xA0)
	envID := testBytes16(0xB0)
	appID := testBytes16(0xC0)

	mkPtr := func(l4 [16]byte, bucket uint64) stqueue.PointerKey {
		return stqueue.PointerKey{
			Scope:     stqueue.ScopePath{L1: acctID, L2: envID, L3: appID, L4: l4},
			BucketVer: 1,
			BucketID:  bucket,
			KeyHash:   bucket * 17,
		}
	}
	ptr0 := mkPtr(g0, 1)
	ptr1 := mkPtr(g1, 2)
	ptr2 := mkPtr(g2, 3)

	nowMS := tc.clk.NowMS()
	ownerID := testBytes16(0xD0)

	// Enqueue 2 items on shard 0, 3 items on shard 1, 4 items on shard 2 (total = 9).
	for i := range 2 {
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr0, ItemID: []byte(fmt.Sprintf("s0-%d", i)), GroupID: testBytes16(0x10),
			AtMS: nowMS - 100, Payload: []byte("p0"), KeySample: []byte(fmt.Sprintf("k0-%d", i)),
		})
		require.NoError(t, err)
	}
	for i := range 3 {
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr1, ItemID: []byte(fmt.Sprintf("s1-%d", i)), GroupID: testBytes16(0x20),
			AtMS: nowMS - 100, Payload: []byte("p1"), KeySample: []byte(fmt.Sprintf("k1-%d", i)),
		})
		require.NoError(t, err)
	}
	for i := range 4 {
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr2, ItemID: []byte(fmt.Sprintf("s2-%d", i)), GroupID: testBytes16(0x30),
			AtMS: nowMS - 100, Payload: []byte("p2"), KeySample: []byte(fmt.Sprintf("k2-%d", i)),
		})
		require.NoError(t, err)
	}

	// 1. QueueStats merges counts across all 3 shards and zeros per-shard LSNs & AdaptiveKHot.
	stats, err := c.QueueStats(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(9), stats.BacklogSize)
	require.Equal(t, int64(3), stats.ReadyPointerCount)
	require.Equal(t, int64(9), stats.HotItemCount)
	require.Equal(t, uint64(0), stats.CommittedLSN)
	require.Equal(t, uint64(0), stats.PersistedCommitLSN)
	require.Equal(t, uint64(0), stats.AppliedLSN)
	require.Equal(t, uint64(0), stats.CheckpointLSN)
	require.Equal(t, 0, stats.AdaptiveKHot)

	// 2. QueueGroupSketches routes to single shard owning g1.
	sk, found, err := c.QueueGroupSketches(ctx, g1)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, g1, sk.GroupScope)
	require.Equal(t, int64(3), sk.BacklogSize)
	require.Equal(t, uint64(3), sk.TotalObserved)

	// 3. QueueReadyPointers concatenates across all 3 shards.
	ready, err := c.QueueReadyPointers(ctx)
	require.NoError(t, err)
	require.Len(t, ready, 3)

	// 4. QueueScopeStats & QueueListPointers: L1 fan-out vs L4 single-shard.
	l1Stats, err := c.QueueScopeStats(ctx, stqueue.ScopePath{L1: acctID}, stqueue.ScopeLevelL1)
	require.NoError(t, err)
	require.Equal(t, int64(9), l1Stats.ReadyCount)
	require.Equal(t, int64(3), l1Stats.PointerCount)

	l4Stats, err := c.QueueScopeStats(ctx, stqueue.ScopePath{L1: acctID, L2: envID, L3: appID, L4: g2}, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Equal(t, int64(4), l4Stats.ReadyCount)
	require.Equal(t, int64(1), l4Stats.PointerCount)

	allPtrs, err := c.QueueListPointers(ctx, stqueue.ScopePath{}, 0)
	require.NoError(t, err)
	require.Len(t, allPtrs, 3)

	l1Ptrs, err := c.QueueListPointers(ctx, stqueue.ScopePath{L1: acctID}, stqueue.ScopeLevelL1)
	require.NoError(t, err)
	require.Len(t, l1Ptrs, 3)

	l4Ptrs, err := c.QueueListPointers(ctx, stqueue.ScopePath{L1: acctID, L2: envID, L3: appID, L4: g0}, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Len(t, l4Ptrs, 1)
	require.Equal(t, ptr0, l4Ptrs[0].Pointer)

	// 5. QueueSetScopePriority (L1 fan-out and L4 single-shard).
	require.NoError(t, c.QueueSetScopePriority(ctx, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelL1,
		ScopeID:  acctID,
		Priority: 175,
		Version:  1,
		Explicit: true,
	}))
	bi0, found, err := c.QueueInspectBucket(ctx, ptr0)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint16(175), bi0.Priority)

	require.NoError(t, c.QueueSetScopePriority(ctx, stqueue.SetScopePriorityReq{
		Level:    stqueue.ScopeLevelL4,
		ScopeID:  g2,
		Priority: 250,
		Version:  2,
		Explicit: true,
	}))
	bi2, found, err := c.QueueInspectBucket(ctx, ptr2)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint16(250), bi2.Priority)

	// 6. QueuePauseScope / QueueIsScopePaused / QueueUnpauseScope: L4 single-shard vs L1 fan-out.
	require.NoError(t, c.QueuePauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: g0,
	}))
	pL4, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL4, g0)
	require.NoError(t, err)
	require.True(t, pL4)
	pOtherL4, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL4, g1)
	require.NoError(t, err)
	require.False(t, pOtherL4)
	require.NoError(t, c.QueueUnpauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: g0,
	}))

	// L1 pause fans out to all 3 shards.
	require.NoError(t, c.QueuePauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: acctID,
	}))
	pL1, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL1, acctID)
	require.NoError(t, err)
	require.True(t, pL1)
	readyWhilePaused, err := c.QueueReadyPointers(ctx)
	require.NoError(t, err)
	require.Empty(t, readyWhilePaused, "all 3 shards must suppress ready pointers under L1 pause")

	require.NoError(t, c.QueueUnpauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: acctID,
	}))
	pL1After, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL1, acctID)
	require.NoError(t, err)
	require.False(t, pL1After)

	// 7. QueueScavenge & QueueClientDeathStats & QueueTelemetrySnapshot merge across shards!
	// Claim 1 short-TTL item on shard 0 and 1 on shard 2 with the same ClientID so both expire.
	c0, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer: ptr0, MaxItems: 1, LeaseTTLMS: 40, OwnerID: ownerID, ClientID: "flaky-worker",
	})
	require.NoError(t, err)
	require.Len(t, c0.Items, 1)
	c2, err := c.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer: ptr2, MaxItems: 1, LeaseTTLMS: 40, OwnerID: ownerID, ClientID: "flaky-worker",
	})
	require.NoError(t, err)
	require.Len(t, c2.Items, 1)

	time.Sleep(80 * time.Millisecond)

	scav, err := c.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 10})
	require.NoError(t, err)
	require.Equal(t, 2, scav.Requeued, "Scavenge must sum requeued leases across shards 0 and 2")
	require.Equal(t, 2, scav.ConfirmedRequeued)

	// Trigger a stale token reject on shard 0 too.
	err = c.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash: c0.Items[0].ItemIDHash,
		LeaseToken: c0.Items[0].LeaseToken,
		ClientID:   "flaky-worker",
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidLease)

	deaths, err := c.QueueClientDeathStats(ctx)
	require.NoError(t, err)
	var flakyEntry *stqueue.ClientDeathEntry
	for i := range deaths.Clients {
		if deaths.Clients[i].ClientID == "flaky-worker" {
			flakyEntry = &deaths.Clients[i]
			break
		}
	}
	require.NotNil(t, flakyEntry, "merged ClientDeathStats must contain flaky-worker")
	require.Equal(t, uint64(2), flakyEntry.ConfirmedDeaths, "deaths across shards 0 and 2 must be summed")
	require.Equal(t, uint64(1), flakyEntry.StaleTokenRejects)

	tele, err := c.QueueTelemetrySnapshot(ctx, tc.clk.NowMS(), stqueue.TopKOptions{TopN: 10})
	require.NoError(t, err)
	require.Equal(t, int64(9), tele.BacklogSize)
	require.Len(t, tele.TopBucketsByDepth, 3)
	require.NotEmpty(t, tele.TopAccounts)
	require.Equal(t, int64(9), tele.TopAccounts[0].Enqueues)
}

func TestQueueFanoutBulkTruncationPagination(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()

	g0 := findQueueGroupForShard(t, tbl, shardIDs[0], 501)
	ptr0 := makeQueuePointerForGroup(g0, 1, 77)
	gid := testBytes16(0x88)
	baseMS := tc.clk.NowMS() + 60_000

	// Enqueue 5 items with 4 KiB payloads at distinct timestamps so cursor pagination is exact.
	const numItems = 5
	payload := bytes.Repeat([]byte("P"), 4096)
	wantIDs := make([]string, numItems)
	for i := range numItems {
		id := fmt.Sprintf("page-item-%02d", i)
		wantIDs[i] = id
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr0,
			ItemID:  []byte(id),
			GroupID: gid,
			AtMS:    baseMS + int64(i)*1000,
			Payload: payload,
		})
		require.NoError(t, err)
	}

	// Lower bulk response ceiling to ~9 KiB so at most 2 items fit per PeekPointer RPC.
	queueBulkResponseMaxBytesOverride.Store(9 * 1024)
	t.Cleanup(func() { queueBulkResponseMaxBytesOverride.Store(0) })

	var (
		collected      []string
		hasAfterCursor bool
		afterAtMS      int64
		afterItemHash  stqueue.ItemKey
		pages          int
	)
	for {
		page, err := c.QueuePeekPointer(ctx, stqueue.PeekPointerReq{
			Pointer:         ptr0,
			MaxItems:        100,
			HasAfterCursor:  hasAfterCursor,
			AfterAtMS:       afterAtMS,
			AfterItemIDHash: afterItemHash,
		})
		require.NoError(t, err)
		require.NotEmpty(t, page.Items, "truncated page must always return >= 1 item for forward progress")
		pages++
		for _, it := range page.Items {
			collected = append(collected, string(it.ItemID))
		}
		if !page.Truncated {
			break
		}
		require.LessOrEqual(t, len(page.Items), 2)
		last := page.Items[len(page.Items)-1]
		hasAfterCursor = true
		afterAtMS = last.AtMS
		afterItemHash = last.ItemIDHash
	}
	require.GreaterOrEqual(t, pages, 3, "must paginate across multiple truncated pages")
	require.Equal(t, wantIDs, collected)

	// Verify forward progress even when 1 single item exceeds the ceiling (always return >= 1 item).
	queueBulkResponseMaxBytesOverride.Store(512)
	singlePage, err := c.QueuePeekPointer(ctx, stqueue.PeekPointerReq{
		Pointer:  ptr0,
		MaxItems: 10,
	})
	require.NoError(t, err)
	require.Len(t, singlePage.Items, 1)
	require.True(t, singlePage.Truncated)

	// Verify raw single-RPC ItemsByGroup truncates cleanly when response exceeds the ceiling,
	// while Client.QueueItemsByGroup transparently auto-paginates to return all 5 items.
	// 5 GroupJobSummary items = 23 + 5*151 = 778 bytes > 350 bytes ceiling -> 2 items per page.
	queueBulkResponseMaxBytesOverride.Store(350)
	sr0, ok := tbl.Shard(shardIDs[0])
	require.True(t, ok)
	rawGrpReq, err := EncodeQueueItemsByGroupReq(QueueItemsByGroupReq{
		Header: ClientHeader{ShardID: shardIDs[0], Epoch: sr0.Epoch, TableVersion: tbl.Version},
		Req:    stqueue.ItemsByGroupReq{GroupID: gid, GroupScope: g0},
	})
	require.NoError(t, err)
	_, rawGrpBytes, err := tc.clientTr.CallBulk(ctx, tc.addrs[sr0.Primary], MsgQueueItemsByGroup, rawGrpReq)
	require.NoError(t, err)
	rawGrpResp, err := DecodeQueueItemsByGroupResp(rawGrpBytes)
	require.NoError(t, err)
	require.True(t, rawGrpResp.Truncated)
	require.Len(t, rawGrpResp.Items, 2)

	allGroup, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID:    gid,
		GroupScope: g0,
	})
	require.NoError(t, err)
	require.False(t, allGroup.Truncated)
	require.Len(t, allGroup.Items, numItems)

	// Verify ListPointers and ReadyPointers auto-paginate across truncated pages.
	for i := range 3 {
		p := makeQueuePointerForGroup(g0, uint64(100+i), uint64(200+i))
		_, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: p,
			ItemID:  []byte(fmt.Sprintf("trunc-ptr-%d", i)),
			GroupID: testBytes16(0x89),
			AtMS:    tc.clk.NowMS() - 100,
			Payload: []byte("x"),
		})
		require.NoError(t, err)
	}
	// Header(7) + 1*160 = 167 <= 200 < Header(7) + 2*160 = 327 -> 1 pointer per wire page.
	queueBulkResponseMaxBytesOverride.Store(200)
	allPtrs, err := c.QueueListPointers(ctx, ptr0.Scope, stqueue.ScopeLevelL4)
	require.NoError(t, err)
	require.Len(t, allPtrs, 4)

	// Header(7) + 1*128 = 135 <= 200 < Header(7) + 2*128 = 263 -> 1 ready event per wire page.
	// Partition.ReadyPointers reports all non-parked non-empty pointers (ptr0 + 3 newly enqueued).
	allReady, err := c.QueueReadyPointers(ctx)
	require.NoError(t, err)
	require.Len(t, allReady, 4)
}

func TestQueueFanoutAutoPaginationComplete(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)
	tbl := tc.coord.Table()

	// Seed 12 distinct pointers across all 3 shards (4 per shard), all due
	// immediately and sharing one GroupID so ListPointers, ReadyPointers, and
	// ItemsByGroup (both fan-out and single-shard) all span multiple pages.
	sharedGID := testBytes16(0xB7)
	wantPtrs := make(map[stqueue.PointerKey]bool, 12)
	wantItemHashes := make(map[stqueue.ItemKey]bool, 12)
	var firstScope [16]byte
	var firstScopeHashes []stqueue.ItemKey

	for sIdx, sid := range shardIDs {
		scope := findQueueGroupForShard(t, tbl, sid, uint64(700+sIdx*31))
		if sIdx == 0 {
			firstScope = scope
		}
		for pIdx := range 4 {
			ptr := makeQueuePointerForGroup(scope, uint64(10+pIdx), uint64(500+sIdx*10+pIdx))
			res, err := c.QueueEnqueue(ctx, stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("autopage-s%d-p%d", sIdx, pIdx)),
				GroupID: sharedGID,
				AtMS:    tc.clk.NowMS() - 100,
				Payload: []byte("autopage-payload"),
			})
			require.NoError(t, err)
			wantPtrs[ptr] = true
			wantItemHashes[res.ItemIDHash] = true
			if sIdx == 0 {
				firstScopeHashes = append(firstScopeHashes, res.ItemIDHash)
			}
		}
	}

	// Count RPC calls per message ID across all node handlers to prove multi-page pagination occurred.
	var listRPCs, readyRPCs, groupRPCs atomic.Int32
	tc.handlerMu.Lock()
	for id, h := range tc.handlers {
		orig := h
		tc.handlers[id] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
			switch msgID {
			case MsgQueueListPointers:
				listRPCs.Add(1)
			case MsgQueueReadyPointers:
				readyRPCs.Add(1)
			case MsgQueueItemsByGroup:
				groupRPCs.Add(1)
			}
			return orig(hctx, msgID, payload)
		}
	}
	tc.handlerMu.Unlock()

	// Force tiny 512-byte bulk ceiling so every shard requires multiple pages.
	queueBulkResponseMaxBytesOverride.Store(512)
	t.Cleanup(func() { queueBulkResponseMaxBytesOverride.Store(0) })

	// 1. QueueListPointers (fan-out across all 3 shards) returns 100% of 12 pointers with zero drops or duplicates.
	ptrs, err := c.QueueListPointers(ctx, stqueue.ScopePath{}, 0)
	require.NoError(t, err)
	require.Len(t, ptrs, len(wantPtrs))
	gotPtrs := make(map[stqueue.PointerKey]bool, len(ptrs))
	for _, p := range ptrs {
		require.False(t, gotPtrs[p.Pointer], "duplicate pointer %v from QueueListPointers", p.Pointer)
		gotPtrs[p.Pointer] = true
	}
	require.Equal(t, wantPtrs, gotPtrs)
	require.Greater(t, int(listRPCs.Load()), len(shardIDs), "QueueListPointers must issue multiple pages per shard")

	// 2. QueueReadyPointers (fan-out across all 3 shards) returns 100% of 12 ready events.
	readyEvs, err := c.QueueReadyPointers(ctx)
	require.NoError(t, err)
	require.Len(t, readyEvs, len(wantPtrs))
	gotReady := make(map[stqueue.PointerKey]bool, len(readyEvs))
	for _, ev := range readyEvs {
		require.False(t, gotReady[ev.Pointer], "duplicate ready event %v from QueueReadyPointers", ev.Pointer)
		gotReady[ev.Pointer] = true
	}
	require.Equal(t, wantPtrs, gotReady)
	require.Greater(t, int(readyRPCs.Load()), len(shardIDs), "QueueReadyPointers must issue multiple pages per shard")

	// 3. QueueItemsByGroup (fan-out across all 3 shards) returns 100% of 12 items with !Truncated.
	allGrp, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{GroupID: sharedGID})
	require.NoError(t, err)
	require.False(t, allGrp.Truncated)
	require.Len(t, allGrp.Items, len(wantItemHashes))
	gotItems := make(map[stqueue.ItemKey]bool, len(allGrp.Items))
	for _, it := range allGrp.Items {
		require.False(t, gotItems[it.ItemIDHash], "duplicate item %x from QueueItemsByGroup", it.ItemIDHash)
		gotItems[it.ItemIDHash] = true
	}
	require.Equal(t, wantItemHashes, gotItems)
	require.Greater(t, int(groupRPCs.Load()), len(shardIDs), "QueueItemsByGroup must issue multiple pages per shard")

	// 4. QueueItemsByGroup (single-shard L4 hint) also paginates cleanly with tiny 300-byte ceiling.
	queueBulkResponseMaxBytesOverride.Store(300)
	singleGrp, err := c.QueueItemsByGroup(ctx, stqueue.ItemsByGroupReq{
		GroupID:    sharedGID,
		GroupScope: firstScope,
	})
	require.NoError(t, err)
	require.False(t, singleGrp.Truncated)
	require.Len(t, singleGrp.Items, len(firstScopeHashes))

	// 5. QueueWakeGroup rejects zero Pointer == nil && GroupScope == zero with ErrInvalidArg.
	require.ErrorIs(t, c.QueueWakeGroup(ctx, stqueue.WakeGroupReq{}), stqueue.ErrInvalidArg)

	// 6. scatterGatherQueue immediate-hit short-circuiting: QueueGetItem
	// without a hint succeeds immediately when the item lives on healthy shard A
	// even while shard B is blackholed/failing over!
	targetItemHash := firstScopeHashes[0]
	unavailableSID := shardIDs[1]
	srUnavail, ok := tbl.Shard(unavailableSID)
	require.True(t, ok)

	unblockStalled := make(chan struct{})
	t.Cleanup(func() { close(unblockStalled) })
	var shardBCanceled atomic.Bool

	tc.handlerMu.Lock()
	origUnavailHandler := tc.handlers[srUnavail.Primary]
	tc.handlers[srUnavail.Primary] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgQueueGetItem {
			req, decErr := DecodeQueueGetItemReq(payload)
			if decErr == nil && req.Header.ShardID == unavailableSID {
				select {
				case <-hctx.Done():
					shardBCanceled.Store(true)
					return 0, nil, hctx.Err()
				case <-unblockStalled:
					return 0, nil, ErrPeerUnavailable
				}
			}
		}
		return origUnavailHandler(hctx, msgID, payload)
	}
	tc.handlerMu.Unlock()

	getStart := time.Now()
	gotItem, getErr := c.QueueGetItem(ctx, stqueue.GetItemReq{ItemIDHash: targetItemHash})
	getElapsed := time.Since(getStart)
	require.NoError(t, getErr, "scatter-gather QueueGetItem must succeed immediately on healthy shard A while shard B is unavailable")
	require.Equal(t, targetItemHash, gotItem.ItemIDHash)
	require.Less(t, getElapsed, 2*time.Second, "scatter-gather hit must short-circuit without waiting for stalled shard B (elapsed=%v)", getElapsed)
}

func TestQueueFanoutPartialFailureConvergence(t *testing.T) {
	tc := newQueueTCPCluster(t, 3, 3, 2)
	ctx := context.Background()
	c := tc.client

	shardIDs := c.QueueShardIDs()
	require.Len(t, shardIDs, 3)

	// Identify the primary node for shardIDs[2] and inject a temporary failure
	// ONLY for MsgQueuePauseScope on shardIDs[2].
	sr2, ok := tc.coord.Table().Shard(shardIDs[2])
	require.True(t, ok)
	targetNode := sr2.Primary
	require.NotEmpty(t, targetNode)

	var failShard2 atomic.Bool
	failShard2.Store(true)

	tc.handlerMu.Lock()
	origHandler := tc.handlers[targetNode]
	tc.handlers[targetNode] = func(hctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		if msgID == MsgQueuePauseScope && failShard2.Load() {
			req, decErr := DecodeQueuePauseScopeReq(payload)
			if decErr == nil && req.Header.ShardID == shardIDs[2] {
				b, encErr := EncodeQueuePauseScopeResp(QueuePauseScopeResp{
					Err: EncodeWireError(errors.New("injected temporary shard 2 failure")),
				})
				return msgID, b, encErr
			}
		}
		return origHandler(hctx, msgID, payload)
	}
	tc.handlerMu.Unlock()

	acctID := testBytes16(0xE1)

	// 1. First L1 PauseScope fan-out fails partially (shards 0 & 1 succeed, shard 2 fails).
	err := c.QueuePauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: acctID,
	})
	require.Error(t, err, "partial fan-out failure must surface error to caller")

	// Verify healthy shards converged immediately while shard 2 is not yet paused.
	shardPaused := func(sid uint32) bool {
		sr, exists := tc.coord.Table().Shard(sid)
		require.True(t, exists)
		qg := tc.nodes[sr.Primary].QueueGroup(sid)
		require.NotNil(t, qg)
		pids := qg.PrimaryPartitionIDs()
		require.NotEmpty(t, pids)
		ep, okEp := qg.PartitionEpoch(pids[0])
		require.True(t, okEp)
		paused, pErr := qg.IsScopePaused(ctx, pids[0], ep, stqueue.ScopeLevelL1, acctID)
		require.NoError(t, pErr)
		return paused
	}
	require.True(t, shardPaused(shardIDs[0]), "healthy shard 0 should have applied pause")
	require.True(t, shardPaused(shardIDs[1]), "healthy shard 1 should have applied pause")
	require.False(t, shardPaused(shardIDs[2]), "failed shard 2 should not be paused yet")

	// QueueIsScopePaused returns true if ANY shard is paused.
	anyPaused, err := c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL1, acctID)
	require.NoError(t, err)
	require.True(t, anyPaused)

	// 2. Recover shard 2 and retry idempotent fan-out -> all 3 shards converge cleanly!
	failShard2.Store(false)
	require.NoError(t, c.QueuePauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: acctID,
	}))
	for _, sid := range shardIDs {
		require.True(t, shardPaused(sid), "shard %d must converge to paused after retry", sid)
	}

	// 3. UnpauseScope fan-out converges all 3 shards back to unpaused.
	require.NoError(t, c.QueueUnpauseScope(ctx, stqueue.PauseScopeReq{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: acctID,
	}))
	for _, sid := range shardIDs {
		require.False(t, shardPaused(sid), "shard %d must converge to unpaused", sid)
	}
	anyPaused, err = c.QueueIsScopePaused(ctx, stqueue.ScopeLevelL1, acctID)
	require.NoError(t, err)
	require.False(t, anyPaused)
}

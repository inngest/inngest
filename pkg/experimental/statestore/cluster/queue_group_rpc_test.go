package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	queueengine "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine"
	queuev2 "github.com/inngest/inngest/pkg/experimental/statestore/queue/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func makeScopedTestPtr(l1, l2, l3, l4 byte, key uint64) stqueue.PointerKey {
	var p stqueue.PointerKey
	p.Scope.L1[0] = l1
	p.Scope.L2[0] = l2
	p.Scope.L3[0] = l3
	p.Scope.L4[0] = l4
	p.BucketVer = 1
	p.BucketID = key
	p.KeyHash = key
	return p
}

func makeTestKey16(b byte) [16]byte {
	var out [16]byte
	out[0] = b
	out[15] = 0x55
	return out
}

// TestQueueGroupRPCFullSurfaceRF3 exercises the full QueueGroup mutating and
// linearizable read/inspection/stats RPC surface on a 3-node RF3 cluster (both
// mem and pebble), verifies zero follower cold hydration (both internal counters
// and independent spyColdLogFS Preads), checks staging/frozen/stale-epoch
// fencing, and verifies full state parity after failover promotion.
func TestQueueGroupRPCFullSurfaceRF3(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))

			rf3 := newTestRF3QueueGroup(t, 200, clk, testQGroupOpts{
				usePebble:        usePebble,
				directColdLeadMS: 60_000,
				hotHeadMaxItems:  4,
			}, 2000)

			const (
				part1       partition.PartitionID    = 1
				partStaging partition.PartitionID    = 2
				partFrozen  partition.PartitionID    = 3
				ep1         partition.OwnershipEpoch = 1
				ep2         partition.OwnershipEpoch = 2
			)

			pri := rf3.primaryNode().group
			require.NoError(t, pri.InitPartition(ctx, part1, ep1))
			require.NoError(t, pri.InitPartition(ctx, partFrozen, ep1))

			// Mount partStaging as staging (unactivated) via SyncPartitionsFromTable.
			stagingTbl := makeQueueGroupTestTable(200, rf3.primaryNode().nodeID,
				[]string{rf3.nodes[0].nodeID, rf3.nodes[1].nodeID, rf3.nodes[2].nodeID},
				map[partition.PartitionID]partition.OwnershipEpoch{
					part1:       ep1,
					partStaging: ep1,
					partFrozen:  ep1,
				}, true)
			rowStaging := stagingTbl.Partitions[partStaging]
			rowStaging.OwnerActivated = false
			stagingTbl.Partitions[partStaging] = rowStaging
			rf3.syncTable(stagingTbl)

			rf3.markCPActivated(part1, ep1)
			rf3.markCPActivated(partFrozen, ep1)
			rf3.flushAll(ctx)

			// Freeze partFrozen so frozen fencing is active on all replicas.
			_, err := pri.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   partFrozen,
				ExpectedEpoch: ep1,
			})
			require.NoError(t, err)
			rf3.flushAll(ctx)

			// Verify PrimaryPartitionIDs and PrimaryPartitionIDForGroup only report active part1.
			require.Equal(t, []partition.PartitionID{part1}, pri.PrimaryPartitionIDs())
			gotPID, gotEp, ok := pri.PrimaryPartitionIDForGroup()
			require.True(t, ok)
			require.Equal(t, part1, gotPID)
			require.Equal(t, ep1, gotEp)

			// Verify followers report no primary partitions.
			for _, f := range rf3.followerNodes() {
				require.Empty(t, f.group.PrimaryPartitionIDs())
				_, _, fok := f.group.PrimaryPartitionIDForGroup()
				require.False(t, fok)
			}

			// Verify staging, frozen, and stale-epoch rejections across all new RPCs.
			dummyPtr := makeScopedTestPtr(9, 9, 9, 9, 9)
			dummyKey := stqueue.HashItemID([]byte("dummy"))
			dummyRun := makeTestGroup(9)

			checkFencedRPCs := func(pid partition.PartitionID, ep partition.OwnershipEpoch, wantErr error) {
				t.Helper()
				_, err := pri.ConfirmLeaseBatch(ctx, pid, ep, stqueue.ConfirmLeaseBatchReq{})
				require.ErrorIs(t, err, wantErr)
				_, err = pri.AckLeaseBatch(ctx, pid, ep, stqueue.AckLeaseBatchReq{})
				require.ErrorIs(t, err, wantErr)
				require.ErrorIs(t, pri.UnclaimAndPark(ctx, pid, ep, stqueue.UnclaimAndParkReq{Pointer: dummyPtr, ParkTTLMS: 1000}), wantErr)
				require.ErrorIs(t, pri.CancelPointer(ctx, pid, ep, dummyPtr), wantErr)
				require.ErrorIs(t, pri.MutateItemByID(ctx, pid, ep, stqueue.MutateItemByIDReq{ItemIDHash: dummyKey, Delete: true}), wantErr)
				_, _, err = pri.ReleaseSingleton(ctx, pid, ep, stqueue.ReleaseSingletonReq{ScopeL4: dummyPtr.Scope.L4, KeyHash: makeTestKey16(1)})
				require.ErrorIs(t, err, wantErr)

				_, err = pri.Stats(ctx, pid, ep)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.IsScopePaused(ctx, pid, ep, stqueue.ScopeLevelL4, dummyPtr.Scope.L4)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.GetItem(ctx, pid, ep, dummyKey)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.PeekPointer(ctx, pid, ep, stqueue.PeekPointerReq{Pointer: dummyPtr, MaxItems: 4})
				require.ErrorIs(t, err, wantErr)
				_, err = pri.ScopeStats(ctx, pid, ep, dummyPtr.Scope, stqueue.ScopeLevelL4)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.ListPointers(ctx, pid, ep, dummyPtr.Scope, stqueue.ScopeLevelL4)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.ReadyPointers(ctx, pid, ep)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.ItemsByGroup(ctx, pid, ep, dummyRun)
				require.ErrorIs(t, err, wantErr)
				_, _, err = pri.InspectBucket(ctx, pid, ep, dummyPtr)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.InspectItem(ctx, pid, ep, dummyKey)
				require.ErrorIs(t, err, wantErr)
				_, _, err = pri.GroupSketches(ctx, pid, ep, dummyPtr.Scope.L4)
				require.ErrorIs(t, err, wantErr)
				_, err = pri.TelemetrySnapshot(ctx, pid, ep, clk.NowMS(), stqueue.TopKOptions{TopN: 10})
				require.ErrorIs(t, err, wantErr)
				_, err = pri.ClientDeathStats(ctx, pid, ep)
				require.ErrorIs(t, err, wantErr)
				_, _, err = pri.GetSingletonRunID(ctx, pid, ep, dummyPtr.Scope.L4, makeTestKey16(1))
				require.ErrorIs(t, err, wantErr)
				_, err = pri.InspectRun(ctx, pid, ep, dummyPtr.Scope.L4, dummyRun)
				require.ErrorIs(t, err, wantErr)
			}

			checkFencedRPCs(partStaging, ep1, ErrPartFutureEpoch)
			checkFencedRPCs(partFrozen, ep1, ErrPartFrozen)
			checkFencedRPCs(part1, ep2, ErrPartFutureEpoch)

			// -----------------------------------------------------------------
			// 1. Mixed hot + direct-to-cold enqueues, GetItem, PeekPointer (0 Arena for cold)
			// -----------------------------------------------------------------
			ptrMixed := makeScopedTestPtr(1, 1, 1, 1, 10)
			ptrParkTarget := makeScopedTestPtr(1, 1, 1, 2, 20)
			ptrCancel := makeScopedTestPtr(1, 1, 1, 3, 30)
			ptrBatch := makeScopedTestPtr(1, 1, 1, 4, 40)
			runMixed := makeTestGroup(11)
			nowMS := clk.NowMS()
			farFutureMS := nowMS + 5*60_000

			hotPayload := []byte("mixed-hot-payload")
			coldPayload1 := bytes.Repeat([]byte("COLD-MIX-1-"), 48)
			coldPayload2 := bytes.Repeat([]byte("COLD-MIX-2-"), 48)

			hResp, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:    ptrMixed,
				ItemID:     []byte("mix-hot-1"),
				GroupID:    runMixed,
				AtMS:       nowMS,
				Payload:    hotPayload,
				RawKeyHash: 1001,
				KeySample:  []byte("customer:alpha"),
			})
			require.NoError(t, err)

			cResp1, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:    ptrMixed,
				ItemID:     []byte("mix-cold-1"),
				GroupID:    runMixed,
				AtMS:       farFutureMS,
				Payload:    coldPayload1,
				RawKeyHash: 1002,
				KeySample:  []byte("customer:beta"),
			})
			require.NoError(t, err)
			require.True(t, cResp1.DirectCold)

			cResp2, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:    ptrMixed,
				ItemID:     []byte("mix-cold-2"),
				GroupID:    runMixed,
				AtMS:       farFutureMS + 50,
				Payload:    coldPayload2,
				RawKeyHash: 1001,
				KeySample:  []byte("customer:alpha"),
			})
			require.NoError(t, err)
			require.True(t, cResp2.DirectCold)

			// GetItem on hot and cold with zero hot Arena allocation for cold.
			gotHot, err := pri.GetItem(ctx, part1, ep1, hResp.ItemKey)
			require.NoError(t, err)
			require.Equal(t, stqueue.ItemLocHot, gotHot.Location)
			require.Equal(t, hotPayload, gotHot.Payload)

			arenaBeforeColdRead := pri.Partition(part1).Arena().Stats().AllocatedBytes
			gotCold, err := pri.GetItem(ctx, part1, ep1, cResp1.ItemKey)
			require.NoError(t, err)
			require.Equal(t, stqueue.ItemLocCold, gotCold.Location)
			require.Equal(t, coldPayload1, gotCold.Payload)
			require.Equal(t, arenaBeforeColdRead, pri.Partition(part1).Arena().Stats().AllocatedBytes,
				"GetItem on cold item must allocate 0 hot Arena bytes")

			_, err = pri.GetItem(ctx, part1, ep1, stqueue.HashItemID([]byte("missing-item")))
			require.ErrorIs(t, err, stqueue.ErrNotFound)

			// PeekPointer across hot + cold with cursor pagination and 0 hot Arena growth.
			page1, err := pri.PeekPointer(ctx, part1, ep1, stqueue.PeekPointerReq{
				Pointer:  ptrMixed,
				MaxItems: 2,
			})
			require.NoError(t, err)
			require.Len(t, page1, 2)
			require.Equal(t, []byte("mix-hot-1"), page1[0].ItemID)
			require.Equal(t, stqueue.ItemLocHot, page1[0].Location)
			require.Equal(t, []byte("mix-cold-1"), page1[1].ItemID)
			require.Equal(t, stqueue.ItemLocCold, page1[1].Location)
			require.Equal(t, coldPayload1, page1[1].Payload)

			page2, err := pri.PeekPointer(ctx, part1, ep1, stqueue.PeekPointerReq{
				Pointer:         ptrMixed,
				MaxItems:        2,
				HasAfterCursor:  true,
				AfterAtMS:       page1[1].AtMS,
				AfterItemIDHash: page1[1].ItemIDHash,
			})
			require.NoError(t, err)
			require.Len(t, page2, 1)
			require.Equal(t, []byte("mix-cold-2"), page2[0].ItemID)
			require.Equal(t, coldPayload2, page2[0].Payload)
			require.Equal(t, arenaBeforeColdRead, pri.Partition(part1).Arena().Stats().AllocatedBytes,
				"PeekPointer on mixed hot+cold must allocate 0 hot Arena bytes")

			// -----------------------------------------------------------------
			// 2. ConfirmLeaseBatch (+ optional Park) and AckLeaseBatch (+ IdempotencyTTL)
			// -----------------------------------------------------------------
			_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrParkTarget, "park-target-1", nowMS, []byte("park-me")))
			require.NoError(t, err)

			b1, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrBatch, "batch-1", nowMS, []byte("b1")))
			require.NoError(t, err)
			b2, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrBatch, "batch-2", nowMS+1, []byte("b2")))
			require.NoError(t, err)
			b3, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrBatch, "batch-3", nowMS+2, []byte("b3")))
			require.NoError(t, err)

			provClaim, err := pri.ClaimBatch(ctx, part1, ep1, queuev2.ClaimBatchReq{
				Pointer:     ptrBatch,
				MaxItems:    2,
				LookaheadMS: 100,
				Provisional: true,
				ClientID:    "worker-batch",
			})
			require.NoError(t, err)
			require.Len(t, provClaim.Items, 2)

			confResp, err := pri.ConfirmLeaseBatch(ctx, part1, ep1, stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{
					{
						ItemIDHash: provClaim.Items[0].ItemKey,
						LeaseToken: provClaim.Items[0].Token.Token,
						LeaseTTLMS: 15_000,
						ClientID:   "worker-batch",
					},
					{
						ItemIDHash: provClaim.Items[1].ItemKey,
						LeaseToken: provClaim.Items[1].Token.Token,
						LeaseTTLMS: 15_000,
						ClientID:   "worker-batch",
					},
				},
				Park: &stqueue.ConfirmLeasePark{
					Pointer: ptrParkTarget,
					TTLMS:   30_000,
				},
			})
			require.NoError(t, err)
			require.Len(t, confResp.Results, 2)
			for _, res := range confResp.Results {
				require.NoError(t, res.Err)
				require.Greater(t, res.LeaseExpiresAtMS, nowMS)
			}

			// Verify ptrParkTarget was parked atomically by ConfirmLeaseBatch.
			parkBuck, foundBuck, err := pri.InspectBucket(ctx, part1, ep1, ptrParkTarget)
			require.NoError(t, err)
			require.True(t, foundBuck)
			require.True(t, parkBuck.Parked)

			// Trigger one stale-token reject so ClientDeathStats has observable zombie metrics.
			staleAckResp, err := pri.AckLeaseBatch(ctx, part1, ep1, stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{
					{
						ItemIDHash: provClaim.Items[0].ItemKey,
						LeaseToken: provClaim.Items[0].Token.Token + 9999,
						ClientID:   "zombie-worker",
					},
				},
			})
			require.NoError(t, err)
			require.Len(t, staleAckResp.Results, 1)
			require.ErrorIs(t, staleAckResp.Results[0].Err, stqueue.ErrInvalidLease)

			// Ack both confirmed leases in one batch, setting IdempotencyTTLMS on batch-1.
			ackResp, err := pri.AckLeaseBatch(ctx, part1, ep1, stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{
					{
						ItemIDHash:       provClaim.Items[0].ItemKey,
						LeaseToken:       provClaim.Items[0].Token.Token,
						ClientID:         "worker-batch",
						IdempotencyTTLMS: 60_000,
					},
					{
						ItemIDHash: provClaim.Items[1].ItemKey,
						LeaseToken: provClaim.Items[1].Token.Token,
						ClientID:   "worker-batch",
					},
				},
			})
			require.NoError(t, err)
			require.Len(t, ackResp.Results, 2)
			require.NoError(t, ackResp.Results[0].Err)
			require.NoError(t, ackResp.Results[1].Err)

			_, err = pri.GetItem(ctx, part1, ep1, b1.ItemKey)
			require.ErrorIs(t, err, stqueue.ErrNotFound)
			_, err = pri.GetItem(ctx, part1, ep1, b2.ItemKey)
			require.ErrorIs(t, err, stqueue.ErrNotFound)

			// Post-ack idempotency ring rejects duplicate re-enqueue of batch-1.
			_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrBatch, "batch-1", nowMS, []byte("dup")))
			require.ErrorIs(t, err, stqueue.ErrIdempotentDuplicate)

			// -----------------------------------------------------------------
			// 3. UnclaimAndPark (volatile provisional + confirmed with RequeueAtMS)
			// -----------------------------------------------------------------
			prov3, err := pri.ClaimBatch(ctx, part1, ep1, queuev2.ClaimBatchReq{
				Pointer:     ptrBatch,
				MaxItems:    1,
				LookaheadMS: 100,
				Provisional: true,
				ClientID:    "worker-unclaim",
			})
			require.NoError(t, err)
			require.Len(t, prov3.Items, 1)
			require.Equal(t, b3.ItemKey, prov3.Items[0].ItemKey)

			require.NoError(t, pri.UnclaimAndPark(ctx, part1, ep1, stqueue.UnclaimAndParkReq{
				Pointer: ptrBatch,
				Items: []stqueue.AckLeaseReq{
					{
						ItemIDHash: prov3.Items[0].ItemKey,
						LeaseToken: prov3.Items[0].Token.Token,
						ClientID:   "worker-unclaim",
					},
				},
				ParkTTLMS: 10_000,
				ClientID:  "worker-unclaim",
			}))

			b3Buck, okBuck, err := pri.InspectBucket(ctx, part1, ep1, ptrBatch)
			require.NoError(t, err)
			require.True(t, okBuck)
			require.True(t, b3Buck.Parked)

			require.NoError(t, pri.WakeGroup(ctx, part1, ep1, stqueue.WakeGroupReq{Pointer: &ptrBatch}))

			conf3, err := pri.ClaimBatch(ctx, part1, ep1, queuev2.ClaimBatchReq{
				Pointer:     ptrBatch,
				MaxItems:    1,
				LookaheadMS: 100,
				Provisional: false,
				ClientID:    "worker-unclaim-confirmed",
			})
			require.NoError(t, err)
			require.Len(t, conf3.Items, 1)

			requeueAt := nowMS + 5_000
			require.NoError(t, pri.UnclaimAndPark(ctx, part1, ep1, stqueue.UnclaimAndParkReq{
				Pointer: ptrBatch,
				Items: []stqueue.AckLeaseReq{
					{
						ItemIDHash: conf3.Items[0].ItemKey,
						LeaseToken: conf3.Items[0].Token.Token,
						ClientID:   "worker-unclaim-confirmed",
					},
				},
				RequeueAtMS: requeueAt,
				ClientID:    "worker-unclaim-confirmed",
			}))
			gotB3, err := pri.GetItem(ctx, part1, ep1, b3.ItemKey)
			require.NoError(t, err)
			require.Equal(t, requeueAt, gotB3.AtMS)
			require.False(t, gotB3.InProgress)

			// -----------------------------------------------------------------
			// 4. MutateItemByID (reschedule + reset attempt on hot & cold, UnleasedOnly, Delete)
			// -----------------------------------------------------------------
			mutHot, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer: ptrMixed,
				ItemID:  []byte("mut-hot"),
				GroupID: runMixed,
				AtMS:    nowMS + 10,
				Attempt: 3,
				Payload: []byte("mut-hot-payload"),
			})
			require.NoError(t, err)

			newHotAt := nowMS + 500
			require.NoError(t, pri.MutateItemByID(ctx, part1, ep1, stqueue.MutateItemByIDReq{
				ItemIDHash:   mutHot.ItemKey,
				Pointer:      &ptrMixed,
				HasAtMS:      true,
				NewAtMS:      newHotAt,
				ResetAttempt: true,
			}))
			gotMutHot, err := pri.GetItem(ctx, part1, ep1, mutHot.ItemKey)
			require.NoError(t, err)
			require.Equal(t, newHotAt, gotMutHot.AtMS)
			require.Equal(t, uint32(0), gotMutHot.Attempt)

			// Mutate cold item (reschedule within cold tier) then delete another cold item.
			newColdAt := farFutureMS + 5_000
			require.NoError(t, pri.MutateItemByID(ctx, part1, ep1, stqueue.MutateItemByIDReq{
				ItemIDHash:   cResp1.ItemKey,
				Pointer:      &ptrMixed,
				HasAtMS:      true,
				NewAtMS:      newColdAt,
				ResetAttempt: true,
			}))
			gotMutCold, err := pri.GetItem(ctx, part1, ep1, cResp1.ItemKey)
			require.NoError(t, err)
			require.Equal(t, newColdAt, gotMutCold.AtMS)
			require.Equal(t, coldPayload1, gotMutCold.Payload)

			require.NoError(t, pri.MutateItemByID(ctx, part1, ep1, stqueue.MutateItemByIDReq{
				ItemIDHash:       cResp2.ItemKey,
				Pointer:          &ptrMixed,
				Delete:           true,
				IdempotencyTTLMS: 60_000,
			}))
			_, err = pri.GetItem(ctx, part1, ep1, cResp2.ItemKey)
			require.ErrorIs(t, err, stqueue.ErrNotFound)

			// UnleasedOnly rejects an actively leased item.
			leasedClaim, err := pri.ClaimBatch(ctx, part1, ep1, queuev2.ClaimBatchReq{
				Pointer:     ptrMixed,
				MaxItems:    1,
				LookaheadMS: 100,
				Provisional: false,
				ClientID:    "worker-leased",
			})
			require.NoError(t, err)
			require.Len(t, leasedClaim.Items, 1)
			require.ErrorIs(t, pri.MutateItemByID(ctx, part1, ep1, stqueue.MutateItemByIDReq{
				ItemIDHash:   leasedClaim.Items[0].ItemKey,
				Pointer:      &ptrMixed,
				Delete:       true,
				UnleasedOnly: true,
			}), stqueue.ErrItemLeased)

			// -----------------------------------------------------------------
			// 5. CancelPointer (hot + cold cleared atomically)
			// -----------------------------------------------------------------
			_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrCancel, "cancel-hot", nowMS, []byte("ch")))
			require.NoError(t, err)
			_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrCancel, "cancel-cold", farFutureMS, bytes.Repeat([]byte("CC"), 64)))
			require.NoError(t, err)

			require.NoError(t, pri.CancelPointer(ctx, part1, ep1, ptrCancel))
			peekCanceled, err := pri.PeekPointer(ctx, part1, ep1, stqueue.PeekPointerReq{Pointer: ptrCancel, MaxItems: 10})
			require.NoError(t, err)
			require.Empty(t, peekCanceled)

			// -----------------------------------------------------------------
			// 6. Singleton (HasSingletonKey / GetSingletonRunID / ReleaseSingleton)
			// -----------------------------------------------------------------
			ptrSingle := makeScopedTestPtr(2, 1, 1, 5, 50)
			singKey := makeTestKey16(77)
			runA := makeTestGroup(0xA1)
			runB := makeTestGroup(0xB2)

			_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:          ptrSingle,
				ItemID:           []byte("single-a-1"),
				GroupID:          runA,
				AtMS:             nowMS,
				Payload:          []byte("sa1"),
				HasSingletonKey:  true,
				SingletonKeyHash: singKey,
			})
			require.NoError(t, err)

			owner, held, err := pri.GetSingletonRunID(ctx, part1, ep1, ptrSingle.Scope.L4, singKey)
			require.NoError(t, err)
			require.True(t, held)
			require.Equal(t, runA, owner)

			// Competing runB is rejected with ErrSingletonExists.
			_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:          ptrSingle,
				ItemID:           []byte("single-b-1"),
				GroupID:          runB,
				AtMS:             nowMS,
				Payload:          []byte("sb1"),
				HasSingletonKey:  true,
				SingletonKeyHash: singKey,
			})
			require.ErrorIs(t, err, stqueue.ErrSingletonExists)

			// Wrong ExpectedGroupID CAS does not release lock.
			_, released, err := pri.ReleaseSingleton(ctx, part1, ep1, stqueue.ReleaseSingletonReq{
				ScopeL4:         ptrSingle.Scope.L4,
				KeyHash:         singKey,
				ExpectedGroupID: runB,
			})
			require.NoError(t, err)
			require.False(t, released)

			// Matching ExpectedGroupID releases lock; runB can now acquire.
			prevOwner, released, err := pri.ReleaseSingleton(ctx, part1, ep1, stqueue.ReleaseSingletonReq{
				ScopeL4:         ptrSingle.Scope.L4,
				KeyHash:         singKey,
				ExpectedGroupID: runA,
			})
			require.NoError(t, err)
			require.True(t, released)
			require.Equal(t, runA, prevOwner)

			_, held, err = pri.GetSingletonRunID(ctx, part1, ep1, ptrSingle.Scope.L4, singKey)
			require.NoError(t, err)
			require.False(t, held)

			_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:          ptrSingle,
				ItemID:           []byte("single-b-2"),
				GroupID:          runB,
				AtMS:             nowMS,
				Payload:          []byte("sb2"),
				HasSingletonKey:  true,
				SingletonKeyHash: singKey,
			})
			require.NoError(t, err)

			// -----------------------------------------------------------------
			// 7. FinalizeOnEmpty (InspectRun + Finalize job F emission)
			// -----------------------------------------------------------------
			ptrFOE := makeScopedTestPtr(3, 1, 1, 6, 60)
			runFOE := makeTestGroup(0xF1)

			_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
				Pointer:         ptrFOE,
				ItemID:          []byte("foe-start-1"),
				GroupID:         runFOE,
				AtMS:            nowMS,
				Payload:         []byte("foe-start"),
				FinalizeOnEmpty: true,
			})
			require.NoError(t, err)

			foeClaim, err := pri.ClaimBatch(ctx, part1, ep1, queuev2.ClaimBatchReq{
				Pointer:     ptrFOE,
				MaxItems:    1,
				LookaheadMS: 100,
				Provisional: true,
				ClientID:    "worker-foe",
			})
			require.NoError(t, err)
			require.Len(t, foeClaim.Items, 1)

			foeConf, err := pri.ConfirmLeaseBatch(ctx, part1, ep1, stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{
					{
						ItemIDHash: foeClaim.Items[0].ItemKey,
						LeaseToken: foeClaim.Items[0].Token.Token,
						LeaseTTLMS: 15_000,
						ClientID:   "worker-foe",
					},
				},
			})
			require.NoError(t, err)
			require.NoError(t, foeConf.Results[0].Err)

			runInfo, err := pri.InspectRun(ctx, part1, ep1, ptrFOE.Scope.L4, runFOE)
			require.NoError(t, err)
			require.True(t, runInfo.Tracked)
			require.Equal(t, uint32(1), runInfo.NormalJobs)
			require.False(t, runInfo.Finalizing)

			// Ack start job -> normal jobs reach 0 -> finalize job F is emitted atomically.
			foeAck, err := pri.AckLeaseBatch(ctx, part1, ep1, stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{
					{
						ItemIDHash: foeClaim.Items[0].ItemKey,
						LeaseToken: foeClaim.Items[0].Token.Token,
						ClientID:   "worker-foe",
					},
				},
			})
			require.NoError(t, err)
			require.NoError(t, foeAck.Results[0].Err)

			runInfo, err = pri.InspectRun(ctx, part1, ep1, ptrFOE.Scope.L4, runFOE)
			require.NoError(t, err)
			require.True(t, runInfo.Tracked)
			require.Equal(t, uint32(0), runInfo.NormalJobs)
			require.True(t, runInfo.Finalizing)

			finPtr := stqueue.FinalizePointer(ptrFOE.Scope)
			finPeek, err := pri.PeekPointer(ctx, part1, ep1, stqueue.PeekPointerReq{Pointer: finPtr, MaxItems: 4})
			require.NoError(t, err)
			require.Len(t, finPeek, 1)
			require.Equal(t, stqueue.FinalizeItemKey(runFOE), finPeek[0].ItemIDHash)

			// -----------------------------------------------------------------
			// 8. Inspection, Stats, PauseScope/IsScopePaused, Sketches, Telemetry, ClientDeathStats
			// -----------------------------------------------------------------
			paused, err := pri.IsScopePaused(ctx, part1, ep1, stqueue.ScopeLevelL4, ptrMixed.Scope.L4)
			require.NoError(t, err)
			require.False(t, paused)

			require.NoError(t, pri.PauseScope(ctx, part1, ep1, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL4,
				ScopeID: ptrMixed.Scope.L4,
				Version: 1,
			}))
			paused, err = pri.IsScopePaused(ctx, part1, ep1, stqueue.ScopeLevelL4, ptrMixed.Scope.L4)
			require.NoError(t, err)
			require.True(t, paused)

			require.NoError(t, pri.UnpauseScope(ctx, part1, ep1, stqueue.PauseScopeReq{
				Level:   stqueue.ScopeLevelL4,
				ScopeID: ptrMixed.Scope.L4,
				Version: 2,
			}))
			paused, err = pri.IsScopePaused(ctx, part1, ep1, stqueue.ScopeLevelL4, ptrMixed.Scope.L4)
			require.NoError(t, err)
			require.False(t, paused)

			partStats, err := pri.Stats(ctx, part1, ep1)
			require.NoError(t, err)
			require.Greater(t, partStats.BacklogSize, int64(0))
			require.Greater(t, partStats.ColdItemCount, int64(0))
			require.Greater(t, partStats.InProgCount, int64(0))

			groupStats := pri.GroupStats()
			require.Equal(t, partStats.BacklogSize, groupStats.BacklogSize)
			require.Equal(t, partStats.ColdItemCount, groupStats.ColdItemCount)
			require.Equal(t, partStats.InProgCount, groupStats.InProgCount)

			scopeSt, err := pri.ScopeStats(ctx, part1, ep1, ptrMixed.Scope, stqueue.ScopeLevelL4)
			require.NoError(t, err)
			require.GreaterOrEqual(t, scopeSt.PointerCount, int64(1))
			require.GreaterOrEqual(t, scopeSt.ColdCount, int64(1))

			listed, err := pri.ListPointers(ctx, part1, ep1, stqueue.ScopePath{}, 0)
			require.NoError(t, err)
			require.NotEmpty(t, listed)

			readyEvs, err := pri.ReadyPointers(ctx, part1, ep1)
			require.NoError(t, err)
			require.NotEmpty(t, readyEvs)

			byGroup, err := pri.ItemsByGroup(ctx, part1, ep1, runMixed)
			require.NoError(t, err)
			require.Equal(t, runMixed, byGroup.GroupID)
			require.GreaterOrEqual(t, len(byGroup.Items), 3) // leased hot + mut-hot + cold-1

			buckInsp, okBuck, err := pri.InspectBucket(ctx, part1, ep1, ptrMixed)
			require.NoError(t, err)
			require.True(t, okBuck)
			require.Equal(t, ptrMixed, buckInsp.Pointer)
			require.Greater(t, buckInsp.Depth, int64(0))

			itemInsp, err := pri.InspectItem(ctx, part1, ep1, mutHot.ItemKey)
			require.NoError(t, err)
			require.Equal(t, mutHot.ItemKey, itemInsp.Item.ItemIDHash)

			sketches, okSk, err := pri.GroupSketches(ctx, part1, ep1, ptrMixed.Scope.L4)
			require.NoError(t, err)
			require.True(t, okSk)
			require.Greater(t, sketches.TotalObserved, uint64(0))

			telem, err := pri.TelemetrySnapshot(ctx, part1, ep1, clk.NowMS(), stqueue.TopKOptions{TopN: 10})
			require.NoError(t, err)
			require.Greater(t, telem.TotalWIP, int64(0))
			require.NotEmpty(t, telem.TopAccounts)

			deaths, err := pri.ClientDeathStats(ctx, part1, ep1)
			require.NoError(t, err)
			require.NotEmpty(t, deaths.TopZombieClients)
			require.Equal(t, []byte("zombie-worker"), deaths.TopZombieClients[0].KeySample)

			// Check observability helpers: ReadBufferPoolInUseBytes == 0 and WALReclaimLag clears on Checkpoint.
			require.Equal(t, int64(0), pri.ReadBufferPoolInUseBytes())
			_, _, stagedLSN, _ := pri.WALState()
			require.Greater(t, pri.WALReclaimLag(stagedLSN+10), uint64(0))
			_, err = pri.Checkpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(0), pri.WALReclaimLag(stagedLSN+10))

			// -----------------------------------------------------------------
			// 9. RF3 Zero Follower Cold Hydration & Failover Parity
			// -----------------------------------------------------------------
			rf3.flushAll(ctx)
			for _, f := range rf3.followerNodes() {
				require.Equal(t, uint64(0), f.group.FollowerColdPayloadReads(),
					"follower %s must have 0 cold payload reads", f.nodeID)
				require.Equal(t, uint64(0), f.group.FollowerExactIndexProbes(),
					"follower %s must have 0 exact index probes", f.nodeID)
				require.Equal(t, uint64(0), f.backing.segPreads.Load(),
					"follower %s spyColdLogFS must observe 0 segment Preads", f.nodeID)
			}

			// Failover to Follower 1 and verify full state parity across RPCs.
			rf3.failoverTo(1)
			newPri := rf3.primaryNode().group

			newStats, err := newPri.Stats(ctx, part1, ep1)
			require.NoError(t, err)
			require.Equal(t, partStats.BacklogSize, newStats.BacklogSize)
			require.Equal(t, partStats.ColdItemCount, newStats.ColdItemCount)
			require.Equal(t, partStats.InProgCount, newStats.InProgCount)

			gotColdAfter, err := newPri.GetItem(ctx, part1, ep1, cResp1.ItemKey)
			require.NoError(t, err)
			require.Equal(t, coldPayload1, gotColdAfter.Payload)
			require.Equal(t, newColdAt, gotColdAfter.AtMS)

			ownerAfter, heldAfter, err := newPri.GetSingletonRunID(ctx, part1, ep1, ptrSingle.Scope.L4, singKey)
			require.NoError(t, err)
			require.True(t, heldAfter)
			require.Equal(t, runB, ownerAfter)

			runInfoAfter, err := newPri.InspectRun(ctx, part1, ep1, ptrFOE.Scope.L4, runFOE)
			require.NoError(t, err)
			require.True(t, runInfoAfter.Tracked)
			require.True(t, runInfoAfter.Finalizing)

			finPeekAfter, err := newPri.PeekPointer(ctx, part1, ep1, stqueue.PeekPointerReq{Pointer: finPtr, MaxItems: 4})
			require.NoError(t, err)
			require.Len(t, finPeekAfter, 1)
			require.Equal(t, stqueue.FinalizeItemKey(runFOE), finPeekAfter[0].ItemIDHash)
		})
	}
}

// TestQueueGroupClaimWorkAndLongPoll verifies ReadyHub-backed ClaimWork
// priority dispatch, cold zero-Arena claim after clock advance, ReadyHub
// overflow rediscovery, ClaimWorkAnyPartition, long-poll wakeup on concurrent
// enqueue, immediate unblock on OnSteppedDown/Fence/ctx.Done, and SyncReadyHub
// after failover promotion.
func TestQueueGroupClaimWorkAndLongPoll(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_100_000, 0))

			// Give each node its own ReadyHub attached to a shared ElasticReadyHubBudget.
			budget := queueengine.NewElasticReadyHubBudget(queueengine.ElasticReadyHubBudgetConfig{
				TotalEntries: 256,
				ChunkSize:    16,
			})
			defer budget.Close()

			rf3 := newTestRF3QueueGroup(t, 201, clk, testQGroupOpts{
				usePebble:        usePebble,
				directColdLeadMS: 60_000,
				hotHeadMaxItems:  8,
			}, 3000)

			// Verify default ReadyHub is initialized and attach ElasticReadyHubBudget.
			for _, n := range rf3.nodes {
				require.NotNil(t, n.group.ReadyHub())
				budget.Register(n.group.ReadyHub())
			}

			const (
				part1 partition.PartitionID    = 1
				part2 partition.PartitionID    = 2
				ep1   partition.OwnershipEpoch = 1
			)

			pri := rf3.primaryNode().group
			require.NoError(t, pri.InitPartition(ctx, part1, ep1))
			require.NoError(t, pri.InitPartition(ctx, part2, ep1))
			rf3.markCPActivated(part1, ep1)
			rf3.markCPActivated(part2, ep1)
			rf3.flushAll(ctx)

			// -----------------------------------------------------------------
			// 1. Priority dispatch across hot pointers + cold zero-Arena claim
			// -----------------------------------------------------------------
			ptrHigh := makeScopedTestPtr(10, 1, 1, 1, 100)
			ptrLow := makeScopedTestPtr(11, 1, 1, 2, 200)
			ptrColdHigh := makeScopedTestPtr(12, 1, 1, 3, 300)
			ptrColdLow := makeScopedTestPtr(13, 1, 1, 4, 400)

			require.NoError(t, pri.SetScopePriority(ctx, part1, ep1, stqueue.SetScopePriorityReq{
				Level:    stqueue.ScopeLevelL4,
				ScopeID:  ptrHigh.Scope.L4,
				Priority: 900,
				Version:  1,
				Explicit: true,
			}))
			require.NoError(t, pri.SetScopePriority(ctx, part1, ep1, stqueue.SetScopePriorityReq{
				Level:    stqueue.ScopeLevelL4,
				ScopeID:  ptrLow.Scope.L4,
				Priority: 10,
				Version:  1,
				Explicit: true,
			}))
			require.NoError(t, pri.SetScopePriority(ctx, part1, ep1, stqueue.SetScopePriorityReq{
				Level:    stqueue.ScopeLevelL4,
				ScopeID:  ptrColdHigh.Scope.L4,
				Priority: 850,
				Version:  1,
				Explicit: true,
			}))
			require.NoError(t, pri.SetScopePriority(ctx, part1, ep1, stqueue.SetScopePriorityReq{
				Level:    stqueue.ScopeLevelL4,
				ScopeID:  ptrColdLow.Scope.L4,
				Priority: 15,
				Version:  1,
				Explicit: true,
			}))

			nowMS := clk.NowMS()
			farFutureMS := nowMS + 5*60_000

			// Enqueue 8 hot items on ptrHigh (earlier AtMS) and 8 on ptrLow.
			for i := range 8 {
				_, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrHigh, fmt.Sprintf("hi-%d", i), nowMS-100+int64(i), []byte("hi-payload")))
				require.NoError(t, err)
				_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrLow, fmt.Sprintf("lo-%d", i), nowMS-50+int64(i), []byte("lo-payload")))
				require.NoError(t, err)
			}

			// Enqueue far-future direct-to-cold items on ptrColdHigh and ptrColdLow.
			coldHighPayload := bytes.Repeat([]byte("COLD-HI-"), 64)
			coldLowPayload := bytes.Repeat([]byte("COLD-LO-"), 64)
			for i := range 3 {
				rH, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrColdHigh, fmt.Sprintf("cold-hi-%d", i), farFutureMS+int64(i), coldHighPayload))
				require.NoError(t, err)
				require.True(t, rH.DirectCold)

				rL, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrColdLow, fmt.Sprintf("cold-lo-%d", i), farFutureMS+10+int64(i), coldLowPayload))
				require.NoError(t, err)
				require.True(t, rL.DirectCold)
			}

			// Drain all 16 hot items via ClaimWork (single-item claims) and check priority bias.
			var first8High int
			claimedHot := 0
			for claimedHot < 16 {
				resp, err := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems:    1,
					Provisional: false,
					ClientID:    "worker-prio",
				})
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				if resp.Pointer == ptrHigh {
					require.Equal(t, uint16(900), resp.Priority)
					if claimedHot < 8 {
						first8High++
					}
				} else {
					require.Equal(t, ptrLow, resp.Pointer)
					require.Equal(t, uint16(10), resp.Priority)
				}
				// Ack each item immediately so hot Arena drains cleanly.
				require.NoError(t, pri.AckLease(ctx, part1, ep1, queuev2.AckLeaseReq{
					ItemKey: resp.Items[0].ItemIDHash,
					Token: stqueue.LogicalLeaseToken{
						PartitionID:    part1,
						OwnershipEpoch: ep1,
						Token:          resp.Items[0].LeaseToken,
					},
					ClientID: "worker-prio",
				}))
				claimedHot++
			}
			require.GreaterOrEqual(t, first8High, 6, "high-priority pointer (900 vs 10) must dominate first 8 claims")

			// With only far-future cold items remaining, non-blocking ClaimWork returns empty.
			emptyResp, err := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				ClientID: "worker-prio",
			})
			require.NoError(t, err)
			require.Empty(t, emptyResp.Items)

			// Advance clock so far-future cold items become due.
			clk.Advance(5*time.Minute + time.Second)
			arenaBeforeCold := pri.Partition(part1).Arena().Stats()
			require.Equal(t, int64(0), arenaBeforeCold.LiveBytes, "hot Arena LiveBytes should be 0 B after draining hot items")
			require.Equal(t, int64(0), arenaBeforeCold.LiveItems, "hot Arena LiveItems should be 0 after draining hot items")

			// Claim all 6 due cold items via ClaimWork and verify 0 B hot Arena allocated.
			var first3ColdHigh int
			claimedCold := 0
			for claimedCold < 6 {
				resp, err := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems:    1,
					Provisional: false,
					ClientID:    "worker-cold",
				})
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				if resp.Pointer == ptrColdHigh {
					require.Equal(t, uint16(850), resp.Priority)
					require.Equal(t, coldHighPayload, resp.Items[0].Payload)
					if claimedCold < 3 {
						first3ColdHigh++
					}
				} else {
					require.Equal(t, ptrColdLow, resp.Pointer)
					require.Equal(t, uint16(15), resp.Priority)
					require.Equal(t, coldLowPayload, resp.Items[0].Payload)
				}
				curArena := pri.Partition(part1).Arena().Stats()
				require.Equal(t, int64(0), curArena.LiveBytes,
					"claiming due cold items via ClaimWork must allocate 0 B hot Arena live bytes")
				require.Equal(t, arenaBeforeCold.AllocatedBytes, curArena.AllocatedBytes,
					"claiming due cold items via ClaimWork must allocate 0 new hot Arena slab bytes")
				require.NoError(t, pri.AckLease(ctx, part1, ep1, queuev2.AckLeaseReq{
					ItemKey: resp.Items[0].ItemIDHash,
					Token: stqueue.LogicalLeaseToken{
						PartitionID:    part1,
						OwnershipEpoch: ep1,
						Token:          resp.Items[0].LeaseToken,
					},
					ClientID: "worker-cold",
				}))
				claimedCold++
			}
			require.GreaterOrEqual(t, first3ColdHigh, 2, "high-priority cold pointer must be preferred")
			require.Equal(t, int64(0), pri.ReadBufferPoolInUseBytes())

			// -----------------------------------------------------------------
			// 2. ClaimWorkAnyPartition across part2 + idempotent nonce replay
			// -----------------------------------------------------------------
			ptrP2 := makeScopedTestPtr(20, 1, 1, 1, 500)
			_, err = pri.Enqueue(ctx, part2, ep1, makeTestEnqueueReq(ptrP2, "p2-any-1", clk.NowMS(), []byte("from-part2")))
			require.NoError(t, err)

			ownerID := makeTestKey16(0x42)
			anyReq := stqueue.ClaimWorkReq{
				OwnerID:     ownerID,
				Seq:         1,
				MaxItems:    1,
				Provisional: true,
				LeaseTTLMS:  10_000,
				ClientID:    "worker-any",
			}
			winPID, anyResp, err := pri.ClaimWorkAnyPartition(ctx, anyReq)
			require.NoError(t, err)
			require.Equal(t, part2, winPID)
			require.Len(t, anyResp.Items, 1)
			require.Equal(t, []byte("from-part2"), anyResp.Items[0].Payload)

			// Re-sending the same (OwnerID, Seq) returns the exact cached claim without re-claiming.
			winPID2, anyResp2, err := pri.ClaimWorkAnyPartition(ctx, anyReq)
			require.NoError(t, err)
			require.Equal(t, part2, winPID2)
			require.Len(t, anyResp2.Items, 1)
			require.Equal(t, anyResp.Items[0].LeaseToken, anyResp2.Items[0].LeaseToken)

			// Confirm and ack part2 item so both partitions are empty for long-poll tests.
			confP2, err := pri.ConfirmLeaseBatch(ctx, part2, ep1, stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{{
					ItemIDHash: anyResp.Items[0].ItemIDHash,
					LeaseToken: anyResp.Items[0].LeaseToken,
					LeaseTTLMS: 10_000,
					ClientID:   "worker-any",
				}},
			})
			require.NoError(t, err)
			require.NoError(t, confP2.Results[0].Err)
			ackP2, err := pri.AckLeaseBatch(ctx, part2, ep1, stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{{
					ItemIDHash: anyResp.Items[0].ItemIDHash,
					LeaseToken: anyResp.Items[0].LeaseToken,
					ClientID:   "worker-any",
				}},
			})
			require.NoError(t, err)
			require.NoError(t, ackP2.Results[0].Err)

			// -----------------------------------------------------------------
			// 3. Bounded ReadyHub overflow rediscovery + stale-ready pruning
			// -----------------------------------------------------------------
			pri.ReadyHub().SetLimits(2, 0)
			for i := range 5 {
				ptrOv := makeScopedTestPtr(30+byte(i), 1, 1, byte(1+i), uint64(600+i))
				_, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrOv, fmt.Sprintf("ov-%d", i), clk.NowMS(), []byte("ov")))
				require.NoError(t, err)
			}
			require.True(t, pri.ReadyHub().IsOverflowed(), "bounded hub with MaxEntries=2 should overflow with 5 pointers")

			// Cancel one pointer and also inject a phantom stale entry directly into
			// ReadyHub with an earlier timestamp to verify non-blocking ClaimWork
			// prunes stale pointers and immediately delivers live work.
			canceledPtr := makeScopedTestPtr(30, 1, 1, 1, 600)
			require.NoError(t, pri.CancelPointer(ctx, part1, ep1, canceledPtr))
			phantomPtr := makeScopedTestPtr(99, 9, 9, 9, 999)
			pri.ReadyHub().OnPointerReady(phantomPtr, clk.NowMS()-10_000, 1)

			drainedOv := 0
			for drainedOv < 4 {
				resp, err := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems:    1,
					MaxWait:     0,
					Provisional: false,
					ClientID:    "worker-ov",
				})
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				require.NotEqual(t, canceledPtr, resp.Pointer)
				require.NotEqual(t, phantomPtr, resp.Pointer)
				require.NoError(t, pri.AckLease(ctx, part1, ep1, queuev2.AckLeaseReq{
					ItemKey: resp.Items[0].ItemIDHash,
					Token: stqueue.LogicalLeaseToken{
						PartitionID:    part1,
						OwnershipEpoch: ep1,
						Token:          resp.Items[0].LeaseToken,
					},
					ClientID: "worker-ov",
				}))
				drainedOv++
			}
			// Restore unbounded limit on ReadyHub for long-poll tests.
			pri.ReadyHub().SetLimits(0, 0)

			// -----------------------------------------------------------------
			// 4. Parked ClaimWork long-poll wakes immediately on concurrent Enqueue
			// -----------------------------------------------------------------
			ptrWake := makeScopedTestPtr(40, 1, 1, 1, 700)
			type claimRes struct {
				resp stqueue.ClaimWorkResp
				err  error
			}
			wakeCh := make(chan claimRes, 1)
			go func() {
				r, cerr := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems:    1,
					MaxWait:     5 * time.Second,
					Provisional: false,
					ClientID:    "worker-longpoll",
				})
				wakeCh <- claimRes{resp: r, err: cerr}
			}()

			require.Eventually(t, func() bool {
				return pri.ReadyHub().WaiterCount() > 0
			}, 2*time.Second, 5*time.Millisecond, "ClaimWork did not park on ReadyHub")

			_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrWake, "wake-item-1", clk.NowMS(), []byte("woken-payload")))
			require.NoError(t, err)

			select {
			case got := <-wakeCh:
				require.NoError(t, got.err)
				require.Len(t, got.resp.Items, 1)
				require.Equal(t, []byte("woken-payload"), got.resp.Items[0].Payload)
				require.NoError(t, pri.AckLease(ctx, part1, ep1, queuev2.AckLeaseReq{
					ItemKey: got.resp.Items[0].ItemIDHash,
					Token: stqueue.LogicalLeaseToken{
						PartitionID:    part1,
						OwnershipEpoch: ep1,
						Token:          got.resp.Items[0].LeaseToken,
					},
					ClientID: "worker-longpoll",
				}))
			case <-time.After(2 * time.Second):
				t.Fatal("parked ClaimWork did not wake promptly after concurrent Enqueue")
			}

			// -----------------------------------------------------------------
			// 5. Parked ClaimWork unblocks immediately on OnSteppedDown() and Fence()
			// -----------------------------------------------------------------
			stepCh := make(chan error, 1)
			go func() {
				_, cerr := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  5 * time.Second,
					ClientID: "worker-stepdown",
				})
				stepCh <- cerr
			}()
			require.Eventually(t, func() bool {
				return pri.ReadyHub().WaiterCount() > 0
			}, 2*time.Second, 5*time.Millisecond)

			pri.OnSteppedDown()
			select {
			case cerr := <-stepCh:
				require.Error(t, cerr)
				require.True(t, errors.Is(cerr, ErrNotPrimary) || errors.Is(cerr, queuev2.ErrNotPrimary) || errors.Is(cerr, engine.ErrFenced),
					"expected ErrNotPrimary/ErrFenced on OnSteppedDown, got %v", cerr)
			case <-time.After(2 * time.Second):
				t.Fatal("parked ClaimWork did not unblock on OnSteppedDown")
			}

			// Re-promote same primary and test Fence() unblock.
			pri.OnBecamePrimary()
			fenceCh := make(chan error, 1)
			go func() {
				_, cerr := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  5 * time.Second,
					ClientID: "worker-fence",
				})
				fenceCh <- cerr
			}()
			require.Eventually(t, func() bool {
				return pri.ReadyHub().WaiterCount() > 0
			}, 2*time.Second, 5*time.Millisecond)

			_, _, _, err = pri.Fence()
			require.NoError(t, err)
			select {
			case cerr := <-fenceCh:
				require.Error(t, cerr)
				require.True(t, errors.Is(cerr, engine.ErrFenced) || errors.Is(cerr, stqueue.ErrFenced) || errors.Is(cerr, ErrNotPrimary),
					"expected ErrFenced/ErrNotPrimary on Fence, got %v", cerr)
			case <-time.After(2 * time.Second):
				t.Fatal("parked ClaimWork did not unblock on Fence")
			}

			// -----------------------------------------------------------------
			// 6. Failover + SyncReadyHub populates ReadyHub for hot and due cold items
			// -----------------------------------------------------------------
			// Re-establish primary on node 0 in a fresh term, enqueue hot + far-future cold,
			// advance clock so cold is due, flush RF3, then failover to Follower 1.
			rf3.startTerm(0, rf3.term+1)
			pri = rf3.primaryNode().group

			ptrFailHot := makeScopedTestPtr(50, 1, 1, 1, 800)
			ptrFailCold := makeScopedTestPtr(51, 1, 1, 2, 801)
			tNow := clk.NowMS()
			tFar := tNow + 5*60_000

			_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrFailHot, "failover-hot-1", tNow, []byte("failover-hot-payload")))
			require.NoError(t, err)
			rFC, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrFailCold, "failover-cold-1", tFar, bytes.Repeat([]byte("FAILOVER-COLD-"), 32)))
			require.NoError(t, err)
			require.True(t, rFC.DirectCold)

			rf3.flushAll(ctx)
			for _, f := range rf3.followerNodes() {
				require.Equal(t, uint64(0), f.group.FollowerColdPayloadReads())
				require.Equal(t, uint64(0), f.group.FollowerExactIndexProbes())
				require.Equal(t, uint64(0), f.backing.segPreads.Load())
			}

			// Advance clock so failover-cold-1 is due when Follower 1 takes over.
			clk.Advance(5*time.Minute + time.Second)

			// Failover to Follower 1; clear ReadyHub first to verify explicit SyncReadyHub populates it.
			rf3.failoverTo(1)
			newPri := rf3.primaryNode().group
			newPri.ReadyHub().SyncReady(nil)
			require.Equal(t, 0, newPri.ReadyHub().Len())

			require.NoError(t, newPri.SyncReadyHub(ctx))
			require.Equal(t, 2, newPri.ReadyHub().Len(), "SyncReadyHub must populate both hot and due cold pointers")

			// Verify promoted Follower 1 immediately serves ClaimWork for both hot and due cold items.
			gotPayloads := make(map[string]bool)
			for range 2 {
				arenaBefore := newPri.Partition(part1).Arena().Stats().AllocatedBytes
				resp, err := newPri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
					MaxItems:    1,
					MaxWait:     0,
					Provisional: false,
					ClientID:    "worker-after-failover",
				})
				require.NoError(t, err)
				require.Len(t, resp.Items, 1)
				id := string(resp.Items[0].ItemID)
				gotPayloads[id] = true
				if id == "failover-cold-1" {
					require.Equal(t, bytes.Repeat([]byte("FAILOVER-COLD-"), 32), resp.Items[0].Payload)
					require.LessOrEqual(t, newPri.Partition(part1).Arena().Stats().AllocatedBytes, arenaBefore,
						"promoted follower cold ClaimWork must allocate 0 B hot Arena")
				} else {
					require.Equal(t, []byte("failover-hot-payload"), resp.Items[0].Payload)
				}
			}
			require.True(t, gotPayloads["failover-hot-1"])
			require.True(t, gotPayloads["failover-cold-1"])
			require.Equal(t, int64(0), newPri.ReadBufferPoolInUseBytes())
		})
	}
}

// TestQueueGroupDeferredApplySingletonAndValidation is the P0-1 regression test:
// verifies that under DeferEngineApply=true, Enqueue and EnqueueBatch enforce all
// queuev2 validation rules and singleton mutual exclusion across consecutive
// Enqueue calls and intra-batch EnqueueBatch calls without losing live items.
func TestQueueGroupDeferredApplySingletonAndValidation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_200_000, 0))

	rf3 := newTestRF3QueueGroup(t, 202, clk, testQGroupOpts{
		usePebble:        false,
		deferEngineApply: true,
		directColdLeadMS: 60_000,
		hotHeadMaxItems:  8,
	}, 4000)

	const (
		part1 partition.PartitionID    = 1
		ep1   partition.OwnershipEpoch = 1
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, part1, ep1))
	rf3.markCPActivated(part1, ep1)
	rf3.flushAll(ctx)

	nowMS := clk.NowMS()
	ptr := makeScopedTestPtr(1, 2, 3, 4, 100)
	runA := makeTestKey16(0xA1)
	runB := makeTestKey16(0xB2)
	runC := makeTestKey16(0xC3)
	runD := makeTestKey16(0xD4)
	singKey1 := stqueue.HashSingletonKey("singleton-key-1")
	singKey2 := stqueue.HashSingletonKey("singleton-key-2")

	// Validation checks mirrored from queuev2.validateEnqueueReq must reject
	// invalid requests before WAL staging even under DeferEngineApply=true.
	_, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  stqueue.FinalizeItemID(runA),
		AtMS:    nowMS,
		Payload: []byte("bad-fin-id"),
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer: stqueue.FinalizePointer(ptr.Scope),
		ItemID:  []byte("bad-fin-ptr"),
		AtMS:    nowMS,
		Payload: []byte("bad-fin-ptr"),
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("zero-gid-singleton"),
		AtMS:             nowMS,
		Payload:          []byte("p"),
		HasSingletonKey:  true,
		SingletonKeyHash: singKey1,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer:         ptr,
		ItemID:          []byte("zero-gid-foe"),
		AtMS:            nowMS,
		Payload:         []byte("p"),
		FinalizeOnEmpty: true,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("zero-gid-flag-foe"),
		AtMS:    nowMS,
		Payload: []byte("p"),
		Flags:   stqueue.ItemFlagFinalizeOnEmpty,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer:            ptr,
		ItemID:             []byte("bad-prio-level"),
		AtMS:               nowMS,
		Payload:            []byte("p"),
		PriorityHint:       100,
		PriorityScopeLevel: 99,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)

	// Stage a normal deferred item first so deferred-apply queue is non-empty,
	// then enqueue two consecutive conflicting singletons without manual flush.
	rNorm, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptr, "norm-1", nowMS, []byte("norm-payload")))
	require.NoError(t, err)

	rSingA, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("sing-run-a"),
		GroupID:          runA,
		AtMS:             nowMS + 1,
		Payload:          []byte("payload-a"),
		HasSingletonKey:  true,
		SingletonKeyHash: singKey1,
	})
	require.NoError(t, err)

	_, err = pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
		Pointer:          ptr,
		ItemID:           []byte("sing-run-b-conflict"),
		GroupID:          runB,
		AtMS:             nowMS + 2,
		Payload:          []byte("payload-b"),
		HasSingletonKey:  true,
		SingletonKeyHash: singKey1,
	})
	require.ErrorIs(t, err, stqueue.ErrSingletonExists)

	// Intra-batch EnqueueBatch with two conflicting runs sharing singKey2 must
	// fail atomically with ErrSingletonExists and preserve all previously live items.
	_, err = pri.EnqueueBatch(ctx, part1, ep1, []stqueue.EnqueueReq{
		{
			Pointer:          ptr,
			ItemID:           []byte("batch-sing-c"),
			GroupID:          runC,
			AtMS:             nowMS + 3,
			Payload:          []byte("payload-c"),
			HasSingletonKey:  true,
			SingletonKeyHash: singKey2,
		},
		{
			Pointer:          ptr,
			ItemID:           []byte("batch-sing-d-conflict"),
			GroupID:          runD,
			AtMS:             nowMS + 4,
			Payload:          []byte("payload-d"),
			HasSingletonKey:  true,
			SingletonKeyHash: singKey2,
		},
	})
	require.ErrorIs(t, err, stqueue.ErrSingletonExists)

	// Verify live items and singleton ownership on primary and after RF3 failover.
	gotNorm, err := pri.GetItem(ctx, part1, ep1, rNorm.ItemKey)
	require.NoError(t, err)
	require.Equal(t, []byte("norm-payload"), gotNorm.Payload)

	gotSingA, err := pri.GetItem(ctx, part1, ep1, rSingA.ItemKey)
	require.NoError(t, err)
	require.Equal(t, []byte("payload-a"), gotSingA.Payload)

	owner1, held1, err := pri.GetSingletonRunID(ctx, part1, ep1, ptr.Scope.L4, singKey1)
	require.NoError(t, err)
	require.True(t, held1)
	require.Equal(t, runA, owner1)

	_, held2, err := pri.GetSingletonRunID(ctx, part1, ep1, ptr.Scope.L4, singKey2)
	require.NoError(t, err)
	require.False(t, held2, "failed intra-batch singleton must not leak")

	rf3.flushAll(ctx)
	rf3.failoverTo(1)
	newPri := rf3.primaryNode().group
	ownerAfter, heldAfter, err := newPri.GetSingletonRunID(ctx, part1, ep1, ptr.Scope.L4, singKey1)
	require.NoError(t, err)
	require.True(t, heldAfter)
	require.Equal(t, runA, ownerAfter)
}

// TestQueueGroupCheckpointFrozenPartitionWALReclaim is the P1-1 regression test:
// verifies that freezing a partition after writes does not wedge WALReclaimFloor
// or WALReclaimLag after Checkpoint(ctx).
func TestQueueGroupCheckpointFrozenPartitionWALReclaim(t *testing.T) {
	for _, usePebble := range []bool{false, true} {
		name := "mem"
		if usePebble {
			name = "pebble"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Unix(1_766_210_000, 0))
			rf3 := newTestRF3QueueGroup(t, 203, clk, testQGroupOpts{
				usePebble:        usePebble,
				directColdLeadMS: 60_000,
			}, 4100)

			const (
				partActive partition.PartitionID    = 1
				partFrozen partition.PartitionID    = 2
				ep1        partition.OwnershipEpoch = 1
			)
			pri := rf3.primaryNode().group
			require.NoError(t, pri.InitPartition(ctx, partActive, ep1))
			require.NoError(t, pri.InitPartition(ctx, partFrozen, ep1))
			rf3.markCPActivated(partActive, ep1)
			rf3.markCPActivated(partFrozen, ep1)
			rf3.flushAll(ctx)

			nowMS := clk.NowMS()
			_, err := pri.Enqueue(ctx, partActive, ep1, makeTestEnqueueReq(makeScopedTestPtr(1, 1, 1, 1, 1), "act-1", nowMS, []byte("a")))
			require.NoError(t, err)
			_, err = pri.Enqueue(ctx, partFrozen, ep1, makeTestEnqueueReq(makeScopedTestPtr(2, 2, 2, 2, 2), "frz-1", nowMS, []byte("f")))
			require.NoError(t, err)
			rf3.flushAll(ctx)
			require.Greater(t, pri.WALReclaimFloor(), uint64(0))

			_, err = pri.FreezePartition(ctx, PartFreezeReq{
				PartitionID:   partFrozen,
				ExpectedEpoch: ep1,
			})
			require.NoError(t, err)
			rf3.flushAll(ctx)

			_, err = pri.Checkpoint(ctx)
			require.NoError(t, err)
			require.Equal(t, uint64(0), pri.WALReclaimFloor(),
				"Checkpoint with frozen partition must advance WALReclaimFloor to 0")
			require.Equal(t, uint64(0), pri.WALReclaimLag(pri.AppliedLSN()),
				"WALReclaimLag must drop to 0 after Checkpoint")
		})
	}
}

// TestQueueGroupClaimWorkReplayIsolation is the P1-2 regression test:
// verifies ClaimWork nonce replay cache is isolated per partition, invalidated on
// Freeze/Unfreeze/Reclaim/epoch-bump/failover, and never leaks across partitions.
func TestQueueGroupClaimWorkReplayIsolation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_220_000, 0))
	rf3 := newTestRF3QueueGroup(t, 204, clk, testQGroupOpts{
		usePebble:        false,
		directColdLeadMS: 60_000,
	}, 4200)

	const (
		part1 partition.PartitionID    = 1
		part2 partition.PartitionID    = 2
		ep1   partition.OwnershipEpoch = 1
		ep2   partition.OwnershipEpoch = 2
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, part1, ep1))
	require.NoError(t, pri.InitPartition(ctx, part2, ep1))
	rf3.markCPActivated(part1, ep1)
	rf3.markCPActivated(part2, ep1)
	rf3.flushAll(ctx)

	nowMS := clk.NowMS()
	ptr1 := makeScopedTestPtr(1, 1, 1, 1, 10)
	ptr2 := makeScopedTestPtr(2, 2, 2, 2, 20)
	_, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptr1, "p1-item-1", nowMS, []byte("p1-v1")))
	require.NoError(t, err)
	_, err = pri.Enqueue(ctx, part2, ep1, makeTestEnqueueReq(ptr2, "p2-item-1", nowMS, []byte("p2-v1")))
	require.NoError(t, err)
	rf3.flushAll(ctx)

	owner := makeTestKey16(0x77)
	req := stqueue.ClaimWorkReq{
		MaxItems:   1,
		MaxWait:    0,
		LeaseTTLMS: 30_000,
		ClientID:   "worker-replay",
		OwnerID:    owner,
		Seq:        42,
	}

	// Claim on part1 with (owner, 42) and verify same-partition idempotent hit.
	resp1, err := pri.ClaimWork(ctx, part1, ep1, req)
	require.NoError(t, err)
	require.Len(t, resp1.Items, 1)
	require.Equal(t, "p1-item-1", string(resp1.Items[0].ItemID))

	resp1Dup, err := pri.ClaimWork(ctx, part1, ep1, req)
	require.NoError(t, err)
	require.Len(t, resp1Dup.Items, 1)
	require.Equal(t, resp1.Items[0].LeaseToken, resp1Dup.Items[0].LeaseToken)

	// Same (owner, 42) on part2 must NOT leak part1's cached response.
	resp2, err := pri.ClaimWork(ctx, part2, ep1, req)
	require.NoError(t, err)
	require.Len(t, resp2.Items, 1)
	require.Equal(t, "p2-item-1", string(resp2.Items[0].ItemID))

	// Freeze part1: repeating ClaimWork(part1, ep1, same nonce) must return ErrPartFrozen.
	_, err = pri.FreezePartition(ctx, PartFreezeReq{PartitionID: part1, ExpectedEpoch: ep1})
	require.NoError(t, err)
	_, err = pri.ClaimWork(ctx, part1, ep1, req)
	require.ErrorIs(t, err, ErrPartFrozen)

	// Unfreeze part1 to ep2: replay cache must be cleared so ep2 claims a fresh item.
	_, err = pri.UnfreezePartition(ctx, PartUnfreezeReq{
		PartitionID:   part1,
		ExpectedEpoch: ep1,
		NewEpoch:      ep2,
	})
	require.NoError(t, err)
	rf3.markCPActivated(part1, ep2)
	_, err = pri.Enqueue(ctx, part1, ep2, makeTestEnqueueReq(ptr1, "p1-item-ep2", nowMS, []byte("p1-v2")))
	require.NoError(t, err)

	respEp2, err := pri.ClaimWork(ctx, part1, ep2, req)
	require.NoError(t, err)
	require.Len(t, respEp2.Items, 1)
	require.Equal(t, "p1-item-ep2", string(respEp2.Items[0].ItemID))

	// Reclaim part2: repeating ClaimWork(part2, ep1, same nonce) must return ErrPartReclaimed.
	_, err = pri.ReclaimPartition(ctx, PartReclaimReq{PartitionID: part2, ReclaimBelowEpoch: ep2})
	require.NoError(t, err)
	_, err = pri.ClaimWork(ctx, part2, ep1, req)
	require.ErrorIs(t, err, ErrPartReclaimed)

	// Failover to Follower 1: new primary must not serve stale replay entries.
	_, err = pri.Enqueue(ctx, part1, ep2, makeTestEnqueueReq(ptr1, "p1-item-failover", nowMS, []byte("p1-v3")))
	require.NoError(t, err)
	rf3.flushAll(ctx)
	rf3.failoverTo(1)
	newPri := rf3.primaryNode().group
	require.NoError(t, newPri.SyncReadyHub(ctx))

	respAfterFail, err := newPri.ClaimWork(ctx, part1, ep2, req)
	require.NoError(t, err)
	require.Len(t, respAfterFail.Items, 1)
	require.Equal(t, "p1-item-failover", string(respAfterFail.Items[0].ItemID))
}

// TestQueueGroupClaimWorkWaitAndBounds is the P1-3, P3-3, and P3-2 ctx.Done
// regression test: verifies MaxWait==0 and 0 < MaxWait <= margin return
// immediately even under a 30s ctx deadline, and parked ClaimWork unblocks on ctx.Done.
func TestQueueGroupClaimWorkWaitAndBounds(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_230_000, 0))
	rf3 := newTestRF3QueueGroup(t, 205, clk, testQGroupOpts{usePebble: false}, 4300)

	const (
		part1 partition.PartitionID    = 1
		ep1   partition.OwnershipEpoch = 1
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, part1, ep1))
	rf3.markCPActivated(part1, ep1)
	rf3.flushAll(ctx)

	// P1-3: MaxWait==0 with a 30s ctx deadline must return immediately.
	ctx30s, cancel30s := context.WithTimeout(ctx, 30*time.Second)
	defer cancel30s()
	start := time.Now()
	resp, err := pri.ClaimWork(ctx30s, part1, ep1, stqueue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  0,
	})
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.Empty(t, resp.Items)
	require.Less(t, elapsed, 50*time.Millisecond, "MaxWait==0 must not block on ctx deadline")

	// P3-3: 0 < MaxWait <= DefaultClaimWorkMargin must clamp to 0 and return immediately.
	start = time.Now()
	resp, err = pri.ClaimWork(ctx30s, part1, ep1, stqueue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  stqueue.DefaultClaimWorkMargin / 2,
	})
	elapsed = time.Since(start)
	require.NoError(t, err)
	require.Empty(t, resp.Items)
	require.Less(t, elapsed, 50*time.Millisecond, "MaxWait <= margin must return immediately")

	// P3-2: ctx.Done while parked immediately unblocks with context.Canceled.
	parkCtx, cancelPark := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() {
		_, cerr := pri.ClaimWork(parkCtx, part1, ep1, stqueue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		errCh <- cerr
	}()
	require.Eventually(t, func() bool {
		return pri.ReadyHub().WaiterCount() > 0
	}, time.Second, time.Millisecond)

	cancelPark()
	select {
	case cerr := <-errCh:
		require.ErrorIs(t, cerr, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("parked ClaimWork did not unblock on ctx cancellation")
	}
}

// TestQueueGroupClaimWorkWakeOnFreezeReclaimAndStaleStarvation covers P1-4 and P1-5:
// parked ClaimWork unblocks immediately on FreezePartition/ReclaimPartition, and
// >20 frozen/reclaimed or stale ReadyHub pointers never starve live work on part1.
func TestQueueGroupClaimWorkWakeOnFreezeReclaimAndStaleStarvation(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_240_000, 0))
	rf3 := newTestRF3QueueGroup(t, 206, clk, testQGroupOpts{usePebble: false}, 4400)

	const (
		part1 partition.PartitionID    = 1
		part2 partition.PartitionID    = 2
		part3 partition.PartitionID    = 3
		ep1   partition.OwnershipEpoch = 1
		ep2   partition.OwnershipEpoch = 2
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, part1, ep1))
	require.NoError(t, pri.InitPartition(ctx, part2, ep1))
	require.NoError(t, pri.InitPartition(ctx, part3, ep1))
	rf3.markCPActivated(part1, ep1)
	rf3.markCPActivated(part2, ep1)
	rf3.markCPActivated(part3, ep1)
	rf3.flushAll(ctx)

	// P1-4a: Parked ClaimWork on part2 unblocks immediately on FreezePartition.
	freezeErrCh := make(chan error, 1)
	go func() {
		_, cerr := pri.ClaimWork(ctx, part2, ep1, stqueue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		freezeErrCh <- cerr
	}()
	require.Eventually(t, func() bool {
		return pri.ReadyHub().WaiterCount() > 0
	}, time.Second, time.Millisecond)

	_, err := pri.FreezePartition(ctx, PartFreezeReq{PartitionID: part2, ExpectedEpoch: ep1})
	require.NoError(t, err)
	select {
	case cerr := <-freezeErrCh:
		require.ErrorIs(t, cerr, ErrPartFrozen)
	case <-time.After(time.Second):
		t.Fatal("parked ClaimWork did not unblock on FreezePartition")
	}

	// P1-4b: Parked ClaimWork on part3 unblocks immediately on ReclaimPartition.
	reclaimErrCh := make(chan error, 1)
	go func() {
		_, cerr := pri.ClaimWork(ctx, part3, ep1, stqueue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		reclaimErrCh <- cerr
	}()
	require.Eventually(t, func() bool {
		return pri.ReadyHub().WaiterCount() > 0
	}, time.Second, time.Millisecond)

	_, err = pri.ReclaimPartition(ctx, PartReclaimReq{PartitionID: part3, ReclaimBelowEpoch: ep2})
	require.NoError(t, err)
	select {
	case cerr := <-reclaimErrCh:
		require.ErrorIs(t, cerr, ErrPartReclaimed)
	case <-time.After(time.Second):
		t.Fatal("parked ClaimWork did not unblock on ReclaimPartition")
	}

	// P1-5: Unfreeze part2, load 24 high-priority ready pointers on part2 and 1
	// lower-priority pointer on part1, then freeze/reclaim part2 AND also inject
	// 24 synthetic stale high-priority pointers directly into ReadyHub. Verify
	// ClaimWork(part1) and ClaimWorkAnyPartition both deliver part1's live work.
	_, err = pri.UnfreezePartition(ctx, PartUnfreezeReq{
		PartitionID:   part2,
		ExpectedEpoch: ep1,
		NewEpoch:      ep2,
	})
	require.NoError(t, err)
	rf3.markCPActivated(part2, ep2)

	nowMS := clk.NowMS()
	for i := range 24 {
		ptrStale := makeScopedTestPtr(9, 1, 1, byte(i+1), uint64(500+i))
		_, err = pri.Enqueue(ctx, part2, ep2, makeTestEnqueueReq(ptrStale, fmt.Sprintf("p2-stale-%d", i), nowMS, []byte("stale")))
		require.NoError(t, err)
	}
	ptrLive := makeScopedTestPtr(1, 1, 1, 1, 900)
	_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrLive, "p1-live-1", nowMS-1, []byte("live-1")))
	require.NoError(t, err)
	_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrLive, "p1-live-2", nowMS, []byte("live-2")))
	require.NoError(t, err)

	// Freeze part2: all 24 pointers from part2 are evicted immediately.
	_, err = pri.FreezePartition(ctx, PartFreezeReq{PartitionID: part2, ExpectedEpoch: ep2})
	require.NoError(t, err)

	// Inject 24 synthetic stale high-priority pointers directly into ReadyHub to
	// force stalePruneSpins >= 16 and verify probe fallthrough still claims live work.
	for i := range 24 {
		pri.ReadyHub().OnReadyEvent(stqueue.ReadyEvent{
			Kind:     stqueue.ReadyEventReady,
			Pointer:  makeScopedTestPtr(77, 1, 1, byte(i+1), uint64(9000+i)),
			MinAtMS:  nowMS - 1000,
			Count:    1,
			Priority: 999,
		})
	}

	resp1, err := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{MaxItems: 1, MaxWait: 0})
	require.NoError(t, err)
	require.Len(t, resp1.Items, 1)
	require.Equal(t, "p1-live-1", string(resp1.Items[0].ItemID))

	// Inject 24 more synthetic stale pointers and test ClaimWorkAnyPartition.
	for i := range 24 {
		pri.ReadyHub().OnReadyEvent(stqueue.ReadyEvent{
			Kind:     stqueue.ReadyEventReady,
			Pointer:  makeScopedTestPtr(88, 1, 1, byte(i+1), uint64(9500+i)),
			MinAtMS:  nowMS - 1000,
			Count:    1,
			Priority: 999,
		})
	}
	winPID, resp2, err := pri.ClaimWorkAnyPartition(ctx, stqueue.ClaimWorkReq{MaxItems: 1, MaxWait: 0})
	require.NoError(t, err)
	require.Equal(t, part1, winPID)
	require.Len(t, resp2.Items, 1)
	require.Equal(t, "p1-live-2", string(resp2.Items[0].ItemID))
}

// TestQueueGroupReadFencingSyncHubScopedAndSiblingBusy covers P1-6, P1-7, P2-5, and P3-2:
// - Read fencing error precedence (ErrPartFrozen/ErrPartReclaimed/ErrPartStaleEpoch/ErrNotPrimary/ErrFenced)
// - Shared ReadyHub non-destructive SyncReadyHub (!ownsReadyHub) and stepped-down guard
// - ClaimWorkScoped filtering
// - siblingBusy immediate wake under frozen SimClock
// - Full ClaimWork fencing error checks.
func TestQueueGroupReadFencingSyncHubScopedAndSiblingBusy(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_250_000, 0))

	// P1-7: Shared caller-owned ReadyHub with a foreign pointer must not be wiped
	// by QueueGroup.SyncReadyHub.
	sharedHub := queueengine.NewReadyHub(clk, 0, 0)
	defer sharedHub.Close()

	rf3 := newTestRF3QueueGroup(t, 207, clk, testQGroupOpts{
		usePebble: false,
		readyHub:  sharedHub,
	}, 4500)

	const (
		part1 partition.PartitionID    = 1
		part2 partition.PartitionID    = 2
		ep1   partition.OwnershipEpoch = 1
		ep2   partition.OwnershipEpoch = 2
	)
	pri := rf3.primaryNode().group
	require.NoError(t, pri.InitPartition(ctx, part1, ep1))
	require.NoError(t, pri.InitPartition(ctx, part2, ep1))
	rf3.markCPActivated(part1, ep1)
	rf3.markCPActivated(part2, ep1)
	rf3.flushAll(ctx)

	nowMS := clk.NowMS()
	ptrForeign := makeScopedTestPtr(99, 99, 99, 99, 9999)
	sharedHub.OnReadyEvent(stqueue.ReadyEvent{
		Kind:     stqueue.ReadyEventReady,
		Pointer:  ptrForeign,
		MinAtMS:  nowMS,
		Count:    1,
		Priority: 100,
	})

	// ClaimWorkScoped: enqueue two scopes on part1 and claim only L4=20.
	ptrScopeA := makeScopedTestPtr(1, 1, 1, 10, 101)
	ptrScopeB := makeScopedTestPtr(1, 1, 1, 20, 102)
	_, err := pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrScopeA, "scope-a-1", nowMS, []byte("a")))
	require.NoError(t, err)
	_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrScopeB, "scope-b-1", nowMS, []byte("b")))
	require.NoError(t, err)

	// SyncReadyHub on shared hub must preserve ptrForeign while merging pri's pointers.
	require.NoError(t, pri.SyncReadyHub(ctx))
	ptrSel, _, _, _, ok := sharedHub.SelectNextForScope(stqueue.ScopeFilter{
		Level:   stqueue.ScopeLevelL1,
		ScopeID: ptrForeign.Scope.L1,
	}, nowMS, 0)
	require.True(t, ok, "shared ReadyHub foreign pointer must not be wiped by SyncReadyHub")
	require.Equal(t, ptrForeign, ptrSel)
	sharedHub.OnPointerEmpty(ptrForeign)

	scopedResp, err := pri.ClaimWorkScoped(ctx, part1, ep1, stqueue.ScopeFilter{
		Level:   stqueue.ScopeLevelL4,
		ScopeID: ptrScopeB.Scope.L4,
	}, stqueue.ClaimWorkReq{MaxItems: 1, MaxWait: 0})
	require.NoError(t, err)
	require.Len(t, scopedResp.Items, 1)
	require.Equal(t, "scope-b-1", string(scopedResp.Items[0].ItemID))

	// Drain scope-a-1 so part1 is empty while part2 has due work (siblingBusy setup).
	drainResp, err := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{MaxItems: 1, MaxWait: 0})
	require.NoError(t, err)
	require.Len(t, drainResp.Items, 1)
	require.Equal(t, "scope-a-1", string(drainResp.Items[0].ItemID))

	// P2-5: Enqueue due work on part2 so ReadyHub has due work from a sibling,
	// then park ClaimWork(part1, MaxWait: 5s) under a frozen SimClock and enqueue
	// onto part1 concurrently. part1's wake channel must wake ClaimWork immediately
	// without advancing SimClock.
	ptrSibling := makeScopedTestPtr(2, 2, 2, 2, 200)
	_, err = pri.Enqueue(ctx, part2, ep1, makeTestEnqueueReq(ptrSibling, "p2-busy-1", nowMS, []byte("busy")))
	require.NoError(t, err)

	type claimRes struct {
		resp stqueue.ClaimWorkResp
		err  error
	}
	sibCh := make(chan claimRes, 1)
	go func() {
		r, cerr := pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  5 * time.Second,
		})
		sibCh <- claimRes{resp: r, err: cerr}
	}()
	// Give goroutine a moment to enter siblingBusy wait, then enqueue on part1.
	time.Sleep(15 * time.Millisecond)
	_, err = pri.Enqueue(ctx, part1, ep1, makeTestEnqueueReq(ptrScopeA, "p1-wakeup-item", nowMS, []byte("wake")))
	require.NoError(t, err)

	select {
	case res := <-sibCh:
		require.NoError(t, res.err)
		require.Len(t, res.resp.Items, 1)
		require.Equal(t, "p1-wakeup-item", string(res.resp.Items[0].ItemID))
	case <-time.After(time.Second):
		t.Fatal("ClaimWork(part1) under siblingBusy did not wake immediately under SimClock")
	}

	// P1-6 & P3-2: Read and ClaimWork fencing checks (stale epoch, frozen, reclaimed,
	// follower/not-primary, fenced).
	missingKey := stqueue.HashItemID([]byte("definitely-missing"))

	// P1-6: Direct regression test for fencing precedence when fn(part) returns
	// a non-ctx error (e.g. ErrItemNotFound) after a concurrent freeze/step-down.
	part1Obj := pri.partition(part1)
	require.NotNil(t, part1Obj)
	err = pri.withLinearizableRead(ctx, part1, ep1, func(p *queueGroupPartition) error {
		p.mu.Lock()
		p.freezeFencing = true
		p.mu.Unlock()
		return stqueue.ErrNotFound
	})
	part1Obj.mu.Lock()
	part1Obj.freezeFencing = false
	part1Obj.mu.Unlock()
	require.ErrorIs(t, err, ErrPartFrozen, "mid-read freeze must take precedence over fn ErrNotFound")

	err = pri.withLinearizableRead(ctx, part1, ep1, func(p *queueGroupPartition) error {
		p.mu.Lock()
		p.reclaimFencing = true
		p.mu.Unlock()
		return stqueue.ErrNotFound
	})
	part1Obj.mu.Lock()
	part1Obj.reclaimFencing = false
	part1Obj.mu.Unlock()
	require.ErrorIs(t, err, ErrPartReclaimed, "mid-read reclaim must take precedence over fn ErrNotFound")

	// Stale epoch (request ep1 when unfreeze bumps to ep2):
	_, err = pri.FreezePartition(ctx, PartFreezeReq{PartitionID: part2, ExpectedEpoch: ep1})
	require.NoError(t, err)
	_, err = pri.GetItem(ctx, part2, ep1, missingKey)
	require.ErrorIs(t, err, ErrPartFrozen)
	_, err = pri.ClaimWork(ctx, part2, ep1, stqueue.ClaimWorkReq{MaxItems: 1})
	require.ErrorIs(t, err, ErrPartFrozen)

	_, err = pri.UnfreezePartition(ctx, PartUnfreezeReq{
		PartitionID:   part2,
		ExpectedEpoch: ep1,
		NewEpoch:      ep2,
	})
	require.NoError(t, err)
	rf3.markCPActivated(part2, ep2)

	_, err = pri.GetItem(ctx, part2, ep1, missingKey)
	require.ErrorIs(t, err, ErrPartStaleEpoch)
	_, err = pri.ClaimWork(ctx, part2, ep1, stqueue.ClaimWorkReq{MaxItems: 1})
	require.ErrorIs(t, err, ErrPartStaleEpoch)

	// Reclaimed:
	_, err = pri.ReclaimPartition(ctx, PartReclaimReq{PartitionID: part2, ReclaimBelowEpoch: ep2 + 1})
	require.NoError(t, err)
	_, err = pri.GetItem(ctx, part2, ep2, missingKey)
	require.ErrorIs(t, err, ErrPartReclaimed)
	_, err = pri.ClaimWork(ctx, part2, ep2, stqueue.ClaimWorkReq{MaxItems: 1})
	require.ErrorIs(t, err, ErrPartReclaimed)

	// Follower (NotPrimary) + stepped-down SyncReadyHub guard:
	f1 := rf3.followerNodes()[0].group
	_, err = f1.GetItem(ctx, part1, ep1, missingKey)
	require.ErrorIs(t, err, queuev2.ErrNotPrimary)
	_, err = f1.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{MaxItems: 1})
	require.True(t, errors.Is(err, ErrNotPrimary) || errors.Is(err, queuev2.ErrNotPrimary))

	// Fenced:
	_, _, _, err = pri.Fence()
	require.NoError(t, err)
	_, err = pri.GetItem(ctx, part1, ep1, missingKey)
	require.True(t, errors.Is(err, engine.ErrFenced) || errors.Is(err, queuev2.ErrNotPrimary))
	_, err = pri.ClaimWork(ctx, part1, ep1, stqueue.ClaimWorkReq{MaxItems: 1})
	require.True(t, errors.Is(err, engine.ErrFenced) || errors.Is(err, stqueue.ErrFenced) || errors.Is(err, ErrNotPrimary))

	// P1-7: SyncReadyHub on stepped-down/fenced node must not populate ReadyHub.
	sharedHub.SyncReady(nil)
	require.NoError(t, pri.SyncReadyHub(ctx))
	require.Equal(t, 0, sharedHub.Len(), "fenced/stepped-down SyncReadyHub must not populate ReadyHub")
}

// TestQueueGroupGroupStatsIgnoresUnCPActivatedPartition verifies P1: an
// un-reclaimed StateActive target orphan (p.active == true at localEpoch but
// cpActivatedEpoch < localEpoch, e.g. after Step 6a ActivateDest followed by
// RecoverDeadDest rollback) must never double-count backlog/inprog/cold stats
// in QueueGroup.GroupStats().
func TestQueueGroupGroupStatsIgnoresUnCPActivatedPartition(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Unix(1_766_000_000, 0))
	rf3 := newTestRF3QueueGroup(t, 205, clk, testQGroupOpts{
		directColdLeadMS: 60_000,
		hotHeadMaxItems:  4,
	}, 2050)
	pri := rf3.primaryNode().group

	const (
		part1 partition.PartitionID    = 1
		part2 partition.PartitionID    = 2
		ep1   partition.OwnershipEpoch = 1
	)
	require.NoError(t, pri.InitPartition(ctx, part1, ep1))
	require.NoError(t, pri.InitPartition(ctx, part2, ep1))
	rf3.markCPActivated(part1, ep1)
	rf3.markCPActivated(part2, ep1)

	ptr1 := makeScopedTestPtr(1, 1, 1, 1, 10)
	ptr2 := makeScopedTestPtr(2, 2, 2, 2, 20)
	nowMS := clk.NowMS()

	for i := range 2 {
		_, err := pri.Enqueue(ctx, part1, ep1, stqueue.EnqueueReq{
			Pointer: ptr1,
			ItemID:  fmt.Appendf(nil, "p1-hot-%d", i),
			GroupID: makeTestKey16(1),
			AtMS:    nowMS,
			Payload: []byte("p1-payload"),
		})
		require.NoError(t, err)
	}
	for i := range 3 {
		_, err := pri.Enqueue(ctx, part2, ep1, stqueue.EnqueueReq{
			Pointer: ptr2,
			ItemID:  fmt.Appendf(nil, "p2-hot-%d", i),
			GroupID: makeTestKey16(2),
			AtMS:    nowMS,
			Payload: []byte("p2-payload"),
		})
		require.NoError(t, err)
	}
	// Also put one cold item and one in-progress item on part2.
	_, err := pri.Enqueue(ctx, part2, ep1, stqueue.EnqueueReq{
		Pointer: ptr2,
		ItemID:  []byte("p2-cold-0"),
		GroupID: makeTestKey16(2),
		AtMS:    nowMS + 120_000,
		Payload: []byte("p2-cold-payload"),
	})
	require.NoError(t, err)
	clm, err := pri.ClaimBatch(ctx, part2, ep1, queuev2.ClaimBatchReq{
		Pointer:     ptr2,
		MaxItems:    1,
		LeaseTTLMS:  10_000,
		Provisional: false,
		ClientID:    "w1",
	})
	require.NoError(t, err)
	require.Len(t, clm.Items, 1)

	st1, err := pri.Stats(ctx, part1, ep1)
	require.NoError(t, err)
	st2, err := pri.Stats(ctx, part2, ep1)
	require.NoError(t, err)
	require.Greater(t, st2.BacklogSize, int64(0))
	require.Greater(t, st2.ColdItemCount, int64(0))
	require.Greater(t, st2.InProgCount, int64(0))

	// Both CP-activated: GroupStats sums both partitions.
	gsBoth := pri.GroupStats()
	require.Equal(t, st1.BacklogSize+st2.BacklogSize, gsBoth.BacklogSize)
	require.Equal(t, st1.ColdItemCount+st2.ColdItemCount, gsBoth.ColdItemCount)
	require.Equal(t, st1.InProgCount+st2.InProgCount, gsBoth.InProgCount)

	// Simulate un-CP-activated StateActive target orphan on part2 (localEpoch=2,
	// active=true, cpActivatedEpoch=0).
	p2 := pri.partition(part2)
	require.NotNil(t, p2)
	p2.mu.Lock()
	p2.localEpoch = 2
	p2.active = true
	p2.cpActivatedEpoch = 0
	p2.mu.Unlock()

	gsOrphanExcluded := pri.GroupStats()
	require.Equal(t, st1.BacklogSize, gsOrphanExcluded.BacklogSize, "un-CP-activated partition must not double-count backlog")
	require.Equal(t, st1.ColdItemCount, gsOrphanExcluded.ColdItemCount, "un-CP-activated partition must not double-count cold items")
	require.Equal(t, st1.InProgCount, gsOrphanExcluded.InProgCount, "un-CP-activated partition must not double-count in-prog items")

	// Once CP confirms OwnerActivated at epoch 2, part2 is counted again.
	p2.mu.Lock()
	p2.cpActivatedEpoch = 2
	p2.mu.Unlock()
	gsRestored := pri.GroupStats()
	require.Equal(t, st1.BacklogSize+st2.BacklogSize, gsRestored.BacklogSize)
	require.Equal(t, st1.ColdItemCount+st2.ColdItemCount, gsRestored.ColdItemCount)
	require.Equal(t, st1.InProgCount+st2.InProgCount, gsRestored.InProgCount)
}

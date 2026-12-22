package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/stretchr/testify/require"
)

func moveQueuePartitionForTest(
	t *testing.T,
	ctx context.Context,
	tc *queueV2TCPCluster,
	partID partition.PartitionID,
	dstGroup uint32,
	reconcileNodes bool,
) *Table {
	t.Helper()
	health := NewControllerPartitionHealth(tc.ctrl)
	moveClient := NewTransportPartitionMoveClient(tc.coord.Table, tc.clientTr)
	orch := NewPartitionMoveOrchestrator(tc.coord, moveClient, health, PartitionMoveConfig{
		SnapChunkBytes: 32 << 10,
		TailFetchBytes: 64 << 10,
	})

	startTbl := tc.coord.Table()
	rowBefore, ok := startTbl.Partition(partID)
	require.True(t, ok)
	_, err := tc.coord.Propose(ctx, Command{
		Type:                   CmdPartitionStartMigration,
		PartitionID:            partID,
		ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
		TargetGroupID:          dstGroup,
	})
	require.NoError(t, err)

	moveDone := false
	for step := range 128 {
		curTbl := tc.coord.Table()
		done, stepErr := orch.StepPartitionMove(ctx, uint64(step+1), curTbl, partID)
		if stepErr != nil {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if done {
			moveDone = true
			break
		}
	}
	require.True(t, moveDone, "live partition move must complete")
	finalTbl := tc.coord.Table()
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, dstGroup, rowAfter.OwnerGroupID)
	require.True(t, rowAfter.OwnerActivated)
	require.Nil(t, rowAfter.Migration)

	if reconcileNodes {
		for _, nid := range tc.nodeOrder {
			require.NoError(t, tc.nodes[nid].ReconcileTable(ctx, finalTbl))
		}
	}
	return finalTbl
}

func TestQueueLeaseLogicalTokenCodecRoundTrip(t *testing.T) {
	hdr := ClientHeader{
		ShardID:        17,
		Epoch:          5,
		TableVersion:   23,
		PartitionID:    1009,
		OwnershipEpoch: 3,
	}
	ptr := testQueuePointer(4)
	gid := testBytes16(0x41)
	itemHash1 := stqueue.HashItemID([]byte("logical-lease-item-1"))
	itemHash2 := stqueue.HashItemID([]byte("logical-lease-item-2"))

	replRaw, err := stqueue.FormatLocalReplicatedToken(4242)
	require.NoError(t, err)
	volRaw, err := stqueue.FormatLocalVolatileToken(7, 9001)
	require.NoError(t, err)

	replLogical := stqueue.LogicalLeaseToken{
		PartitionID:    1009,
		OwnershipEpoch: 2,
		Token:          replRaw,
	}
	volLogical := stqueue.LogicalLeaseToken{
		PartitionID:    1009,
		OwnershipEpoch: 3,
		Token:          volRaw,
	}
	require.True(t, replLogical.IsValid())
	require.True(t, volLogical.IsValid())

	// Verify exact 16-byte big-endian layout matches LogicalLeaseToken.MarshalBinary.
	wantBin, err := replLogical.MarshalBinary()
	require.NoError(t, err)
	require.Len(t, wantBin, stqueue.LogicalLeaseTokenWireSize)

	ackWire, err := EncodeQueueAckLeaseReq(QueueAckLeaseReq{
		Header: hdr,
		Req: stqueue.AckLeaseReq{
			ItemIDHash:       itemHash1,
			LeaseToken:       (uint64(17) << 44) | 1,
			LogicalToken:     replLogical,
			ClientID:         "worker-1",
			IdempotencyTTLMS: 10_000,
		},
	})
	require.NoError(t, err)
	logicalOff := queueClientHeaderSize + queueItemKeyWireSize + 8
	require.Equal(t, wantBin, ackWire[logicalOff:logicalOff+stqueue.LogicalLeaseTokenWireSize])

	// Verify zero LogicalToken encodes as 16 zero bytes for legacy compatibility.
	legacyAckWire, err := EncodeQueueAckLeaseReq(QueueAckLeaseReq{
		Header: hdr,
		Req: stqueue.AckLeaseReq{
			ItemIDHash: itemHash1,
			LeaseToken: (uint64(17) << 44) | 1,
		},
	})
	require.NoError(t, err)
	require.Equal(t, make([]byte, stqueue.LogicalLeaseTokenWireSize), legacyAckWire[logicalOff:logicalOff+stqueue.LogicalLeaseTokenWireSize])

	t.Run("ClaimBatchResp", func(t *testing.T) {
		in := QueueClaimBatchResp{
			Resp: stqueue.ClaimBatchResp{
				RemainingCount: 2,
				NextAtMS:       1_766_000_001_000,
				Items: []stqueue.ClaimedItem{
					{
						Pointer:          ptr,
						ItemID:           []byte("item-repl"),
						ItemIDHash:       itemHash1,
						GroupID:          gid,
						AtMS:             1_766_000_000_000,
						Payload:          []byte("p1"),
						LeaseToken:       (uint64(17) << 44) | 1,
						LogicalToken:     replLogical,
						LeaseExpiresAtMS: 1_766_000_030_000,
						ClientID:         "w1",
					},
					{
						Pointer:          ptr,
						ItemID:           []byte("item-vol"),
						ItemIDHash:       itemHash2,
						GroupID:          gid,
						AtMS:             1_766_000_000_500,
						Payload:          []byte("p2"),
						LeaseToken:       (uint64(17) << 44) | 2,
						LogicalToken:     volLogical,
						LeaseExpiresAtMS: 1_766_000_002_500,
						ClientID:         "w1",
						Provisional:      true,
					},
				},
			},
		}
		b, err := EncodeQueueClaimBatchResp(in)
		require.NoError(t, err)
		got, err := DecodeQueueClaimBatchResp(b)
		require.NoError(t, err)
		require.True(t, reflect.DeepEqual(got, in))
		assertTruncatedAndTrailing(t, "QueueClaimBatchResp/logical", b, DecodeQueueClaimBatchResp)
	})

	t.Run("ClaimWorkAndClaimWorkNodeResp", func(t *testing.T) {
		cw := QueueClaimWorkResp{
			Resp: stqueue.ClaimWorkResp{
				Pointer:        ptr,
				RemainingCount: 1,
				Priority:       100,
				Items: []stqueue.ClaimedItem{{
					Pointer:          ptr,
					ItemID:           []byte("cw-1"),
					ItemIDHash:       itemHash1,
					GroupID:          gid,
					LeaseToken:       (uint64(17) << 44) | 3,
					LogicalToken:     volLogical,
					LeaseExpiresAtMS: 1_766_000_002_000,
					Provisional:      true,
				}},
			},
		}
		b, err := EncodeQueueClaimWorkResp(cw)
		require.NoError(t, err)
		got, err := DecodeQueueClaimWorkResp(b)
		require.NoError(t, err)
		require.True(t, reflect.DeepEqual(got, cw))
		assertTruncatedAndTrailing(t, "QueueClaimWorkResp/logical", b, DecodeQueueClaimWorkResp)

		cwn := QueueClaimWorkNodeResp{
			Resp: stqueue.ClaimWorkNodeResp{
				ShardID:           17,
				PrimaryShardCount: 2,
				Resp:              cw.Resp,
			},
		}
		nb, err := EncodeQueueClaimWorkNodeResp(cwn)
		require.NoError(t, err)
		gotN, err := DecodeQueueClaimWorkNodeResp(nb)
		require.NoError(t, err)
		require.True(t, reflect.DeepEqual(gotN, cwn))
		assertTruncatedAndTrailing(t, "QueueClaimWorkNodeResp/logical", nb, DecodeQueueClaimWorkNodeResp)
	})

	t.Run("SingleAndBatchLeaseReqs", func(t *testing.T) {
		assertCodecRoundTrip(t, "ConfirmLeaseReq", QueueConfirmLeaseReq{
			Header: hdr,
			Req: stqueue.ConfirmLeaseReq{
				ItemIDHash:   itemHash1,
				LeaseToken:   (uint64(17) << 44) | 1,
				LogicalToken: volLogical,
				LeaseTTLMS:   30_000,
				ClientID:     "w1",
			},
		}, EncodeQueueConfirmLeaseReq, DecodeQueueConfirmLeaseReq)

		assertCodecRoundTrip(t, "ExtendLeaseReq", QueueExtendLeaseReq{
			Header: hdr,
			Req: stqueue.ExtendLeaseReq{
				ItemIDHash:    itemHash1,
				LeaseToken:    (uint64(17) << 44) | 1,
				LogicalToken:  replLogical,
				NewLeaseTTLMS: 45_000,
				Confirm:       true,
				ClientID:      "w1",
			},
		}, EncodeQueueExtendLeaseReq, DecodeQueueExtendLeaseReq)

		assertCodecRoundTrip(t, "AckLeaseReq", QueueAckLeaseReq{
			Header: hdr,
			Req: stqueue.AckLeaseReq{
				ItemIDHash:       itemHash1,
				LeaseToken:       (uint64(17) << 44) | 1,
				LogicalToken:     replLogical,
				ClientID:         "w1",
				IdempotencyTTLMS: 60_000,
			},
		}, EncodeQueueAckLeaseReq, DecodeQueueAckLeaseReq)

		flags := uint16(5)
		attempt := uint32(2)
		assertCodecRoundTrip(t, "RequeueReq", QueueRequeueReq{
			Header: hdr,
			Req: stqueue.RequeueReq{
				ItemIDHash:     itemHash1,
				LeaseToken:     (uint64(17) << 44) | 1,
				LogicalToken:   replLogical,
				NewAtMS:        1_766_000_050_000,
				NewPointer:     &ptr,
				Flags:          &flags,
				Attempt:        &attempt,
				Payload:        []byte("updated"),
				ReplacePayload: true,
				ClientID:       "w1",
			},
		}, EncodeQueueRequeueReq, DecodeQueueRequeueReq)

		assertCodecRoundTrip(t, "CommitLeaseReq", QueueCommitLeaseReq{
			Header: hdr,
			Req: stqueue.CommitLeaseReq{
				Ack: stqueue.AckLeaseReq{
					ItemIDHash:   itemHash1,
					LeaseToken:   (uint64(17) << 44) | 1,
					LogicalToken: replLogical,
					ClientID:     "w1",
				},
				Next: []stqueue.EnqueueReq{{
					Pointer: ptr,
					ItemID:  []byte("next-1"),
					GroupID: gid,
					AtMS:    1_766_000_010_000,
					Payload: []byte("next-p"),
				}},
			},
		}, EncodeQueueCommitLeaseReq, DecodeQueueCommitLeaseReq)

		assertCodecRoundTrip(t, "ConfirmLeaseBatchReq", QueueConfirmLeaseBatchReq{
			Header: hdr,
			Req: stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{
					{ItemIDHash: itemHash1, LeaseToken: (uint64(17) << 44) | 1, LogicalToken: volLogical, LeaseTTLMS: 10_000, ClientID: "w1"},
					{ItemIDHash: itemHash2, LeaseToken: (uint64(17) << 44) | 2, LeaseTTLMS: 10_000},
				},
				Park: &stqueue.ConfirmLeasePark{Pointer: ptr, TTLMS: 5_000},
			},
		}, EncodeQueueConfirmLeaseBatchReq, DecodeQueueConfirmLeaseBatchReq)

		assertCodecRoundTrip(t, "AckLeaseBatchReq", QueueAckLeaseBatchReq{
			Header: hdr,
			Req: stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{
					{ItemIDHash: itemHash1, LeaseToken: (uint64(17) << 44) | 1, LogicalToken: replLogical, ClientID: "w1"},
					{ItemIDHash: itemHash2, LeaseToken: (uint64(17) << 44) | 2, IdempotencyTTLMS: 5_000},
				},
			},
		}, EncodeQueueAckLeaseBatchReq, DecodeQueueAckLeaseBatchReq)

		assertCodecRoundTrip(t, "UnclaimAndParkReq", QueueUnclaimAndParkReq{
			Header: hdr,
			Req: stqueue.UnclaimAndParkReq{
				Pointer: ptr,
				Items: []stqueue.AckLeaseReq{
					{ItemIDHash: itemHash1, LeaseToken: (uint64(17) << 44) | 1, LogicalToken: replLogical, ClientID: "w1"},
				},
				ParkTTLMS:   5_000,
				RequeueAtMS: 1_766_000_020_000,
				ClientID:    "w1",
			},
		}, EncodeQueueUnclaimAndParkReq, DecodeQueueUnclaimAndParkReq)

		assertCodecRoundTrip(t, "GetItemResp", QueueGetItemResp{
			Item: stqueue.StoredItem{
				Pointer:          ptr,
				ItemID:           []byte("stored-1"),
				ItemIDHash:       itemHash1,
				GroupID:          gid,
				InProgress:       true,
				LeaseToken:       (uint64(17) << 44) | 1,
				LogicalToken:     replLogical,
				LeaseExpiresAtMS: 1_766_000_030_000,
				ClientID:         "w1",
				Location:         stqueue.ItemLocInProg,
			},
		}, EncodeQueueGetItemResp, DecodeQueueGetItemResp)
	})

	t.Run("RejectsUint32Overflow", func(t *testing.T) {
		badPart := stqueue.LogicalLeaseToken{
			PartitionID:    stqueue.MaxLogicalLeasePartitionID + 1,
			OwnershipEpoch: 1,
			Token:          replRaw,
		}
		_, err := EncodeQueueAckLeaseReq(QueueAckLeaseReq{
			Header: hdr,
			Req:    stqueue.AckLeaseReq{ItemIDHash: itemHash1, LogicalToken: badPart},
		})
		require.ErrorIs(t, err, ErrInvalidMessage)

		badEpoch := stqueue.LogicalLeaseToken{
			PartitionID:    1,
			OwnershipEpoch: stqueue.MaxLogicalLeaseOwnershipEpoch + 1,
			Token:          replRaw,
		}
		_, err = EncodeQueueConfirmLeaseReq(QueueConfirmLeaseReq{
			Header: hdr,
			Req:    stqueue.ConfirmLeaseReq{ItemIDHash: itemHash1, LogicalToken: badEpoch},
		})
		require.ErrorIs(t, err, ErrInvalidMessage)
	})

	// Also verify big-endian decoding directly on raw bytes.
	raw := make([]byte, stqueue.LogicalLeaseTokenWireSize)
	binary.BigEndian.PutUint32(raw[0:4], uint32(replLogical.PartitionID))
	binary.BigEndian.PutUint32(raw[4:8], uint32(replLogical.OwnershipEpoch))
	binary.BigEndian.PutUint64(raw[8:16], replLogical.Token)
	r := newBinReader(raw)
	dec, err := r.getLogicalLeaseToken()
	require.NoError(t, err)
	require.Equal(t, replLogical, dec)
}

// TestQueueLeaseOpsAcrossLivePartitionMove verifies that leases claimed and
// confirmed before a live partition move (G1 -> G2) carry 16-byte
// LogicalLeaseTokens on the wire and transparently route ExtendLease, AckLease,
// Requeue, CommitLease, ConfirmLeaseBatch, AckLeaseBatch, and UnclaimAndPark to
// G2 after the move (including via stale client tables), while rejecting
// invalid, wrong-epoch, future-epoch, and expired tokens cleanly.
func TestQueueLeaseOpsAcrossLivePartitionMove(t *testing.T) {
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: 2,
		rf:             3,
		clk:            clk,
	})
	ctx := context.Background()

	tbl := tc.coord.Table()
	require.Len(t, tbl.QueueShardIDs, 2)
	srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	srcParts := tbl.PartitionsForGroup(srcGroup)
	require.Len(t, srcParts, 1)
	partID := srcParts[0].PartitionID

	health := NewControllerPartitionHealth(tc.ctrl)
	queueTCPWaitUntil(t, 10*time.Second, "both queue groups healthy", func() bool {
		cur := tc.coord.Table()
		return health.IsGroupHealthyTarget(cur, srcGroup) && health.IsGroupHealthyTarget(cur, dstGroup)
	})

	// Create a second client whose cached table stays pinned to pre-move V1 until
	// redirected by G1 after the move.
	staleClient, err := NewClient(ClientConfig{
		Transport:   tc.clientTr,
		Coordinator: tc.coord,
		Clock:       clk,
	})
	require.NoError(t, err)
	defer func() { _ = staleClient.Close() }()
	_, err = staleClient.RefreshTable(ctx)
	require.NoError(t, err)

	srcScope := findQueueGroupForShard(t, tbl, srcGroup, 0xA401)
	dstScope := findQueueGroupForShard(t, tbl, dstGroup, 0xA402)
	ptrMain := makeQueuePointerForGroup(srcScope, 1, 1)
	ptrAlt := makeQueuePointerForGroup(srcScope, 2, 2)
	ptrUnclaim := makeQueuePointerForGroup(srcScope, 3, 3)
	ptrClaimWork := makeQueuePointerForGroup(srcScope, 4, 4)
	ptrDstNative := makeQueuePointerForGroup(dstScope, 1, 1)
	grpID := makeQueueV2Scope16(0xA410, 1)
	nowMS := clk.NowMS()

	// Enqueue 5 items on ptrMain (for Extend+Ack, Requeue, CommitLease, and Confirm/AckBatch x2),
	// 1 item on ptrUnclaim (for UnclaimAndPark), and 1 item on ptrClaimWork (for ClaimWork).
	for i := range 5 {
		_, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptrMain,
			ItemID:  fmt.Appendf(nil, "move-lease-main-%d", i),
			GroupID: grpID,
			AtMS:    nowMS + int64(i),
			Payload: fmt.Appendf(nil, "payload-main-%d", i),
		})
		require.NoError(t, err)
	}
	_, err = tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrUnclaim,
		ItemID:  []byte("move-lease-unclaim"),
		GroupID: grpID,
		AtMS:    nowMS,
		Payload: []byte("payload-unclaim"),
	})
	require.NoError(t, err)

	// Claim & confirm all 5 items on ptrMain BEFORE the move (on G1, epoch 1).
	cbMain, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrMain,
		MaxItems:    5,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "pre-move-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbMain.Items, 5)
	for i, it := range cbMain.Items {
		require.True(t, it.LogicalToken.IsValid(), "item %d must carry valid LogicalToken", i)
		require.Equal(t, partID, it.LogicalToken.PartitionID)
		require.Equal(t, partition.OwnershipEpoch(1), it.LogicalToken.OwnershipEpoch)
		require.Equal(t, srcGroup, stqueue.ShardIDFromLeaseToken(it.LeaseToken))
	}
	confItems := make([]stqueue.ConfirmLeaseReq, len(cbMain.Items))
	for i, it := range cbMain.Items {
		confItems[i] = stqueue.ConfirmLeaseReq{
			ItemIDHash:   it.ItemIDHash,
			LeaseToken:   it.LeaseToken,
			LogicalToken: it.LogicalToken,
			LeaseTTLMS:   30_000,
			ClientID:     "pre-move-worker",
		}
	}
	confResp, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{Items: confItems})
	require.NoError(t, err)
	require.Len(t, confResp.Results, 5)
	for i, r := range confResp.Results {
		require.NoError(t, r.Err, "pre-move confirm %d", i)
	}

	// Non-provisional claim on ptrUnclaim BEFORE the move.
	cbUnclaim, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrUnclaim,
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		Provisional: false,
		ClientID:    "pre-move-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbUnclaim.Items, 1)
	require.True(t, cbUnclaim.Items[0].LogicalToken.IsValid())
	require.Equal(t, partID, cbUnclaim.Items[0].LogicalToken.PartitionID)

	// ClaimWork on srcGroup BEFORE the move.
	_, err = tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrClaimWork,
		ItemID:  []byte("move-lease-cw"),
		GroupID: grpID,
		AtMS:    nowMS,
		Payload: []byte("payload-cw"),
	})
	require.NoError(t, err)
	cwResp, err := tc.client.QueueClaimWork(ctx, srcGroup, stqueue.ClaimWorkReq{
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "pre-move-cw",
		MaxWait:     2 * time.Second,
	})
	require.NoError(t, err)
	require.Len(t, cwResp.Items, 1)
	cwItem := cwResp.Items[0]
	require.True(t, cwItem.LogicalToken.IsValid())
	require.Equal(t, partID, cwItem.LogicalToken.PartitionID)
	_, err = tc.client.QueueConfirmLease(ctx, stqueue.ConfirmLeaseReq{
		ItemIDHash:   cwItem.ItemIDHash,
		LeaseToken:   cwItem.LeaseToken,
		LogicalToken: cwItem.LogicalToken,
		LeaseTTLMS:   30_000,
		ClientID:     "pre-move-cw",
	})
	require.NoError(t, err)

	// Also enqueue & claim 1 native item on dstGroup (for mixed multi-partition batch tests after move).
	_, err = tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: ptrDstNative,
		ItemID:  []byte("dst-native-item"),
		GroupID: grpID,
		AtMS:    nowMS,
		Payload: []byte("dst-native-payload"),
	})
	require.NoError(t, err)
	cbNative, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
		Pointer:     ptrDstNative,
		MaxItems:    1,
		LeaseTTLMS:  30_000,
		Provisional: true,
		ClientID:    "native-worker",
	})
	require.NoError(t, err)
	require.Len(t, cbNative.Items, 1)
	nativeItem := cbNative.Items[0]
	require.True(t, nativeItem.LogicalToken.IsValid())
	require.NotEqual(t, partID, nativeItem.LogicalToken.PartitionID)

	// Now execute the live partition move: partID moves G1 (srcGroup) -> G2 (dstGroup), epoch 1 -> 2!
	finalTbl := moveQueuePartitionForTest(t, ctx, tc, partID, dstGroup, true)
	rowAfter, ok := finalTbl.Partition(partID)
	require.True(t, ok)
	require.Equal(t, partition.OwnershipEpoch(2), rowAfter.OwnershipEpoch)

	// Verify GetItem on G2 also returns valid LogicalToken matching the migrated lease.
	storedItem, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: cbMain.Items[0].ItemIDHash,
		Pointer:    &ptrMain,
	})
	require.NoError(t, err)
	require.Equal(t, cbMain.Items[0].LogicalToken, storedItem.LogicalToken)

	// 1) ExtendLease + AckLease on item[0] through staleClient (cached table still says G1!).
	// Note LeaseToken STILL has srcGroup in its upper 20 bits, proving LogicalToken drives routing!
	expMS, err := staleClient.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    cbMain.Items[0].ItemIDHash,
		LeaseToken:    cbMain.Items[0].LeaseToken,
		LogicalToken:  cbMain.Items[0].LogicalToken,
		NewLeaseTTLMS: 60_000,
		ClientID:      "post-move-worker",
	})
	require.NoError(t, err)
	require.Greater(t, expMS, nowMS)

	// Negative check BEFORE acking item[0]: wrong/invalid/future epochs must fail cleanly.
	zeroEpochTok := cbMain.Items[0].LogicalToken
	zeroEpochTok.OwnershipEpoch = 0
	_, err = tc.client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    cbMain.Items[0].ItemIDHash,
		LogicalToken:  zeroEpochTok,
		NewLeaseTTLMS: 10_000,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidLease)

	wrongEpochTok := cbMain.Items[0].LogicalToken
	wrongEpochTok.OwnershipEpoch = rowAfter.OwnershipEpoch // epoch 2 != granted epoch 1
	_, err = tc.client.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    cbMain.Items[0].ItemIDHash,
		LogicalToken:  wrongEpochTok,
		NewLeaseTTLMS: 10_000,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidLease)

	futureEpochTok := cbMain.Items[0].LogicalToken
	futureEpochTok.OwnershipEpoch = rowAfter.OwnershipEpoch + 50
	shortClient, err := NewClient(ClientConfig{
		Transport:    tc.clientTr,
		Coordinator:  tc.coord,
		Clock:        clk,
		MaxRetries:   1,
		RetryBackoff: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	defer func() { _ = shortClient.Close() }()
	_, err = shortClient.QueueExtendLease(ctx, stqueue.ExtendLeaseReq{
		ItemIDHash:    cbMain.Items[0].ItemIDHash,
		LogicalToken:  futureEpochTok,
		NewLeaseTTLMS: 10_000,
	})
	require.ErrorIs(t, err, ErrPartFutureEpoch)

	// Ack item[0] on G2 via staleClient (even with LeaseToken == 0, purely LogicalToken).
	require.NoError(t, staleClient.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:   cbMain.Items[0].ItemIDHash,
		LogicalToken: cbMain.Items[0].LogicalToken,
		ClientID:     "post-move-worker",
	}))
	// Re-acking already-acked item fails cleanly with ErrInvalidLease.
	err = tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
		ItemIDHash:   cbMain.Items[0].ItemIDHash,
		LogicalToken: cbMain.Items[0].LogicalToken,
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidLease)

	// 2) Requeue item[1] on G2 (in-place on ptrMain + ReplacePayload); NewPointer rejected with ErrInvalidArg.
	err = tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash:     cbMain.Items[1].ItemIDHash,
		LeaseToken:     cbMain.Items[1].LeaseToken,
		LogicalToken:   cbMain.Items[1].LogicalToken,
		NewAtMS:        nowMS,
		NewPointer:     &ptrAlt,
		Payload:        []byte("requeued-on-g2"),
		ReplacePayload: true,
		ClientID:       "post-move-worker",
	})
	require.ErrorIs(t, err, stqueue.ErrInvalidArg)
	require.NoError(t, tc.client.QueueRequeue(ctx, stqueue.RequeueReq{
		ItemIDHash:     cbMain.Items[1].ItemIDHash,
		LeaseToken:     cbMain.Items[1].LeaseToken,
		LogicalToken:   cbMain.Items[1].LogicalToken,
		NewAtMS:        nowMS,
		Payload:        []byte("requeued-on-g2"),
		ReplacePayload: true,
		ClientID:       "post-move-worker",
	}))
	requeuedGot, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: cbMain.Items[1].ItemIDHash,
		Pointer:    &ptrMain,
	})
	require.NoError(t, err)
	require.Equal(t, []byte("requeued-on-g2"), requeuedGot.Payload)
	require.Equal(t, ptrMain, requeuedGot.Pointer)

	// 3) CommitLease item[2] on G2 atomically enqueuing a follow-up item on partID.
	commitRes, err := tc.client.QueueCommitLease(ctx, stqueue.CommitLeaseReq{
		Ack: stqueue.AckLeaseReq{
			ItemIDHash:   cbMain.Items[2].ItemIDHash,
			LeaseToken:   cbMain.Items[2].LeaseToken,
			LogicalToken: cbMain.Items[2].LogicalToken,
			ClientID:     "post-move-worker",
		},
		Next: []stqueue.EnqueueReq{{
			Pointer: ptrMain,
			ItemID:  []byte("followup-from-commit-on-g2"),
			GroupID: grpID,
			AtMS:    nowMS,
			Payload: []byte("followup-payload"),
		}},
	})
	require.NoError(t, err)
	require.Len(t, commitRes, 1)
	followItem, err := tc.client.QueueGetItem(ctx, stqueue.GetItemReq{
		ItemIDHash: commitRes[0].ItemIDHash,
		Pointer:    &ptrMain,
	})
	require.NoError(t, err)
	require.Equal(t, []byte("followup-payload"), followItem.Payload)

	// 4) ConfirmLeaseBatch across BOTH migrated items (items[3], items[4] on partID)
	// AND dstGroup's native partition item (nativeItem) in a single call!
	batchConf, err := tc.client.QueueConfirmLeaseBatch(ctx, stqueue.ConfirmLeaseBatchReq{
		Items: []stqueue.ConfirmLeaseReq{
			{
				ItemIDHash:   cbMain.Items[3].ItemIDHash,
				LeaseToken:   cbMain.Items[3].LeaseToken,
				LogicalToken: cbMain.Items[3].LogicalToken,
				LeaseTTLMS:   30_000,
				ClientID:     "post-move-batch",
			},
			{
				ItemIDHash:   nativeItem.ItemIDHash,
				LeaseToken:   nativeItem.LeaseToken,
				LogicalToken: nativeItem.LogicalToken,
				LeaseTTLMS:   30_000,
				ClientID:     "native-worker",
			},
			{
				ItemIDHash:   cbMain.Items[4].ItemIDHash,
				LeaseToken:   cbMain.Items[4].LeaseToken,
				LogicalToken: cbMain.Items[4].LogicalToken,
				LeaseTTLMS:   30_000,
				ClientID:     "post-move-batch",
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, batchConf.Results, 3)
	for i, r := range batchConf.Results {
		require.NoError(t, r.Err, "post-move ConfirmLeaseBatch[%d]", i)
	}

	// 5) AckLeaseBatch across BOTH migrated items (items[3], items[4]) + nativeItem + ClaimWork item!
	batchAck, err := tc.client.QueueAckLeaseBatch(ctx, stqueue.AckLeaseBatchReq{
		Items: []stqueue.AckLeaseReq{
			{ItemIDHash: cbMain.Items[3].ItemIDHash, LeaseToken: cbMain.Items[3].LeaseToken, LogicalToken: cbMain.Items[3].LogicalToken},
			{ItemIDHash: nativeItem.ItemIDHash, LeaseToken: nativeItem.LeaseToken, LogicalToken: nativeItem.LogicalToken},
			{ItemIDHash: cbMain.Items[4].ItemIDHash, LeaseToken: cbMain.Items[4].LeaseToken, LogicalToken: cbMain.Items[4].LogicalToken},
			{ItemIDHash: cwItem.ItemIDHash, LeaseToken: cwItem.LeaseToken, LogicalToken: cwItem.LogicalToken},
		},
	})
	require.NoError(t, err)
	require.Len(t, batchAck.Results, 4)
	for i, r := range batchAck.Results {
		require.NoError(t, r.Err, "post-move AckLeaseBatch[%d]", i)
	}

	// 6) UnclaimAndPark rejects cross-partition Pointer vs LogicalToken immediately
	// with ErrInvalidArg, and direct RPC with Header.PartitionID != LogicalToken.PartitionID
	// rejects with ErrInvalidLease.
	crossErr := tc.client.QueueUnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer: ptrDstNative,
		Items: []stqueue.AckLeaseReq{{
			ItemIDHash:   cbUnclaim.Items[0].ItemIDHash,
			LeaseToken:   cbUnclaim.Items[0].LeaseToken,
			LogicalToken: cbUnclaim.Items[0].LogicalToken,
			ClientID:     "post-move-worker",
		}},
		ParkTTLMS: 10_000,
		ClientID:  "post-move-worker",
	})
	require.ErrorIs(t, crossErr, stqueue.ErrInvalidArg)

	dstPrimary := tc.nodes[finalTbl.Shards[dstGroup].Primary]
	mismatchReqBytes, err := EncodeQueueUnclaimAndParkReq(QueueUnclaimAndParkReq{
		Header: ClientHeader{
			ShardID:        dstGroup,
			PartitionID:    nativeItem.LogicalToken.PartitionID,
			OwnershipEpoch: 1,
		},
		Req: stqueue.UnclaimAndParkReq{
			Pointer: ptrDstNative,
			Items: []stqueue.AckLeaseReq{{
				ItemIDHash:   cbUnclaim.Items[0].ItemIDHash,
				LeaseToken:   cbUnclaim.Items[0].LeaseToken,
				LogicalToken: cbUnclaim.Items[0].LogicalToken,
				ClientID:     "post-move-worker",
			}},
			ParkTTLMS: 10_000,
			ClientID:  "post-move-worker",
		},
	})
	require.NoError(t, err)
	_, mismatchRespBytes, err := dstPrimary.HandleRPC(ctx, MsgQueueUnclaimAndPark, mismatchReqBytes)
	require.NoError(t, err)
	mismatchResp, err := DecodeQueueUnclaimAndParkResp(mismatchRespBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(mismatchResp.Err), stqueue.ErrInvalidLease)

	// 7) UnclaimAndPark on G2 using pre-move LogicalToken (with old srcGroup prefix in LeaseToken).
	require.NoError(t, tc.client.QueueUnclaimAndPark(ctx, stqueue.UnclaimAndParkReq{
		Pointer: ptrUnclaim,
		Items: []stqueue.AckLeaseReq{{
			ItemIDHash:   cbUnclaim.Items[0].ItemIDHash,
			LeaseToken:   cbUnclaim.Items[0].LeaseToken,
			LogicalToken: cbUnclaim.Items[0].LogicalToken,
			ClientID:     "post-move-worker",
		}},
		ParkTTLMS: 10_000,
		ClientID:  "post-move-worker",
	}))
	ins, found, err := tc.client.QueueInspectBucket(ctx, ptrUnclaim)
	require.NoError(t, err)
	require.True(t, found)
	require.True(t, ins.Parked)
}

// TestQueueClientFrozenRetryBudgetAndStaleNodeTable verifies:
//  1. ErrPartFrozen uses a dedicated frozen retry budget without burning
//     ClientConfig.MaxRetries and completes immediately upon unfreeze/redirect.
//  2. Frozen retry budget exhaustion returns ErrPartFrozen cleanly and respects
//     context cancellation.
//  3. Node Queue v2 handlers consult authoritative local QueueGroup partition
//     state BEFORE cached node table routing so a stale node table never
//     mis-rejects a locally owned partition or hides a local freeze/reclaim.
func TestNodeQueueV2FrozenRetryBudgetAndStaleNodeTable(t *testing.T) {
	ctx := context.Background()

	t.Run("FrozenRetryBudgetExceedsMaxRetriesAndRedirects", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 2,
			queuePartCount: 2,
			rf:             3,
			clk:            clk,
		})
		tbl := tc.coord.Table()
		srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
		partID := tbl.PartitionsForGroup(srcGroup)[0].PartitionID
		srcScope := findQueueGroupForShard(t, tbl, srcGroup, 0xF101)
		ptr := makeQueuePointerForGroup(srcScope, 1, 1)

		health := NewControllerPartitionHealth(tc.ctrl)
		queueTCPWaitUntil(t, 10*time.Second, "groups healthy", func() bool {
			cur := tc.coord.Table()
			return health.IsGroupHealthyTarget(cur, srcGroup) && health.IsGroupHealthyTarget(cur, dstGroup)
		})

		// Freeze partID on srcGroup's primary via a real started migration, then
		// finish the live move G1 -> G2 after 200ms (well past 2*10ms+20ms = 30ms
		// normal maxRetries budget).
		srcPrimary := tc.nodes[tbl.Shards[srcGroup].Primary]
		srcQG := srcPrimary.QueueGroup(srcGroup)
		require.NotNil(t, srcQG)

		moveClient := NewTransportPartitionMoveClient(tc.coord.Table, tc.clientTr)
		orch := NewPartitionMoveOrchestrator(tc.coord, moveClient, health, PartitionMoveConfig{
			SnapChunkBytes: 32 << 10,
			TailFetchBytes: 64 << 10,
		})
		rowBefore, ok := tbl.Partition(partID)
		require.True(t, ok)
		_, err := tc.coord.Propose(ctx, Command{
			Type:                   CmdPartitionStartMigration,
			PartitionID:            partID,
			ExpectedOwnershipEpoch: rowBefore.OwnershipEpoch,
			TargetGroupID:          dstGroup,
		})
		require.NoError(t, err)

		// Step the migration until the source partition is locally frozen
		// (before publishing the new owner).
		var stepNum uint64
		for stepNum < 64 {
			stepNum++
			_, stepErr := orch.StepPartitionMove(ctx, stepNum, tc.coord.Table(), partID)
			if stepErr != nil {
				time.Sleep(15 * time.Millisecond)
				continue
			}
			if srcQG.localPartitionInfo(partID).state == queueLocalPartFrozen {
				break
			}
		}
		require.Equal(t, queueLocalPartFrozen, srcQG.localPartitionInfo(partID).state, "source partition must be frozen")

		// Configure a client with very small MaxRetries (2) & RetryBackoff (10ms)
		// so normal retries would exhaust in ~30ms, while FrozenRetryBudget (5s)
		// lets the request survive the 200ms freeze window and redirect to G2!
		frozenClient, err := NewClient(ClientConfig{
			Transport:         tc.clientTr,
			Coordinator:       tc.coord,
			Clock:             clk,
			MaxRetries:        2,
			RetryBackoff:      10 * time.Millisecond,
			FrozenRetryBudget: 5 * time.Second,
		})
		require.NoError(t, err)
		defer func() { _ = frozenClient.Close() }()
		_, err = frozenClient.RefreshTable(ctx)
		require.NoError(t, err)

		// pause again after the new owner is published and before it is active.
		// no group accepts writes then, so the client must keep waiting.
		var moveCompleted atomic.Bool
		moveDoneCh := make(chan error, 1)
		go func() {
			time.Sleep(200 * time.Millisecond)
			publishPaused := false
			for i := 0; i < 128; i++ {
				if row, ok := tc.coord.Table().Partition(partID); ok && !row.OwnerActivated && !publishPaused {
					publishPaused = true
					time.Sleep(200 * time.Millisecond)
				}
				stepNum++
				done, stepErr := orch.StepPartitionMove(ctx, stepNum, tc.coord.Table(), partID)
				if stepErr != nil {
					time.Sleep(15 * time.Millisecond)
					continue
				}
				if done {
					finalTbl := tc.coord.Table()
					for _, nid := range tc.nodeOrder {
						_ = tc.nodes[nid].ReconcileTable(ctx, finalTbl)
					}
					moveCompleted.Store(true)
					moveDoneCh <- nil
					return
				}
			}
			moveDoneCh <- errors.New("partition move did not complete")
		}()

		enq, err := frozenClient.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("survived-freeze"),
			GroupID: makeQueueV2Scope16(0xF102, 1),
			AtMS:    clk.NowMS(),
			Payload: []byte("ok"),
		})
		require.NoError(t, err)
		require.NoError(t, <-moveDoneCh)
		require.True(t, moveCompleted.Load(), "enqueue must succeed after live move completes")
		require.NotZero(t, enq.LSN)

		// Now freeze partID on dstGroup and verify FrozenRetryBudget exhaustion
		// returns ErrPartFrozen cleanly without hanging.
		postTbl := tc.coord.Table()
		rowAfter, ok := postTbl.Partition(partID)
		require.True(t, ok)
		dstPrimary := tc.nodes[postTbl.Shards[dstGroup].Primary]
		dstQG := dstPrimary.QueueGroup(dstGroup)
		require.NotNil(t, dstQG)
		_, err = dstQG.FreezePartition(ctx, PartFreezeReq{
			PartitionID:   partID,
			ExpectedEpoch: rowAfter.OwnershipEpoch,
		})
		require.NoError(t, err)

		exhaustClient, err := NewClient(ClientConfig{
			Transport:         tc.clientTr,
			Coordinator:       tc.coord,
			Clock:             clk,
			MaxRetries:        2,
			RetryBackoff:      10 * time.Millisecond,
			FrozenRetryBudget: 120 * time.Millisecond,
		})
		require.NoError(t, err)
		defer func() { _ = exhaustClient.Close() }()
		_, err = exhaustClient.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("exhaust-freeze"),
			GroupID: makeQueueV2Scope16(0xF103, 1),
			AtMS:    clk.NowMS(),
			Payload: []byte("nope"),
		})
		require.ErrorIs(t, err, ErrPartFrozen)
	})

	t.Run("StaleNodeTableChecksAuthoritativeLocalQueueGroupFirst", func(t *testing.T) {
		clk := newOffsetWallClock()
		tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
			numNodes:       3,
			numQueueShards: 2,
			queuePartCount: 2,
			rf:             3,
			clk:            clk,
			// reports can replace the stale table below, so they stay off.  reports
			// also renew the primary leases, so the leases must outlive the test.
			leaseTTL: time.Minute,
			mutateNodeCfg: func(_ string, cfg *NodeConfig) {
				cfg.ReportInterval = 10 * time.Minute
			},
		})
		preTbl := tc.coord.Table().Clone()
		srcGroup, dstGroup := preTbl.QueueShardIDs[0], preTbl.QueueShardIDs[1]
		partID := preTbl.PartitionsForGroup(srcGroup)[0].PartitionID
		srcScope := findQueueGroupForShard(t, preTbl, srcGroup, 0xF201)
		ptr := makeQueuePointerForGroup(srcScope, 1, 1)
		grpID := makeQueueV2Scope16(0xF202, 1)

		health := NewControllerPartitionHealth(tc.ctrl)
		queueTCPWaitUntil(t, 10*time.Second, "groups healthy", func() bool {
			for _, nid := range tc.nodeOrder {
				_, _ = tc.nodes[nid].SendReport(ctx)
			}
			cur := tc.coord.Table()
			return health.IsGroupHealthyTarget(cur, srcGroup) && health.IsGroupHealthyTarget(cur, dstGroup)
		})

		// Move partID G1 -> G2 (epoch 1 -> 2) and reconcile nodes so G2 activates partID.
		postTbl := moveQueuePartitionForTest(t, ctx, tc, partID, dstGroup, true)
		rowAfter, ok := postTbl.Partition(partID)
		require.True(t, ok)
		require.Equal(t, dstGroup, rowAfter.OwnerGroupID)
		require.Equal(t, partition.OwnershipEpoch(2), rowAfter.OwnershipEpoch)

		// Refresh client BEFORE regressing dstPrimary's cached table so the client
		// has the real postTbl and routes to G2 with PartitionID=partID, OwnershipEpoch=2.
		_, err := tc.client.RefreshTable(ctx)
		require.NoError(t, err)

		// Now deliberately regress G2 primary's cached node table back to preTbl
		// (where partID is still listed under srcGroup at epoch 1), while G2's
		// local QueueGroup authoritatively hosts partID active at epoch 2.
		// Matching postTbl.Version keeps currentTable() pinned to staleTbl
		// without racing n.coord or triggering background table reconciliation.
		dstPrimary := tc.nodes[postTbl.Shards[dstGroup].Primary]
		staleTbl := preTbl.Clone()
		staleTbl.Version = postTbl.Version
		dstPrimary.tablePtr.Store(staleTbl)
		t.Cleanup(func() {
			dstPrimary.tablePtr.Store(postTbl)
		})

		// Enqueue, ClaimBatch, AckLease (LogicalToken), ParkBucket, WakeGroup, CancelPointer
		// must ALL succeed on G2 despite G2 holding a stale cached node table!
		enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("stale-node-table-item"),
			GroupID: grpID,
			AtMS:    clk.NowMS(),
			Payload: []byte("served-locally"),
		})
		require.NoError(t, err)
		require.NotZero(t, enq.LSN)

		cb, err := tc.client.QueueClaimBatch(ctx, stqueue.ClaimBatchReq{
			Pointer:     ptr,
			MaxItems:    1,
			LeaseTTLMS:  10_000,
			Provisional: false,
			ClientID:    "stale-tbl-worker",
		})
		require.NoError(t, err)
		require.Len(t, cb.Items, 1)
		require.NoError(t, tc.client.QueueAckLease(ctx, stqueue.AckLeaseReq{
			ItemIDHash:   cb.Items[0].ItemIDHash,
			LogicalToken: cb.Items[0].LogicalToken,
			ClientID:     "stale-tbl-worker",
		}))
		require.NoError(t, tc.client.QueueParkBucket(ctx, stqueue.ParkBucketReq{
			Pointer: ptr,
			TTLMS:   5_000,
		}))
		require.NoError(t, tc.client.QueueWakeGroup(ctx, stqueue.WakeGroupReq{
			Pointer: &ptr,
		}))
		require.NoError(t, tc.client.QueueCancelPointer(ctx, ptr))

		// Also verify direct RPC with Header.PartitionID == 0 (scope-resolved)
		// to G2 with stale node table still resolves locally to active partID!
		rawPark, err := EncodeQueueParkBucketReq(QueueParkBucketReq{
			Header: ClientHeader{ShardID: dstGroup},
			Req:    stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 1_000},
		})
		require.NoError(t, err)
		_, respBytes, err := dstPrimary.HandleRPC(ctx, MsgQueueParkBucket, rawPark)
		require.NoError(t, err)
		parkResp, err := DecodeQueueParkBucketResp(respBytes)
		require.NoError(t, err)
		require.NoError(t, DecodeWireError(parkResp.Err))

		// Conversely, regress srcGroup primary's cached node table to preTbl (thinks
		// srcGroup still owns partID at epoch 1), while local QueueGroup already
		// reclaimed partID: direct request must fail closed with ErrPartReclaimed!
		srcPrimary := tc.nodes[postTbl.Shards[srcGroup].Primary]
		staleSrcTbl := preTbl.Clone()
		staleSrcTbl.Version = postTbl.Version
		srcPrimary.tablePtr.Store(staleSrcTbl)
		t.Cleanup(func() {
			srcPrimary.tablePtr.Store(postTbl)
		})
		rawEnq, err := EncodeQueueEnqueueReq(QueueEnqueueReq{
			Header: ClientHeader{ShardID: srcGroup, PartitionID: partID, OwnershipEpoch: 1},
			Req: stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("stale-src-rejected"),
				GroupID: grpID,
				AtMS:    clk.NowMS(),
				Payload: []byte("no"),
			},
		})
		require.NoError(t, err)
		_, enqRespBytes, err := srcPrimary.HandleRPC(ctx, MsgQueueEnqueue, rawEnq)
		require.NoError(t, err)
		enqResp, err := DecodeQueueEnqueueResp(enqRespBytes)
		require.NoError(t, err)
		require.ErrorIs(t, DecodeWireError(enqResp.Err), ErrPartReclaimed)

		// Also verify a 2-hop stale table (pointing to a different group at an epoch
		// strictly below local reclaimedBelow) does not emit a backward
		// PartitionMovedError when Header.OwnershipEpoch == 0.
		staleOlderHopTbl := postTbl.Clone()
		olderRow := staleOlderHopTbl.Partitions[partID]
		olderRow.OwnerGroupID = dstGroup
		olderRow.OwnershipEpoch = 1
		staleOlderHopTbl.Partitions[partID] = olderRow
		srcPrimary.tablePtr.Store(staleOlderHopTbl)

		rawEnqZeroEpoch, err := EncodeQueueEnqueueReq(QueueEnqueueReq{
			Header: ClientHeader{ShardID: srcGroup, PartitionID: partID, OwnershipEpoch: 0},
			Req: stqueue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("stale-hop-rejected"),
				GroupID: grpID,
				AtMS:    clk.NowMS(),
				Payload: []byte("no"),
			},
		})
		require.NoError(t, err)
		_, hopRespBytes, err := srcPrimary.HandleRPC(ctx, MsgQueueEnqueue, rawEnqZeroEpoch)
		require.NoError(t, err)
		hopResp, err := DecodeQueueEnqueueResp(hopRespBytes)
		require.NoError(t, err)
		hopErr := DecodeWireError(hopResp.Err)
		var pme *PartitionMovedError
		require.False(t, errors.As(hopErr, &pme), "stale table below reclaimedBelow must not emit backward PartitionMovedError")
		require.ErrorIs(t, hopErr, ErrPartReclaimed)

		rawParkZeroEpoch, err := EncodeQueueParkBucketReq(QueueParkBucketReq{
			Header: ClientHeader{ShardID: srcGroup},
			Req:    stqueue.ParkBucketReq{Pointer: ptr, TTLMS: 1_000},
		})
		require.NoError(t, err)
		_, hopParkBytes, err := srcPrimary.HandleRPC(ctx, MsgQueueParkBucket, rawParkZeroEpoch)
		require.NoError(t, err)
		hopParkResp, err := DecodeQueueParkBucketResp(hopParkBytes)
		require.NoError(t, err)
		hopParkErr := DecodeWireError(hopParkResp.Err)
		require.False(t, errors.As(hopParkErr, &pme), "scope-resolved stale table below reclaimedBelow must not emit backward PartitionMovedError")
		require.ErrorIs(t, hopParkErr, ErrPartReclaimed)
	})
}

// TestQueueDrainingZeroPartitionPrimaryGroup verifies that a primary QueueGroup
// hosting 0 active partitions (after all partitions migrated away) handles
// Cancel*, ParkBucket, WakeGroup, MutateItemByID, and Scavenge cleanly without
// returning ErrPartNotFound.
func TestNodeQueueV2DrainingZeroPartitionPrimaryGroup(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: 2,
		rf:             3,
		clk:            clk,
	})

	tbl := tc.coord.Table()
	srcGroup, dstGroup := tbl.QueueShardIDs[0], tbl.QueueShardIDs[1]
	partID := tbl.PartitionsForGroup(srcGroup)[0].PartitionID
	movedScope := findQueueGroupForShard(t, tbl, srcGroup, 0xD001)
	movedPtr := makeQueuePointerForGroup(movedScope, 1, 1)
	grpID := makeQueueV2Scope16(0xD002, 1)

	health := NewControllerPartitionHealth(tc.ctrl)
	queueTCPWaitUntil(t, 10*time.Second, "groups healthy", func() bool {
		cur := tc.coord.Table()
		return health.IsGroupHealthyTarget(cur, srcGroup) && health.IsGroupHealthyTarget(cur, dstGroup)
	})

	// Seed an item before draining srcGroup completely.
	enq, err := tc.client.QueueEnqueue(ctx, stqueue.EnqueueReq{
		Pointer: movedPtr,
		ItemID:  []byte("drain-item-1"),
		GroupID: grpID,
		AtMS:    clk.NowMS() + 10_000,
		Payload: []byte("drain-payload"),
	})
	require.NoError(t, err)

	// Move the ONLY partition off srcGroup -> dstGroup so srcGroup hosts 0 active partitions.
	finalTbl := moveQueuePartitionForTest(t, ctx, tc, partID, dstGroup, true)
	srcPrimary := tc.nodes[finalTbl.Shards[srcGroup].Primary]
	require.Empty(t, srcPrimary.QueueGroup(srcGroup).PrimaryPartitionIDs(), "srcGroup must host 0 active partitions")

	// 1) Direct RPCs targeting the moved partition on 0-partition srcGroup must
	// return PartitionMovedError pointing to dstGroup (never ErrPartNotFound).
	assertMovedToDst := func(name string, msgID uint8, reqBytes []byte, decodeErr func([]byte) error) {
		t.Helper()
		_, respBytes, err := srcPrimary.HandleRPC(ctx, msgID, reqBytes)
		require.NoError(t, err, name)
		wErr := decodeErr(respBytes)
		var pme *PartitionMovedError
		require.ErrorAs(t, wErr, &pme, "%s must return PartitionMovedError, got %v", name, wErr)
		require.Equal(t, dstGroup, pme.OwnerGroupID, name)
		require.Equal(t, partID, pme.PartitionID, name)
	}

	bCancelPtr, err := EncodeQueueCancelPointerReq(QueueCancelPointerReq{
		Header:  ClientHeader{ShardID: srcGroup},
		Pointer: movedPtr,
	})
	require.NoError(t, err)
	assertMovedToDst("CancelPointer/moved", MsgQueueCancelPointer, bCancelPtr, func(b []byte) error {
		r, _ := DecodeQueueCancelPointerResp(b)
		return DecodeWireError(r.Err)
	})

	bPark, err := EncodeQueueParkBucketReq(QueueParkBucketReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.ParkBucketReq{Pointer: movedPtr, TTLMS: 5_000},
	})
	require.NoError(t, err)
	assertMovedToDst("ParkBucket/moved", MsgQueueParkBucket, bPark, func(b []byte) error {
		r, _ := DecodeQueueParkBucketResp(b)
		return DecodeWireError(r.Err)
	})

	bWake, err := EncodeQueueWakeGroupReq(QueueWakeGroupReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.WakeGroupReq{Pointer: &movedPtr},
	})
	require.NoError(t, err)
	assertMovedToDst("WakeGroup/moved", MsgQueueWakeGroup, bWake, func(b []byte) error {
		r, _ := DecodeQueueWakeGroupResp(b)
		return DecodeWireError(r.Err)
	})

	bCancelItemMoved, err := EncodeQueueCancelItemReq(QueueCancelItemReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.CancelItemReq{Pointer: movedPtr, ItemIDHash: enq.ItemIDHash, GroupID: grpID},
	})
	require.NoError(t, err)
	assertMovedToDst("CancelItem/moved", MsgQueueCancelItem, bCancelItemMoved, func(b []byte) error {
		r, _ := DecodeQueueCancelItemResp(b)
		return DecodeWireError(r.Err)
	})

	bCancelGrpMoved, err := EncodeQueueCancelGroupReq(QueueCancelGroupReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.CancelGroupReq{GroupID: grpID, GroupScope: movedScope},
	})
	require.NoError(t, err)
	assertMovedToDst("CancelGroup/moved", MsgQueueCancelGroup, bCancelGrpMoved, func(b []byte) error {
		r, _ := DecodeQueueCancelGroupResp(b)
		return DecodeWireError(r.Err)
	})

	bMutMoved, err := EncodeQueueMutateItemByIDReq(QueueMutateItemByIDReq{
		Header: ClientHeader{ShardID: srcGroup, PartitionID: partID, OwnershipEpoch: 1},
		Req:    stqueue.MutateItemByIDReq{ItemIDHash: enq.ItemIDHash, HasAtMS: true, NewAtMS: clk.NowMS()},
	})
	require.NoError(t, err)
	assertMovedToDst("MutateItemByID/moved", MsgQueueMutateItemByID, bMutMoved, func(b []byte) error {
		r, _ := DecodeQueueMutateItemByIDResp(b)
		return DecodeWireError(r.Err)
	})

	// 2) Unscoped fan-out RPCs directly on 0-partition srcGroup must return clean
	// no-ops (nil error; ErrNotFound for scatter-gather MutateItemByID).
	bScav, err := EncodeQueueScavengeReq(QueueScavengeReq{Header: ClientHeader{ShardID: srcGroup}})
	require.NoError(t, err)
	_, respBytes, err := srcPrimary.HandleRPC(ctx, MsgQueueScavenge, bScav)
	require.NoError(t, err)
	scavResp, err := DecodeQueueScavengeResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(scavResp.Err))
	require.Equal(t, stqueue.ScavengeResp{}, scavResp.Resp)

	bCancelGrpFanout, err := EncodeQueueCancelGroupReq(QueueCancelGroupReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.CancelGroupReq{GroupID: makeQueueV2Scope16(0xD099, 1)},
	})
	require.NoError(t, err)
	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueCancelGroup, bCancelGrpFanout)
	require.NoError(t, err)
	cgResp, err := DecodeQueueCancelGroupResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(cgResp.Err))

	bCancelItemFanout, err := EncodeQueueCancelItemReq(QueueCancelItemReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.CancelItemReq{ItemIDHash: stqueue.HashItemID([]byte("missing"))},
	})
	require.NoError(t, err)
	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueCancelItem, bCancelItemFanout)
	require.NoError(t, err)
	ciResp, err := DecodeQueueCancelItemResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(ciResp.Err))

	bBulkCancelFanout, err := EncodeQueueBulkCancelReq(QueueBulkCancelReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.BulkCancelReq{StartMS: 1, EndMS: 2},
	})
	require.NoError(t, err)
	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueBulkCancel, bBulkCancelFanout)
	require.NoError(t, err)
	bcResp, err := DecodeQueueBulkCancelResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(bcResp.Err))

	bMutScatter, err := EncodeQueueMutateItemByIDReq(QueueMutateItemByIDReq{
		Header: ClientHeader{ShardID: srcGroup},
		Req:    stqueue.MutateItemByIDReq{ItemIDHash: enq.ItemIDHash, HasAtMS: true, NewAtMS: clk.NowMS()},
	})
	require.NoError(t, err)
	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueMutateItemByID, bMutScatter)
	require.NoError(t, err)
	mutResp, err := DecodeQueueMutateItemByIDResp(respBytes)
	require.NoError(t, err)
	require.ErrorIs(t, DecodeWireError(mutResp.Err), stqueue.ErrNotFound)

	// 3) Full client fan-out operations (QueueScavenge, QueueMutateItemByID without
	// hint, QueueCancelGroup without scope, QueueParkBucket, QueueWakeGroup) all
	// succeed cleanly across the cluster even though srcGroup has 0 partitions!
	_, err = tc.client.QueueScavenge(ctx, stqueue.ScavengeReq{MaxItems: 16})
	require.NoError(t, err)
	require.NoError(t, tc.client.QueueMutateItemByID(ctx, stqueue.MutateItemByIDReq{
		ItemIDHash: enq.ItemIDHash,
		HasAtMS:    true,
		NewAtMS:    clk.NowMS(),
	}))
	require.NoError(t, tc.client.QueueParkBucket(ctx, stqueue.ParkBucketReq{
		Pointer: movedPtr,
		TTLMS:   5_000,
	}))
	require.NoError(t, tc.client.QueueWakeGroup(ctx, stqueue.WakeGroupReq{
		Pointer: &movedPtr,
	}))
	require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
		GroupID: grpID,
	}))

	// 4) Also verify CancelPointer / ParkBucket / WakeGroup return clean no-op
	// (never ErrPartNotFound) on a 0-partition primary with no QueueSlotPartitions.
	unpartTbl := finalTbl.Clone()
	unpartTbl.Version = finalTbl.Version
	unpartTbl.QueueSlotPartitions = SlotTable{}
	unpartTbl.Partitions = nil
	unpartTbl.QueueSlots = NewEvenSlotTable([]uint32{srcGroup})
	srcPrimary.tablePtr.Store(unpartTbl)
	t.Cleanup(func() {
		srcPrimary.tablePtr.Store(finalTbl)
	})

	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueCancelPointer, bCancelPtr)
	require.NoError(t, err)
	cpResp, err := DecodeQueueCancelPointerResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(cpResp.Err))

	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueParkBucket, bPark)
	require.NoError(t, err)
	pkResp, err := DecodeQueueParkBucketResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(pkResp.Err))

	_, respBytes, err = srcPrimary.HandleRPC(ctx, MsgQueueWakeGroup, bWake)
	require.NoError(t, err)
	wkResp, err := DecodeQueueWakeGroupResp(respBytes)
	require.NoError(t, err)
	require.NoError(t, DecodeWireError(wkResp.Err))
}

// TestQueueMaintTickRunsGCUnderRecoverableSpacePressure verifies that
// runQueueGroupMaintTick still runs RunColdGC to recycle dead segments when
// UnhealthyError reports recoverable space pressure (ENOSPC/EDQUOT), while
// continuing to skip non-space-pressure fatal unhealthy errors.
func TestNodeQueueV2MaintTickRunsGCUnderRecoverableSpacePressure(t *testing.T) {
	ctx := context.Background()
	clk := newOffsetWallClock()
	tc := newQueueV2TCPCluster(t, queueV2TCPClusterOpts{
		numNodes:       3,
		numQueueShards: 2,
		queuePartCount: 2,
		rf:             3,
		clk:            clk,
		mutateNodeCfg: func(_ string, cfg *NodeConfig) {
			cfg.QueueColdLogSegmentBytes = 64 << 10
			cfg.QueueColdLogSealIdleAge = 10 * time.Minute
			cfg.QueueMaintInterval = 10 * time.Minute
			cfg.QueueDirectColdLeadMS = 60_000
		},
	})

	tbl := tc.coord.Table()
	sid := tbl.QueueShardIDs[0]
	partID := tbl.PartitionsForGroup(sid)[0].PartitionID
	priNode := tc.nodes[tbl.Shards[sid].Primary]
	qg := priNode.QueueGroup(sid)

	sc := findQueueGroupForShard(t, tbl, sid, 0xE501)
	ptr := makeQueuePointerForGroup(sc, 1, 1)
	grpID := makeQueueV2Scope16(0xE502, 1)
	nowMS := clk.NowMS()

	reqs := make([]stqueue.EnqueueReq, 20)
	for i := range reqs {
		reqs[i] = stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "enospc-gc-%02d", i),
			GroupID: grpID,
			AtMS:    nowMS + 120_000 + int64(i),
			Payload: bytes.Repeat([]byte{'g'}, 4096),
		}
	}
	res, err := tc.client.QueueEnqueueBatch(ctx, reqs)
	require.NoError(t, err)
	for _, r := range res {
		require.NoError(t, r.Err)
	}
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))
	p := qg.partition(partID)
	require.NoError(t, p.coldStore.FlushSpillBuffers(ctx))
	_, err = p.coldStore.FlushPendingSST(ctx)
	require.NoError(t, err)
	_, err = qg.SealIdleOlderThan(0)
	require.NoError(t, err)

	// Cancel all items so sealed coldlog segments become 100% dead and recyclable.
	require.NoError(t, tc.client.QueueCancelGroup(ctx, stqueue.CancelGroupReq{
		GroupID:    grpID,
		GroupScope: sc,
	}))
	require.NoError(t, qg.FlushPendingReplicatedContext(ctx))

	// Inject recoverable ENOSPC error on shard 0 runtime and verify the
	// production maintenance pass (runQueueMaintPass via queueMaintDirty)
	// still invokes GC and re-marks the shard dirty.
	qg.Runtime().RecordReadError(fmt.Errorf("coldlog write: %w", syscall.ENOSPC))
	require.ErrorIs(t, qg.UnhealthyError(), syscall.ENOSPC)

	// Drain any unrelated dirty shards so we observe only sid's visit.
	priNode.takeDirtyQueueShards(&priNode.queueMaintDirty)
	beforeVisits := priNode.queueMaintVisitedShards.Load()
	priNode.queueMaintDirty.MarkDirty(sid)
	priNode.runQueueMaintPass(ctx)
	require.Equal(t, beforeVisits+1, priNode.queueMaintVisitedShards.Load(), "maint pass must not skip recoverable ENOSPC")
	vm := qg.V2MetricsSnapshot()
	require.Greater(t, vm.ColdLogRecycledTotal, uint64(0), "RunColdGC must recycle dead segments under recoverable ENOSPC")

	// Non-space-pressure fatal unhealthy error on shard 1 must still be skipped
	// by runQueueMaintPass.
	sidFatal := tbl.QueueShardIDs[1]
	fatalNode := tc.nodes[tbl.Shards[sidFatal].Primary]
	qgFatal := fatalNode.QueueGroup(sidFatal)
	qgFatal.Runtime().RecordReadError(fmt.Errorf("disk read: %w", syscall.EIO))
	require.ErrorIs(t, qgFatal.UnhealthyError(), syscall.EIO)
	fatalNode.takeDirtyQueueShards(&fatalNode.queueMaintDirty)
	visitsBeforeFatal := fatalNode.queueMaintVisitedShards.Load()
	fatalNode.queueMaintDirty.MarkDirty(sidFatal)
	fatalNode.runQueueMaintPass(ctx)
	require.Equal(t, visitsBeforeFatal, fatalNode.queueMaintVisitedShards.Load(), "maint pass must skip non-ENOSPC fatal unhealthy error")
}

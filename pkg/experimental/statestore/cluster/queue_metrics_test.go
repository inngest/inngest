package cluster

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/inngest/inngest/pkg/experimental/statestore/topk"
	"github.com/stretchr/testify/require"
)

func TestQueueRPCMsgIDMappingComplete(t *testing.T) {
	expectedWrites := map[uint8]bool{
		MsgQueueEnqueue:           true,
		MsgQueueClaimBatch:        true,
		MsgQueueClaimWork:         true,
		MsgQueueConfirmLease:      true,
		MsgQueueExtendLease:       true,
		MsgQueueAckLease:          true,
		MsgQueueRequeue:           true,
		MsgQueueUnclaimAndPark:    true,
		MsgQueueCommitLease:       true,
		MsgQueueCancelItem:        true,
		MsgQueueCancelPointer:     true,
		MsgQueueCancelGroup:       true,
		MsgQueueBulkCancel:        true,
		MsgQueueParkBucket:        true,
		MsgQueueWakeGroup:         true,
		MsgQueueScavenge:          true,
		MsgQueueItemsByGroup:      false,
		MsgQueueStats:             false,
		MsgQueueGroupSketches:     false,
		MsgQueueTelemetrySnapshot: false,
		MsgQueueClientDeathStats:  false,
		MsgQueueInspectBucket:     false,
		MsgQueueInspectItem:       false,
		MsgQueueSetScopePriority:  true,
		MsgQueuePauseScope:        true,
		MsgQueueUnpauseScope:      true,
		MsgQueueIsScopePaused:     false,
		MsgQueueGetItem:           false,
		MsgQueuePeekPointer:       false,
		MsgQueueScopeStats:        false,
		MsgQueueListPointers:      false,
		MsgQueueReadyPointers:     false,
		MsgQueueMutateItemByID:    true,
		MsgQueueGetSingleton:      false,
		MsgQueueReleaseSingleton:  true,
		MsgQueueInspectRun:        false,
		MsgQueueConfirmLeaseBatch: true,
		MsgQueueAckLeaseBatch:     true,
		MsgQueueClaimWorkNode:     true,
		MsgQueueEnqueueBatch:      true,
	}
	require.Len(t, expectedWrites, 40)

	seenOps := make(map[rpcOp]uint8, 40)
	seenNames := make(map[string]rpcOp, 40)

	for msgID := MsgQueueEnqueue; msgID <= MsgQueueEnqueueBatch; msgID++ {
		if msgID == MsgKVRange {
			continue
		}
		op := rpcOpForMsgID(msgID)
		require.NotEqual(t, opUnknown, op, "msgID %d mapped to opUnknown", msgID)

		if prevMsg, dup := seenOps[op]; dup {
			t.Fatalf("msgID %d and %d collided on rpcOp %d", prevMsg, msgID, op)
		}
		seenOps[op] = msgID

		require.Equal(t, shardKindIdxQueue, opShardKindIdx[op], "msgID %d (%s) wrong shardKindIdx", msgID, opNames[op])

		name := opNames[op]
		require.True(t, strings.HasPrefix(name, "queue_"), "msgID %d opName %q must start with queue_", msgID, name)
		if prevOp, dup := seenNames[name]; dup {
			t.Fatalf("rpcOp %d and %d collided on name %q", prevOp, op, name)
		}
		seenNames[name] = op

		wantWrite, ok := expectedWrites[msgID]
		require.True(t, ok, "missing write expectation for msgID %d", msgID)
		require.Equal(t, wantWrite, opIsWrite[op], "msgID %d (%s) opIsWrite mismatch", msgID, name)
	}

	require.Len(t, seenOps, 40)
	require.Equal(t, opUnknown, rpcOpForMsgID(MaxExtClientMsgID))
}

func TestQueueClassifyRPCError(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus rpcStatus
		wantRej    rejectionReason
		wantIsRej  bool
	}{
		{"not_found", stqueue.ErrNotFound, statusNotFound, 0, false},
		{"run_not_tracked", stqueue.ErrRunNotTracked, statusNotFound, 0, false},
		{"duplicate_item", stqueue.ErrDuplicateItem, statusConflict, 0, false},
		{"idempotent_duplicate", stqueue.ErrIdempotentDuplicate, statusConflict, 0, false},
		{"singleton_exists", stqueue.ErrSingletonExists, statusConflict, 0, false},
		{"item_leased", stqueue.ErrItemLeased, statusConflict, 0, false},
		{"canceled", stqueue.ErrCanceled, statusConflict, 0, false},
		{"overlay_full", stqueue.ErrOverlayFull, statusOverlayFull, rejOverlayFull, true},
		{"arena_full", stqueue.ErrArenaFull, statusOverlayFull, rejOverloadArenaMemory, true},
		{"fenced", stqueue.ErrFenced, statusFenced, rejFenced, true},
		{"not_fenced", stqueue.ErrNotFenced, statusFenced, rejFenced, true},
		{"invalid_arg", stqueue.ErrInvalidArg, statusInvalidArg, rejInvalidArg, true},
		{"invalid_lease", stqueue.ErrInvalidLease, statusInvalidArg, rejInvalidArg, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, rej, isRej := classifyRPCError(tc.err)
			require.Equal(t, tc.wantStatus, st)
			require.Equal(t, tc.wantRej, rej)
			require.Equal(t, tc.wantIsRej, isRej)

			wrapped := fmt.Errorf("queue rpc failed: %w", tc.err)
			stW, rejW, isRejW := classifyRPCError(wrapped)
			require.Equal(t, tc.wantStatus, stW)
			require.Equal(t, tc.wantRej, rejW)
			require.Equal(t, tc.wantIsRej, isRejW)
		})
	}
}

func TestQueueClientRPCMetricsAndTopKEndToEnd(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	clk := sim.NewSimClock(time.Unix(1_767_100_000, 0))
	coord := NewMemCoordinator(clk)
	t.Cleanup(func() { _ = coord.Close() })
	mt := NewMemTransport(clk)

	tbl, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{
			{ID: "n-q-metrics", Addr: "n-q-metrics:9000", AZ: "az-a", BootID: "boot-qm"},
		},
		RF:             1,
		NumQueueShards: 1,
	})
	require.NoError(t, err)
	qSID := tbl.QueueShardIDs[0]

	n, err := NewNode(NodeConfig{
		NodeID:                      "n-q-metrics",
		Addr:                        "n-q-metrics:9000",
		BootID:                      "boot-qm",
		Clock:                       clk,
		Coordinator:                 coord,
		Transport:                   mt.Client("n-q-metrics:9000"),
		WALFS:                       sim.NewSimFS(sim.NewRand(9101)),
		ShardFSFactory:              makeQueueSimShardFSFactory(9100),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		QueueColdIndexMemTableBytes: 1 << 20,
		QueuePebbleFS:               vfs.NewMem(),
		TopKSampleRate:              1,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })
	mt.Register("n-q-metrics:9000", n.HandleRPC)

	require.NoError(t, n.ReconcileTable(ctx, tbl))
	rep := n.Replica(qSID)
	require.NotNil(t, rep)
	sent := rep.OnReportSent()
	rep.OnReportAck(sent, 30*time.Second, clk.NowMS())
	require.True(t, rep.IsOpen())

	hdr := ClientHeader{
		ShardID:      qSID,
		TableVersion: tbl.Version,
	}

	var scopeL1 [16]byte
	copy(scopeL1[:], "tenant-q-obs")
	var scopeL4 [16]byte
	copy(scopeL4[:], "fn-queue-group-1")
	var groupID [16]byte
	copy(groupID[:], []byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80})

	ptr := stqueue.PointerKey{
		Scope: stqueue.ScopePath{
			L1: scopeL1,
			L4: scopeL4,
		},
		BucketID: 1,
		KeyHash:  42,
	}

	// Capture baselines before issuing Queue RPCs.
	n.FlushMetrics(ctx, true)
	baseEnqOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue", "status": "ok", "shard_kind": "queue"})
	baseEnqConflict, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue", "status": "conflict", "shard_kind": "queue"})
	baseClaimOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_claim_batch", "status": "ok", "shard_kind": "queue"})
	baseAckOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_ack_lease", "status": "ok", "shard_kind": "queue"})
	baseAckInvalid, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_ack_lease", "status": "invalid_arg", "shard_kind": "queue"})
	baseStatsOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_stats", "status": "ok", "shard_kind": "queue"})
	baseGetOK, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_get_item", "status": "ok", "shard_kind": "queue"})
	baseGetNotFound, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_get_item", "status": "not_found", "shard_kind": "queue"})
	baseWrongShard, _ := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_stats", "status": "wrong_shard", "shard_kind": "queue"})
	baseRejInvalid, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "queue", "reason": "invalid_arg"})
	baseRejWrongShard, _ := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "queue", "reason": "wrong_shard"})
	baseWriteBytes, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "queue", "direction": "write"})
	baseReadBytes, _ := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "queue", "direction": "read"})
	baseEnqDurCount, _ := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_enqueue", "shard_kind": "queue"})
	baseClaimDurCount, _ := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_claim_batch", "shard_kind": "queue"})
	baseStatsDurCount, _ := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_stats", "shard_kind": "queue"})

	// 1. Enqueue one item (ok).
	itemPayload := bytes.Repeat([]byte("q"), 1024)
	enqReqBytes, err := EncodeQueueEnqueueReq(QueueEnqueueReq{
		Header: hdr,
		Req: stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("item-obs-1"),
			GroupID: groupID,
			AtMS:    clk.NowMS(),
			Payload: itemPayload,
		},
	})
	require.NoError(t, err)
	respID, respBytes, err := n.HandleRPC(ctx, MsgQueueEnqueue, enqReqBytes)
	require.NoError(t, err)
	require.Equal(t, MsgQueueEnqueue, respID)
	enqResp, err := DecodeQueueEnqueueResp(respBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, enqResp.Err.Code)

	// 2. Duplicate Enqueue (status="conflict").
	_, dupRespBytes, err := n.HandleRPC(ctx, MsgQueueEnqueue, enqReqBytes)
	require.NoError(t, err)
	dupResp, err := DecodeQueueEnqueueResp(dupRespBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, dupResp.Err.Code)

	// 3. GetItem existing (ok) and missing (not_found).
	getReqBytes, err := EncodeQueueGetItemReq(QueueGetItemReq{
		Header: hdr,
		Req: stqueue.GetItemReq{
			ItemIDHash: enqResp.ItemIDHash,
			Pointer:    &ptr,
		},
	})
	require.NoError(t, err)
	_, getRespBytes, err := n.HandleRPC(ctx, MsgQueueGetItem, getReqBytes)
	require.NoError(t, err)
	getResp, err := DecodeQueueGetItemResp(getRespBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, getResp.Err.Code)
	require.Equal(t, itemPayload, getResp.Item.Payload)

	missingReqBytes, err := EncodeQueueGetItemReq(QueueGetItemReq{
		Header: hdr,
		Req: stqueue.GetItemReq{
			ItemIDHash: stqueue.HashItemID([]byte("missing-item")),
			Pointer:    &ptr,
		},
	})
	require.NoError(t, err)
	_, missingRespBytes, err := n.HandleRPC(ctx, MsgQueueGetItem, missingReqBytes)
	require.NoError(t, err)
	missingResp, err := DecodeQueueGetItemResp(missingRespBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, missingResp.Err.Code)

	// 4. Stats (ok) and Stats with wrong shard ID (wrong_shard rejection).
	statsReqBytes, err := EncodeQueueStatsReq(QueueStatsReq{Header: hdr})
	require.NoError(t, err)
	_, statsRespBytes, err := n.HandleRPC(ctx, MsgQueueStats, statsReqBytes)
	require.NoError(t, err)
	statsResp, err := DecodeQueueStatsResp(statsRespBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, statsResp.Err.Code)

	wrongShardReqBytes, err := EncodeQueueStatsReq(QueueStatsReq{
		Header: ClientHeader{ShardID: qSID + 999, TableVersion: tbl.Version},
	})
	require.NoError(t, err)
	_, wrongShardRespBytes, err := n.HandleRPC(ctx, MsgQueueStats, wrongShardReqBytes)
	require.NoError(t, err)
	wrongShardResp, err := DecodeQueueStatsResp(wrongShardRespBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, wrongShardResp.Err.Code)

	// 5. ClaimBatch (write + claimed read payload).
	claimReqBytes, err := EncodeQueueClaimBatchReq(QueueClaimBatchReq{
		Header: hdr,
		Req: stqueue.ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   4,
			LeaseTTLMS: 30_000,
			ClientID:   "worker-1",
		},
	})
	require.NoError(t, err)
	_, claimRespBytes, err := n.HandleRPC(ctx, MsgQueueClaimBatch, claimReqBytes)
	require.NoError(t, err)
	claimResp, err := DecodeQueueClaimBatchResp(claimRespBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, claimResp.Err.Code)
	require.Len(t, claimResp.Resp.Items, 1)
	leaseToken := claimResp.Resp.Items[0].LeaseToken

	// 6. AckLease valid (ok), then AckLease stale token (invalid_arg rejection).
	ackReqBytes, err := EncodeQueueAckLeaseReq(QueueAckLeaseReq{
		Header: hdr,
		Req: stqueue.AckLeaseReq{
			ItemIDHash: enqResp.ItemIDHash,
			LeaseToken: leaseToken,
			ClientID:   "worker-1",
		},
	})
	require.NoError(t, err)
	_, ackRespBytes, err := n.HandleRPC(ctx, MsgQueueAckLease, ackReqBytes)
	require.NoError(t, err)
	ackResp, err := DecodeQueueAckLeaseResp(ackRespBytes)
	require.NoError(t, err)
	require.Equal(t, WireErrNone, ackResp.Err.Code)

	_, staleAckRespBytes, err := n.HandleRPC(ctx, MsgQueueAckLease, ackReqBytes)
	require.NoError(t, err)
	staleAckResp, err := DecodeQueueAckLeaseResp(staleAckRespBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, staleAckResp.Err.Code)

	// 7. Malformed payload decode error -> invalid_arg rejection.
	_, badRespBytes, err := n.HandleRPC(ctx, MsgQueueAckLease, []byte{0xff})
	require.NoError(t, err)
	badResp, err := DecodeQueueAckLeaseResp(badRespBytes)
	require.NoError(t, err)
	require.NotEqual(t, WireErrNone, badResp.Err.Code)

	// Flush metrics and verify every Queue metric family was emitted.
	n.FlushMetrics(ctx, true)

	gotEnqOK, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue", "status": "ok", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotEnqOK-baseEnqOK)

	gotEnqConflict, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_enqueue", "status": "conflict", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotEnqConflict-baseEnqConflict)

	gotClaimOK, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_claim_batch", "status": "ok", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotClaimOK-baseClaimOK)

	gotAckOK, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_ack_lease", "status": "ok", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotAckOK-baseAckOK)

	gotAckInvalid, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_ack_lease", "status": "invalid_arg", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(2), gotAckInvalid-baseAckInvalid, "expected stale lease + decode error as invalid_arg")

	gotStatsOK, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_stats", "status": "ok", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotStatsOK-baseStatsOK)

	gotGetOK, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_get_item", "status": "ok", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotGetOK-baseGetOK)

	gotGetNotFound, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_get_item", "status": "not_found", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotGetNotFound-baseGetNotFound)

	gotWrongShard, ok := clusterMetricValue(t, "inngest_statestore_ops_total", map[string]string{"op": "queue_stats", "status": "wrong_shard", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotWrongShard-baseWrongShard)

	gotRejInvalid, ok := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "queue", "reason": "invalid_arg"})
	require.True(t, ok)
	require.Equal(t, int64(2), gotRejInvalid-baseRejInvalid)

	gotRejWrongShard, ok := clusterMetricValue(t, "inngest_statestore_rejections_total", map[string]string{"shard_kind": "queue", "reason": "wrong_shard"})
	require.True(t, ok)
	require.Equal(t, int64(1), gotRejWrongShard-baseRejWrongShard)

	gotWriteBytes, ok := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "queue", "direction": "write"})
	require.True(t, ok)
	require.Greater(t, gotWriteBytes-baseWriteBytes, int64(len(itemPayload)))

	gotReadBytes, ok := clusterMetricValue(t, "inngest_statestore_payload_bytes_total", map[string]string{"shard_kind": "queue", "direction": "read"})
	require.True(t, ok)
	require.Greater(t, gotReadBytes-baseReadBytes, int64(2*len(itemPayload)), "expected read bytes from GetItem + ClaimBatch")

	gotEnqDurCount, ok := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_enqueue", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, uint64(2), gotEnqDurCount-baseEnqDurCount)

	gotClaimDurCount, ok := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_claim_batch", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, uint64(1), gotClaimDurCount-baseClaimDurCount)

	gotStatsDurCount, ok := clusterHistCount(t, "inngest_statestore_op_duration", map[string]string{"op": "queue_stats", "shard_kind": "queue"})
	require.True(t, ok)
	require.Equal(t, uint64(2), gotStatsDurCount-baseStatsDurCount)

	// Verify Top-K snapshot captured queue traffic with formatted scope/group.
	snap, shardsIncluded, err := n.TopK(topk.TopKOptions{TopN: 10, ShardKind: "queue"}, -1)
	require.NoError(t, err)
	require.Equal(t, 1, shardsIncluded)
	require.GreaterOrEqual(t, snap.TotalOps, int64(8))
	require.Greater(t, snap.TotalWrites, int64(0))
	require.Greater(t, snap.TotalReads, int64(0))
	require.Greater(t, snap.TotalErrors, int64(0))
	require.Greater(t, snap.TotalWriteBytes, int64(len(itemPayload)))
	require.Greater(t, snap.TotalReadBytes, int64(len(itemPayload)))

	foundTenant := false
	for _, entry := range snap.TopTenantsByOps {
		if entry.Tenant == "tenant-q-obs" && entry.ShardKind == "queue" {
			foundTenant = true
			require.Greater(t, entry.EstOps, int64(0))
			break
		}
	}
	require.True(t, foundTenant, "expected tenant-q-obs in TopTenantsByOps, got %+v", snap.TopTenantsByOps)

	wantGroupKey := hex.EncodeToString(groupID[:])
	foundKey := false
	for _, hk := range snap.TopHotKeys {
		if hk.Tenant == "tenant-q-obs" && hk.Namespace == "queue" && hk.Key == wantGroupKey && hk.ShardKind == "queue" {
			foundKey = true
			break
		}
	}
	require.True(t, foundKey, "expected queue hot key %q in TopHotKeys, got %+v", wantGroupKey, snap.TopHotKeys)

	assertLowCardinalityTags(t)
}

func TestHealthExportsNilSafetyAndReplicaRuntimeWiring(t *testing.T) {
	// Nil-safe exports must not panic.
	var nilNode *Node
	require.False(t, nilNode.WALHalted())
	require.False(t, nilNode.DiskFull())

	var nilRep *Replica
	require.NoError(t, nilRep.UnhealthyError())
	require.False(t, nilRep.ApplyStalled())

	// Mount all 4 shard kinds and confirm Replica.runtimeStore is wired for all 4.
	clk := sim.NewSimClock(time.Unix(1_767_200_000, 0))
	n, err := NewNode(NodeConfig{
		NodeID:                      "n-health-wiring",
		Addr:                        "n-health-wiring:9000",
		Clock:                       clk,
		WALFS:                       sim.NewSimFS(sim.NewRand(9201)),
		ShardFSFactory:              makeQueueSimShardFSFactory(9200),
		KeyTTL:                      time.Hour,
		ClaimTTL:                    time.Hour,
		IdemPebbleCacheBytes:        64 << 20,
		IdemPebbleFS:                vfs.NewMem(),
		KVCacheBytes:                32 << 20,
		KVMinBlockCacheBytes:        8 << 20,
		KVMemTableBytes:             1 << 20,
		KVPebbleFS:                  vfs.NewMem(),
		QueueColdIndexMemTableBytes: 1 << 20,
		QueuePebbleFS:               vfs.NewMem(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = n.Close() })

	rows := []ShardRow{
		{ShardID: 1, Kind: ShardKindRun},
		{ShardID: 2, Kind: ShardKindIdem},
		{ShardID: 3, Kind: ShardKindKV},
		{ShardID: 4, Kind: ShardKindQueue},
	}
	_, mountErrs, _ := n.mountShardsParallel(rows)
	for _, row := range rows {
		require.NoError(t, mountErrs[row.ShardID])
		rep := n.Replica(row.ShardID)
		require.NotNil(t, rep)
		require.NotNil(t, rep.runtimeStore, "shard %d (%s) must wire runtimeStore", row.ShardID, row.Kind)
		require.NotNil(t, rep.storeRuntime(), "shard %d (%s) must expose *shard.Runtime", row.ShardID, row.Kind)
		require.NoError(t, rep.UnhealthyError())
		require.False(t, rep.ApplyStalled())

		sd, ok := n.ShardDebug(row.ShardID)
		require.True(t, ok)
		require.False(t, sd.ApplyStalled)
	}
}

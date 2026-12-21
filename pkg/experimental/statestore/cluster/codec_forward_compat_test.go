package cluster

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"reflect"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/shard"
	"github.com/inngest/inngest/pkg/experimental/statestore/wal"
	"github.com/oklog/ulid/v2"
)

func assertWireForwardCompat[T any](
	t *testing.T,
	name string,
	wire []byte,
	want T,
	decode func([]byte) (T, error),
	checkTruncation bool,
) {
	t.Helper()

	gotExact, err := decode(wire)
	if err != nil {
		t.Fatalf("%s: exact decode failed: %v", name, err)
	}
	if !reflect.DeepEqual(gotExact, want) {
		t.Fatalf("%s: exact decode mismatch:\ngot:  %+v\nwant: %+v", name, gotExact, want)
	}

	trailing := []byte{0xDE, 0xAD, 0xBE, 0xEF, 0x42, 0x99}
	withTrailing := append(append([]byte(nil), wire...), trailing...)
	before := CodecTrailingBytesIgnored()
	gotTrailing, err := decode(withTrailing)
	if err != nil {
		t.Fatalf("%s: decode with trailing bytes failed: %v", name, err)
	}
	if !reflect.DeepEqual(gotTrailing, want) {
		t.Fatalf("%s: trailing-bytes decode mismatch:\ngot:  %+v\nwant: %+v", name, gotTrailing, want)
	}
	if after := CodecTrailingBytesIgnored(); after < before+uint64(len(trailing)) {
		t.Fatalf("%s: CodecTrailingBytesIgnored did not advance by at least %d: before=%d after=%d", name, len(trailing), before, after)
	}

	if checkTruncation {
		for cut := range len(wire) {
			if _, err := decode(wire[:cut]); !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("%s: truncated at %d/%d: got err=%v, want ErrInvalidMessage", name, cut, len(wire), err)
			}
		}
	} else if len(wire) > 0 {
		// Even for messages with optional trailing fields, cutting before the
		// first field must fail with ErrInvalidMessage.
		if _, err := decode(wire[:1]); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("%s: truncated at 1/%d: got err=%v, want ErrInvalidMessage", name, len(wire), err)
		}
	}
}

func assertCatchupStartForwardCompat[T any](t *testing.T, name string, wire []byte, want T, decode func([]byte) (T, error)) {
	t.Helper()
	assertWireForwardCompat(t, name, wire, want, decode, false)
	// an older peer ends the frame just before the length and flag.
	// every other cut leaves a partial field.
	for cut := range len(wire) {
		if cut == len(wire)-5 {
			continue
		}
		if _, err := decode(wire[:cut]); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("%s: truncated at %d/%d: got err=%v, want ErrInvalidMessage", name, cut, len(wire), err)
		}
	}
}

func TestWireCodecForwardCompatibility(t *testing.T) {
	hdr := ClientHeader{ShardID: 11, Epoch: 5, TableVersion: 23}
	var runID ulid.ULID
	for i := range runID {
		runID[i] = byte(i + 1)
	}

	// --- codec.go (replication / catchup / idem internal RPCs) ---
	t.Run("codec/ReplBatch", func(t *testing.T) {
		in := ReplBatchMsg{
			ShardID: 3,
			Epoch:   2,
			Term:    9,
			PrevLSN: 41,
			Records: []wal.Record{{
				Type:       wal.RecCreateRun,
				ShardID:    3,
				Term:       9,
				LSN:        42,
				PrefixHash: 0x12345678,
				Payload:    []byte("rec-payload"),
			}},
			LeaderCommittedLSN: 41,
			TruncateToLSN:      10,
			TruncateToTerm:     8,
			TruncateToHash:     0xabcd,
			Pipelined:          true,
		}
		assertWireForwardCompat(t, "ReplBatch", EncodeReplBatch(in), in, DecodeReplBatch, true)
	})

	t.Run("codec/ReplBatch_default", func(t *testing.T) {
		in := ReplBatchMsg{ShardID: 3, Epoch: 2, Term: 9, Pipelined: false}
		assertWireForwardCompat(t, "ReplBatch_default", EncodeReplBatch(in), in, DecodeReplBatch, true)
	})

	t.Run("codec/ReplAck", func(t *testing.T) {
		in := ReplAckMsg{
			ShardID:            3,
			Epoch:              2,
			Term:               9,
			OK:                 true,
			LastTerm:           9,
			DurableLSN:         42,
			AppliedLSN:         41,
			PrefixHash:         0x1234,
			ApplyLatencyUS:     55,
			BootID:             "boot-xyz",
			NeedTruncate:       true,
			Anchors:            []LogAnchor{{LSN: 40, Term: 9, PrefixHash: 0x999}},
			QueueWaitLatencyUS: 1234,
			OverloadReason:     shard.OverloadWALPending,
		}
		assertWireForwardCompat(t, "ReplAck", EncodeReplAck(in), in, DecodeReplAck, true)
	})

	t.Run("codec/ReplAck_default", func(t *testing.T) {
		in := ReplAckMsg{ShardID: 3, Epoch: 2, Term: 9, OK: true}
		assertWireForwardCompat(t, "ReplAck_default", EncodeReplAck(in), in, DecodeReplAck, true)
	})

	t.Run("codec/CatchupStartReq", func(t *testing.T) {
		in := CatchupStartReqMsg{
			ShardID:           7,
			Epoch:             2,
			Term:              3,
			SessionID:         99,
			FollowerID:        "n2",
			FollowerAddr:      "n2:9000",
			LocalTerm:         1,
			LocalLSN:          10,
			LocalPrefixHash:   0xabc,
			NeedsFullSnapshot: true,
			SkipLiveStream:    true,
			PacePrewarm:       true,
		}
		assertCatchupStartForwardCompat(t, "CatchupStartReq", EncodeCatchupStartReq(in), in, DecodeCatchupStartReq)
	})

	t.Run("codec/CatchupStartReq_default", func(t *testing.T) {
		in := CatchupStartReqMsg{
			ShardID:      7,
			SessionID:    99,
			FollowerID:   "n2",
			FollowerAddr: "n2:9000",
		}
		assertCatchupStartForwardCompat(t, "CatchupStartReq_default", EncodeCatchupStartReq(in), in, DecodeCatchupStartReq)
	})

	t.Run("codec/CatchupStartReq_skip_only", func(t *testing.T) {
		in := CatchupStartReqMsg{
			ShardID:        7,
			SessionID:      99,
			SkipLiveStream: true,
			PacePrewarm:    false,
		}
		assertCatchupStartForwardCompat(t, "CatchupStartReq_skip_only", EncodeCatchupStartReq(in), in, DecodeCatchupStartReq)
	})

	t.Run("codec/CatchupStartResp", func(t *testing.T) {
		in := CatchupStartRespMsg{
			ShardID:            7,
			OK:                 true,
			SessionID:          99,
			Term:               3,
			SnapLSN:            42,
			PrefixHash:         0xdef,
			EngineTag:          KVPebbleSnapshotEngineTag,
			ColdBlocks:         []CatchupBlockInfo{{Filename: "000005.sst", Size: 1024, Checksum: 0x55}},
			DeltaMode:          true,
			DeltaRecords:       []wal.Record{{Type: wal.RecTermBarrier, ShardID: 7, Term: 3, LSN: 43}},
			AuxSegments:        []CatchupAuxInfo{{Filename: "aux-1", Size: 512, Checksum: 0x77, Kind: "idx", SegID: 1}},
			SnapshotInstanceID: 0x123456789abcdef0,
		}
		assertCatchupStartForwardCompat(t, "CatchupStartResp", EncodeCatchupStartResp(in), in, DecodeCatchupStartResp)
	})

	t.Run("codec/CatchupStartResp_default", func(t *testing.T) {
		in := CatchupStartRespMsg{ShardID: 7, OK: true, SessionID: 99}
		assertCatchupStartForwardCompat(t, "CatchupStartResp_default", EncodeCatchupStartResp(in), in, DecodeCatchupStartResp)
	})

	t.Run("codec/CatchupStartResp_aux_only", func(t *testing.T) {
		in := CatchupStartRespMsg{
			ShardID:     7,
			OK:          true,
			SessionID:   99,
			AuxSegments: []CatchupAuxInfo{{Filename: "aux-1", Size: 512, Checksum: 0x77, Kind: "idx", SegID: 1}},
		}
		assertCatchupStartForwardCompat(t, "CatchupStartResp_aux_only", EncodeCatchupStartResp(in), in, DecodeCatchupStartResp)
	})

	t.Run("codec/CatchupDeltaChunkReq", func(t *testing.T) {
		in := CatchupDeltaChunkReqMsg{ShardID: 7, SessionID: 99, FollowerID: "n2", Term: 3, FromLSN: 42, PrevPrefixHash: 123}
		assertWireForwardCompat(t, "CatchupDeltaChunkReq", EncodeCatchupDeltaChunkReq(in), in, DecodeCatchupDeltaChunkReq, true)
	})

	t.Run("codec/CatchupDeltaChunkResp", func(t *testing.T) {
		in := CatchupDeltaChunkRespMsg{
			ShardID: 7, SessionID: 99, Term: 3, OK: true, EOF: true,
			Records: []wal.Record{
				{Type: wal.RecKVOp, ShardID: 7, Term: 3, LSN: 42, PrefixHash: 456, Payload: []byte("rec")},
				{Type: wal.RecTermBarrier, ShardID: 7, Term: 3, LSN: 43, PrefixHash: 789},
			},
		}
		assertWireForwardCompat(t, "CatchupDeltaChunkResp", EncodeCatchupDeltaChunkResp(in), in, DecodeCatchupDeltaChunkResp, true)
		in = CatchupDeltaChunkRespMsg{ShardID: 7, SessionID: 99, Term: 3, NeedSnapshot: true, ErrMsg: "history unavailable"}
		assertWireForwardCompat(t, "CatchupDeltaChunkResp_error", EncodeCatchupDeltaChunkResp(in), in, DecodeCatchupDeltaChunkResp, true)
	})

	t.Run("codec/CatchupDoneReq", func(t *testing.T) {
		in := CatchupDoneReqMsg{
			ShardID:        7,
			SessionID:      99,
			FollowerID:     "n2",
			AppliedLSN:     42,
			Abort:          true,
			FollowerBootID: "boot-n2",
		}
		assertWireForwardCompat(t, "CatchupDoneReq", EncodeCatchupDoneReq(in), in, DecodeCatchupDoneReq, true)
	})

	t.Run("codec/CatchupDoneReq_default", func(t *testing.T) {
		in := CatchupDoneReqMsg{
			ShardID:    7,
			SessionID:  99,
			FollowerID: "n2",
			AppliedLSN: 42,
		}
		assertWireForwardCompat(t, "CatchupDoneReq_default", EncodeCatchupDoneReq(in), in, DecodeCatchupDoneReq, true)
	})

	t.Run("codec/CatchupChunkReq", func(t *testing.T) {
		in := CatchupChunkReqMsg{
			ShardID:   7,
			SessionID: 99,
			Filename:  "000005.sst",
			Offset:    4096,
			Length:    65536,
		}
		assertWireForwardCompat(t, "CatchupChunkReq", EncodeCatchupChunkReq(in), in, DecodeCatchupChunkReq, true)
	})

	t.Run("codec/CatchupDoneResp", func(t *testing.T) {
		in := CatchupDoneRespMsg{
			ShardID:   7,
			SessionID: 99,
			OK:        true,
			ErrMsg:    "none",
		}
		assertWireForwardCompat(t, "CatchupDoneResp", EncodeCatchupDoneResp(in), in, DecodeCatchupDoneResp, true)
	})

	t.Run("codec/IdemTombstoneReq", func(t *testing.T) {
		in := IdemTombstoneReqMsg{
			ShardID:       4,
			AccountID:     "acct-1",
			IdemKey:       "idem-1",
			OrigExpiresMS: 1700000000000,
			RunID:         runID,
		}
		assertWireForwardCompat(t, "IdemTombstoneReq", EncodeIdemTombstoneReq(in), in, DecodeIdemTombstoneReq, true)
	})

	t.Run("codec/IdemTombstoneReq_default", func(t *testing.T) {
		in := IdemTombstoneReqMsg{ShardID: 4}
		assertWireForwardCompat(t, "IdemTombstoneReq_default", EncodeIdemTombstoneReq(in), in, DecodeIdemTombstoneReq, true)
	})

	t.Run("codec/IdemTombstoneResp", func(t *testing.T) {
		in := IdemTombstoneRespMsg{ShardID: 4, OK: true, ErrMsg: ""}
		assertWireForwardCompat(t, "IdemTombstoneResp", EncodeIdemTombstoneResp(in), in, DecodeIdemTombstoneResp, true)
	})

	// --- client_codec.go ---
	t.Run("client_codec/IdemClaimReq", func(t *testing.T) {
		in := IdemClaimReq{
			Header:    hdr,
			AccountID: "acct-1",
			IdemKey:   "idem-key-1",
			RunID:     runID,
		}
		assertWireForwardCompat(t, "IdemClaimReq", EncodeIdemClaimReq(in), in, DecodeIdemClaimReq, true)
	})

	t.Run("client_codec/IdemClaimResp", func(t *testing.T) {
		in := IdemClaimResp{
			RunID:  runID,
			Status: IdemClaimCreated,
		}
		assertWireForwardCompat(t, "IdemClaimResp", EncodeIdemClaimResp(in), in, DecodeIdemClaimResp, true)
	})

	t.Run("client_codec/FinalizationClaimResp", func(t *testing.T) {
		in := FinalizationClaimResp{
			Claimed:     true,
			HandleID:    777,
			ExpiresAtMS: 1700000000000,
		}
		assertWireForwardCompat(t, "FinalizationClaimResp", EncodeFinalizationClaimResp(in), in, DecodeFinalizationClaimResp, false)
	})

	t.Run("client_codec/AdminForceElectReq", func(t *testing.T) {
		in := AdminForceElectReq{
			ShardID:         5,
			CandidateNodeID: "node-3",
			AllowDataLoss:   true,
		}
		assertWireForwardCompat(t, "AdminForceElectReq", EncodeAdminForceElectReq(in), in, DecodeAdminForceElectReq, false)
	})

	t.Run("client_codec/AdminRemoveNodeReq", func(t *testing.T) {
		in := AdminRemoveNodeReq{
			NodeID: "node-4",
		}
		assertWireForwardCompat(t, "AdminRemoveNodeReq", EncodeAdminRemoveNodeReq(in), in, DecodeAdminRemoveNodeReq, false)
	})

	// --- kv_codec.go ---
	t.Run("kv_codec/KVGetReq", func(t *testing.T) {
		in := KVGetReq{
			Header: hdr,
			Key:    testKVKey(t, kvstore.KindValue, 1, "ns", "k1"),
		}
		wire, err := EncodeKVGetReq(in)
		if err != nil {
			t.Fatalf("EncodeKVGetReq: %v", err)
		}
		assertWireForwardCompat(t, "KVGetReq", wire, in, DecodeKVGetReq, true)
	})

	t.Run("kv_codec/KVSetReq", func(t *testing.T) {
		expected := uint64(9)
		in := KVSetReq{
			Header:      hdr,
			Key:         testKVKey(t, kvstore.KindValue, 2, "ns", "k2"),
			Value:       []byte("hello-kv"),
			Expected:    &expected,
			TTL:         5 * time.Second,
			ExpiresAtMS: 1700000123456,
		}
		wire, err := EncodeKVSetReq(in)
		if err != nil {
			t.Fatalf("EncodeKVSetReq: %v", err)
		}
		assertWireForwardCompat(t, "KVSetReq", wire, in, DecodeKVSetReq, true)
	})

	t.Run("kv_codec/KVRangeReq", func(t *testing.T) {
		var tenant [32]byte
		for i := range tenant {
			tenant[i] = byte(0x30 + i)
		}
		in := KVRangeReq{
			Header:    hdr,
			Tenant:    tenant,
			Kind:      kvstore.KindValue,
			Namespace: "vol_ns",
			Directory: "vol:01JTEST",
			Prefix:    "p:",
			Start:     "p:a",
			End:       "p:z",
			After:     "p:b",
			Limit:     50,
			MaxBytes:  1 << 20,
			KeysOnly:  true,
			Reverse:   true,
		}
		wire, err := EncodeKVRangeReq(in)
		if err != nil {
			t.Fatalf("EncodeKVRangeReq: %v", err)
		}
		assertWireForwardCompat(t, "KVRangeReq", wire, in, DecodeKVRangeReq, true)
	})

	t.Run("kv_codec/KVRangeResp", func(t *testing.T) {
		var tenant [32]byte
		for i := range tenant {
			tenant[i] = byte(0x40 + i)
		}
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "vol_ns", "vol:01JTEST", "item:01")
		if err != nil {
			t.Fatalf("NewDirKey: %v", err)
		}
		in := KVRangeResp{
			Entries: []kvstore.Entry{
				{
					Key:   k,
					Meta:  kvstore.Meta{Version: 7, ExpiresAtMS: 1700000000000, ValueLen: 5},
					Value: []byte("hello"),
				},
			},
			NextCursor: "item:01",
			HasMore:    true,
		}
		wire, err := EncodeKVRangeResp(in)
		if err != nil {
			t.Fatalf("EncodeKVRangeResp: %v", err)
		}
		assertWireForwardCompat(t, "KVRangeResp", wire, in, DecodeKVRangeResp, true)
	})

	// --- queue_codec.go ---
	t.Run("queue_codec/QueueConfirmLeaseReq", func(t *testing.T) {
		in := QueueConfirmLeaseReq{
			Header: hdr,
			Req: stqueue.ConfirmLeaseReq{
				ItemIDHash: stqueue.HashItemID([]byte("item-7")),
				LeaseToken: 0x123456789,
				ClientID:   "worker-1",
				LeaseTTLMS: 30_000,
			},
		}
		wire, err := EncodeQueueConfirmLeaseReq(in)
		if err != nil {
			t.Fatalf("EncodeQueueConfirmLeaseReq: %v", err)
		}
		assertWireForwardCompat(t, "QueueConfirmLeaseReq", wire, in, DecodeQueueConfirmLeaseReq, true)
	})

	t.Run("queue_codec/QueueAckLeaseResp", func(t *testing.T) {
		in := QueueAckLeaseResp{
			Err: EncodeWireError(stqueue.ErrInvalidLease),
		}
		wire, err := EncodeQueueAckLeaseResp(in)
		if err != nil {
			t.Fatalf("EncodeQueueAckLeaseResp: %v", err)
		}
		assertWireForwardCompat(t, "QueueAckLeaseResp", wire, in, DecodeQueueAckLeaseResp, true)
	})

	t.Run("queue_codec/QueueConfirmLeaseBatchReq", func(t *testing.T) {
		in := QueueConfirmLeaseBatchReq{
			Header: hdr,
			Req: stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{
					{
						ItemIDHash: stqueue.HashItemID([]byte("item-7")),
						LeaseToken: 0x123456789,
						ClientID:   "worker-1",
						LeaseTTLMS: 30_000,
					},
				},
			},
		}
		wire, err := EncodeQueueConfirmLeaseBatchReq(in)
		if err != nil {
			t.Fatalf("EncodeQueueConfirmLeaseBatchReq: %v", err)
		}
		assertWireForwardCompat(t, "QueueConfirmLeaseBatchReq", wire, in, DecodeQueueConfirmLeaseBatchReq, true)
	})

	t.Run("queue_codec/QueueConfirmLeaseBatchResp", func(t *testing.T) {
		in := QueueConfirmLeaseBatchResp{
			Results: []QueueConfirmLeaseBatchItemResp{
				{LeaseExpiresAtMS: 1_766_000_030_000},
				{Err: EncodeWireError(stqueue.ErrInvalidLease)},
			},
		}
		wire, err := EncodeQueueConfirmLeaseBatchResp(in)
		if err != nil {
			t.Fatalf("EncodeQueueConfirmLeaseBatchResp: %v", err)
		}
		assertWireForwardCompat(t, "QueueConfirmLeaseBatchResp", wire, in, DecodeQueueConfirmLeaseBatchResp, true)
	})

	t.Run("queue_codec/QueueAckLeaseBatchReq", func(t *testing.T) {
		in := QueueAckLeaseBatchReq{
			Header: hdr,
			Req: stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{
					{
						ItemIDHash:       stqueue.HashItemID([]byte("item-8")),
						LeaseToken:       0x123456789,
						ClientID:         "worker-1",
						IdempotencyTTLMS: 60_000,
					},
				},
			},
		}
		wire, err := EncodeQueueAckLeaseBatchReq(in)
		if err != nil {
			t.Fatalf("EncodeQueueAckLeaseBatchReq: %v", err)
		}
		assertWireForwardCompat(t, "QueueAckLeaseBatchReq", wire, in, DecodeQueueAckLeaseBatchReq, true)
	})

	t.Run("queue_codec/QueueAckLeaseBatchResp", func(t *testing.T) {
		in := QueueAckLeaseBatchResp{
			Results: []QueueAckLeaseBatchItemResp{
				{},
				{Err: EncodeWireError(stqueue.ErrInvalidLease)},
			},
		}
		wire, err := EncodeQueueAckLeaseBatchResp(in)
		if err != nil {
			t.Fatalf("EncodeQueueAckLeaseBatchResp: %v", err)
		}
		assertWireForwardCompat(t, "QueueAckLeaseBatchResp", wire, in, DecodeQueueAckLeaseBatchResp, true)
	})

	t.Run("queue_codec/QueueClaimWorkNodeReq", func(t *testing.T) {
		var ownerID [16]byte
		ownerID[0] = 0xAB
		in := QueueClaimWorkNodeReq{
			Header: hdr,
			Req: stqueue.ClaimWorkNodeReq{
				OwnerID:     ownerID,
				Seq:         77,
				ClientID:    "worker-node-1",
				MaxItems:    16,
				LeaseTTLMS:  2000,
				Provisional: true,
				LookaheadMS: 50,
				MaxWait:     5 * time.Second,
				ShardIDs:    []uint32{101, 102, 105},
			},
		}
		wire, err := EncodeQueueClaimWorkNodeReq(in)
		if err != nil {
			t.Fatalf("EncodeQueueClaimWorkNodeReq: %v", err)
		}
		assertWireForwardCompat(t, "QueueClaimWorkNodeReq", wire, in, DecodeQueueClaimWorkNodeReq, true)
	})

	t.Run("queue_codec/QueueClaimWorkNodeResp", func(t *testing.T) {
		var scopeL4 [16]byte
		scopeL4[0] = 0xCD
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L4: scopeL4},
			BucketID: 3,
			KeyHash:  99,
		}
		in := QueueClaimWorkNodeResp{
			Resp: stqueue.ClaimWorkNodeResp{
				ShardID:           102,
				NextWakeMS:        1_766_000_050_000,
				PrimaryShardCount: 8,
				Resp: stqueue.ClaimWorkResp{
					Pointer:        ptr,
					RemainingCount: 4,
					NextAtMS:       1_766_000_005_000,
					Priority:       100,
					Items: []stqueue.ClaimedItem{
						{
							Pointer:          ptr,
							ItemID:           []byte("item-node-1"),
							ItemIDHash:       stqueue.HashItemID([]byte("item-node-1")),
							AtMS:             1_766_000_000_000,
							Payload:          []byte("payload"),
							LeaseToken:       0x22334455,
							LeaseExpiresAtMS: 1_766_000_002_000,
							ClientID:         "worker-node-1",
							Provisional:      true,
						},
					},
				},
			},
		}
		wire, err := EncodeQueueClaimWorkNodeResp(in)
		if err != nil {
			t.Fatalf("EncodeQueueClaimWorkNodeResp: %v", err)
		}
		assertWireForwardCompat(t, "QueueClaimWorkNodeResp", wire, in, DecodeQueueClaimWorkNodeResp, true)
	})

	t.Run("queue_codec/QueueEnqueueBatchReq", func(t *testing.T) {
		var scopeL4, groupID [16]byte
		scopeL4[0] = 0xEF
		groupID[0] = 0x12
		ptr := stqueue.PointerKey{
			Scope:    stqueue.ScopePath{L4: scopeL4},
			BucketID: 5,
			KeyHash:  123,
		}
		in := QueueEnqueueBatchReq{
			Header: hdr,
			Items: []stqueue.EnqueueReq{
				{
					Pointer:        ptr,
					ItemID:         []byte("fc-enq-1"),
					GroupID:        groupID,
					AtMS:           1_766_000_000_000,
					ConstraintKeys: []byte("ck-fc"),
					Payload:        []byte("payload-fc"),
					KeySample:      []byte("ks-fc"),
					TrackSingleton: true,
				},
			},
		}
		wire, err := EncodeQueueEnqueueBatchReq(in)
		if err != nil {
			t.Fatalf("EncodeQueueEnqueueBatchReq: %v", err)
		}
		assertWireForwardCompat(t, "QueueEnqueueBatchReq", wire, in, DecodeQueueEnqueueBatchReq, true)
	})

	t.Run("queue_codec/QueueEnqueueBatchResp", func(t *testing.T) {
		var existingGID [16]byte
		existingGID[0] = 0x34
		in := QueueEnqueueBatchResp{
			Results: []QueueEnqueueBatchItemResp{
				{
					LSN:        777,
					ItemIDHash: stqueue.HashItemID([]byte("fc-enq-1")),
				},
				{
					Err:             EncodeWireError(stqueue.ErrDuplicateItem),
					ItemIDHash:      stqueue.HashItemID([]byte("fc-enq-2")),
					ExistingGroupID: existingGID,
				},
			},
		}
		wire, err := EncodeQueueEnqueueBatchResp(in)
		if err != nil {
			t.Fatalf("EncodeQueueEnqueueBatchResp: %v", err)
		}
		assertWireForwardCompat(t, "QueueEnqueueBatchResp", wire, in, DecodeQueueEnqueueBatchResp, true)
	})
}

func TestBinCodecExtensionHelpers(t *testing.T) {
	t.Run("length_prefixed_extension_roundtrip_and_skip", func(t *testing.T) {
		// Newer writer emits base field + ext1 (with v1 and v2 subfields) + ext2.
		w := newBinWriter(64)
		w.putUint32(42)
		w.putExtension(func(ew *binWriter) {
			ew.putString("v1-ext")
			ew.putUint64(9001) // v2 subfield unknown to intermediate reader
		})
		w.putExtension(func(ew *binWriter) {
			ew.putBool(true)
		})

		// 1) Oldest reader reads only base field and skips both extensions via checkDone.
		before := CodecTrailingBytesIgnored()
		rOld := newBinReader(w.buf)
		base, err := rOld.getUint32()
		if err != nil || base != 42 {
			t.Fatalf("oldest reader base=(%d, %v), want (42, nil)", base, err)
		}
		if err := rOld.checkDone(); err != nil {
			t.Fatalf("oldest reader checkDone: %v", err)
		}
		if after := CodecTrailingBytesIgnored(); after <= before {
			t.Fatalf("expected CodecTrailingBytesIgnored to advance: before=%d after=%d", before, after)
		}

		// 2) Intermediate reader reads ext1's v1 string, ignores ext1's v2 uint64
		// inside the bounded sub-reader, and still cleanly reads ext2.
		rMid := newBinReader(w.buf)
		if _, err := rMid.getUint32(); err != nil {
			t.Fatalf("mid reader base: %v", err)
		}
		ext1, ok, err := rMid.readExtension()
		if err != nil || !ok {
			t.Fatalf("mid reader ext1: ok=%v err=%v", ok, err)
		}
		s, err := ext1.getString()
		if err != nil || s != "v1-ext" {
			t.Fatalf("mid reader ext1 string=(%q, %v)", s, err)
		}
		if err := ext1.checkDone(); err != nil {
			t.Fatalf("mid reader ext1 checkDone: %v", err)
		}
		ext2, ok, err := rMid.readExtension()
		if err != nil || !ok {
			t.Fatalf("mid reader ext2: ok=%v err=%v", ok, err)
		}
		flag, err := ext2.getBool()
		if err != nil || !flag {
			t.Fatalf("mid reader ext2 flag=(%v, %v)", flag, err)
		}
		if err := ext2.checkExact(); err != nil {
			t.Fatalf("mid reader ext2 checkExact: %v", err)
		}
		if err := rMid.checkExact(); err != nil {
			t.Fatalf("mid reader checkExact: %v", err)
		}

		// 3) Newer reader receiving an older message (no extension bytes) sees ok=false.
		wOld := newBinWriter(4)
		wOld.putUint32(7)
		rNew := newBinReader(wOld.buf)
		if _, err := rNew.getUint32(); err != nil {
			t.Fatalf("new reader base: %v", err)
		}
		_, ok, err = rNew.readExtension()
		if err != nil || ok {
			t.Fatalf("expected (ok=false, err=nil) on older message, got ok=%v err=%v", ok, err)
		}
	})

	t.Run("length_prefixed_extension_truncation", func(t *testing.T) {
		w := newBinWriter(32)
		w.putExtension(func(ew *binWriter) {
			ew.putString("hello")
		})
		for cut := 1; cut < len(w.buf); cut++ {
			r := newBinReader(w.buf[:cut])
			if _, _, err := r.readExtension(); !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("truncated extension at %d/%d: got err=%v, want ErrInvalidMessage", cut, len(w.buf), err)
			}
		}
	})

	t.Run("tlv_ext_fields_roundtrip_unknown_skip_and_truncation", func(t *testing.T) {
		w := newBinWriter(64)
		w.putExtField(1, []byte("alpha"))
		w.putExtField(2, nil)
		w.putExtField(99, []byte{0x01, 0x02, 0x03}) // unknown future tag

		var gotTag1 []byte
		var sawTag2 bool
		r := newBinReader(w.buf)
		err := r.readExtFields(func(tag uint8, val []byte) error {
			switch tag {
			case 1:
				gotTag1 = bytes.Clone(val)
			case 2:
				sawTag2 = len(val) == 0
			default:
				// Unknown tag ignored.
			}
			return nil
		})
		if err != nil {
			t.Fatalf("readExtFields: %v", err)
		}
		if string(gotTag1) != "alpha" || !sawTag2 {
			t.Fatalf("unexpected decoded TLV fields: tag1=%q sawTag2=%v", gotTag1, sawTag2)
		}

		// nil callback validates and skips all TLV fields cleanly.
		rSkip := newBinReader(w.buf)
		if err := rSkip.readExtFields(nil); err != nil {
			t.Fatalf("readExtFields(nil): %v", err)
		}
		if err := rSkip.checkExact(); err != nil {
			t.Fatalf("readExtFields(nil) did not consume all bytes: %v", err)
		}

		// Truncated TLV payload must fail with ErrInvalidMessage.
		for cut := 1; cut < len(w.buf); cut++ {
			// Skip exact boundaries between complete TLV entries.
			if cut == 1+4+5 || cut == 1+4+5+1+4 {
				continue
			}
			rt := newBinReader(w.buf[:cut])
			if err := rt.readExtFields(nil); !errors.Is(err, ErrInvalidMessage) {
				t.Fatalf("truncated TLV at %d/%d: got err=%v, want ErrInvalidMessage", cut, len(w.buf), err)
			}
		}
	})
}

func TestCheckExactAndSnapshotDecodersRejectTrailingBytes(t *testing.T) {
	t.Run("binReader_checkExact", func(t *testing.T) {
		w := newBinWriter(8)
		w.putUint32(123)

		rExact := newBinReader(w.buf)
		if _, err := rExact.getUint32(); err != nil {
			t.Fatalf("getUint32: %v", err)
		}
		if err := rExact.checkExact(); err != nil {
			t.Fatalf("checkExact on exact buffer: %v", err)
		}

		before := CodecTrailingBytesIgnored()
		rTrail := newBinReader(append(append([]byte(nil), w.buf...), 0xFF))
		if _, err := rTrail.getUint32(); err != nil {
			t.Fatalf("getUint32: %v", err)
		}
		if err := rTrail.checkExact(); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("checkExact on trailing byte: got err=%v, want ErrInvalidMessage", err)
		}
		if after := CodecTrailingBytesIgnored(); after != before {
			t.Fatalf("checkExact should not increment CodecTrailingBytesIgnored: before=%d after=%d", before, after)
		}
	})

	t.Run("decodeIdemDiskSnapshot_rejects_trailing_bytes", func(t *testing.T) {
		var runID ulid.ULID
		runID[0] = 0x42
		items := []idemSnapItem{{
			mk:  idemMapKey{accountID: "acct", key: "k1"},
			ent: idemEntry{runID: runID, expiresAtMS: 123456, tombstoned: false},
		}}
		valid := encodeIdemDiskSnapshot(3, 10, 0xbeef, items)
		if _, _, _, _, err := decodeIdemDiskSnapshot(valid, "idem.snap"); err != nil {
			t.Fatalf("valid decodeIdemDiskSnapshot failed: %v", err)
		}

		// Inject a trailing byte inside the CRC-protected body and recompute CRC
		// so we specifically exercise r.checkExact().
		bodyWithTrailing := append(append([]byte(nil), valid[:len(valid)-4]...), 0xAB)
		corrupt := binary.LittleEndian.AppendUint32(bodyWithTrailing, crc32.Checksum(bodyWithTrailing, idemSnapCRC32Table))
		if _, _, _, _, err := decodeIdemDiskSnapshot(corrupt, "idem.snap"); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("decodeIdemDiskSnapshot with trailing byte: got err=%v, want ErrInvalidMessage", err)
		}
	})

	t.Run("decodeMemEngineSnapshot_rejects_trailing_bytes", func(t *testing.T) {
		eng := kvengine.NewMemEngine()
		defer func() { _ = eng.Close() }()
		k := testKVKey(t, kvstore.KindValue, 5, "ns", "snap-key")
		if err := eng.Apply([]kvengine.Mutation{
			{Op: kvengine.OpPut, Key: k, Value: []byte("v1")},
			{Op: kvengine.OpSetMeta, Key: k, Meta: kvstore.Meta{Version: 1, ValueLen: 2}},
		}, 1); err != nil {
			t.Fatalf("eng.Apply: %v", err)
		}
		valid, err := encodeMemEngineSnapshot(eng, 1)
		if err != nil {
			t.Fatalf("encodeMemEngineSnapshot: %v", err)
		}
		decEng, err := decodeMemEngineSnapshot(valid)
		if err != nil {
			t.Fatalf("valid decodeMemEngineSnapshot failed: %v", err)
		}
		_ = decEng.Close()

		// Inject a trailing byte inside the CRC-protected body and recompute CRC
		// so we specifically exercise r.checkExact().
		bodyWithTrailing := append(append([]byte(nil), valid[:len(valid)-4]...), 0xAB)
		corrupt := binary.LittleEndian.AppendUint32(bodyWithTrailing, crc32.Checksum(bodyWithTrailing, kvSnapCRC32Table))
		if _, err := decodeMemEngineSnapshot(corrupt); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("decodeMemEngineSnapshot with trailing byte: got err=%v, want ErrInvalidMessage", err)
		}
	})

	t.Run("decodeIdemWireSnapshot_rejects_trailing_bytes", func(t *testing.T) {
		var runID ulid.ULID
		runID[0] = 0x77
		w := newBinWriter(64)
		w.putUint32(idemSnapMagic)
		w.putUint8(idemSnapVersion)
		w.putUint32(1)
		w.putString("acct")
		w.putString("k1")
		w.buf = append(w.buf, runID[:]...)
		w.putInt64(99999)
		w.putBool(false)

		if _, err := decodeIdemWireSnapshot(w.buf); err != nil {
			t.Fatalf("valid decodeIdemWireSnapshot failed: %v", err)
		}
		withTrailing := append(append([]byte(nil), w.buf...), 0xAB)
		if _, err := decodeIdemWireSnapshot(withTrailing); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("decodeIdemWireSnapshot with trailing byte: got err=%v, want ErrInvalidMessage", err)
		}
	})

	t.Run("decodeIdemWALPayload_rejects_trailing_bytes", func(t *testing.T) {
		var runID ulid.ULID
		runID[0] = 0x88
		valid := encodeIdemWALPayload(idemWALOpClaim, "acct", "k1", runID, 55555)
		if _, _, _, _, _, err := decodeIdemWALPayload(valid); err != nil {
			t.Fatalf("valid decodeIdemWALPayload failed: %v", err)
		}
		withTrailing := append(append([]byte(nil), valid...), 0xAB)
		if _, _, _, _, _, err := decodeIdemWALPayload(withTrailing); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("decodeIdemWALPayload with trailing byte: got err=%v, want ErrInvalidMessage", err)
		}
	})
}

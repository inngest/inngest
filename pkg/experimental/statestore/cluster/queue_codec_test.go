package cluster

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	stqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
)

func testQueuePointer(seed byte) stqueue.PointerKey {
	var ptr stqueue.PointerKey
	for i := range 16 {
		ptr.Scope.L1[i] = seed + byte(i)
		ptr.Scope.L2[i] = seed + 16 + byte(i)
		ptr.Scope.L3[i] = seed + 32 + byte(i)
		ptr.Scope.L4[i] = seed + 48 + byte(i)
	}
	ptr.BucketVer = uint32(seed) + 1
	ptr.BucketID = uint64(seed)*100 + 7
	ptr.KeyHash = uint64(seed)*1000 + 99
	return ptr
}

func testBytes16(seed byte) [16]byte {
	var out [16]byte
	for i := range out {
		out[i] = seed + byte(i)
	}
	return out
}

func TestQueueCodecRoundTripAndFraming(t *testing.T) {
	hdr := ClientHeader{ShardID: 17, Epoch: 5, TableVersion: 23}
	ptr1 := testQueuePointer(1)
	ptr2 := testQueuePointer(9)
	gid1 := testBytes16(0x10)
	gid2 := testBytes16(0x20)
	ownerID := testBytes16(0x30)
	itemHash := stqueue.HashItemID([]byte("job-item-123"))
	sampleWireErr := EncodeWireError(fmt.Errorf("detail: %w", stqueue.ErrInvalidLease))

	t.Run("QueueEnqueueReq", func(t *testing.T) {
		cases := []struct {
			name string
			in   QueueEnqueueReq
			want QueueEnqueueReq
		}{
			{
				name: "all_fields",
				in: QueueEnqueueReq{
					Header: hdr,
					Req: stqueue.EnqueueReq{
						Pointer:            ptr1,
						ItemID:             []byte("item-abc-1"),
						GroupID:            gid1,
						AtMS:               1766000001234,
						Flags:              0x0305,
						Attempt:            4,
						PointerFlags:       stqueue.PointerFlagSequential,
						Sequential:         true,
						ConstraintKeys:     []byte("ck-tenant-1"),
						Payload:            []byte(`{"hello":"world"}`),
						RawKeyHash:         0xdeadbeefcafebabe,
						KeySample:          []byte("user-42"),
						PriorityHint:       250,
						PriorityVersion:    98765,
						PriorityScopeLevel: stqueue.ScopeLevelL3,
						SingletonKeyHash:   stqueue.HashSingletonKey("codec-sgl-key"),
						HasSingletonKey:    true,
						TrackSingleton:     true,
						FinalizeOnEmpty:    true,
					},
				},
				want: QueueEnqueueReq{
					Header: hdr,
					Req: stqueue.EnqueueReq{
						Pointer:            ptr1,
						ItemID:             []byte("item-abc-1"),
						GroupID:            gid1,
						AtMS:               1766000001234,
						Flags:              0x0305,
						Attempt:            4,
						PointerFlags:       stqueue.PointerFlagSequential,
						Sequential:         true,
						ConstraintKeys:     []byte("ck-tenant-1"),
						Payload:            []byte(`{"hello":"world"}`),
						RawKeyHash:         0xdeadbeefcafebabe,
						KeySample:          []byte("user-42"),
						PriorityHint:       250,
						PriorityVersion:    98765,
						PriorityScopeLevel: stqueue.ScopeLevelL3,
						SingletonKeyHash:   stqueue.HashSingletonKey("codec-sgl-key"),
						HasSingletonKey:    true,
						TrackSingleton:     true,
						FinalizeOnEmpty:    true,
					},
				},
			},
			{
				name: "finalize_on_empty_only",
				in: QueueEnqueueReq{
					Header: hdr,
					Req: stqueue.EnqueueReq{
						Pointer:         ptr1,
						ItemID:          []byte("item-fin-only"),
						GroupID:         gid2,
						FinalizeOnEmpty: true,
					},
				},
				want: QueueEnqueueReq{
					Header: hdr,
					Req: stqueue.EnqueueReq{
						Pointer:         ptr1,
						ItemID:          []byte("item-fin-only"),
						GroupID:         gid2,
						FinalizeOnEmpty: true,
					},
				},
			},
			{
				name: "minimal_nil_slices",
				in: QueueEnqueueReq{
					Header: hdr,
					Req: stqueue.EnqueueReq{
						Pointer: ptr2,
						ItemID:  []byte("min"),
					},
				},
				want: QueueEnqueueReq{
					Header: hdr,
					Req: stqueue.EnqueueReq{
						Pointer: ptr2,
						ItemID:  []byte("min"),
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeQueueEnqueueReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeQueueEnqueueReq: %v", err)
				}
				got, err := DecodeQueueEnqueueReq(b)
				if err != nil {
					t.Fatalf("DecodeQueueEnqueueReq: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
				}
				assertTruncatedAndTrailing(t, "QueueEnqueueReq/"+tc.name, b, DecodeQueueEnqueueReq)
			})
		}
	})

	t.Run("QueueEnqueueResp", func(t *testing.T) {
		cases := []struct {
			name string
			in   QueueEnqueueResp
			want QueueEnqueueResp
		}{
			{
				name: "ok",
				in: QueueEnqueueResp{
					LSN:        4242,
					ItemIDHash: itemHash,
				},
				want: QueueEnqueueResp{
					LSN:        4242,
					ItemIDHash: itemHash,
				},
			},
			{
				// ExistingGroupID and ItemIDHash MUST be preserved with WireErrQueueDuplicateItem.
				name: "duplicate_item_preserves_existing_group_id",
				in: QueueEnqueueResp{
					Err:             EncodeWireError(stqueue.ErrDuplicateItem),
					ItemIDHash:      itemHash,
					ExistingGroupID: gid2,
				},
				want: QueueEnqueueResp{
					Err:             EncodeWireError(stqueue.ErrDuplicateItem),
					ItemIDHash:      itemHash,
					ExistingGroupID: gid2,
				},
			},
			{
				name: "idempotent_duplicate_preserves_item_hash",
				in: QueueEnqueueResp{
					Err:        EncodeWireError(stqueue.ErrIdempotentDuplicate),
					ItemIDHash: itemHash,
				},
				want: QueueEnqueueResp{
					Err:        EncodeWireError(stqueue.ErrIdempotentDuplicate),
					ItemIDHash: itemHash,
				},
			},
			{
				name: "other_error_omits_body",
				in: QueueEnqueueResp{
					Err:             EncodeWireError(stqueue.ErrCanceled),
					LSN:             999,
					ItemIDHash:      itemHash,
					ExistingGroupID: gid1,
				},
				want: QueueEnqueueResp{
					Err: EncodeWireError(stqueue.ErrCanceled),
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeQueueEnqueueResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeQueueEnqueueResp: %v", err)
				}
				got, err := DecodeQueueEnqueueResp(b)
				if err != nil {
					t.Fatalf("DecodeQueueEnqueueResp: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
				}
				assertTruncatedAndTrailing(t, "QueueEnqueueResp/"+tc.name, b, DecodeQueueEnqueueResp)
			})
		}
	})

	t.Run("QueueClaimBatchReq", func(t *testing.T) {
		in := QueueClaimBatchReq{
			Header: hdr,
			Req: stqueue.ClaimBatchReq{
				Pointer:     ptr1,
				MaxItems:    32,
				LookaheadMS: 500,
				LeaseTTLMS:  15_000,
				Provisional: true,
				Sequential:  true,
				OwnerID:     ownerID,
				ClientID:    "worker-pod-7",
			},
		}
		b, err := EncodeQueueClaimBatchReq(in)
		if err != nil {
			t.Fatalf("EncodeQueueClaimBatchReq: %v", err)
		}
		got, err := DecodeQueueClaimBatchReq(b)
		if err != nil {
			t.Fatalf("DecodeQueueClaimBatchReq: %v", err)
		}
		if !reflect.DeepEqual(got, in) {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, in)
		}
		assertTruncatedAndTrailing(t, "QueueClaimBatchReq", b, DecodeQueueClaimBatchReq)
	})

	t.Run("QueueClaimBatchResp", func(t *testing.T) {
		cases := []struct {
			name string
			in   QueueClaimBatchResp
		}{
			{
				name: "with_claimed_items",
				in: QueueClaimBatchResp{
					Resp: stqueue.ClaimBatchResp{
						Items: []stqueue.ClaimedItem{
							{
								Pointer:             ptr1,
								ItemID:              []byte("item-1"),
								ItemIDHash:          itemHash,
								GroupID:             gid1,
								AtMS:                1766000000100,
								EnqueueLSN:          101,
								Flags:               7,
								ConstraintKeys:      []byte("ck-1"),
								Payload:             []byte("payload-1"),
								LeaseToken:          (uint64(17) << 44) | 1,
								LeaseExpiresAtMS:    1766000002100,
								ClientID:            "worker-a",
								Provisional:         true,
								Attempt:             2,
								ScavengeCount:       1,
								ProvisionalExpiries: 3,
								SystemLatencyMS:     14,
								SojournLatencyMS:    42,
							},
							{
								Pointer:             ptr2,
								ItemID:              []byte("item-2"),
								ItemIDHash:          stqueue.HashItemID([]byte("item-2")),
								GroupID:             gid2,
								AtMS:                1766000000200,
								EnqueueLSN:          102,
								Flags:               0,
								ConstraintKeys:      nil,
								Payload:             nil,
								LeaseToken:          (uint64(17) << 44) | 2,
								LeaseExpiresAtMS:    1766000030200,
								ClientID:            "",
								Provisional:         false,
								Attempt:             0,
								ScavengeCount:       0,
								ProvisionalExpiries: 0,
								SystemLatencyMS:     5,
								SojournLatencyMS:    5,
							},
						},
						RemainingCount: 12,
						NextAtMS:       1766000005000,
						Parked:         false,
						WakeAtMS:       0,
					},
				},
			},
			{
				name: "parked_empty",
				in: QueueClaimBatchResp{
					Resp: stqueue.ClaimBatchResp{
						RemainingCount: 3,
						NextAtMS:       1766000009000,
						Parked:         true,
						WakeAtMS:       1766000010000,
					},
				},
			},
			{
				name: "wire_error",
				in:   QueueClaimBatchResp{Err: sampleWireErr},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeQueueClaimBatchResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeQueueClaimBatchResp: %v", err)
				}
				got, err := DecodeQueueClaimBatchResp(b)
				if err != nil {
					t.Fatalf("DecodeQueueClaimBatchResp: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "QueueClaimBatchResp/"+tc.name, b, DecodeQueueClaimBatchResp)
			})
		}

		// Verify optional RetrySelection extension: round-trip, backward-compatible
		// legacy-frame decode, truncated extension rejection, and trailing unknown bytes.
		t.Run("retry_selection_extension", func(t *testing.T) {
			in := QueueClaimBatchResp{
				Resp: stqueue.ClaimBatchResp{
					RemainingCount: 7,
					NextAtMS:       1766000008000,
					Parked:         false,
					WakeAtMS:       0,
					RetrySelection: true,
				},
			}
			b, err := EncodeQueueClaimBatchResp(in)
			if err != nil {
				t.Fatalf("EncodeQueueClaimBatchResp: %v", err)
			}
			got, err := DecodeQueueClaimBatchResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueClaimBatchResp: %v", err)
			}
			if !reflect.DeepEqual(got, in) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, in)
			}
			// Legacy frame (stopping right before the 6-byte extension) decodes
			// identically with RetrySelection=false.
			legacyBytes := b[:len(b)-6]
			legacyGot, err := DecodeQueueClaimBatchResp(legacyBytes)
			if err != nil {
				t.Fatalf("DecodeQueueClaimBatchResp(legacy): %v", err)
			}
			wantLegacy := in
			wantLegacy.Resp.RetrySelection = false
			if !reflect.DeepEqual(legacyGot, wantLegacy) {
				t.Fatalf("legacy mismatch:\ngot:  %+v\nwant: %+v", legacyGot, wantLegacy)
			}
			// Every cut except the legacy boundary (len-6) must fail with ErrInvalidMessage.
			for cut := range len(b) {
				if cut == len(b)-6 {
					continue
				}
				if _, err := DecodeQueueClaimBatchResp(b[:cut]); !errors.Is(err, ErrInvalidMessage) {
					t.Fatalf("truncated at %d/%d: got err=%v, want ErrInvalidMessage", cut, len(b), err)
				}
			}
			// Unknown trailing bytes after extension are ignored cleanly.
			before := CodecTrailingBytesIgnored()
			withTrailing := append(append([]byte(nil), b...), 0xAB, 0xCD, 0xEF)
			gotTrailing, err := DecodeQueueClaimBatchResp(withTrailing)
			if err != nil {
				t.Fatalf("trailing bytes: got err=%v, want nil", err)
			}
			if !reflect.DeepEqual(gotTrailing, in) {
				t.Fatalf("trailing mismatch:\ngot:  %+v\nwant: %+v", gotTrailing, in)
			}
			if after := CodecTrailingBytesIgnored(); after < before+3 {
				t.Fatalf("CodecTrailingBytesIgnored did not advance: before=%d after=%d", before, after)
			}
		})
	})

	t.Run("QueueClaimWorkReq_and_Resp", func(t *testing.T) {
		inReq := QueueClaimWorkReq{
			Header: hdr,
			Req: stqueue.ClaimWorkReq{
				OwnerID:     ownerID,
				Seq:         42,
				ClientID:    "scanner-pod-9",
				MaxItems:    16,
				LeaseTTLMS:  2_000,
				Provisional: true,
				LookaheadMS: 250,
				MaxWait:     3_500 * time.Millisecond,
				ShardID:     17,
			},
		}
		rb, err := EncodeQueueClaimWorkReq(inReq)
		if err != nil {
			t.Fatalf("EncodeQueueClaimWorkReq: %v", err)
		}
		gotReq, err := DecodeQueueClaimWorkReq(rb)
		if err != nil {
			t.Fatalf("DecodeQueueClaimWorkReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "QueueClaimWorkReq", rb, DecodeQueueClaimWorkReq)

		for _, tc := range []struct {
			name string
			in   QueueClaimWorkResp
		}{
			{
				name: "with_claimed_items",
				in: QueueClaimWorkResp{
					Resp: stqueue.ClaimWorkResp{
						Pointer: ptr1,
						Items: []stqueue.ClaimedItem{
							{
								Pointer:             ptr1,
								ItemID:              []byte("cw-item-1"),
								ItemIDHash:          itemHash,
								GroupID:             gid1,
								AtMS:                1766000000100,
								EnqueueLSN:          201,
								Flags:               5,
								ConstraintKeys:      []byte("ck-cw"),
								Payload:             []byte("cw-payload"),
								LeaseToken:          (uint64(17) << 44) | 11,
								LeaseExpiresAtMS:    1766000002100,
								ClientID:            "scanner-pod-9",
								Provisional:         true,
								Attempt:             1,
								ScavengeCount:       0,
								ProvisionalExpiries: 2,
								SystemLatencyMS:     7,
								SojournLatencyMS:    19,
							},
						},
						RemainingCount: 4,
						NextAtMS:       1766000005000,
						Priority:       125,
					},
				},
			},
			{
				name: "empty_timeout_resp",
				in:   QueueClaimWorkResp{},
			},
			{
				name: "limit_exceeded_err",
				in:   QueueClaimWorkResp{Err: EncodeWireError(statestore.ErrLimitExceeded)},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeQueueClaimWorkResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeQueueClaimWorkResp: %v", err)
				}
				got, err := DecodeQueueClaimWorkResp(b)
				if err != nil {
					t.Fatalf("DecodeQueueClaimWorkResp: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "QueueClaimWorkResp/"+tc.name, b, DecodeQueueClaimWorkResp)
			})
		}
	})

	t.Run("QueueConfirmLeaseReq_and_Resp", func(t *testing.T) {
		inReq := QueueConfirmLeaseReq{
			Header: hdr,
			Req: stqueue.ConfirmLeaseReq{
				ItemIDHash: itemHash,
				LeaseToken: (uint64(17) << 44) | 55,
				LeaseTTLMS: 30_000,
				ClientID:   "worker-1",
			},
		}
		rb, err := EncodeQueueConfirmLeaseReq(inReq)
		if err != nil {
			t.Fatalf("EncodeQueueConfirmLeaseReq: %v", err)
		}
		gotReq, err := DecodeQueueConfirmLeaseReq(rb)
		if err != nil {
			t.Fatalf("DecodeQueueConfirmLeaseReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "QueueConfirmLeaseReq", rb, DecodeQueueConfirmLeaseReq)

		for _, tc := range []struct {
			name string
			in   QueueConfirmLeaseResp
		}{
			{name: "ok", in: QueueConfirmLeaseResp{LeaseExpiresAtMS: 1766000099999}},
			{name: "err", in: QueueConfirmLeaseResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueConfirmLeaseResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueConfirmLeaseResp: %v", err)
			}
			got, err := DecodeQueueConfirmLeaseResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueConfirmLeaseResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueConfirmLeaseResp/"+tc.name, b, DecodeQueueConfirmLeaseResp)
		}
	})

	t.Run("QueueConfirmLeaseBatchReq_and_Resp", func(t *testing.T) {
		itemHash2 := stqueue.HashItemID([]byte("queue-item-2"))
		inReq := QueueConfirmLeaseBatchReq{
			Header: hdr,
			Req: stqueue.ConfirmLeaseBatchReq{
				Items: []stqueue.ConfirmLeaseReq{
					{ItemIDHash: itemHash, LeaseToken: (uint64(17) << 44) | 55, LeaseTTLMS: 30_000, ClientID: "worker-1"},
					{ItemIDHash: itemHash2, LeaseToken: (uint64(17) << 44) | 56, LeaseTTLMS: 15_000, ClientID: ""},
				},
			},
		}
		rb, err := EncodeQueueConfirmLeaseBatchReq(inReq)
		if err != nil {
			t.Fatalf("EncodeQueueConfirmLeaseBatchReq: %v", err)
		}
		gotReq, err := DecodeQueueConfirmLeaseBatchReq(rb)
		if err != nil {
			t.Fatalf("DecodeQueueConfirmLeaseBatchReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "QueueConfirmLeaseBatchReq", rb, DecodeQueueConfirmLeaseBatchReq)

		for _, tc := range []struct {
			name string
			in   QueueConfirmLeaseBatchResp
		}{
			{
				name: "mixed_results",
				in: QueueConfirmLeaseBatchResp{
					Results: []QueueConfirmLeaseBatchItemResp{
						{LeaseExpiresAtMS: 1766000099999},
						{Err: EncodeWireError(stqueue.ErrInvalidLease)},
						{Err: EncodeWireError(stqueue.ErrCanceled)},
					},
				},
			},
			{name: "empty", in: QueueConfirmLeaseBatchResp{}},
			{name: "top_err", in: QueueConfirmLeaseBatchResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueConfirmLeaseBatchResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueConfirmLeaseBatchResp: %v", err)
			}
			got, err := DecodeQueueConfirmLeaseBatchResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueConfirmLeaseBatchResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueConfirmLeaseBatchResp/"+tc.name, b, DecodeQueueConfirmLeaseBatchResp)
		}
	})

	t.Run("QueueAckLeaseBatchReq_and_Resp", func(t *testing.T) {
		itemHash2 := stqueue.HashItemID([]byte("queue-item-2"))
		inReq := QueueAckLeaseBatchReq{
			Header: hdr,
			Req: stqueue.AckLeaseBatchReq{
				Items: []stqueue.AckLeaseReq{
					{ItemIDHash: itemHash, LeaseToken: (uint64(17) << 44) | 55, ClientID: "worker-1", IdempotencyTTLMS: 60_000},
					{ItemIDHash: itemHash2, LeaseToken: (uint64(17) << 44) | 56, ClientID: ""},
				},
			},
		}
		rb, err := EncodeQueueAckLeaseBatchReq(inReq)
		if err != nil {
			t.Fatalf("EncodeQueueAckLeaseBatchReq: %v", err)
		}
		gotReq, err := DecodeQueueAckLeaseBatchReq(rb)
		if err != nil {
			t.Fatalf("DecodeQueueAckLeaseBatchReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "QueueAckLeaseBatchReq", rb, DecodeQueueAckLeaseBatchReq)

		for _, tc := range []struct {
			name string
			in   QueueAckLeaseBatchResp
		}{
			{
				name: "mixed_results",
				in: QueueAckLeaseBatchResp{
					Results: []QueueAckLeaseBatchItemResp{
						{},
						{Err: EncodeWireError(stqueue.ErrInvalidLease)},
					},
				},
			},
			{name: "empty", in: QueueAckLeaseBatchResp{}},
			{name: "top_err", in: QueueAckLeaseBatchResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueAckLeaseBatchResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueAckLeaseBatchResp: %v", err)
			}
			got, err := DecodeQueueAckLeaseBatchResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueAckLeaseBatchResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueAckLeaseBatchResp/"+tc.name, b, DecodeQueueAckLeaseBatchResp)
		}
	})

	t.Run("QueueExtendLeaseReq_and_Resp", func(t *testing.T) {
		inReq := QueueExtendLeaseReq{
			Header: hdr,
			Req: stqueue.ExtendLeaseReq{
				ItemIDHash:    itemHash,
				LeaseToken:    (uint64(17) << 44) | 77,
				NewLeaseTTLMS: 60_000,
				Confirm:       true,
				ClientID:      "worker-2",
			},
		}
		rb, err := EncodeQueueExtendLeaseReq(inReq)
		if err != nil {
			t.Fatalf("EncodeQueueExtendLeaseReq: %v", err)
		}
		gotReq, err := DecodeQueueExtendLeaseReq(rb)
		if err != nil {
			t.Fatalf("DecodeQueueExtendLeaseReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "QueueExtendLeaseReq", rb, DecodeQueueExtendLeaseReq)

		for _, tc := range []struct {
			name string
			in   QueueExtendLeaseResp
		}{
			{name: "ok", in: QueueExtendLeaseResp{LeaseExpiresAtMS: 1766000159999}},
			{name: "err", in: QueueExtendLeaseResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueExtendLeaseResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueExtendLeaseResp: %v", err)
			}
			got, err := DecodeQueueExtendLeaseResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueExtendLeaseResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueExtendLeaseResp/"+tc.name, b, DecodeQueueExtendLeaseResp)
		}
	})

	t.Run("QueueAckLeaseReq_and_Resp", func(t *testing.T) {
		inReq := QueueAckLeaseReq{
			Header: hdr,
			Req: stqueue.AckLeaseReq{
				ItemIDHash:       itemHash,
				LeaseToken:       (uint64(17) << 44) | 88,
				ClientID:         "worker-3",
				IdempotencyTTLMS: 120_000,
			},
		}
		rb, err := EncodeQueueAckLeaseReq(inReq)
		if err != nil {
			t.Fatalf("EncodeQueueAckLeaseReq: %v", err)
		}
		gotReq, err := DecodeQueueAckLeaseReq(rb)
		if err != nil {
			t.Fatalf("DecodeQueueAckLeaseReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "QueueAckLeaseReq", rb, DecodeQueueAckLeaseReq)

		for _, tc := range []struct {
			name string
			in   QueueAckLeaseResp
		}{
			{name: "ok", in: QueueAckLeaseResp{}},
			{name: "err", in: QueueAckLeaseResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueAckLeaseResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueAckLeaseResp: %v", err)
			}
			got, err := DecodeQueueAckLeaseResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueAckLeaseResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueAckLeaseResp/"+tc.name, b, DecodeQueueAckLeaseResp)
		}
	})

	t.Run("QueueRequeueReq_and_Resp", func(t *testing.T) {
		flagsVal := uint16(0x0042)
		attemptVal := uint32(5)
		zeroFlags := uint16(0)
		zeroAttempt := uint32(0)
		cases := []struct {
			name string
			in   QueueRequeueReq
		}{
			{
				name: "all_optionals_set",
				in: QueueRequeueReq{
					Header: hdr,
					Req: stqueue.RequeueReq{
						ItemIDHash:     itemHash,
						LeaseToken:     (uint64(17) << 44) | 99,
						NewAtMS:        1766000050000,
						NewPointer:     &ptr2,
						Flags:          &flagsVal,
						Attempt:        &attemptVal,
						Payload:        []byte("updated-payload"),
						ReplacePayload: true,
						ClientID:       "worker-4",
					},
				},
			},
			{
				name: "zero_value_optionals",
				in: QueueRequeueReq{
					Header: hdr,
					Req: stqueue.RequeueReq{
						ItemIDHash: itemHash,
						LeaseToken: (uint64(17) << 44) | 100,
						NewAtMS:    0,
						Flags:      &zeroFlags,
						Attempt:    &zeroAttempt,
					},
				},
			},
			{
				name: "nil_optionals",
				in: QueueRequeueReq{
					Header: hdr,
					Req: stqueue.RequeueReq{
						ItemIDHash: itemHash,
						LeaseToken: (uint64(17) << 44) | 101,
						NewAtMS:    1766000060000,
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rb, err := EncodeQueueRequeueReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeQueueRequeueReq: %v", err)
				}
				got, err := DecodeQueueRequeueReq(rb)
				if err != nil {
					t.Fatalf("DecodeQueueRequeueReq: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "QueueRequeueReq/"+tc.name, rb, DecodeQueueRequeueReq)
			})
		}

		for _, tc := range []struct {
			name string
			in   QueueRequeueResp
		}{
			{name: "ok", in: QueueRequeueResp{}},
			{name: "err", in: QueueRequeueResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueRequeueResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueRequeueResp: %v", err)
			}
			got, err := DecodeQueueRequeueResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueRequeueResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueRequeueResp/"+tc.name, b, DecodeQueueRequeueResp)
		}
	})

	t.Run("QueueUnclaimAndParkReq_and_Resp", func(t *testing.T) {
		cases := []struct {
			name string
			in   QueueUnclaimAndParkReq
		}{
			{
				name: "items_and_park",
				in: QueueUnclaimAndParkReq{
					Header: hdr,
					Req: stqueue.UnclaimAndParkReq{
						Pointer: ptr1,
						Items: []stqueue.AckLeaseReq{
							{
								ItemIDHash: itemHash,
								LeaseToken: (uint64(17) << 44) | 10,
								ClientID:   "w1",
							},
							{
								ItemIDHash:       stqueue.HashItemID([]byte("item-b")),
								LeaseToken:       (uint64(17) << 44) | 11,
								ClientID:         "w2",
								IdempotencyTTLMS: 5000,
							},
						},
						ParkWakeAtMS: 1766000010000,
						ParkTTLMS:    3000,
						RequeueAtMS:  1766000005000,
						ClientID:     "scanner-1",
					},
				},
			},
			{
				name: "park_only_no_items",
				in: QueueUnclaimAndParkReq{
					Header: hdr,
					Req: stqueue.UnclaimAndParkReq{
						Pointer:   ptr2,
						ParkTTLMS: 2000,
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rb, err := EncodeQueueUnclaimAndParkReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeQueueUnclaimAndParkReq: %v", err)
				}
				got, err := DecodeQueueUnclaimAndParkReq(rb)
				if err != nil {
					t.Fatalf("DecodeQueueUnclaimAndParkReq: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("req mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "QueueUnclaimAndParkReq/"+tc.name, rb, DecodeQueueUnclaimAndParkReq)
			})
		}

		for _, tc := range []struct {
			name string
			in   QueueUnclaimAndParkResp
		}{
			{name: "ok", in: QueueUnclaimAndParkResp{}},
			{name: "err", in: QueueUnclaimAndParkResp{Err: sampleWireErr}},
		} {
			b, err := EncodeQueueUnclaimAndParkResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueUnclaimAndParkResp: %v", err)
			}
			got, err := DecodeQueueUnclaimAndParkResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueUnclaimAndParkResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("resp mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "QueueUnclaimAndParkResp/"+tc.name, b, DecodeQueueUnclaimAndParkResp)
		}
	})
}

func TestQueueCodecWireErrors(t *testing.T) {
	queueErrors := []struct {
		name     string
		sentinel error
		code     WireErrorCode
	}{
		{"ErrNotFound", stqueue.ErrNotFound, WireErrQueueNotFound},
		{"ErrDuplicateItem", stqueue.ErrDuplicateItem, WireErrQueueDuplicateItem},
		{"ErrIdempotentDuplicate", stqueue.ErrIdempotentDuplicate, WireErrQueueIdempotentDuplicate},
		{"ErrInvalidLease", stqueue.ErrInvalidLease, WireErrQueueInvalidLease},
		{"ErrItemLeased", stqueue.ErrItemLeased, WireErrQueueItemLeased},
		{"ErrOverlayFull", stqueue.ErrOverlayFull, WireErrQueueOverlayFull},
		{"ErrArenaFull", stqueue.ErrArenaFull, WireErrQueueArenaFull},
		{"ErrInvalidArg", stqueue.ErrInvalidArg, WireErrQueueInvalidArg},
		{"ErrCanceled", stqueue.ErrCanceled, WireErrQueueCanceled},
		{"ErrClosed", stqueue.ErrClosed, WireErrQueueClosed},
		{"ErrFenced", stqueue.ErrFenced, WireErrQueueFenced},
		{"ErrSingletonExists", stqueue.ErrSingletonExists, WireErrQueueSingletonExists},
		{"ErrLimitExceeded", statestore.ErrLimitExceeded, WireErrLimitExceeded},
	}

	for _, tc := range queueErrors {
		t.Run(tc.name, func(t *testing.T) {
			wrapped := fmt.Errorf("ctx detail: %w", tc.sentinel)
			we := EncodeWireError(wrapped)
			if we.Code != tc.code {
				t.Fatalf("EncodeWireError(%s) code = %d, want %d", tc.name, we.Code, tc.code)
			}
			w := newBinWriter(wireErrHint(we))
			w.putWireError(we)
			r := newBinReader(w.buf)
			decWE, err := r.getWireError()
			if err != nil {
				t.Fatalf("getWireError: %v", err)
			}
			if err := r.checkDone(); err != nil {
				t.Fatalf("checkDone: %v", err)
			}
			decErr := DecodeWireError(decWE)
			if !errors.Is(decErr, tc.sentinel) {
				t.Fatalf("DecodeWireError(%s) = %v, want errors.Is(_, %v)", tc.name, decErr, tc.sentinel)
			}
		})
	}

	t.Run("MutationOutcomeUnknown_precedence_over_fenced", func(t *testing.T) {
		for _, errIn := range []error{
			stqueue.ErrMutationOutcomeUnknown,
			fmt.Errorf("%w: %w", stqueue.ErrMutationOutcomeUnknown, stqueue.ErrFenced),
			fmt.Errorf("%w: %w", stqueue.ErrMutationOutcomeUnknown, &NotPrimaryError{ShardID: 1}),
			fmt.Errorf("%w: %w", engine.ErrMutationOutcomeUnknown, stqueue.ErrFenced),
		} {
			we := EncodeWireError(errIn)
			if we.Code != WireErrMutationOutcomeUnknown {
				t.Fatalf("EncodeWireError(%v) code = %d, want WireErrMutationOutcomeUnknown (%d)",
					errIn, we.Code, WireErrMutationOutcomeUnknown)
			}
			dec := DecodeWireError(we)
			if !errors.Is(dec, engine.ErrMutationOutcomeUnknown) {
				t.Fatalf("DecodeWireError = %v, want engine.ErrMutationOutcomeUnknown", dec)
			}
		}
	})

	t.Run("mapQueueError_closed_preserves_queue_sentinel", func(t *testing.T) {
		mapped := mapQueueError(stqueue.ErrClosed)
		we := EncodeWireError(mapped)
		if we.Code != WireErrQueueClosed {
			t.Fatalf("EncodeWireError(mapQueueError(stqueue.ErrClosed)) code = %d, want WireErrQueueClosed (%d)",
				we.Code, WireErrQueueClosed)
		}
		dec := DecodeWireError(we)
		if !errors.Is(dec, stqueue.ErrClosed) {
			t.Fatalf("DecodeWireError = %v, want stqueue.ErrClosed", dec)
		}
	})

	t.Run("isRetryableClientError_queue_sentinels", func(t *testing.T) {
		for _, retryableErr := range []error{stqueue.ErrFenced, stqueue.ErrClosed} {
			ok, _, _ := isRetryableClientError(retryableErr)
			if !ok {
				t.Fatalf("isRetryableClientError(%v) = false, want true", retryableErr)
			}
		}
		for _, nonRetryableErr := range []error{
			stqueue.ErrNotFound,
			stqueue.ErrDuplicateItem,
			stqueue.ErrInvalidLease,
			stqueue.ErrInvalidArg,
			stqueue.ErrCanceled,
		} {
			ok, _, _ := isRetryableClientError(nonRetryableErr)
			if ok {
				t.Fatalf("isRetryableClientError(%v) = true, want false", nonRetryableErr)
			}
		}
	})
}

func assertCodecRoundTrip[T any](
	t *testing.T,
	name string,
	in T,
	encode func(T) ([]byte, error),
	decode func([]byte) (T, error),
) {
	t.Helper()
	b, err := encode(in)
	if err != nil {
		t.Fatalf("%s: encode: %v", name, err)
	}
	got, err := decode(b)
	if err != nil {
		t.Fatalf("%s: decode: %v", name, err)
	}
	if !reflect.DeepEqual(got, in) {
		t.Fatalf("%s: round-trip mismatch:\ngot:  %+v\nwant: %+v", name, got, in)
	}
	assertTruncatedAndTrailing(t, name, b, decode)
}

func TestQueueCodecExtendedOpsRoundTripAndFraming(t *testing.T) {
	hdr := ClientHeader{ShardID: 19, Epoch: 8, TableVersion: 41}
	ptr1 := testQueuePointer(11)
	ptr2 := testQueuePointer(22)
	gid1 := testBytes16(0x11)
	gid2 := testBytes16(0x22)
	scope1 := testBytes16(0x44)
	itemHash1 := stqueue.HashItemID([]byte("ext-item-1"))
	itemHash2 := stqueue.HashItemID([]byte("ext-item-2"))
	sampleWireErr := EncodeWireError(fmt.Errorf("detail: %w", stqueue.ErrNotFound))

	sampleTopKeys := []stqueue.TopKeyEntry{
		{KeyHash: 0x1234, KeySample: []byte("k-1"), Count: 99, Error: 2},
		{KeyHash: 0x5678, KeySample: nil, Count: 42, Error: 0},
	}
	sampleBucketRanking := stqueue.BucketRankingEntry{
		Pointer:        ptr1,
		Depth:          120,
		HotCount:       40,
		L0Count:        30,
		ColdCount:      50,
		InProgCount:    4,
		Parked:         true,
		ParkWakeAtMS:   1766000015000,
		NextAtMS:       1766000001000,
		EstCardinality: 312.5,
		TopKeys:        sampleTopKeys,
		TotalObserved:  9001,
		MeanExecTimeMS: 125.75,
		CompletionRate: 32.5,
		EstBurndownSec: 3.69,
		BurndownKnown:  true,
		BurndownSource: "bucket_rate",
	}
	sampleBucketInsp := stqueue.BucketInspection{
		BucketRankingEntry: sampleBucketRanking,
		Priority:           200,
		Paused:             true,
	}
	sampleStoredItem := stqueue.StoredItem{
		Pointer:             ptr1,
		ItemID:              []byte("stored-item-1"),
		ItemIDHash:          itemHash1,
		GroupID:             gid1,
		AtMS:                1766000002000,
		EnqueueLSN:          555,
		Flags:               0x0013,
		ConstraintKeys:      []byte("ck-stored"),
		Payload:             []byte("payload-stored"),
		Attempt:             3,
		ScavengeCount:       1,
		ProvisionalExpiries: 2,
		InProgress:          true,
		LeaseToken:          (uint64(19) << 44) | 77,
		LeaseExpiresAtMS:    1766000032000,
		ClientID:            "worker-ext",
		Provisional:         false,
		Location:            stqueue.ItemLocInProg,
	}

	t.Run("CommitLease", func(t *testing.T) {
		assertCodecRoundTrip(t, "CommitLeaseReq", QueueCommitLeaseReq{
			Header: hdr,
			Req: stqueue.CommitLeaseReq{
				Ack: stqueue.AckLeaseReq{
					ItemIDHash:       itemHash1,
					LeaseToken:       (uint64(19) << 44) | 1,
					ClientID:         "worker-c",
					IdempotencyTTLMS: 30_000,
				},
				Next: []stqueue.EnqueueReq{
					{
						Pointer:            ptr1,
						ItemID:             []byte("follow-1"),
						GroupID:            gid1,
						AtMS:               1766000003000,
						Flags:              7,
						Attempt:            1,
						PointerFlags:       stqueue.PointerFlagSequential,
						Sequential:         true,
						ConstraintKeys:     []byte("ck-f1"),
						Payload:            []byte("p-f1"),
						RawKeyHash:         0xabcdef,
						KeySample:          []byte("ks-1"),
						PriorityHint:       150,
						PriorityVersion:    12,
						PriorityScopeLevel: stqueue.ScopeLevelL4,
						SingletonKeyHash:   stqueue.HashSingletonKey("commit-sgl-key"),
						HasSingletonKey:    true,
						TrackSingleton:     true,
						FinalizeOnEmpty:    true,
					},
				},
			},
		}, EncodeQueueCommitLeaseReq, DecodeQueueCommitLeaseReq)

		assertCodecRoundTrip(t, "CommitLeaseReq/empty_next", QueueCommitLeaseReq{
			Header: hdr,
			Req: stqueue.CommitLeaseReq{
				Ack: stqueue.AckLeaseReq{ItemIDHash: itemHash1, LeaseToken: (uint64(19) << 44) | 2},
			},
		}, EncodeQueueCommitLeaseReq, DecodeQueueCommitLeaseReq)

		assertCodecRoundTrip(t, "CommitLeaseResp/ok", QueueCommitLeaseResp{
			Results: []stqueue.EnqueueResp{
				{LSN: 1001, ItemIDHash: itemHash1, ExistingGroupID: gid1},
				{LSN: 1001, ItemIDHash: itemHash2, ExistingGroupID: gid2},
			},
		}, EncodeQueueCommitLeaseResp, DecodeQueueCommitLeaseResp)
		assertCodecRoundTrip(t, "CommitLeaseResp/err", QueueCommitLeaseResp{Err: sampleWireErr}, EncodeQueueCommitLeaseResp, DecodeQueueCommitLeaseResp)
	})

	t.Run("CancelItem", func(t *testing.T) {
		assertCodecRoundTrip(t, "CancelItemReq", QueueCancelItemReq{
			Header: hdr,
			Req:    stqueue.CancelItemReq{Pointer: ptr1, ItemIDHash: itemHash1, GroupID: gid1},
		}, EncodeQueueCancelItemReq, DecodeQueueCancelItemReq)
		assertCodecRoundTrip(t, "CancelItemResp/ok", QueueCancelItemResp{}, EncodeQueueCancelItemResp, DecodeQueueCancelItemResp)
		assertCodecRoundTrip(t, "CancelItemResp/err", QueueCancelItemResp{Err: sampleWireErr}, EncodeQueueCancelItemResp, DecodeQueueCancelItemResp)
	})

	t.Run("CancelPointer", func(t *testing.T) {
		assertCodecRoundTrip(t, "CancelPointerReq", QueueCancelPointerReq{Header: hdr, Pointer: ptr1}, EncodeQueueCancelPointerReq, DecodeQueueCancelPointerReq)
		assertCodecRoundTrip(t, "CancelPointerResp/ok", QueueCancelPointerResp{}, EncodeQueueCancelPointerResp, DecodeQueueCancelPointerResp)
		assertCodecRoundTrip(t, "CancelPointerResp/err", QueueCancelPointerResp{Err: sampleWireErr}, EncodeQueueCancelPointerResp, DecodeQueueCancelPointerResp)
	})

	t.Run("CancelGroup", func(t *testing.T) {
		assertCodecRoundTrip(t, "CancelGroupReq", QueueCancelGroupReq{
			Header: hdr,
			Req:    stqueue.CancelGroupReq{GroupID: gid1, GroupScope: scope1},
		}, EncodeQueueCancelGroupReq, DecodeQueueCancelGroupReq)
		assertCodecRoundTrip(t, "CancelGroupResp/ok", QueueCancelGroupResp{}, EncodeQueueCancelGroupResp, DecodeQueueCancelGroupResp)
		assertCodecRoundTrip(t, "CancelGroupResp/err", QueueCancelGroupResp{Err: sampleWireErr}, EncodeQueueCancelGroupResp, DecodeQueueCancelGroupResp)
	})

	t.Run("BulkCancel", func(t *testing.T) {
		assertCodecRoundTrip(t, "BulkCancelReq", QueueBulkCancelReq{
			Header: hdr,
			Req:    stqueue.BulkCancelReq{GroupScope: scope1, StartMS: 1000, EndMS: 9000},
		}, EncodeQueueBulkCancelReq, DecodeQueueBulkCancelReq)
		assertCodecRoundTrip(t, "BulkCancelResp/ok", QueueBulkCancelResp{}, EncodeQueueBulkCancelResp, DecodeQueueBulkCancelResp)
		assertCodecRoundTrip(t, "BulkCancelResp/err", QueueBulkCancelResp{Err: sampleWireErr}, EncodeQueueBulkCancelResp, DecodeQueueBulkCancelResp)
	})

	t.Run("ParkBucket", func(t *testing.T) {
		assertCodecRoundTrip(t, "ParkBucketReq", QueueParkBucketReq{
			Header: hdr,
			Req:    stqueue.ParkBucketReq{Pointer: ptr1, WakeAtMS: 1766000010000, TTLMS: 5000},
		}, EncodeQueueParkBucketReq, DecodeQueueParkBucketReq)
		assertCodecRoundTrip(t, "ParkBucketResp/ok", QueueParkBucketResp{}, EncodeQueueParkBucketResp, DecodeQueueParkBucketResp)
		assertCodecRoundTrip(t, "ParkBucketResp/err", QueueParkBucketResp{Err: sampleWireErr}, EncodeQueueParkBucketResp, DecodeQueueParkBucketResp)
	})

	t.Run("WakeGroup", func(t *testing.T) {
		assertCodecRoundTrip(t, "WakeGroupReq/with_ptr", QueueWakeGroupReq{
			Header: hdr,
			Req:    stqueue.WakeGroupReq{GroupScope: scope1, Pointer: &ptr1},
		}, EncodeQueueWakeGroupReq, DecodeQueueWakeGroupReq)
		assertCodecRoundTrip(t, "WakeGroupReq/no_ptr", QueueWakeGroupReq{
			Header: hdr,
			Req:    stqueue.WakeGroupReq{GroupScope: scope1},
		}, EncodeQueueWakeGroupReq, DecodeQueueWakeGroupReq)
		assertCodecRoundTrip(t, "WakeGroupResp/ok", QueueWakeGroupResp{}, EncodeQueueWakeGroupResp, DecodeQueueWakeGroupResp)
		assertCodecRoundTrip(t, "WakeGroupResp/err", QueueWakeGroupResp{Err: sampleWireErr}, EncodeQueueWakeGroupResp, DecodeQueueWakeGroupResp)
	})

	t.Run("Scavenge", func(t *testing.T) {
		assertCodecRoundTrip(t, "ScavengeReq", QueueScavengeReq{
			Header: hdr,
			Req:    stqueue.ScavengeReq{MaxItems: 250, RequeueDelayMS: 1500},
		}, EncodeQueueScavengeReq, DecodeQueueScavengeReq)
		assertCodecRoundTrip(t, "ScavengeResp/ok", QueueScavengeResp{
			Resp: stqueue.ScavengeResp{
				Requeued:            10,
				ProvisionalRequeued: 4,
				ConfirmedRequeued:   6,
				DroppedCanceled:     2,
				ScavengeDropped:     1,
			},
		}, EncodeQueueScavengeResp, DecodeQueueScavengeResp)
		assertCodecRoundTrip(t, "ScavengeResp/err", QueueScavengeResp{Err: sampleWireErr}, EncodeQueueScavengeResp, DecodeQueueScavengeResp)
	})

	t.Run("ItemsByGroup", func(t *testing.T) {
		assertCodecRoundTrip(t, "ItemsByGroupReq", QueueItemsByGroupReq{
			Header: hdr,
			Req:    stqueue.ItemsByGroupReq{GroupID: gid1, GroupScope: scope1},
		}, EncodeQueueItemsByGroupReq, DecodeQueueItemsByGroupReq)
		assertCodecRoundTrip(t, "ItemsByGroupReq/cursor", QueueItemsByGroupReq{
			Header:          hdr,
			Req:             stqueue.ItemsByGroupReq{GroupID: gid1, GroupScope: scope1},
			HasAfterCursor:  true,
			AfterItemIDHash: itemHash2,
		}, EncodeQueueItemsByGroupReq, DecodeQueueItemsByGroupReq)
		assertCodecRoundTrip(t, "ItemsByGroupResp/ok", QueueItemsByGroupResp{
			GroupID:   gid1,
			Truncated: true,
			Items: []stqueue.GroupJobSummary{
				{
					ItemIDHash:  itemHash1,
					PointerHash: ptr1.PointerHash(),
					Pointer:     ptr1,
					AtMS:        1766000001000,
					EnqueueLSN:  42,
					InProg:      true,
					InL0:        false,
					InCold:      true,
					ColdLoc: coldqueue.ColdLocHint{
						BlockID:    7,
						BlockEpoch: 99,
						SlotOrPage: 12,
						BlockType:  coldqueue.BlockType(1),
						Valid:      true,
					},
				},
			},
		}, EncodeQueueItemsByGroupResp, DecodeQueueItemsByGroupResp)
		assertCodecRoundTrip(t, "ItemsByGroupResp/err", QueueItemsByGroupResp{Err: sampleWireErr}, EncodeQueueItemsByGroupResp, DecodeQueueItemsByGroupResp)
	})

	t.Run("Stats", func(t *testing.T) {
		assertCodecRoundTrip(t, "StatsReq", QueueStatsReq{Header: hdr}, EncodeQueueStatsReq, DecodeQueueStatsReq)
		assertCodecRoundTrip(t, "StatsResp/ok", QueueStatsResp{
			Stats: stqueue.QueueStats{
				BacklogSize:          100,
				InProgCount:          5,
				ReadyPointerCount:    12,
				ParkedPointerCount:   3,
				HotItemCount:         60,
				L0ItemCount:          20,
				ColdItemCount:        20,
				PendingFinalizeCount: 2,
				AllocatedHotChunks:   10,
				AllocatedHotBytes:    40960,
				AdaptiveKHot:         64,
				OverlayBytes:         8192,
				CommittedLSN:         900,
				PersistedCommitLSN:   880,
				AppliedLSN:           900,
				CheckpointLSN:        850,
				CanceledGroups:       4,
				CanceledItems:        11,
				CanceledPointers:     2,
				BulkCancelRules:      1,
				ScavengeDropped:      7,
			},
		}, EncodeQueueStatsResp, DecodeQueueStatsResp)
		assertCodecRoundTrip(t, "StatsResp/err", QueueStatsResp{Err: sampleWireErr}, EncodeQueueStatsResp, DecodeQueueStatsResp)
	})

	t.Run("GroupSketches", func(t *testing.T) {
		assertCodecRoundTrip(t, "GroupSketchesReq", QueueGroupSketchesReq{Header: hdr, GroupScope: scope1}, EncodeQueueGroupSketchesReq, DecodeQueueGroupSketchesReq)
		var snap stqueue.GroupSketchesSnapshot
		snap.GroupScope = scope1
		snap.HLLCur[0] = 5
		snap.HLLCur[stqueue.HLLRegisters-1] = 11
		snap.HLLPrev[7] = 3
		snap.EstimatedUniqueKeys = 456.25
		snap.TopKeys = sampleTopKeys
		snap.TotalObserved = 12345
		snap.DepthHistogram[2] = 9
		snap.BacklogSize = 77
		assertCodecRoundTrip(t, "GroupSketchesResp/found", QueueGroupSketchesResp{Found: true, Snapshot: snap}, EncodeQueueGroupSketchesResp, DecodeQueueGroupSketchesResp)
		assertCodecRoundTrip(t, "GroupSketchesResp/not_found", QueueGroupSketchesResp{Found: false}, EncodeQueueGroupSketchesResp, DecodeQueueGroupSketchesResp)
		assertCodecRoundTrip(t, "GroupSketchesResp/err", QueueGroupSketchesResp{Err: sampleWireErr}, EncodeQueueGroupSketchesResp, DecodeQueueGroupSketchesResp)
	})

	t.Run("TelemetrySnapshot", func(t *testing.T) {
		acct := testBytes16(0xA1)
		sc := ptr1.Scope
		assertCodecRoundTrip(t, "TelemetrySnapshotReq/filtered", QueueTelemetrySnapshotReq{
			Header: hdr,
			NowMS:  1766000009000,
			Opts: stqueue.TopKOptions{
				TopN:          25,
				FilterAccount: &acct,
				FilterScope:   &sc,
				FilterLevel:   stqueue.ScopeLevelL3,
			},
		}, EncodeQueueTelemetrySnapshotReq, DecodeQueueTelemetrySnapshotReq)
		assertCodecRoundTrip(t, "TelemetrySnapshotReq/default", QueueTelemetrySnapshotReq{
			Header: hdr,
			NowMS:  1766000009000,
		}, EncodeQueueTelemetrySnapshotReq, DecodeQueueTelemetrySnapshotReq)

		var tSnap stqueue.TopKSnapshot
		tSnap.WindowSeconds = 300.5
		tSnap.HLLRegs[10] = 7
		tSnap.RollingUniqueKeys = 888
		tSnap.BacklogSize = 50
		tSnap.InProgCount = 6
		tSnap.TotalWIP = 56
		tSnap.BucketDepthBins[1] = 12
		tSnap.KeysPerFunctionBins[2] = 4
		tSnap.MaxFunctionKeys = 99
		tSnap.SystemLatencyBinsMS[3] = 15
		tSnap.SojournLatencyBinsMS[4] = 16
		tSnap.ExecDurationBinsMS[5] = 17
		tSnap.TopAccounts = []stqueue.AccountTrafficEntry{{
			AccountID: acct, Enqueues: 10, Claims: 9, Acks: 8, Scavenges: 1, Parks: 2,
			EstOps: 30, EstOpsError: 1, Samples: 15,
			EstEnqueueRPS: 1.5, EstClaimRPS: 1.4, EstAckRPS: 1.3, EstScavengeRPS: 0.1, EstParkRPS: 0.2,
		}}
		tSnap.TopEnvs = []stqueue.EnvTrafficEntry{{
			AccountID: acct, EnvID: testBytes16(0xB2), Enqueues: 5, Claims: 4, Acks: 3, Scavenges: 0, Parks: 1,
			EstOps: 13, EstOpsError: 0, Samples: 6,
			EstEnqueueRPS: 0.5, EstClaimRPS: 0.4, EstAckRPS: 0.3, EstScavengeRPS: 0, EstParkRPS: 0.1,
		}}
		tSnap.TopFunctions = []stqueue.FunctionTrafficEntry{{
			Scope: sc, Enqueues: 8, Claims: 7, Acks: 6, Scavenges: 1, Parks: 0,
			EstOps: 22, EstOpsError: 2, Samples: 9,
			EstEnqueueRPS: 0.8, EstClaimRPS: 0.7, EstAckRPS: 0.6, EstScavengeRPS: 0.1, EstParkRPS: 0,
		}}
		tSnap.TopHotKeys = []stqueue.HotKeyEntry{{
			Pointer: ptr1, Enqueues: 20, Claims: 18, Acks: 17, Scavenges: 1, Parks: 3,
			EstOps: 59, EstOpsError: 3, Samples: 21,
			EstEnqueueRPS: 2.0, EstClaimRPS: 1.8, EstAckRPS: 1.7, EstScavengeRPS: 0.1, EstParkRPS: 0.3,
		}}
		tSnap.TopDeadClients = []stqueue.ClientTrafficEntry{{
			ClientID: "dead-worker-1", ConfirmedDeaths: 4, ProvisionalDeaths: 2, StaleTokenRejects: 5,
			EstOps: 11, EstOpsError: 1, Samples: 7, EstDeathRPS: 0.02, EstZombieRPS: 0.015,
		}}
		tSnap.TopBucketsByDepth = []stqueue.BucketRankingEntry{sampleBucketRanking}
		tSnap.TopBucketsByCardinality = []stqueue.BucketRankingEntry{sampleBucketRanking}
		tSnap.TopBucketsByBurndown = []stqueue.BucketRankingEntry{sampleBucketRanking}
		sampleLL := stqueue.LittlesLawMetrics{
			Scope: sc, BacklogSize: 30, InProgCount: 5, TotalWIP: 35,
			EnqueueCount: 100, ClaimCount: 95, AckCount: 90, ScavengeCount: 2,
			SumSystemWaitMS: 500, SumSojournWaitMS: 900, SumQueueWaitMS: 1200, SumExecTimeMS: 4500,
			ArrivalRate: 10.0, DispatchRate: 9.5, CompletionRate: 9.0, ScavengeRate: 0.2,
			MeanSystemWaitMS: 5.2, MeanSojournWaitMS: 9.4, MeanQueueWaitMS: 12.6, MeanExecTimeMS: 50.0,
			ImpliedQueueWaitSec: 3.0, ImpliedWIPTimeSec: 0.55, ImpliedTotalResidenceSec: 3.5,
			EstDrainSec: 3.33, SaturationRatio: 1.11, LittlesLawDrift: 0.42,
		}
		tSnap.EnvLittlesLaw = []stqueue.LittlesLawMetrics{sampleLL}
		tSnap.FunctionLittlesLaw = []stqueue.LittlesLawMetrics{sampleLL}

		assertCodecRoundTrip(t, "TelemetrySnapshotResp/ok", QueueTelemetrySnapshotResp{Snapshot: tSnap}, EncodeQueueTelemetrySnapshotResp, DecodeQueueTelemetrySnapshotResp)
		assertCodecRoundTrip(t, "TelemetrySnapshotResp/err", QueueTelemetrySnapshotResp{Err: sampleWireErr}, EncodeQueueTelemetrySnapshotResp, DecodeQueueTelemetrySnapshotResp)
	})

	t.Run("ClientDeathStats", func(t *testing.T) {
		assertCodecRoundTrip(t, "ClientDeathStatsReq", QueueClientDeathStatsReq{Header: hdr}, EncodeQueueClientDeathStatsReq, DecodeQueueClientDeathStatsReq)
		assertCodecRoundTrip(t, "ClientDeathStatsResp/ok", QueueClientDeathStatsResp{
			Snapshot: stqueue.ClientDeathSnapshot{
				TopDeadClients:             sampleTopKeys,
				TopProvisionalDeathClients: sampleTopKeys[:1],
				TopZombieClients:           sampleTopKeys[1:],
				Clients: []stqueue.ClientDeathEntry{
					{
						ClientID:          "worker-dead",
						ConfirmedDeaths:   3,
						ProvisionalDeaths: 2,
						StaleTokenRejects: 7,
						ActiveLeases:      1,
						LastDeathAtMS:     1766000011000,
					},
				},
			},
		}, EncodeQueueClientDeathStatsResp, DecodeQueueClientDeathStatsResp)
		assertCodecRoundTrip(t, "ClientDeathStatsResp/err", QueueClientDeathStatsResp{Err: sampleWireErr}, EncodeQueueClientDeathStatsResp, DecodeQueueClientDeathStatsResp)
	})

	t.Run("InspectBucket", func(t *testing.T) {
		assertCodecRoundTrip(t, "InspectBucketReq", QueueInspectBucketReq{Header: hdr, Pointer: ptr1}, EncodeQueueInspectBucketReq, DecodeQueueInspectBucketReq)
		assertCodecRoundTrip(t, "InspectBucketResp/found", QueueInspectBucketResp{Found: true, Inspection: sampleBucketInsp}, EncodeQueueInspectBucketResp, DecodeQueueInspectBucketResp)
		assertCodecRoundTrip(t, "InspectBucketResp/not_found", QueueInspectBucketResp{Found: false}, EncodeQueueInspectBucketResp, DecodeQueueInspectBucketResp)
		assertCodecRoundTrip(t, "InspectBucketResp/err", QueueInspectBucketResp{Err: sampleWireErr}, EncodeQueueInspectBucketResp, DecodeQueueInspectBucketResp)
	})

	t.Run("InspectItem", func(t *testing.T) {
		assertCodecRoundTrip(t, "InspectItemReq/with_ptr", QueueInspectItemReq{
			Header: hdr,
			Req:    stqueue.InspectItemReq{ItemIDHash: itemHash1, Pointer: &ptr1, GroupScope: scope1},
		}, EncodeQueueInspectItemReq, DecodeQueueInspectItemReq)
		assertCodecRoundTrip(t, "InspectItemReq/no_ptr", QueueInspectItemReq{
			Header: hdr,
			Req:    stqueue.InspectItemReq{ItemIDHash: itemHash1},
		}, EncodeQueueInspectItemReq, DecodeQueueInspectItemReq)
		assertCodecRoundTrip(t, "InspectItemResp/ok", QueueInspectItemResp{
			Inspection: stqueue.ItemInspection{
				Item:            sampleStoredItem,
				Bucket:          sampleBucketInsp,
				Position:        14,
				PositionExact:   true,
				ScheduledWaitMS: 2500,
				EstQueueWaitSec: 1.75,
				EstStartETASec:  2.5,
				EstFinishETASec: 2.625,
				ETAKnown:        true,
				ETASource:       "bucket_rate",
			},
		}, EncodeQueueInspectItemResp, DecodeQueueInspectItemResp)
		assertCodecRoundTrip(t, "InspectItemResp/err", QueueInspectItemResp{Err: sampleWireErr}, EncodeQueueInspectItemResp, DecodeQueueInspectItemResp)
	})

	t.Run("SetScopePriority", func(t *testing.T) {
		assertCodecRoundTrip(t, "SetScopePriorityReq", QueueSetScopePriorityReq{
			Header: hdr,
			Req: stqueue.SetScopePriorityReq{
				Level:    stqueue.ScopeLevelPointer,
				ScopeID:  scope1,
				Pointer:  ptr1,
				Priority: 300,
				Version:  42,
				Explicit: true,
			},
		}, EncodeQueueSetScopePriorityReq, DecodeQueueSetScopePriorityReq)
		assertCodecRoundTrip(t, "SetScopePriorityResp/ok", QueueSetScopePriorityResp{}, EncodeQueueSetScopePriorityResp, DecodeQueueSetScopePriorityResp)
		assertCodecRoundTrip(t, "SetScopePriorityResp/err", QueueSetScopePriorityResp{Err: sampleWireErr}, EncodeQueueSetScopePriorityResp, DecodeQueueSetScopePriorityResp)
	})

	t.Run("PauseScope_and_UnpauseScope_and_IsScopePaused", func(t *testing.T) {
		assertCodecRoundTrip(t, "PauseScopeReq", QueuePauseScopeReq{
			Header: hdr,
			Req:    stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL1, ScopeID: scope1, Version: 1766000012345},
		}, EncodeQueuePauseScopeReq, DecodeQueuePauseScopeReq)
		assertCodecRoundTrip(t, "PauseScopeResp/ok", QueuePauseScopeResp{}, EncodeQueuePauseScopeResp, DecodeQueuePauseScopeResp)
		assertCodecRoundTrip(t, "PauseScopeResp/err", QueuePauseScopeResp{Err: sampleWireErr}, EncodeQueuePauseScopeResp, DecodeQueuePauseScopeResp)

		assertCodecRoundTrip(t, "UnpauseScopeReq", QueueUnpauseScopeReq{
			Header: hdr,
			Req:    stqueue.PauseScopeReq{Level: stqueue.ScopeLevelL4, ScopeID: scope1, Version: 1766000012346},
		}, EncodeQueueUnpauseScopeReq, DecodeQueueUnpauseScopeReq)
		assertCodecRoundTrip(t, "UnpauseScopeResp/ok", QueueUnpauseScopeResp{}, EncodeQueueUnpauseScopeResp, DecodeQueueUnpauseScopeResp)
		assertCodecRoundTrip(t, "UnpauseScopeResp/err", QueueUnpauseScopeResp{Err: sampleWireErr}, EncodeQueueUnpauseScopeResp, DecodeQueueUnpauseScopeResp)

		assertCodecRoundTrip(t, "IsScopePausedReq", QueueIsScopePausedReq{
			Header: hdr, Level: stqueue.ScopeLevelL2, ScopeID: scope1,
		}, EncodeQueueIsScopePausedReq, DecodeQueueIsScopePausedReq)
		assertCodecRoundTrip(t, "IsScopePausedResp/true", QueueIsScopePausedResp{Paused: true}, EncodeQueueIsScopePausedResp, DecodeQueueIsScopePausedResp)
		assertCodecRoundTrip(t, "IsScopePausedResp/false", QueueIsScopePausedResp{Paused: false}, EncodeQueueIsScopePausedResp, DecodeQueueIsScopePausedResp)
		assertCodecRoundTrip(t, "IsScopePausedResp/err", QueueIsScopePausedResp{Err: sampleWireErr}, EncodeQueueIsScopePausedResp, DecodeQueueIsScopePausedResp)
	})

	t.Run("GetItem", func(t *testing.T) {
		assertCodecRoundTrip(t, "GetItemReq/with_ptr", QueueGetItemReq{
			Header: hdr,
			Req:    stqueue.GetItemReq{ItemIDHash: itemHash1, Pointer: &ptr1, GroupScope: scope1},
		}, EncodeQueueGetItemReq, DecodeQueueGetItemReq)
		assertCodecRoundTrip(t, "GetItemReq/no_ptr", QueueGetItemReq{
			Header: hdr,
			Req:    stqueue.GetItemReq{ItemIDHash: itemHash1},
		}, EncodeQueueGetItemReq, DecodeQueueGetItemReq)
		assertCodecRoundTrip(t, "GetItemResp/ok", QueueGetItemResp{Item: sampleStoredItem}, EncodeQueueGetItemResp, DecodeQueueGetItemResp)
		assertCodecRoundTrip(t, "GetItemResp/err", QueueGetItemResp{Err: sampleWireErr}, EncodeQueueGetItemResp, DecodeQueueGetItemResp)
	})

	t.Run("PeekPointer", func(t *testing.T) {
		assertCodecRoundTrip(t, "PeekPointerReq", QueuePeekPointerReq{
			Header: hdr,
			Req:    stqueue.PeekPointerReq{Pointer: ptr1, FromMS: 1000, UntilMS: 9000, MaxItems: 128},
		}, EncodeQueuePeekPointerReq, DecodeQueuePeekPointerReq)
		assertCodecRoundTrip(t, "PeekPointerReq/cursor", QueuePeekPointerReq{
			Header: hdr,
			Req: stqueue.PeekPointerReq{
				Pointer:         ptr1,
				FromMS:          1000,
				UntilMS:         9000,
				MaxItems:        128,
				HasAfterCursor:  true,
				AfterAtMS:       5000,
				AfterItemIDHash: itemHash2,
			},
		}, EncodeQueuePeekPointerReq, DecodeQueuePeekPointerReq)
		assertCodecRoundTrip(t, "PeekPointerResp/ok", QueuePeekPointerResp{
			Items:     []stqueue.StoredItem{sampleStoredItem},
			Truncated: true,
		}, EncodeQueuePeekPointerResp, DecodeQueuePeekPointerResp)
		assertCodecRoundTrip(t, "PeekPointerResp/empty", QueuePeekPointerResp{}, EncodeQueuePeekPointerResp, DecodeQueuePeekPointerResp)
		assertCodecRoundTrip(t, "PeekPointerResp/err", QueuePeekPointerResp{Err: sampleWireErr}, EncodeQueuePeekPointerResp, DecodeQueuePeekPointerResp)
	})

	t.Run("ScopeStats", func(t *testing.T) {
		assertCodecRoundTrip(t, "ScopeStatsReq", QueueScopeStatsReq{
			Header: hdr, Scope: ptr1.Scope, Level: stqueue.ScopeLevelL3,
		}, EncodeQueueScopeStatsReq, DecodeQueueScopeStatsReq)
		assertCodecRoundTrip(t, "ScopeStatsResp/ok", QueueScopeStatsResp{
			Stats: stqueue.ScopeStatsResp{
				ReadyCount:   11,
				FutureCount:  22,
				InProgCount:  3,
				ParkedCount:  2,
				ColdCount:    44,
				PointerCount: 5,
			},
		}, EncodeQueueScopeStatsResp, DecodeQueueScopeStatsResp)
		assertCodecRoundTrip(t, "ScopeStatsResp/err", QueueScopeStatsResp{Err: sampleWireErr}, EncodeQueueScopeStatsResp, DecodeQueueScopeStatsResp)
	})

	t.Run("ListPointers", func(t *testing.T) {
		assertCodecRoundTrip(t, "ListPointersReq", QueueListPointersReq{
			Header: hdr, Scope: ptr1.Scope, Level: stqueue.ScopeLevelL1,
		}, EncodeQueueListPointersReq, DecodeQueueListPointersReq)
		assertCodecRoundTrip(t, "ListPointersReq/cursor", QueueListPointersReq{
			Header:           hdr,
			Scope:            ptr1.Scope,
			Level:            stqueue.ScopeLevelL1,
			HasAfterCursor:   true,
			AfterPointerHash: [16]byte(ptr2.PointerHash()),
		}, EncodeQueueListPointersReq, DecodeQueueListPointersReq)
		assertCodecRoundTrip(t, "ListPointersResp/ok", QueueListPointersResp{
			Truncated: true,
			Pointers: []stqueue.PointerSummary{
				{
					Pointer:                 ptr1,
					MinAtMS:                 1766000001000,
					HotCount:                10,
					L0Count:                 20,
					ColdCount:               30,
					ColdWheelCount:          5,
					InProgCount:             2,
					ProvisionalCount:        1,
					AwaitingConfirm:         true,
					ProvisionalLeaseUntilMS: 1766000003000,
					Parked:                  true,
					ParkWakeAtMS:            1766000009000,
					Paused:                  true,
					Sequential:              true,
				},
			},
		}, EncodeQueueListPointersResp, DecodeQueueListPointersResp)
		assertCodecRoundTrip(t, "ListPointersResp/err", QueueListPointersResp{Err: sampleWireErr}, EncodeQueueListPointersResp, DecodeQueueListPointersResp)
	})

	t.Run("ReadyPointers", func(t *testing.T) {
		assertCodecRoundTrip(t, "ReadyPointersReq", QueueReadyPointersReq{Header: hdr}, EncodeQueueReadyPointersReq, DecodeQueueReadyPointersReq)
		assertCodecRoundTrip(t, "ReadyPointersReq/cursor", QueueReadyPointersReq{
			Header:           hdr,
			HasAfterCursor:   true,
			AfterPointerHash: [16]byte(ptr2.PointerHash()),
		}, EncodeQueueReadyPointersReq, DecodeQueueReadyPointersReq)
		assertCodecRoundTrip(t, "ReadyPointersResp/ok", QueueReadyPointersResp{
			Truncated: true,
			Events: []stqueue.ReadyEvent{
				{
					Kind:                    stqueue.ReadyEventReady,
					Pointer:                 ptr2,
					MinAtMS:                 1766000001000,
					Count:                   15,
					WakeAtMS:                1766000005000,
					Priority:                250,
					ProvisionalCount:        2,
					AwaitingConfirm:         true,
					ProvisionalLeaseUntilMS: 1766000003000,
				},
			},
		}, EncodeQueueReadyPointersResp, DecodeQueueReadyPointersResp)
		assertCodecRoundTrip(t, "ReadyPointersResp/err", QueueReadyPointersResp{Err: sampleWireErr}, EncodeQueueReadyPointersResp, DecodeQueueReadyPointersResp)
	})

	t.Run("MutateItemByID", func(t *testing.T) {
		assertCodecRoundTrip(t, "MutateItemByIDReq/with_ptr", QueueMutateItemByIDReq{
			Header: hdr,
			Req: stqueue.MutateItemByIDReq{
				ItemIDHash:       itemHash1,
				Pointer:          &ptr1,
				GroupScope:       scope1,
				Delete:           true,
				IdempotencyTTLMS: 60_000,
				HasAtMS:          true,
				NewAtMS:          1766000050000,
				ResetAttempt:     true,
				UnleasedOnly:     true,
			},
		}, EncodeQueueMutateItemByIDReq, DecodeQueueMutateItemByIDReq)
		assertCodecRoundTrip(t, "MutateItemByIDReq/no_ptr", QueueMutateItemByIDReq{
			Header: hdr,
			Req:    stqueue.MutateItemByIDReq{ItemIDHash: itemHash2, Delete: true},
		}, EncodeQueueMutateItemByIDReq, DecodeQueueMutateItemByIDReq)
		assertCodecRoundTrip(t, "MutateItemByIDResp/ok", QueueMutateItemByIDResp{}, EncodeQueueMutateItemByIDResp, DecodeQueueMutateItemByIDResp)
		assertCodecRoundTrip(t, "MutateItemByIDResp/err", QueueMutateItemByIDResp{Err: sampleWireErr}, EncodeQueueMutateItemByIDResp, DecodeQueueMutateItemByIDResp)
	})

	t.Run("GetSingleton", func(t *testing.T) {
		keyHash := stqueue.HashSingletonKey("wire-sgl-1")
		assertCodecRoundTrip(t, "GetSingletonReq", QueueGetSingletonReq{
			Header:  hdr,
			ScopeL4: scope1,
			KeyHash: keyHash,
		}, EncodeQueueGetSingletonReq, DecodeQueueGetSingletonReq)
		assertCodecRoundTrip(t, "GetSingletonResp/found", QueueGetSingletonResp{
			Found:   true,
			GroupID: gid1,
		}, EncodeQueueGetSingletonResp, DecodeQueueGetSingletonResp)
		assertCodecRoundTrip(t, "GetSingletonResp/absent", QueueGetSingletonResp{
			Found: false,
		}, EncodeQueueGetSingletonResp, DecodeQueueGetSingletonResp)
		assertCodecRoundTrip(t, "GetSingletonResp/err", QueueGetSingletonResp{
			Err: sampleWireErr,
		}, EncodeQueueGetSingletonResp, DecodeQueueGetSingletonResp)
	})

	t.Run("ReleaseSingleton", func(t *testing.T) {
		keyHash := stqueue.HashSingletonKey("wire-sgl-2")
		assertCodecRoundTrip(t, "ReleaseSingletonReq/cas", QueueReleaseSingletonReq{
			Header: hdr,
			Req: stqueue.ReleaseSingletonReq{
				ScopeL4:         scope1,
				KeyHash:         keyHash,
				ExpectedGroupID: gid1,
			},
		}, EncodeQueueReleaseSingletonReq, DecodeQueueReleaseSingletonReq)
		assertCodecRoundTrip(t, "ReleaseSingletonReq/unconditional", QueueReleaseSingletonReq{
			Header: hdr,
			Req: stqueue.ReleaseSingletonReq{
				ScopeL4: scope1,
				KeyHash: keyHash,
			},
		}, EncodeQueueReleaseSingletonReq, DecodeQueueReleaseSingletonReq)
		assertCodecRoundTrip(t, "ReleaseSingletonResp/released", QueueReleaseSingletonResp{
			Released:    true,
			PrevGroupID: gid1,
		}, EncodeQueueReleaseSingletonResp, DecodeQueueReleaseSingletonResp)
		assertCodecRoundTrip(t, "ReleaseSingletonResp/noop", QueueReleaseSingletonResp{
			Released: false,
		}, EncodeQueueReleaseSingletonResp, DecodeQueueReleaseSingletonResp)
		assertCodecRoundTrip(t, "ReleaseSingletonResp/err", QueueReleaseSingletonResp{
			Err: sampleWireErr,
		}, EncodeQueueReleaseSingletonResp, DecodeQueueReleaseSingletonResp)
	})

	t.Run("InspectRun", func(t *testing.T) {
		assertCodecRoundTrip(t, "InspectRunReq/with_scope", QueueInspectRunReq{
			Header:  hdr,
			ScopeL4: scope1,
			GroupID: gid1,
		}, EncodeQueueInspectRunReq, DecodeQueueInspectRunReq)
		assertCodecRoundTrip(t, "InspectRunReq/zero_scope", QueueInspectRunReq{
			Header:  hdr,
			GroupID: gid2,
		}, EncodeQueueInspectRunReq, DecodeQueueInspectRunReq)
		assertCodecRoundTrip(t, "InspectRunResp/tracked_active", QueueInspectRunResp{
			Resp: stqueue.InspectRunResp{
				NormalJobs:   7,
				Finalizing:   false,
				Tracked:      true,
				HasSingleton: true,
			},
		}, EncodeQueueInspectRunResp, DecodeQueueInspectRunResp)
		assertCodecRoundTrip(t, "InspectRunResp/finalizing", QueueInspectRunResp{
			Resp: stqueue.InspectRunResp{
				NormalJobs:   0,
				Finalizing:   true,
				Tracked:      true,
				HasSingleton: false,
			},
		}, EncodeQueueInspectRunResp, DecodeQueueInspectRunResp)
		assertCodecRoundTrip(t, "InspectRunResp/untracked", QueueInspectRunResp{
			Resp: stqueue.InspectRunResp{},
		}, EncodeQueueInspectRunResp, DecodeQueueInspectRunResp)
		assertCodecRoundTrip(t, "InspectRunResp/err", QueueInspectRunResp{
			Err: sampleWireErr,
		}, EncodeQueueInspectRunResp, DecodeQueueInspectRunResp)
	})
}

func TestQueueCodecEnqueueBatchRoundTrip(t *testing.T) {
	hdr := ClientHeader{ShardID: 19, Epoch: 7, TableVersion: 41}
	ptr1 := testQueuePointer(3)
	ptr2 := testQueuePointer(11)
	gid1 := testBytes16(0x11)
	gid2 := testBytes16(0x22)
	itemHash1 := stqueue.HashItemID([]byte("batch-item-1"))
	itemHash2 := stqueue.HashItemID([]byte("batch-item-2"))
	itemHash3 := stqueue.HashItemID([]byte("batch-item-3"))

	reqIn := QueueEnqueueBatchReq{
		Header: hdr,
		Items: []stqueue.EnqueueReq{
			{
				Pointer:            ptr1,
				ItemID:             []byte("batch-item-1"),
				GroupID:            gid1,
				AtMS:               1766000001234,
				Flags:              0x0305,
				Attempt:            4,
				PointerFlags:       stqueue.PointerFlagSequential,
				Sequential:         true,
				ConstraintKeys:     []byte("ck-tenant-1"),
				Payload:            []byte(`{"step":1}`),
				RawKeyHash:         0xdeadbeefcafebabe,
				KeySample:          []byte("user-42"),
				PriorityHint:       250,
				PriorityVersion:    98765,
				PriorityScopeLevel: stqueue.ScopeLevelL3,
				SingletonKeyHash:   stqueue.HashSingletonKey("batch-sgl-1"),
				HasSingletonKey:    true,
				TrackSingleton:     true,
				FinalizeOnEmpty:    true,
			},
			{
				Pointer: ptr2,
				ItemID:  []byte("batch-item-2"),
				GroupID: gid2,
				AtMS:    1766000005678,
			},
		},
	}

	wireReq, err := EncodeQueueEnqueueBatchReq(reqIn)
	if err != nil {
		t.Fatalf("EncodeQueueEnqueueBatchReq: %v", err)
	}
	gotReq, err := DecodeQueueEnqueueBatchReq(wireReq)
	if err != nil {
		t.Fatalf("DecodeQueueEnqueueBatchReq: %v", err)
	}
	if !reflect.DeepEqual(gotReq, reqIn) {
		t.Fatalf("QueueEnqueueBatchReq mismatch:\ngot:  %+v\nwant: %+v", gotReq, reqIn)
	}
	assertTruncatedAndTrailing(t, "QueueEnqueueBatchReq", wireReq, DecodeQueueEnqueueBatchReq)

	// Verify appendQueueEnqueueBatchReq reuses caller-provided capacity without reallocating.
	reused := make([]byte, 0, len(wireReq)+16)
	appended, err := appendQueueEnqueueBatchReq(reused, reqIn)
	if err != nil {
		t.Fatalf("appendQueueEnqueueBatchReq: %v", err)
	}
	if !bytes.Equal(appended, wireReq) || &appended[0] != &reused[:1][0] {
		t.Fatalf("appendQueueEnqueueBatchReq did not reuse backing buffer or match EncodeQueueEnqueueBatchReq")
	}

	// Verify borrowed decode aliases wireReq with cap == len (3-index slices)
	// while copied decode does not alias wireReq.
	borrowed, err := decodeQueueEnqueueBatchReqBorrowed(wireReq)
	if err != nil {
		t.Fatalf("decodeQueueEnqueueBatchReqBorrowed: %v", err)
	}
	if !reflect.DeepEqual(borrowed, reqIn) {
		t.Fatalf("borrowed decode mismatch:\ngot:  %+v\nwant: %+v", borrowed, reqIn)
	}
	if cap(borrowed.Items[0].ItemID) != len(borrowed.Items[0].ItemID) ||
		cap(borrowed.Items[0].ConstraintKeys) != len(borrowed.Items[0].ConstraintKeys) ||
		cap(borrowed.Items[0].Payload) != len(borrowed.Items[0].Payload) ||
		cap(borrowed.Items[0].KeySample) != len(borrowed.Items[0].KeySample) {
		t.Fatalf("borrowed slices must be 3-index sliced (cap == len)")
	}
	wireCopy := append([]byte(nil), wireReq...)
	borrowedCopy, err := decodeQueueEnqueueBatchReqBorrowed(wireCopy)
	if err != nil {
		t.Fatalf("decodeQueueEnqueueBatchReqBorrowed(copy): %v", err)
	}
	if &borrowedCopy.Items[0].Payload[0] != &wireCopy[bytes.Index(wireCopy, reqIn.Items[0].Payload)] {
		t.Fatalf("borrowed Payload must alias input wire slice")
	}
	if &gotReq.Items[0].Payload[0] == &wireReq[bytes.Index(wireReq, reqIn.Items[0].Payload)] {
		t.Fatalf("DecodeQueueEnqueueBatchReq must copy Payload bytes")
	}

	respCases := []struct {
		name string
		in   QueueEnqueueBatchResp
		want QueueEnqueueBatchResp
	}{
		{
			name: "mixed_item_results",
			in: QueueEnqueueBatchResp{
				Results: []QueueEnqueueBatchItemResp{
					{
						LSN:        1001,
						ItemIDHash: itemHash1,
					},
					{
						Err:             EncodeWireError(stqueue.ErrDuplicateItem),
						ItemIDHash:      itemHash2,
						ExistingGroupID: gid2,
					},
					{
						Err:        EncodeWireError(stqueue.ErrIdempotentDuplicate),
						ItemIDHash: itemHash3,
					},
					{
						Err:             EncodeWireError(stqueue.ErrCanceled),
						LSN:             999,
						ItemIDHash:      itemHash1,
						ExistingGroupID: gid1,
					},
				},
			},
			want: QueueEnqueueBatchResp{
				Results: []QueueEnqueueBatchItemResp{
					{
						LSN:        1001,
						ItemIDHash: itemHash1,
					},
					{
						Err:             EncodeWireError(stqueue.ErrDuplicateItem),
						ItemIDHash:      itemHash2,
						ExistingGroupID: gid2,
					},
					{
						Err:        EncodeWireError(stqueue.ErrIdempotentDuplicate),
						ItemIDHash: itemHash3,
					},
					{
						Err: EncodeWireError(stqueue.ErrCanceled),
					},
				},
			},
		},
		{
			name: "empty_results",
			in:   QueueEnqueueBatchResp{},
			want: QueueEnqueueBatchResp{},
		},
		{
			name: "top_level_err_omits_results",
			in: QueueEnqueueBatchResp{
				Err: EncodeWireError(&NotPrimaryError{ShardID: 19, PrimaryNode: "n2", PrimaryAddr: "127.0.0.1:9002", Term: 4}),
				Results: []QueueEnqueueBatchItemResp{
					{LSN: 1, ItemIDHash: itemHash1},
				},
			},
			want: QueueEnqueueBatchResp{
				Err: EncodeWireError(&NotPrimaryError{ShardID: 19, PrimaryNode: "n2", PrimaryAddr: "127.0.0.1:9002", Term: 4}),
			},
		},
	}
	for _, tc := range respCases {
		t.Run("resp/"+tc.name, func(t *testing.T) {
			b, err := EncodeQueueEnqueueBatchResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeQueueEnqueueBatchResp: %v", err)
			}
			got, err := DecodeQueueEnqueueBatchResp(b)
			if err != nil {
				t.Fatalf("DecodeQueueEnqueueBatchResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
			}
			assertTruncatedAndTrailing(t, "QueueEnqueueBatchResp/"+tc.name, b, DecodeQueueEnqueueBatchResp)

			// Verify pooled encoder produces identical bytes.
			pb, bp, err := encodeQueueEnqueueBatchRespMaybePooled(true, tc.in)
			if err != nil {
				t.Fatalf("encodeQueueEnqueueBatchRespMaybePooled: %v", err)
			}
			if !bytes.Equal(pb, b) {
				t.Fatalf("pooled bytes mismatch")
			}
			releaseBinBuf(bp)
		})
	}
}

func TestQueueCodecEnqueueBatchGoldenBytes(t *testing.T) {
	// Pin exact wire layout with non-zero values for every field of
	// QueueEnqueueBatchReq and QueueEnqueueBatchResp.
	var l1, l2, l3, l4, gid, sgl [16]byte
	for i := range 16 {
		l1[i] = byte(0x10 + i)
		l2[i] = byte(0x20 + i)
		l3[i] = byte(0x30 + i)
		l4[i] = byte(0x40 + i)
		gid[i] = byte(0x50 + i)
		sgl[i] = byte(0x60 + i)
	}
	req := QueueEnqueueBatchReq{
		Header: ClientHeader{
			ShardID:      0x01020304,
			Epoch:        0x1112131415161718,
			TableVersion: 0x2122232425262728,
		},
		Items: []stqueue.EnqueueReq{
			{
				Pointer: stqueue.PointerKey{
					Scope:     stqueue.ScopePath{L1: l1, L2: l2, L3: l3, L4: l4},
					BucketVer: 0x05060708,
					BucketID:  0x3132333435363738,
					KeyHash:   0x4142434445464748,
				},
				ItemID:             []byte{0xaa, 0xbb},
				GroupID:            gid,
				AtMS:               0x0102030405060708,
				Flags:              0x090a,
				Attempt:            0x0b0c0d0e,
				PointerFlags:       0x0f10,
				Sequential:         true,
				ConstraintKeys:     []byte{0xcc, 0xdd, 0xee},
				Payload:            []byte{0xde, 0xad, 0xbe, 0xef},
				RawKeyHash:         0x5152535455565758,
				KeySample:          []byte{0x77},
				PriorityHint:       0x1234,
				PriorityVersion:    0x6162636465666768,
				PriorityScopeLevel: 0x04,
				SingletonKeyHash:   sgl,
				HasSingletonKey:    true,
				TrackSingleton:     true,
				FinalizeOnEmpty:    true,
			},
		},
	}

	var wantReq []byte
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 0x01020304)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x1112131415161718)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x2122232425262728)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0) // PartitionID
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0) // OwnershipEpoch
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 1) // Count
	wantReq = append(wantReq, l1[:]...)
	wantReq = append(wantReq, l2[:]...)
	wantReq = append(wantReq, l3[:]...)
	wantReq = append(wantReq, l4[:]...)
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 0x05060708)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x3132333435363738)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x4142434445464748)
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 2)
	wantReq = append(wantReq, 0xaa, 0xbb)
	wantReq = append(wantReq, gid[:]...)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x0102030405060708)
	wantReq = binary.LittleEndian.AppendUint16(wantReq, 0x090a)
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 0x0b0c0d0e)
	wantReq = binary.LittleEndian.AppendUint16(wantReq, 0x0f10)
	wantReq = append(wantReq, 1) // Sequential
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 3)
	wantReq = append(wantReq, 0xcc, 0xdd, 0xee)
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 4)
	wantReq = append(wantReq, 0xde, 0xad, 0xbe, 0xef)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x5152535455565758)
	wantReq = binary.LittleEndian.AppendUint32(wantReq, 1)
	wantReq = append(wantReq, 0x77)
	wantReq = binary.LittleEndian.AppendUint16(wantReq, 0x1234)
	wantReq = binary.LittleEndian.AppendUint64(wantReq, 0x6162636465666768)
	wantReq = append(wantReq, 0x04) // PriorityScopeLevel
	wantReq = append(wantReq, sgl[:]...)
	wantReq = append(wantReq, 1)                                                              // HasSingletonKey
	wantReq = append(wantReq, queueEnqueueFlagTrackSingleton|queueEnqueueFlagFinalizeOnEmpty) // flags = 0x03

	gotReqBytes, err := EncodeQueueEnqueueBatchReq(req)
	if err != nil {
		t.Fatalf("EncodeQueueEnqueueBatchReq: %v", err)
	}
	if !bytes.Equal(gotReqBytes, wantReq) {
		t.Fatalf("QueueEnqueueBatchReq golden bytes mismatch:\ngot:  %x\nwant: %x", gotReqBytes, wantReq)
	}

	var hash1, hash2 stqueue.ItemKey
	for i := range 16 {
		hash1[i] = byte(0x80 + i)
		hash2[i] = byte(0x90 + i)
	}
	resp := QueueEnqueueBatchResp{
		Results: []QueueEnqueueBatchItemResp{
			{
				LSN:        0x7172737475767778,
				ItemIDHash: hash1,
			},
			{
				Err:             WireError{Code: WireErrQueueDuplicateItem, Msg: "dup"},
				ItemIDHash:      hash2,
				ExistingGroupID: gid,
			},
		},
	}

	var wantResp []byte
	wantResp = binary.LittleEndian.AppendUint16(wantResp, uint16(WireErrNone))
	wantResp = binary.LittleEndian.AppendUint32(wantResp, 2)
	// Item 0: ok
	wantResp = binary.LittleEndian.AppendUint16(wantResp, uint16(WireErrNone))
	wantResp = binary.LittleEndian.AppendUint64(wantResp, 0x7172737475767778)
	wantResp = append(wantResp, hash1[:]...)
	// Item 1: duplicate
	wantResp = binary.LittleEndian.AppendUint16(wantResp, uint16(WireErrQueueDuplicateItem))
	wantResp = binary.LittleEndian.AppendUint32(wantResp, 3)
	wantResp = append(wantResp, "dup"...)
	wantResp = binary.LittleEndian.AppendUint32(wantResp, 0) // empty Data
	wantResp = append(wantResp, hash2[:]...)
	wantResp = append(wantResp, gid[:]...)

	gotRespBytes, err := EncodeQueueEnqueueBatchResp(resp)
	if err != nil {
		t.Fatalf("EncodeQueueEnqueueBatchResp: %v", err)
	}
	if !bytes.Equal(gotRespBytes, wantResp) {
		t.Fatalf("QueueEnqueueBatchResp golden bytes mismatch:\ngot:  %x\nwant: %x", gotRespBytes, wantResp)
	}
}

func TestQueueCodecEnqueueBatchCapsAndMalformed(t *testing.T) {
	hdr := ClientHeader{ShardID: 7, Epoch: 2, TableVersion: 9}
	ptr := testQueuePointer(5)

	validItem := func(id string) stqueue.EnqueueReq {
		return stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    1000,
		}
	}

	// 1. Empty batch rejected on encode.
	if _, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{Header: hdr}); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, stqueue.ErrInvalidArg) {
		t.Fatalf("EncodeQueueEnqueueBatchReq(empty): got %v, want ErrInvalidMessage & ErrInvalidArg", err)
	}

	// 2. Exact MaxEnqueueBatchItems encodes and decodes cleanly; +1 fails.
	exactItems := make([]stqueue.EnqueueReq, MaxEnqueueBatchItems)
	for i := range exactItems {
		exactItems[i] = validItem(fmt.Sprintf("it-%d", i))
	}
	exactWire, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{Header: hdr, Items: exactItems})
	if err != nil {
		t.Fatalf("EncodeQueueEnqueueBatchReq(MaxEnqueueBatchItems): %v", err)
	}
	gotExact, err := DecodeQueueEnqueueBatchReq(exactWire)
	if err != nil || len(gotExact.Items) != MaxEnqueueBatchItems {
		t.Fatalf("DecodeQueueEnqueueBatchReq(MaxEnqueueBatchItems): len=%d err=%v", len(gotExact.Items), err)
	}
	tooMany := append(exactItems, validItem("extra"))
	if _, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{Header: hdr, Items: tooMany}); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, stqueue.ErrInvalidArg) {
		t.Fatalf("EncodeQueueEnqueueBatchReq(Max+1): got %v, want ErrInvalidMessage & ErrInvalidArg", err)
	}

	// 3. Per-item field caps on encode.
	badItemCases := []struct {
		name string
		item stqueue.EnqueueReq
	}{
		{"empty_item_id", stqueue.EnqueueReq{Pointer: ptr, ItemID: nil}},
		{"oversized_item_id", stqueue.EnqueueReq{Pointer: ptr, ItemID: bytes.Repeat([]byte("a"), stqueue.MaxItemIDBytes+1)}},
		{"oversized_constraint_keys", stqueue.EnqueueReq{Pointer: ptr, ItemID: []byte("ok"), ConstraintKeys: bytes.Repeat([]byte("c"), stqueue.MaxConstraintKeysBytes+1)}},
		{"oversized_payload", stqueue.EnqueueReq{Pointer: ptr, ItemID: []byte("ok"), Payload: make([]byte, stqueue.MaxItemPayloadBytes+1)}},
	}
	for _, tc := range badItemCases {
		t.Run("encode/"+tc.name, func(t *testing.T) {
			if _, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{Header: hdr, Items: []stqueue.EnqueueReq{tc.item}}); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, stqueue.ErrInvalidArg) {
				t.Fatalf("got %v, want ErrInvalidMessage & ErrInvalidArg", err)
			}
		})
	}

	// 4. Total batch wire size > tcp.MaxBulkFrameBytes rejected on encode before allocating.
	sharedThreeMiB := make([]byte, stqueue.MaxItemPayloadBytes) // 3 MiB each
	oversizedBatch := make([]stqueue.EnqueueReq, 14)            // 14 * 3 MiB = 42 MiB > 40 MiB
	for i := range oversizedBatch {
		oversizedBatch[i] = stqueue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("big-%d", i)),
			Payload: sharedThreeMiB,
		}
	}
	if _, err := EncodeQueueEnqueueBatchReq(QueueEnqueueBatchReq{Header: hdr, Items: oversizedBatch}); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, tcp.ErrFrameTooLarge) || !errors.Is(err, stqueue.ErrInvalidArg) {
		t.Fatalf("EncodeQueueEnqueueBatchReq(42 MiB): got %v, want ErrInvalidMessage & ErrFrameTooLarge & ErrInvalidArg", err)
	}

	// 5. Decode rejects > tcp.MaxBulkFrameBytes frame immediately.
	oversizedRaw := make([]byte, tcp.MaxBulkFrameBytes+1)
	if _, err := DecodeQueueEnqueueBatchReq(oversizedRaw); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, tcp.ErrFrameTooLarge) {
		t.Fatalf("DecodeQueueEnqueueBatchReq(>MaxBulkFrameBytes): got %v, want ErrInvalidMessage & ErrFrameTooLarge", err)
	}
	if _, err := DecodeQueueEnqueueBatchResp(oversizedRaw); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, tcp.ErrFrameTooLarge) {
		t.Fatalf("DecodeQueueEnqueueBatchResp(>MaxBulkFrameBytes): got %v, want ErrInvalidMessage & ErrFrameTooLarge", err)
	}

	// 6. Decode rejects count == 0, count == MaxEnqueueBatchItems+1, and huge count without OOM.
	for _, count := range []uint32{0, MaxEnqueueBatchItems + 1, 1_000_000, 0x7fffffff} {
		var raw []byte
		raw = binary.LittleEndian.AppendUint32(raw, hdr.ShardID)
		raw = binary.LittleEndian.AppendUint64(raw, hdr.Epoch)
		raw = binary.LittleEndian.AppendUint64(raw, hdr.TableVersion)
		raw = binary.LittleEndian.AppendUint64(raw, uint64(hdr.PartitionID))
		raw = binary.LittleEndian.AppendUint64(raw, uint64(hdr.OwnershipEpoch))
		raw = binary.LittleEndian.AppendUint32(raw, count)
		if _, err := DecodeQueueEnqueueBatchReq(raw); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("DecodeQueueEnqueueBatchReq(count=%d): got %v, want ErrInvalidMessage", count, err)
		}
	}

	// 7. Decode rejects count == MaxEnqueueBatchItems+1 even with enough bytes, before slice alloc.
	rawHeader := exactWire[:queueClientHeaderSize]
	oneItemWire := exactWire[queueClientHeaderSize+4 : queueClientHeaderSize+4+enqueueReqWireSize(&exactItems[0])]
	var tooManyWire []byte
	tooManyWire = append(tooManyWire, rawHeader...)
	tooManyWire = binary.LittleEndian.AppendUint32(tooManyWire, MaxEnqueueBatchItems+1)
	for range MaxEnqueueBatchItems + 1 {
		tooManyWire = append(tooManyWire, oneItemWire...)
	}
	if _, err := DecodeQueueEnqueueBatchReq(tooManyWire); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeQueueEnqueueBatchReq(Max+1 full wire): got %v, want ErrInvalidMessage", err)
	}
	allocs := testing.AllocsPerRun(20, func() {
		_, _ = DecodeQueueEnqueueBatchReq(tooManyWire)
	})
	if allocs > 10 {
		t.Fatalf("DecodeQueueEnqueueBatchReq(Max+1) allocated too much (%v allocs)", allocs)
	}

	// 8. Decode rejects forged per-item field lengths exceeding caps before allocation.
	buildForgedItemWire := func(itemIDLen, ckLen, plLen uint32) []byte {
		var b []byte
		b = binary.LittleEndian.AppendUint32(b, hdr.ShardID)
		b = binary.LittleEndian.AppendUint64(b, hdr.Epoch)
		b = binary.LittleEndian.AppendUint64(b, hdr.TableVersion)
		b = binary.LittleEndian.AppendUint64(b, uint64(hdr.PartitionID))
		b = binary.LittleEndian.AppendUint64(b, uint64(hdr.OwnershipEpoch))
		b = binary.LittleEndian.AppendUint32(b, 1) // count = 1
		// PointerKey (84 bytes)
		b = append(b, make([]byte, queuePointerKeyWireSize)...)
		// ItemID
		b = binary.LittleEndian.AppendUint32(b, itemIDLen)
		if itemIDLen <= stqueue.MaxItemIDBytes {
			b = append(b, make([]byte, itemIDLen)...)
		} else {
			b = append(b, make([]byte, queueEnqueueReqMinWireSize)...)
			return b
		}
		// GroupID(16) + AtMS(8) + Flags(2) + Attempt(4) + PointerFlags(2) + Sequential(1) = 33
		b = append(b, make([]byte, 33)...)
		// ConstraintKeys
		b = binary.LittleEndian.AppendUint32(b, ckLen)
		if ckLen <= stqueue.MaxConstraintKeysBytes {
			b = append(b, make([]byte, ckLen)...)
		} else {
			b = append(b, make([]byte, queueEnqueueReqMinWireSize)...)
			return b
		}
		// Payload
		b = binary.LittleEndian.AppendUint32(b, plLen)
		b = append(b, make([]byte, queueEnqueueReqMinWireSize)...)
		return b
	}

	if _, err := DecodeQueueEnqueueBatchReq(buildForgedItemWire(0, 0, 0)); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("DecodeQueueEnqueueBatchReq(empty ItemID): got %v, want ErrInvalidMessage", err)
	}
	if _, err := DecodeQueueEnqueueBatchReq(buildForgedItemWire(stqueue.MaxItemIDBytes+1, 0, 0)); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeQueueEnqueueBatchReq(ItemID>max): got %v, want ErrInvalidMessage exceeding max", err)
	}
	if _, err := DecodeQueueEnqueueBatchReq(buildForgedItemWire(4, stqueue.MaxConstraintKeysBytes+1, 0)); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeQueueEnqueueBatchReq(ConstraintKeys>max): got %v, want ErrInvalidMessage exceeding max", err)
	}
	if _, err := DecodeQueueEnqueueBatchReq(buildForgedItemWire(4, 0, stqueue.MaxItemPayloadBytes+1)); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeQueueEnqueueBatchReq(Payload>max): got %v, want ErrInvalidMessage exceeding max", err)
	}

	// 9. Response caps on encode and decode.
	tooManyResps := make([]QueueEnqueueBatchItemResp, MaxEnqueueBatchItems+1)
	if _, err := EncodeQueueEnqueueBatchResp(QueueEnqueueBatchResp{Results: tooManyResps}); !errors.Is(err, ErrInvalidMessage) || !errors.Is(err, stqueue.ErrInvalidArg) {
		t.Fatalf("EncodeQueueEnqueueBatchResp(Max+1): got %v, want ErrInvalidMessage & ErrInvalidArg", err)
	}
	for _, count := range []uint32{MaxEnqueueBatchItems + 1, 1_000_000, 0x7fffffff} {
		var rawResp []byte
		rawResp = binary.LittleEndian.AppendUint16(rawResp, uint16(WireErrNone))
		rawResp = binary.LittleEndian.AppendUint32(rawResp, count)
		if _, err := DecodeQueueEnqueueBatchResp(rawResp); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("DecodeQueueEnqueueBatchResp(count=%d): got %v, want ErrInvalidMessage", count, err)
		}
	}
}

func FuzzDecodeQueueEnqueueBatchReq(f *testing.F) {
	seedReq := QueueEnqueueBatchReq{
		Header: ClientHeader{ShardID: 3, Epoch: 1, TableVersion: 2},
		Items: []stqueue.EnqueueReq{
			{
				Pointer:        testQueuePointer(1),
				ItemID:         []byte("fuzz-1"),
				GroupID:        testBytes16(0x10),
				AtMS:           123456,
				ConstraintKeys: []byte("ck"),
				Payload:        []byte("payload"),
				KeySample:      []byte("ks"),
				TrackSingleton: true,
			},
		},
	}
	if wire, err := EncodeQueueEnqueueBatchReq(seedReq); err == nil {
		f.Add(wire)
		f.Add(wire[:len(wire)/2])
	}
	f.Add([]byte{})
	f.Add([]byte{1, 2, 3, 4})

	f.Fuzz(func(t *testing.T, data []byte) {
		req, err := DecodeQueueEnqueueBatchReq(data)
		if err != nil {
			return
		}
		reenc, err := EncodeQueueEnqueueBatchReq(req)
		if err != nil {
			t.Fatalf("re-encode failed for decoded QueueEnqueueBatchReq: %v", err)
		}
		req2, err := DecodeQueueEnqueueBatchReq(reenc)
		if err != nil {
			t.Fatalf("re-decode failed: %v", err)
		}
		if !reflect.DeepEqual(req, req2) {
			t.Fatalf("fuzz round-trip mismatch")
		}
	})
}

func FuzzDecodeQueueEnqueueBatchResp(f *testing.F) {
	seedOK := QueueEnqueueBatchResp{
		Results: []QueueEnqueueBatchItemResp{
			{LSN: 42, ItemIDHash: stqueue.HashItemID([]byte("a"))},
			{Err: EncodeWireError(stqueue.ErrDuplicateItem), ItemIDHash: stqueue.HashItemID([]byte("b")), ExistingGroupID: testBytes16(0x20)},
			{Err: EncodeWireError(stqueue.ErrIdempotentDuplicate), ItemIDHash: stqueue.HashItemID([]byte("c"))},
			{Err: EncodeWireError(stqueue.ErrCanceled)},
		},
	}
	if wire, err := EncodeQueueEnqueueBatchResp(seedOK); err == nil {
		f.Add(wire)
		f.Add(wire[:len(wire)/2])
	}
	if wire, err := EncodeQueueEnqueueBatchResp(QueueEnqueueBatchResp{Err: EncodeWireError(ErrNotPrimary)}); err == nil {
		f.Add(wire)
	}
	f.Add([]byte{})
	f.Add([]byte{0, 0, 1, 0, 0, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		resp, err := DecodeQueueEnqueueBatchResp(data)
		if err != nil {
			return
		}
		reenc, err := EncodeQueueEnqueueBatchResp(resp)
		if err != nil {
			t.Fatalf("re-encode failed for decoded QueueEnqueueBatchResp: %v", err)
		}
		resp2, err := DecodeQueueEnqueueBatchResp(reenc)
		if err != nil {
			t.Fatalf("re-decode failed: %v", err)
		}
		if !reflect.DeepEqual(resp, resp2) {
			t.Fatalf("fuzz round-trip mismatch")
		}
	})
}

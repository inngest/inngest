package cluster

import (
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore"
	"github.com/inngest/inngest/pkg/statestore/engine"
	stqueue "github.com/inngest/inngest/pkg/statestore/queue"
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
				// D7: ExistingGroupID and ItemIDHash MUST be preserved with WireErrQueueDuplicateItem.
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

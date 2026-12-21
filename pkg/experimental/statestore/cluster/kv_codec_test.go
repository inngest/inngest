package cluster

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	kvengine "github.com/inngest/inngest/pkg/experimental/statestore/kvstore/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/record/engine"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

func testKVKey(t *testing.T, kind kvstore.Kind, tenantSeed byte, ns, name string) kvstore.Key {
	t.Helper()
	var tenant [32]byte
	for i := range tenant {
		tenant[i] = tenantSeed + byte(i)
	}
	k, err := kvstore.NewKey(tenant, kind, ns, name)
	if err != nil {
		t.Fatalf("NewKey(%q, %q): %v", ns, name, err)
	}
	return k
}

func assertTruncatedAndTrailing[T any](t *testing.T, name string, wire []byte, decode func([]byte) (T, error)) {
	t.Helper()

	// Every strict prefix must fail with ErrInvalidMessage.
	for cut := range len(wire) {
		if _, err := decode(wire[:cut]); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("%s: truncated at %d/%d: got err=%v, want ErrInvalidMessage", name, cut, len(wire), err)
		}
	}

	// Trailing unknown bytes must be accepted and ignored for forward compatibility,
	// producing an identical decoded value and incrementing CodecTrailingBytesIgnored.
	want, err := decode(wire)
	if err != nil {
		t.Fatalf("%s: exact decode failed: %v", name, err)
	}
	before := CodecTrailingBytesIgnored()
	trailing := []byte{0xAB, 0xCD, 0xEF}
	withTrailing := append(append([]byte(nil), wire...), trailing...)
	got, err := decode(withTrailing)
	if err != nil {
		t.Fatalf("%s: trailing bytes: got err=%v, want nil", name, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: trailing bytes decode mismatch:\ngot:  %+v\nwant: %+v", name, got, want)
	}
	if after := CodecTrailingBytesIgnored(); after < before+uint64(len(trailing)) {
		t.Fatalf("%s: CodecTrailingBytesIgnored did not advance by at least %d: before=%d after=%d", name, len(trailing), before, after)
	}
}

func TestKVCodecRoundTripAndFraming(t *testing.T) {
	hdr := ClientHeader{ShardID: 42, Epoch: 7, TableVersion: 19}
	valKey := testKVKey(t, kvstore.KindValue, 1, "tenant_ns-1", "my_key-99")
	listKey := testKVKey(t, kvstore.KindList, 2, "list_ns", "queue_items")
	sampleMeta := kvstore.Meta{
		Version:     123456789,
		ExpiresAtMS: 1700000000123,
		ValueLen:    11,
		Count:       3,
		Bytes:       999,
		LastSeq:     77,
	}
	sampleWireErr := EncodeWireError(fmt.Errorf("wrapped: %w", kvstore.ErrConflict))

	t.Run("KVGetReq", func(t *testing.T) {
		in := KVGetReq{Header: hdr, Key: valKey}
		b, err := EncodeKVGetReq(in)
		if err != nil {
			t.Fatalf("EncodeKVGetReq: %v", err)
		}
		got, err := DecodeKVGetReq(b)
		if err != nil {
			t.Fatalf("DecodeKVGetReq: %v", err)
		}
		if got != in {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, in)
		}
		assertTruncatedAndTrailing(t, "KVGetReq", b, DecodeKVGetReq)
	})

	t.Run("KVGetResp", func(t *testing.T) {
		cases := []struct {
			name string
			in   KVGetResp
			want KVGetResp
		}{
			{
				name: "ok_with_value",
				in:   KVGetResp{Meta: sampleMeta, Value: []byte("hello-world")},
				want: KVGetResp{Meta: sampleMeta, Value: []byte("hello-world")},
			},
			{
				name: "ok_nil_value",
				in:   KVGetResp{Meta: kvstore.Meta{Version: 1}, Value: nil},
				want: KVGetResp{Meta: kvstore.Meta{Version: 1}, Value: nil},
			},
			{
				name: "ok_empty_value",
				in:   KVGetResp{Meta: kvstore.Meta{Version: 2}, Value: []byte{}},
				want: KVGetResp{Meta: kvstore.Meta{Version: 2}, Value: nil},
			},
			{
				name: "wire_error",
				in:   KVGetResp{Err: EncodeWireError(kvstore.ErrNotFound)},
				want: KVGetResp{Err: EncodeWireError(kvstore.ErrNotFound)},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeKVGetResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVGetResp: %v", err)
				}
				got, err := DecodeKVGetResp(b)
				if err != nil {
					t.Fatalf("DecodeKVGetResp: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
				}
				assertTruncatedAndTrailing(t, "KVGetResp/"+tc.name, b, DecodeKVGetResp)
			})
		}
	})

	t.Run("KVSetReq", func(t *testing.T) {
		cases := []struct {
			name string
			in   KVSetReq
			want KVSetReq
		}{
			{
				name: "with_expected_and_ttl",
				in: KVSetReq{
					Header:      hdr,
					Key:         valKey,
					Value:       []byte("payload-bytes"),
					Expected:    new(uint64(99)),
					TTL:         30 * time.Second,
					ExpiresAtMS: 1700000123456,
				},
				want: KVSetReq{
					Header:      hdr,
					Key:         valKey,
					Value:       []byte("payload-bytes"),
					Expected:    new(uint64(99)),
					TTL:         30 * time.Second,
					ExpiresAtMS: 1700000123456,
				},
			},
			{
				name: "expected_zero_nil_value",
				in: KVSetReq{
					Header:   hdr,
					Key:      valKey,
					Value:    nil,
					Expected: new(uint64(0)),
				},
				want: KVSetReq{
					Header:   hdr,
					Key:      valKey,
					Value:    nil,
					Expected: new(uint64(0)),
				},
			},
			{
				name: "no_expected_empty_value",
				in: KVSetReq{
					Header:   hdr,
					Key:      valKey,
					Value:    []byte{},
					Expected: nil,
				},
				want: KVSetReq{
					Header:   hdr,
					Key:      valKey,
					Value:    nil,
					Expected: nil,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeKVSetReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVSetReq: %v", err)
				}
				got, err := DecodeKVSetReq(b)
				if err != nil {
					t.Fatalf("DecodeKVSetReq: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
				}
				assertTruncatedAndTrailing(t, "KVSetReq/"+tc.name, b, DecodeKVSetReq)
			})
		}
	})

	t.Run("KVSetResp", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			in   KVSetResp
		}{
			{name: "ok", in: KVSetResp{Meta: sampleMeta}},
			{name: "err", in: KVSetResp{Err: sampleWireErr}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeKVSetResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVSetResp: %v", err)
				}
				got, err := DecodeKVSetResp(b)
				if err != nil {
					t.Fatalf("DecodeKVSetResp: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "KVSetResp/"+tc.name, b, DecodeKVSetResp)
			})
		}
	})

	t.Run("KVDeleteReq", func(t *testing.T) {
		cases := []struct {
			name string
			in   KVDeleteReq
		}{
			{
				name: "both_optional_set",
				in: KVDeleteReq{
					Header:              hdr,
					Key:                 valKey,
					Expected:            new(uint64(5)),
					ExpectedExpiresAtMS: new(int64(1700000000000)),
				},
			},
			{
				name: "both_zero_pointers",
				in: KVDeleteReq{
					Header:              hdr,
					Key:                 valKey,
					Expected:            new(uint64(0)),
					ExpectedExpiresAtMS: new(int64(0)),
				},
			},
			{
				name: "both_nil",
				in: KVDeleteReq{
					Header: hdr,
					Key:    valKey,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				b, err := EncodeKVDeleteReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVDeleteReq: %v", err)
				}
				got, err := DecodeKVDeleteReq(b)
				if err != nil {
					t.Fatalf("DecodeKVDeleteReq: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "KVDeleteReq/"+tc.name, b, DecodeKVDeleteReq)
			})
		}
	})

	t.Run("KVDeleteResp", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			in   KVDeleteResp
		}{
			{name: "ok", in: KVDeleteResp{}},
			{name: "err", in: KVDeleteResp{Err: sampleWireErr}},
		} {
			b, err := EncodeKVDeleteResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeKVDeleteResp: %v", err)
			}
			got, err := DecodeKVDeleteResp(b)
			if err != nil {
				t.Fatalf("DecodeKVDeleteResp: %v", err)
			}
			if !reflect.DeepEqual(got, tc.in) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
			}
			assertTruncatedAndTrailing(t, "KVDeleteResp/"+tc.name, b, DecodeKVDeleteResp)
		}
	})

	t.Run("KVExtendReq_and_Resp", func(t *testing.T) {
		inReq := KVExtendReq{Header: hdr, Key: valKey, ExpiresAtMS: 1700009999000}
		rb, err := EncodeKVExtendReq(inReq)
		if err != nil {
			t.Fatalf("EncodeKVExtendReq: %v", err)
		}
		gotReq, err := DecodeKVExtendReq(rb)
		if err != nil {
			t.Fatalf("DecodeKVExtendReq: %v", err)
		}
		if gotReq != inReq {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "KVExtendReq", rb, DecodeKVExtendReq)

		for _, resp := range []KVExtendResp{{}, {Err: EncodeWireError(kvstore.ErrNotFound)}} {
			eb, err := EncodeKVExtendResp(resp)
			if err != nil {
				t.Fatalf("EncodeKVExtendResp: %v", err)
			}
			gotResp, err := DecodeKVExtendResp(eb)
			if err != nil {
				t.Fatalf("DecodeKVExtendResp: %v", err)
			}
			if !reflect.DeepEqual(gotResp, resp) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotResp, resp)
			}
			assertTruncatedAndTrailing(t, "KVExtendResp", eb, DecodeKVExtendResp)
		}
	})

	t.Run("KVListPushReq_and_Resp", func(t *testing.T) {
		inReq := KVListPushReq{
			Header: hdr,
			Key:    listKey,
			Item: kvstore.Item{
				ID:    "item-1",
				Seq:   42,
				Value: []byte("item-payload"),
			},
			Overwrite:   true,
			MaxItems:    100,
			MaxBytes:    1 << 20,
			TTL:         5 * time.Minute,
			ExpiresAtMS: 1700005555000,
		}
		rb, err := EncodeKVListPushReq(inReq)
		if err != nil {
			t.Fatalf("EncodeKVListPushReq: %v", err)
		}
		gotReq, err := DecodeKVListPushReq(rb)
		if err != nil {
			t.Fatalf("DecodeKVListPushReq: %v", err)
		}
		if !reflect.DeepEqual(gotReq, inReq) {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "KVListPushReq", rb, DecodeKVListPushReq)

		// Empty item value round-trip.
		emptyReq := KVListPushReq{
			Header: hdr,
			Key:    listKey,
			Item:   kvstore.Item{ID: "empty", Value: []byte{}},
		}
		eb, err := EncodeKVListPushReq(emptyReq)
		if err != nil {
			t.Fatalf("EncodeKVListPushReq(empty): %v", err)
		}
		gotEmpty, err := DecodeKVListPushReq(eb)
		if err != nil {
			t.Fatalf("DecodeKVListPushReq(empty): %v", err)
		}
		if len(gotEmpty.Item.Value) != 0 || gotEmpty.Item.ID != "empty" {
			t.Fatalf("empty item mismatch: %+v", gotEmpty.Item)
		}

		for _, resp := range []KVListPushResp{
			{Pushed: true},
			{Pushed: false},
			{Err: EncodeWireError(kvstore.ErrFull)},
		} {
			pb, err := EncodeKVListPushResp(resp)
			if err != nil {
				t.Fatalf("EncodeKVListPushResp: %v", err)
			}
			gotResp, err := DecodeKVListPushResp(pb)
			if err != nil {
				t.Fatalf("DecodeKVListPushResp: %v", err)
			}
			if !reflect.DeepEqual(gotResp, resp) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotResp, resp)
			}
			assertTruncatedAndTrailing(t, "KVListPushResp", pb, DecodeKVListPushResp)
		}
	})

	t.Run("KVListPeekReq_and_Resp", func(t *testing.T) {
		inReq := KVListPeekReq{
			Header: hdr,
			Key:    listKey,
			Limit:  50,
			MinSeq: 12,
			MaxSeq: kvstore.NoMaxSeq,
		}
		rb, err := EncodeKVListPeekReq(inReq)
		if err != nil {
			t.Fatalf("EncodeKVListPeekReq: %v", err)
		}
		gotReq, err := DecodeKVListPeekReq(rb)
		if err != nil {
			t.Fatalf("DecodeKVListPeekReq: %v", err)
		}
		if gotReq != inReq {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "KVListPeekReq", rb, DecodeKVListPeekReq)

		respCases := []struct {
			name string
			in   KVListPeekResp
			want KVListPeekResp
		}{
			{
				name: "items",
				in: KVListPeekResp{
					Items: []kvstore.Item{
						{ID: "a", Seq: 1, Value: []byte("one")},
						{ID: "b", Seq: 2, Value: nil},
						{ID: "c", Seq: 3, Value: []byte{}},
					},
					Version:   42,
					Truncated: true,
				},
				want: KVListPeekResp{
					Items: []kvstore.Item{
						{ID: "a", Seq: 1, Value: []byte("one")},
						{ID: "b", Seq: 2, Value: nil},
						{ID: "c", Seq: 3, Value: nil},
					},
					Version:   42,
					Truncated: true,
				},
			},
			{
				name: "empty_items",
				in:   KVListPeekResp{Items: nil, Version: 7, Truncated: false},
				want: KVListPeekResp{Items: nil, Version: 7, Truncated: false},
			},
			{
				name: "err",
				in:   KVListPeekResp{Err: EncodeWireError(kvstore.ErrInvalidKey)},
				want: KVListPeekResp{Err: EncodeWireError(kvstore.ErrInvalidKey)},
			},
		}
		for _, tc := range respCases {
			t.Run(tc.name, func(t *testing.T) {
				pb, err := EncodeKVListPeekResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVListPeekResp: %v", err)
				}
				got, err := DecodeKVListPeekResp(pb)
				if err != nil {
					t.Fatalf("DecodeKVListPeekResp: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.want)
				}
				assertTruncatedAndTrailing(t, "KVListPeekResp/"+tc.name, pb, DecodeKVListPeekResp)
			})
		}
	})

	t.Run("KVListRemoveReq_and_Resp", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			in   KVListRemoveReq
		}{
			{
				name: "with_ids",
				in: KVListRemoveReq{
					Header:      hdr,
					Key:         listKey,
					IDs:         []string{"id1", "id2", "id3"},
					TTL:         10 * time.Second,
					ExpiresAtMS: 1700001111000,
				},
			},
			{
				name: "empty_ids",
				in: KVListRemoveReq{
					Header: hdr,
					Key:    listKey,
					IDs:    []string{},
				},
			},
			{
				name: "nil_ids",
				in: KVListRemoveReq{
					Header: hdr,
					Key:    listKey,
					IDs:    nil,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rb, err := EncodeKVListRemoveReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVListRemoveReq: %v", err)
				}
				got, err := DecodeKVListRemoveReq(rb)
				if err != nil {
					t.Fatalf("DecodeKVListRemoveReq: %v", err)
				}
				if !reflect.DeepEqual(got, tc.in) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, tc.in)
				}
				assertTruncatedAndTrailing(t, "KVListRemoveReq/"+tc.name, rb, DecodeKVListRemoveReq)
			})
		}

		for _, resp := range []KVListRemoveResp{{}, {Err: EncodeWireError(kvstore.ErrOverlayFull)}} {
			eb, err := EncodeKVListRemoveResp(resp)
			if err != nil {
				t.Fatalf("EncodeKVListRemoveResp: %v", err)
			}
			got, err := DecodeKVListRemoveResp(eb)
			if err != nil {
				t.Fatalf("DecodeKVListRemoveResp: %v", err)
			}
			if !reflect.DeepEqual(got, resp) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", got, resp)
			}
			assertTruncatedAndTrailing(t, "KVListRemoveResp", eb, DecodeKVListRemoveResp)
		}
	})

	t.Run("KVListClearReq_and_Resp", func(t *testing.T) {
		inReq := KVListClearReq{Header: hdr, Key: listKey}
		rb, err := EncodeKVListClearReq(inReq)
		if err != nil {
			t.Fatalf("EncodeKVListClearReq: %v", err)
		}
		gotReq, err := DecodeKVListClearReq(rb)
		if err != nil {
			t.Fatalf("DecodeKVListClearReq: %v", err)
		}
		if gotReq != inReq {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "KVListClearReq", rb, DecodeKVListClearReq)

		for _, resp := range []KVListClearResp{{}, {Err: EncodeWireError(kvstore.ErrOverlayFull)}} {
			eb, err := EncodeKVListClearResp(resp)
			if err != nil {
				t.Fatalf("EncodeKVListClearResp: %v", err)
			}
			gotResp, err := DecodeKVListClearResp(eb)
			if err != nil {
				t.Fatalf("DecodeKVListClearResp: %v", err)
			}
			if !reflect.DeepEqual(gotResp, resp) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotResp, resp)
			}
			assertTruncatedAndTrailing(t, "KVListClearResp", eb, DecodeKVListClearResp)
		}
	})

	t.Run("KVListStatReq_and_Resp", func(t *testing.T) {
		inReq := KVListStatReq{Header: hdr, Key: listKey}
		rb, err := EncodeKVListStatReq(inReq)
		if err != nil {
			t.Fatalf("EncodeKVListStatReq: %v", err)
		}
		gotReq, err := DecodeKVListStatReq(rb)
		if err != nil {
			t.Fatalf("DecodeKVListStatReq: %v", err)
		}
		if gotReq != inReq {
			t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotReq, inReq)
		}
		assertTruncatedAndTrailing(t, "KVListStatReq", rb, DecodeKVListStatReq)

		stat := kvstore.ListStat{
			Count:       15,
			Bytes:       1 << 20,
			LastSeq:     88,
			ExpiresAtMS: 1700002222000,
		}
		for _, resp := range []KVListStatResp{
			{Stat: stat},
			{Err: EncodeWireError(kvstore.ErrInvalidKey)},
		} {
			eb, err := EncodeKVListStatResp(resp)
			if err != nil {
				t.Fatalf("EncodeKVListStatResp: %v", err)
			}
			gotResp, err := DecodeKVListStatResp(eb)
			if err != nil {
				t.Fatalf("DecodeKVListStatResp: %v", err)
			}
			if !reflect.DeepEqual(gotResp, resp) {
				t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotResp, resp)
			}
			assertTruncatedAndTrailing(t, "KVListStatResp", eb, DecodeKVListStatResp)
		}
	})

	t.Run("KVRangeReq_and_Resp", func(t *testing.T) {
		var tenant [32]byte
		for i := range tenant {
			tenant[i] = byte(0x50 + i)
		}
		dirKey1, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "vol_ns", "vol:01J9XYZ", "node:0001")
		if err != nil {
			t.Fatalf("NewDirKey: %v", err)
		}
		dirKey2, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "vol_ns", "vol:01J9XYZ", "node:0002")
		if err != nil {
			t.Fatalf("NewDirKey: %v", err)
		}

		reqCases := []struct {
			name string
			in   KVRangeReq
		}{
			{
				name: "all_fields_and_flags",
				in: KVRangeReq{
					Header:    hdr,
					Tenant:    tenant,
					Kind:      kvstore.KindValue,
					Namespace: "vol_ns",
					Directory: "vol:01J9XYZ",
					Prefix:    "node:",
					Start:     "node:0001",
					End:       "node:9999",
					After:     "node:0000",
					Limit:     250,
					MaxBytes:  1 << 20,
					KeysOnly:  true,
					Reverse:   true,
				},
			},
			{
				name: "minimal_defaults",
				in: KVRangeReq{
					Header:    hdr,
					Tenant:    tenant,
					Kind:      kvstore.KindValue,
					Namespace: "ns",
					Directory: "dir:1",
				},
			},
		}
		for _, tc := range reqCases {
			t.Run("req_"+tc.name, func(t *testing.T) {
				rb, err := EncodeKVRangeReq(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVRangeReq: %v", err)
				}
				gotReq, err := DecodeKVRangeReq(rb)
				if err != nil {
					t.Fatalf("DecodeKVRangeReq: %v", err)
				}
				if gotReq != tc.in {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotReq, tc.in)
				}
				assertTruncatedAndTrailing(t, "KVRangeReq/"+tc.name, rb, DecodeKVRangeReq)
			})
		}

		respCases := []struct {
			name string
			in   KVRangeResp
			want KVRangeResp
		}{
			{
				name: "entries_with_more",
				in: KVRangeResp{
					Entries: []kvstore.Entry{
						{Key: dirKey1, Meta: sampleMeta, Value: []byte("val-1")},
						{Key: dirKey2, Meta: kvstore.Meta{Version: 9}, Value: nil},
					},
					NextCursor: "node:0002",
					HasMore:    true,
				},
				want: KVRangeResp{
					Entries: []kvstore.Entry{
						{Key: dirKey1, Meta: sampleMeta, Value: []byte("val-1")},
						{Key: dirKey2, Meta: kvstore.Meta{Version: 9}, Value: nil},
					},
					NextCursor: "node:0002",
					HasMore:    true,
				},
			},
			{
				name: "empty_page",
				in:   KVRangeResp{Entries: nil, NextCursor: "", HasMore: false},
				want: KVRangeResp{Entries: nil, NextCursor: "", HasMore: false},
			},
			{
				name: "err",
				in:   KVRangeResp{Err: EncodeWireError(kvstore.ErrInvalidKey)},
				want: KVRangeResp{Err: EncodeWireError(kvstore.ErrInvalidKey)},
			},
		}
		for _, tc := range respCases {
			t.Run("resp_"+tc.name, func(t *testing.T) {
				eb, err := EncodeKVRangeResp(tc.in)
				if err != nil {
					t.Fatalf("EncodeKVRangeResp: %v", err)
				}
				gotResp, err := DecodeKVRangeResp(eb)
				if err != nil {
					t.Fatalf("DecodeKVRangeResp: %v", err)
				}
				if !reflect.DeepEqual(gotResp, tc.want) {
					t.Fatalf("mismatch:\ngot:  %+v\nwant: %+v", gotResp, tc.want)
				}
				assertTruncatedAndTrailing(t, "KVRangeResp/"+tc.name, eb, DecodeKVRangeResp)
			})
		}
	})
}

func TestKVCodecLarge8MiBValues(t *testing.T) {
	const eightMiB = 8 << 20
	bigVal := make([]byte, eightMiB)
	for i := range bigVal {
		bigVal[i] = byte((i*31 + 7) & 0xff)
	}

	hdr := ClientHeader{ShardID: 9, Epoch: 3, TableVersion: 11}
	valKey := testKVKey(t, kvstore.KindValue, 9, "big_ns", "big_val")
	listKey := testKVKey(t, kvstore.KindList, 10, "big_list_ns", "big_list")

	// KVSetReq 8 MiB
	setReq := KVSetReq{Header: hdr, Key: valKey, Value: bigVal, Expected: new(uint64(1)), TTL: time.Minute}
	setWire, err := EncodeKVSetReq(setReq)
	if err != nil {
		t.Fatalf("EncodeKVSetReq(8MiB): %v", err)
	}
	if len(setWire) > eightMiB+256 {
		t.Fatalf("unexpectedly bloated 8MiB KVSetReq wire len=%d", len(setWire))
	}
	gotSet, err := DecodeKVSetReq(setWire)
	if err != nil {
		t.Fatalf("DecodeKVSetReq(8MiB): %v", err)
	}
	if !bytes.Equal(gotSet.Value, bigVal) || gotSet.Key != valKey || gotSet.Header != hdr {
		t.Fatalf("8MiB KVSetReq mismatch")
	}

	// KVGetResp 8 MiB
	getResp := KVGetResp{
		Meta:  kvstore.Meta{Version: 5, ValueLen: eightMiB},
		Value: bigVal,
	}
	getWire, err := EncodeKVGetResp(getResp)
	if err != nil {
		t.Fatalf("EncodeKVGetResp(8MiB): %v", err)
	}
	if len(getWire) > eightMiB+128 {
		t.Fatalf("unexpectedly bloated 8MiB KVGetResp wire len=%d", len(getWire))
	}
	gotGet, err := DecodeKVGetResp(getWire)
	if err != nil {
		t.Fatalf("DecodeKVGetResp(8MiB): %v", err)
	}
	if !bytes.Equal(gotGet.Value, bigVal) || gotGet.Meta != getResp.Meta {
		t.Fatalf("8MiB KVGetResp mismatch")
	}

	// KVListPushReq 8 MiB
	pushReq := KVListPushReq{
		Header: hdr,
		Key:    listKey,
		Item:   kvstore.Item{ID: "chunk-0", Seq: 1, Value: bigVal},
	}
	pushWire, err := EncodeKVListPushReq(pushReq)
	if err != nil {
		t.Fatalf("EncodeKVListPushReq(8MiB): %v", err)
	}
	gotPush, err := DecodeKVListPushReq(pushWire)
	if err != nil {
		t.Fatalf("DecodeKVListPushReq(8MiB): %v", err)
	}
	if !bytes.Equal(gotPush.Item.Value, bigVal) || gotPush.Item.ID != "chunk-0" {
		t.Fatalf("8MiB KVListPushReq mismatch")
	}

	// KVListPeekResp 8 MiB
	peekResp := KVListPeekResp{
		Items: []kvstore.Item{
			{ID: "chunk-0", Seq: 1, Value: bigVal},
			{ID: "chunk-1", Seq: 2, Value: []byte("tail")},
		},
	}
	peekWire, err := EncodeKVListPeekResp(peekResp)
	if err != nil {
		t.Fatalf("EncodeKVListPeekResp(8MiB): %v", err)
	}
	gotPeek, err := DecodeKVListPeekResp(peekWire)
	if err != nil {
		t.Fatalf("DecodeKVListPeekResp(8MiB): %v", err)
	}
	if len(gotPeek.Items) != 2 || !bytes.Equal(gotPeek.Items[0].Value, bigVal) || !bytes.Equal(gotPeek.Items[1].Value, []byte("tail")) {
		t.Fatalf("8MiB KVListPeekResp mismatch")
	}
}

func TestKVCodecRejectsInvalidKeyAndOversizedLengths(t *testing.T) {
	hdr := ClientHeader{ShardID: 1, Epoch: 1, TableVersion: 1}
	validKey := testKVKey(t, kvstore.KindValue, 1, "ns", "name")

	// Exact MaxNamespaceLen (32 bytes) on NS, MaxDirectoryLen (64 bytes) on Dir
	// (including ':' separators), and MaxNameLen (128 bytes) on Name must encode
	// and decode cleanly.
	maxPartNS := strings.Repeat("a", kvstore.MaxNamespaceLen)
	maxPartDir := "vol:" + strings.Repeat("d", kvstore.MaxDirectoryLen-4)
	maxPartName := "key:" + strings.Repeat("b", kvstore.MaxNameLen-4)
	var maxTenant [32]byte
	for i := range maxTenant {
		maxTenant[i] = byte(2 + i)
	}
	maxKey, err := kvstore.NewDirKey(maxTenant, kvstore.KindValue, maxPartNS, maxPartDir, maxPartName)
	if err != nil {
		t.Fatalf("NewDirKey(exact max lengths): %v", err)
	}
	maxWire, err := EncodeKVGetReq(KVGetReq{Header: hdr, Key: maxKey})
	if err != nil {
		t.Fatalf("EncodeKVGetReq(exact max lengths): %v", err)
	}
	gotMax, err := DecodeKVGetReq(maxWire)
	if err != nil {
		t.Fatalf("DecodeKVGetReq(exact max lengths): %v", err)
	}
	if gotMax.Key != maxKey {
		t.Fatalf("exact max lengths key round-trip mismatch")
	}

	// Exact max lengths in KVRangeReq (including ':' in dir and bounds) must round-trip.
	maxRangeReq := KVRangeReq{
		Header:    hdr,
		Tenant:    maxTenant,
		Kind:      kvstore.KindValue,
		Namespace: maxPartNS,
		Directory: maxPartDir,
		Prefix:    maxPartName,
		Start:     maxPartName,
		End:       maxPartName,
		After:     maxPartName,
		Limit:     kvstore.MaxRangeLimit,
		MaxBytes:  kvstore.MaxRangeWireBytes,
		KeysOnly:  true,
		Reverse:   true,
	}
	maxRangeWire, err := EncodeKVRangeReq(maxRangeReq)
	if err != nil {
		t.Fatalf("EncodeKVRangeReq(exact max lengths): %v", err)
	}
	gotMaxRange, err := DecodeKVRangeReq(maxRangeWire)
	if err != nil || gotMaxRange != maxRangeReq {
		t.Fatalf("DecodeKVRangeReq(exact max lengths): got=%+v err=%v", gotMaxRange, err)
	}

	// Encode rejects NSLen > MaxNamespaceLen, DirLen > MaxDirectoryLen, or NameLen > MaxNameLen across all request codecs.
	badNS := validKey
	badNS.NSLen = kvstore.MaxNamespaceLen + 1
	badDir := validKey
	badDir.DirLen = kvstore.MaxDirectoryLen + 1
	badName := validKey
	badName.NameLen = kvstore.MaxNameLen + 1
	for _, k := range []kvstore.Key{badNS, badDir, badName} {
		if _, err := EncodeKVGetReq(KVGetReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVGetReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVSetReq(KVSetReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVSetReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVDeleteReq(KVDeleteReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVDeleteReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVExtendReq(KVExtendReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVExtendReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVListPushReq(KVListPushReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVListPushReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVListPeekReq(KVListPeekReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVListPeekReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVListRemoveReq(KVListRemoveReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVListRemoveReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVListClearReq(KVListClearReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVListClearReq(bad key): got %v, want ErrInvalidKey", err)
		}
		if _, err := EncodeKVListStatReq(KVListStatReq{Header: hdr, Key: k}); !errors.Is(err, kvstore.ErrInvalidKey) {
			t.Fatalf("EncodeKVListStatReq(bad key): got %v, want ErrInvalidKey", err)
		}
	}

	// EncodeKVRangeReq rejects 33-byte NS, 65-byte Dir, and 129-byte bounds.
	if _, err := EncodeKVRangeReq(KVRangeReq{Header: hdr, Namespace: strings.Repeat("n", kvstore.MaxNamespaceLen+1), Directory: "d"}); !errors.Is(err, kvstore.ErrInvalidKey) {
		t.Fatalf("EncodeKVRangeReq(33-byte NS): got %v, want ErrInvalidKey", err)
	}
	if _, err := EncodeKVRangeReq(KVRangeReq{Header: hdr, Namespace: "ns", Directory: strings.Repeat("d", kvstore.MaxDirectoryLen+1)}); !errors.Is(err, kvstore.ErrInvalidKey) {
		t.Fatalf("EncodeKVRangeReq(65-byte Dir): got %v, want ErrInvalidKey", err)
	}
	for _, tc := range []struct {
		name string
		req  KVRangeReq
	}{
		{"prefix", KVRangeReq{Header: hdr, Namespace: "ns", Directory: "d", Prefix: strings.Repeat("p", kvstore.MaxNameLen+1)}},
		{"start", KVRangeReq{Header: hdr, Namespace: "ns", Directory: "d", Start: strings.Repeat("s", kvstore.MaxNameLen+1)}},
		{"end", KVRangeReq{Header: hdr, Namespace: "ns", Directory: "d", End: strings.Repeat("e", kvstore.MaxNameLen+1)}},
		{"after", KVRangeReq{Header: hdr, Namespace: "ns", Directory: "d", After: strings.Repeat("a", kvstore.MaxNameLen+1)}},
	} {
		if _, err := EncodeKVRangeReq(tc.req); !errors.Is(err, kvstore.ErrInvalidArg) {
			t.Fatalf("EncodeKVRangeReq(129-byte %s): got %v, want ErrInvalidArg", tc.name, err)
		}
	}

	// Build complete non-truncated wire frames with 33-byte NS, 65-byte Dir, or
	// 129-byte Name so decoding reaches and fails the max-length check rather
	// than truncation.
	buildRawKVGet := func(nsBytes, dirBytes, nameBytes []byte) []byte {
		var b []byte
		b = binary.LittleEndian.AppendUint32(b, hdr.ShardID)
		b = binary.LittleEndian.AppendUint64(b, hdr.Epoch)
		b = binary.LittleEndian.AppendUint64(b, hdr.TableVersion)
		b = append(b, validKey.Tenant[:]...)
		b = append(b, uint8(validKey.Kind))
		b = append(b, uint8(len(nsBytes)))
		b = append(b, nsBytes...)
		b = append(b, uint8(len(dirBytes)))
		b = append(b, dirBytes...)
		b = append(b, uint8(len(nameBytes)))
		b = append(b, nameBytes...)
		return b
	}

	corruptNS := buildRawKVGet(bytes.Repeat([]byte("n"), kvstore.MaxNamespaceLen+1), nil, []byte("name"))
	if _, err := DecodeKVGetReq(corruptNS); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeKVGetReq(33-byte NS): got %v, want ErrInvalidMessage exceeding MaxNamespaceLen", err)
	}

	corruptDir := buildRawKVGet([]byte("ns"), bytes.Repeat([]byte("d"), kvstore.MaxDirectoryLen+1), []byte("name"))
	if _, err := DecodeKVGetReq(corruptDir); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeKVGetReq(65-byte Dir): got %v, want ErrInvalidMessage exceeding MaxDirectoryLen", err)
	}

	corruptName := buildRawKVGet([]byte("ns"), nil, bytes.Repeat([]byte("k"), kvstore.MaxNameLen+1))
	if _, err := DecodeKVGetReq(corruptName); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeKVGetReq(129-byte Name): got %v, want ErrInvalidMessage exceeding MaxNameLen", err)
	}

	// DecodeKVRangeReq rejects 65-byte Dir on the wire without allocating.
	var corruptRangeDir []byte
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, hdr.ShardID)
	corruptRangeDir = binary.LittleEndian.AppendUint64(corruptRangeDir, hdr.Epoch)
	corruptRangeDir = binary.LittleEndian.AppendUint64(corruptRangeDir, hdr.TableVersion)
	corruptRangeDir = append(corruptRangeDir, validKey.Tenant[:]...)
	corruptRangeDir = append(corruptRangeDir, uint8(kvstore.KindValue))
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 2)
	corruptRangeDir = append(corruptRangeDir, "ns"...)
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, kvstore.MaxDirectoryLen+1)
	corruptRangeDir = append(corruptRangeDir, bytes.Repeat([]byte("d"), kvstore.MaxDirectoryLen+1)...)
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 0) // prefix
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 0) // start
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 0) // end
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 0) // after
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 10)
	corruptRangeDir = binary.LittleEndian.AppendUint32(corruptRangeDir, 0)
	corruptRangeDir = append(corruptRangeDir, 0)
	if _, err := DecodeKVRangeReq(corruptRangeDir); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("DecodeKVRangeReq(65-byte Dir): got %v, want ErrInvalidMessage exceeding MaxDirectoryLen", err)
	}

	// DecodeKVRangeResp rejects entry count > MaxRangeLimit without OOM.
	var badRangeResp []byte
	badRangeResp = binary.LittleEndian.AppendUint16(badRangeResp, uint16(WireErrNone))
	badRangeResp = append(badRangeResp, 0)                           // HasMore = false
	badRangeResp = binary.LittleEndian.AppendUint32(badRangeResp, 0) // empty NextCursor
	badRangeResp = binary.LittleEndian.AppendUint32(badRangeResp, kvstore.MaxRangeLimit+1)
	if _, err := DecodeKVRangeResp(badRangeResp); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVRangeResp(MaxRangeLimit+1): got %v, want ErrInvalidMessage", err)
	}

	// EncodeKVRangeResp rejects oversized responses (>= tcp.MaxBulkFrameBytes)
	// before allocating an oversized buffer.
	sharedEightMiB := make([]byte, kvstore.MaxValueBytes)
	oversizedEntries := make([]kvstore.Entry, 6) // 6 * 8 MiB = 48 MiB > 40 MiB MaxBulkFrameBytes
	for i := range oversizedEntries {
		oversizedEntries[i] = kvstore.Entry{
			Key:   validKey,
			Meta:  kvstore.Meta{Version: uint64(i + 1), ValueLen: uint32(len(sharedEightMiB))},
			Value: sharedEightMiB,
		}
	}
	if _, err := EncodeKVRangeResp(KVRangeResp{Entries: oversizedEntries}); !errors.Is(err, tcp.ErrFrameTooLarge) || !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("EncodeKVRangeResp(48 MiB): got %v, want tcp.ErrFrameTooLarge & ErrInvalidMessage", err)
	}

	// DecodeKVListPeekResp rejects implausible item count without OOM.
	var badPeek []byte
	badPeek = binary.LittleEndian.AppendUint16(badPeek, uint16(WireErrNone))
	badPeek = append(badPeek, 0)                                   // Truncated = false
	badPeek = binary.LittleEndian.AppendUint64(badPeek, 1)         // Version = 1
	badPeek = binary.LittleEndian.AppendUint64(badPeek, 1)         // LastSeq = 1
	badPeek = binary.LittleEndian.AppendUint32(badPeek, 1_000_000) // claims 1M items with 0 bytes remaining
	if _, err := DecodeKVListPeekResp(badPeek); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVListPeekResp(implausible count): got %v, want ErrInvalidMessage", err)
	}

	// EncodeKVListRemoveReq rejects > MaxRemoveIDs with statestore.ErrInvalidArg,
	// while exact MaxRemoveIDs encodes and decodes cleanly.
	exactIDs := make([]string, kvstore.MaxRemoveIDs)
	for i := range exactIDs {
		exactIDs[i] = fmt.Sprintf("i%d", i)
	}
	exactRemWire, err := EncodeKVListRemoveReq(KVListRemoveReq{Header: hdr, Key: validKey, IDs: exactIDs})
	if err != nil {
		t.Fatalf("EncodeKVListRemoveReq(MaxRemoveIDs): %v", err)
	}
	gotExactRem, err := DecodeKVListRemoveReq(exactRemWire)
	if err != nil || len(gotExactRem.IDs) != kvstore.MaxRemoveIDs {
		t.Fatalf("DecodeKVListRemoveReq(MaxRemoveIDs): len=%d err=%v", len(gotExactRem.IDs), err)
	}

	tooManyIDs := append(exactIDs, "extra")
	if _, err := EncodeKVListRemoveReq(KVListRemoveReq{Header: hdr, Key: validKey, IDs: tooManyIDs}); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("EncodeKVListRemoveReq(MaxRemoveIDs+1): got %v, want statestore.ErrInvalidArg", err)
	}

	// DecodeKVListRemoveReq rejects > MaxRemoveIDs BEFORE allocating the IDs slice,
	// even when the wire payload contains enough bytes to satisfy remaining/4.
	var oversizedRem []byte
	oversizedRem = binary.LittleEndian.AppendUint32(oversizedRem, hdr.ShardID)
	oversizedRem = binary.LittleEndian.AppendUint64(oversizedRem, hdr.Epoch)
	oversizedRem = binary.LittleEndian.AppendUint64(oversizedRem, hdr.TableVersion)
	oversizedRem = binary.LittleEndian.AppendUint64(oversizedRem, uint64(hdr.PartitionID))
	oversizedRem = binary.LittleEndian.AppendUint64(oversizedRem, uint64(hdr.OwnershipEpoch))
	oversizedRem = append(oversizedRem, validKey.Tenant[:]...)
	oversizedRem = append(oversizedRem, uint8(validKey.Kind))
	oversizedRem = append(oversizedRem, validKey.NSLen)
	oversizedRem = append(oversizedRem, validKey.NS[:validKey.NSLen]...)
	oversizedRem = append(oversizedRem, validKey.DirLen)
	oversizedRem = append(oversizedRem, validKey.Dir[:validKey.DirLen]...)
	oversizedRem = append(oversizedRem, validKey.NameLen)
	oversizedRem = append(oversizedRem, validKey.Name[:validKey.NameLen]...)
	oversizedRem = append(oversizedRem, 1) // present = true
	const badCount = kvstore.MaxRemoveIDs + 1
	oversizedRem = binary.LittleEndian.AppendUint32(oversizedRem, badCount)
	for range badCount {
		oversizedRem = binary.LittleEndian.AppendUint32(oversizedRem, 1)
		oversizedRem = append(oversizedRem, 'a')
	}
	oversizedRem = binary.LittleEndian.AppendUint64(oversizedRem, 0) // TTL
	oversizedRem = binary.LittleEndian.AppendUint64(oversizedRem, 0) // ExpiresAtMS
	if _, err := DecodeKVListRemoveReq(oversizedRem); !errors.Is(err, ErrInvalidMessage) || !strings.Contains(err.Error(), "exceeds maximum") {
		t.Fatalf("DecodeKVListRemoveReq(MaxRemoveIDs+1): got %v, want ErrInvalidMessage exceeding maximum", err)
	}
	remAllocs := testing.AllocsPerRun(20, func() {
		_, _ = DecodeKVListRemoveReq(oversizedRem)
	})
	if remAllocs > 10 {
		t.Fatalf("DecodeKVListRemoveReq(MaxRemoveIDs+1) allocated too much (%v allocs); must reject before slice allocation", remAllocs)
	}

	// DecodeKVListRemoveReq rejects implausible IDs slice count (e.g. 2M / 0x7fffffff) without OOM.
	remWire, err := EncodeKVListRemoveReq(KVListRemoveReq{Header: hdr, Key: validKey, IDs: []string{"a"}})
	if err != nil {
		t.Fatalf("EncodeKVListRemoveReq: %v", err)
	}
	idsCountOff := kvClientHeaderSize + kvKeyWireSize(validKey) + 1 // after present bool
	for _, bogus := range []uint32{2_000_000, 0x7fffffff} {
		corruptRem := append([]byte(nil), remWire...)
		binary.LittleEndian.PutUint32(corruptRem[idsCountOff:idsCountOff+4], bogus)
		if _, err := DecodeKVListRemoveReq(corruptRem); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("DecodeKVListRemoveReq(count=%d): got %v, want ErrInvalidMessage", bogus, err)
		}
	}

	// DecodeKVGetResp rejects oversized value length.
	getWire, err := EncodeKVGetResp(KVGetResp{Meta: kvstore.Meta{Version: 1}, Value: []byte("abc")})
	if err != nil {
		t.Fatalf("EncodeKVGetResp: %v", err)
	}
	valLenOff := 2 + kvMetaWireSize
	corruptGet := append([]byte(nil), getWire...)
	binary.LittleEndian.PutUint32(corruptGet[valLenOff:valLenOff+4], 0x7fffffff)
	if _, err := DecodeKVGetResp(corruptGet); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVGetResp(oversized value): got %v, want ErrInvalidMessage", err)
	}
}

func TestKVCodecWireErrorsPreserveErrorsIs(t *testing.T) {
	sentinels := []struct {
		name     string
		sentinel error
		wantCode WireErrorCode
	}{
		{name: "ErrNotFound", sentinel: kvstore.ErrNotFound, wantCode: WireErrNotFound},
		{name: "ErrConflict", sentinel: kvstore.ErrConflict, wantCode: WireErrKVConflict},
		{name: "ErrFull", sentinel: kvstore.ErrFull, wantCode: WireErrKVFull},
		{name: "ErrTooLarge", sentinel: kvstore.ErrTooLarge, wantCode: WireErrKVTooLarge},
		{name: "ErrOverlayFull", sentinel: kvstore.ErrOverlayFull, wantCode: WireErrKVOverlayFull},
		{name: "ErrInvalidKey", sentinel: kvstore.ErrInvalidKey, wantCode: WireErrKVInvalidKey},
	}

	for _, tc := range sentinels {
		for _, wrapped := range []bool{false, true} {
			errIn := tc.sentinel
			label := tc.name + "/bare"
			if wrapped {
				errIn = fmt.Errorf("context detail: %w", tc.sentinel)
				label = tc.name + "/wrapped"
			}
			t.Run(label, func(t *testing.T) {
				we := EncodeWireError(errIn)
				if we.Code != tc.wantCode {
					t.Fatalf("EncodeWireError code=%d, want %d", we.Code, tc.wantCode)
				}
				raw, err := EncodeKVSetResp(KVSetResp{Err: we})
				if err != nil {
					t.Fatalf("EncodeKVSetResp: %v", err)
				}
				decoded, err := DecodeKVSetResp(raw)
				if err != nil {
					t.Fatalf("DecodeKVSetResp: %v", err)
				}
				gotErr := DecodeWireError(decoded.Err)
				if !errors.Is(gotErr, tc.sentinel) {
					t.Fatalf("decoded err=%v does not satisfy errors.Is(..., %v)", gotErr, tc.sentinel)
				}
				if wrapped && gotErr.Error() != errIn.Error() {
					t.Fatalf("wrapped message lost: got %q, want %q", gotErr.Error(), errIn.Error())
				}
			})
		}
	}
}

func TestKVCodecClientMessageIDRange(t *testing.T) {
	if MinClientMsgID != 32 || MaxClientMsgID != 63 {
		t.Fatalf("primary client range = %d..%d, want 32..63", MinClientMsgID, MaxClientMsgID)
	}
	if MinExtClientMsgID != 128 || MaxExtClientMsgID != 191 {
		t.Fatalf("extended client range = %d..%d, want 128..191", MinExtClientMsgID, MaxExtClientMsgID)
	}
	for id := range 256 {
		msgID := uint8(id)
		want := (msgID >= 32 && msgID <= 63) || (msgID >= 128 && msgID <= 191)
		if got := IsClientMessageID(msgID); got != want {
			t.Fatalf("IsClientMessageID(%d) = %v, want %v", msgID, got, want)
		}
	}
}

func TestKVCodecListPeekRespSinglePassAndSizeBound(t *testing.T) {
	if MaxKVListPeekResponseBytes != 32<<20 {
		t.Fatalf("MaxKVListPeekResponseBytes = %d, want %d", MaxKVListPeekResponseBytes, 32<<20)
	}
	if MaxKVListPeekResponseBytes >= tcp.MaxBulkFrameBytes {
		t.Fatalf("MaxKVListPeekResponseBytes (%d) must be strictly below tcp.MaxBulkFrameBytes (%d)",
			MaxKVListPeekResponseBytes, tcp.MaxBulkFrameBytes)
	}

	// Verify single-pass exact allocation (no slice growth / doubling).
	resp := KVListPeekResp{
		Items: []kvstore.Item{
			{ID: "item-0", Seq: 1, Value: bytes.Repeat([]byte("a"), 1024)},
			{ID: "item-1", Seq: 2, Value: bytes.Repeat([]byte("b"), 4096)},
			{ID: "item-2", Seq: 3, Value: bytes.Repeat([]byte("c"), 8192)},
		},
	}
	wire, err := EncodeKVListPeekResp(resp)
	if err != nil {
		t.Fatalf("EncodeKVListPeekResp: %v", err)
	}
	if len(wire) != cap(wire) {
		t.Fatalf("expected exact single-pass capacity: len=%d cap=%d", len(wire), cap(wire))
	}
	allocs := testing.AllocsPerRun(50, func() {
		b, encErr := EncodeKVListPeekResp(resp)
		if encErr != nil || len(b) != len(wire) {
			t.Fatalf("EncodeKVListPeekResp failed inside alloc check: err=%v len=%d", encErr, len(b))
		}
	})
	if allocs > 1 {
		t.Fatalf("EncodeKVListPeekResp allocs=%v, want <= 1", allocs)
	}

	// Exact boundary (MaxKVListPeekResponseBytes) must encode and round-trip cleanly.
	const headerOverhead = KVListPeekRespHeaderBytes // WireErrNone(2) + Truncated(1) + ItemCount(4)
	itemID := "it"
	perItemOverhead := KVListPeekItemWireOverhead + len(itemID)
	halfValLen := (MaxKVListPeekResponseBytes - headerOverhead - 2*perItemOverhead) / 2
	exactResp := KVListPeekResp{
		Items: []kvstore.Item{
			{ID: itemID, Seq: 1, Value: make([]byte, halfValLen)},
			{ID: itemID, Seq: 2, Value: make([]byte, MaxKVListPeekResponseBytes-headerOverhead-2*perItemOverhead-halfValLen)},
		},
		Truncated: true,
	}
	exactWire, err := EncodeKVListPeekResp(exactResp)
	if err != nil {
		t.Fatalf("EncodeKVListPeekResp(exact boundary): %v", err)
	}
	if len(exactWire) != MaxKVListPeekResponseBytes || cap(exactWire) != MaxKVListPeekResponseBytes {
		t.Fatalf("exact boundary wire len=%d cap=%d, want %d", len(exactWire), cap(exactWire), MaxKVListPeekResponseBytes)
	}
	decodedExact, err := DecodeKVListPeekResp(exactWire)
	if err != nil {
		t.Fatalf("DecodeKVListPeekResp(exact boundary): %v", err)
	}
	if decodedExact.Err.Code != WireErrNone || !decodedExact.Truncated || len(decodedExact.Items) != 2 ||
		len(decodedExact.Items[0].Value) != len(exactResp.Items[0].Value) ||
		len(decodedExact.Items[1].Value) != len(exactResp.Items[1].Value) {
		t.Fatalf("exact boundary decoded mismatch: err=%+v trunc=%v items=%d", decodedExact.Err, decodedExact.Truncated, len(decodedExact.Items))
	}

	// Verify PeekRangeBounded + EncodeKVListPeekResp exact budget alignment on 4 x 8 MiB items.
	t.Run("peek_range_bounded_matches_wire_budget_4x8MiB", func(t *testing.T) {
		eng := kvengine.NewMemEngine()
		k := testKVKey(t, kvstore.KindList, 77, "align_ns", "four_8mib")
		val8MiB := bytes.Repeat([]byte{0x3C}, kvstore.MaxValueBytes)
		muts := make([]kvengine.Mutation, 5)
		for i := range 4 {
			muts[i] = kvengine.Mutation{
				Op:      kvengine.OpPutListItem,
				Key:     k,
				ItemSeq: uint64(i + 1),
				Value:   val8MiB,
			}
			muts[i].SetItemID(fmt.Sprintf("i%d", i))
		}
		muts[4] = kvengine.Mutation{
			Op:  kvengine.OpSetMeta,
			Key: k,
			Meta: kvstore.Meta{
				Version: 1,
				Count:   4,
				Bytes:   4 * kvstore.MaxValueBytes,
				LastSeq: 4,
			},
		}
		if err := eng.Apply(muts, 1); err != nil {
			t.Fatalf("eng.Apply: %v", err)
		}
		tbl, err := kvengine.NewTable(kvengine.TableOptions{
			Engine: eng,
			Log:    codecStubKVLog{},
			Clock:  sys.NewRealClock(),
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		budget := MaxKVListPeekResponseBytes - KVListPeekRespHeaderBytes
		p1, trunc1, err := tbl.PeekRangeBounded(context.Background(), k, 0, 0, kvstore.NoMaxSeq, budget, KVListPeekItemWireOverhead)
		if err != nil || len(p1) != 3 || !trunc1 {
			t.Fatalf("page 1 = (len=%d, trunc=%v, err=%v), want (3, true, nil)", len(p1), trunc1, err)
		}
		w1, err := EncodeKVListPeekResp(KVListPeekResp{Items: p1, Truncated: trunc1})
		if err != nil {
			t.Fatalf("EncodeKVListPeekResp(page 1): %v", err)
		}
		d1, err := DecodeKVListPeekResp(w1)
		if err != nil || d1.Err.Code != WireErrNone || !d1.Truncated || len(d1.Items) != 3 {
			t.Fatalf("DecodeKVListPeekResp(page 1): err=%v wireErr=%+v trunc=%v len=%d", err, d1.Err, d1.Truncated, len(d1.Items))
		}

		p2, trunc2, err := tbl.PeekRangeBounded(context.Background(), k, 0, d1.Items[2].Seq+1, kvstore.NoMaxSeq, budget, KVListPeekItemWireOverhead)
		if err != nil || len(p2) != 1 || trunc2 {
			t.Fatalf("page 2 = (len=%d, trunc=%v, err=%v), want (1, false, nil)", len(p2), trunc2, err)
		}
		w2, err := EncodeKVListPeekResp(KVListPeekResp{Items: p2, Truncated: trunc2})
		if err != nil {
			t.Fatalf("EncodeKVListPeekResp(page 2): %v", err)
		}
		d2, err := DecodeKVListPeekResp(w2)
		if err != nil || d2.Err.Code != WireErrNone || d2.Truncated || len(d2.Items) != 1 || d2.Items[0].ID != "i3" {
			t.Fatalf("DecodeKVListPeekResp(page 2): err=%v wireErr=%+v trunc=%v items=%d", err, d2.Err, d2.Truncated, len(d2.Items))
		}
	})

	// Exceeding MaxKVListPeekResponseBytes by even 1 byte (or by multiple large
	// items totaling 36 MiB) must produce a tiny kvstore.ErrTooLarge wire error
	// response instead of an oversized frame.
	oneOver := KVListPeekResp{
		Items: []kvstore.Item{
			exactResp.Items[0],
			{ID: itemID, Seq: 2, Value: make([]byte, len(exactResp.Items[1].Value)+1)},
		},
	}
	twelveMiB := make([]byte, 12<<20)
	multiItemOversize := KVListPeekResp{
		Items: []kvstore.Item{
			{ID: "a", Seq: 1, Value: twelveMiB},
			{ID: "b", Seq: 2, Value: twelveMiB},
			{ID: "c", Seq: 3, Value: twelveMiB},
		},
	}
	for _, tc := range []struct {
		name string
		in   KVListPeekResp
	}{
		{name: "one_byte_over", in: oneOver},
		{name: "36MiB_multi_item", in: multiItemOversize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := EncodeKVListPeekResp(tc.in)
			if err != nil {
				t.Fatalf("EncodeKVListPeekResp(%s): %v", tc.name, err)
			}
			if len(b) >= 256 {
				t.Fatalf("oversized response should encode compact wire error, got %d bytes", len(b))
			}
			got, err := DecodeKVListPeekResp(b)
			if err != nil {
				t.Fatalf("DecodeKVListPeekResp(%s): %v", tc.name, err)
			}
			if gotErr := DecodeWireError(got.Err); !errors.Is(gotErr, kvstore.ErrTooLarge) {
				t.Fatalf("decoded error = %v, want kvstore.ErrTooLarge", gotErr)
			}
			if len(got.Items) != 0 {
				t.Fatalf("expected 0 items in error response, got %d", len(got.Items))
			}
		})
	}
}

type codecStubKVLog struct{}

func (codecStubKVLog) Stage([]byte) (kvengine.Staged, error)         { return kvengine.Staged{}, nil }
func (codecStubKVLog) Finish(context.Context, kvengine.Staged) error { return nil }
func (codecStubKVLog) WaitCommitted(context.Context, uint64) error   { return nil }

// TestKVCodecGoldenWireLayout asserts exact byte-for-byte wire encodings for
// every KV request and response codec using distinct non-repeating values per
// field so swapping any two fields in encoder and decoder fails immediately.
func TestKVCodecGoldenWireLayout(t *testing.T) {
	hdr := ClientHeader{
		ShardID:        0x11223344,
		Epoch:          0x0102030405060708,
		TableVersion:   0x1112131415161718,
		PartitionID:    0x1122334455667788,
		OwnershipEpoch: 0x99aabbccddeeff01,
	}
	valKey := testKVKey(t, kvstore.KindValue, 0x20, "ns_v", "name_v")
	listKey := testKVKey(t, kvstore.KindList, 0x40, "ns_l", "name_l")
	meta := kvstore.Meta{
		Version:     0x2122232425262728,
		ExpiresAtMS: 0x3132333435363738,
		ValueLen:    0x41424344,
		Count:       0x51525354,
		Bytes:       0x6162636465666768,
		LastSeq:     0x7172737475767778,
	}
	stat := kvstore.ListStat{
		Count:       0x13141516,
		Bytes:       0x232425262728292a,
		LastSeq:     0x333435363738393a,
		ExpiresAtMS: 0x434445464748494a,
	}

	appendHdr := func(b []byte) []byte {
		b = binary.LittleEndian.AppendUint32(b, hdr.ShardID)
		b = binary.LittleEndian.AppendUint64(b, hdr.Epoch)
		b = binary.LittleEndian.AppendUint64(b, hdr.TableVersion)
		b = binary.LittleEndian.AppendUint64(b, uint64(hdr.PartitionID))
		b = binary.LittleEndian.AppendUint64(b, uint64(hdr.OwnershipEpoch))
		return b
	}
	appendKey := func(b []byte, k kvstore.Key) []byte {
		b = append(b, k.Tenant[:]...)
		b = append(b, uint8(k.Kind))
		b = append(b, k.NSLen)
		b = append(b, k.NS[:k.NSLen]...)
		b = append(b, k.DirLen)
		b = append(b, k.Dir[:k.DirLen]...)
		b = append(b, k.NameLen)
		b = append(b, k.Name[:k.NameLen]...)
		return b
	}
	appendMeta := func(b []byte, m kvstore.Meta) []byte {
		b = binary.LittleEndian.AppendUint64(b, m.Version)
		b = binary.LittleEndian.AppendUint64(b, uint64(m.ExpiresAtMS))
		b = binary.LittleEndian.AppendUint32(b, m.ValueLen)
		b = binary.LittleEndian.AppendUint32(b, m.Count)
		b = binary.LittleEndian.AppendUint64(b, m.Bytes)
		b = binary.LittleEndian.AppendUint64(b, m.LastSeq)
		return b
	}
	appendStr := func(b []byte, s string) []byte {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(s)))
		return append(b, s...)
	}
	appendBytes := func(b []byte, p []byte) []byte {
		b = binary.LittleEndian.AppendUint32(b, uint32(len(p)))
		return append(b, p...)
	}
	appendOK := func(b []byte) []byte {
		return binary.LittleEndian.AppendUint16(b, uint16(WireErrNone))
	}

	assertGolden := func(t *testing.T, name string, got, want []byte) {
		t.Helper()
		if !bytes.Equal(got, want) {
			t.Fatalf("%s golden wire mismatch:\ngot  (%dB): %x\nwant (%dB): %x", name, len(got), got, len(want), want)
		}
	}

	t.Run("KVGetReq", func(t *testing.T) {
		in := KVGetReq{Header: hdr, Key: valKey}
		want := appendKey(appendHdr(nil), valKey)
		got, err := EncodeKVGetReq(in)
		if err != nil {
			t.Fatalf("EncodeKVGetReq: %v", err)
		}
		assertGolden(t, "KVGetReq", got, want)
		dec, err := DecodeKVGetReq(want)
		if err != nil || dec != in {
			t.Fatalf("DecodeKVGetReq: dec=%+v err=%v", dec, err)
		}
	})

	t.Run("KVGetResp", func(t *testing.T) {
		in := KVGetResp{Meta: meta, Value: []byte("get-val")}
		want := appendBytes(appendMeta(appendOK(nil), meta), in.Value)
		got, err := EncodeKVGetResp(in)
		if err != nil {
			t.Fatalf("EncodeKVGetResp: %v", err)
		}
		assertGolden(t, "KVGetResp", got, want)
		dec, err := DecodeKVGetResp(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVGetResp: dec=%+v err=%v", dec, err)
		}
	})

	t.Run("KVSetReq", func(t *testing.T) {
		exp := uint64(0x5566778899aabbcc)
		in := KVSetReq{
			Header:      hdr,
			Key:         valKey,
			Value:       []byte("set-val"),
			Expected:    &exp,
			TTL:         time.Duration(0x102030405060708),
			ExpiresAtMS: 0x0a0b0c0d0e0f1011,
		}
		want := appendBytes(appendKey(appendHdr(nil), valKey), in.Value)
		want = append(want, 1)
		want = binary.LittleEndian.AppendUint64(want, exp)
		want = binary.LittleEndian.AppendUint64(want, uint64(in.TTL))
		want = binary.LittleEndian.AppendUint64(want, uint64(in.ExpiresAtMS))
		got, err := EncodeKVSetReq(in)
		if err != nil {
			t.Fatalf("EncodeKVSetReq: %v", err)
		}
		assertGolden(t, "KVSetReq", got, want)
		dec, err := DecodeKVSetReq(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVSetReq: dec=%+v err=%v", dec, err)
		}
	})

	t.Run("KVSetResp", func(t *testing.T) {
		in := KVSetResp{Meta: meta}
		want := appendMeta(appendOK(nil), meta)
		got, err := EncodeKVSetResp(in)
		if err != nil {
			t.Fatalf("EncodeKVSetResp: %v", err)
		}
		assertGolden(t, "KVSetResp", got, want)
		dec, err := DecodeKVSetResp(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVSetResp: dec=%+v err=%v", dec, err)
		}
	})

	t.Run("KVDeleteReq", func(t *testing.T) {
		exp := uint64(0x01030507090b0d0f)
		expAt := int64(0x020406080a0c0e10)
		in := KVDeleteReq{
			Header:              hdr,
			Key:                 valKey,
			Expected:            &exp,
			ExpectedExpiresAtMS: &expAt,
		}
		want := appendKey(appendHdr(nil), valKey)
		want = append(want, 1)
		want = binary.LittleEndian.AppendUint64(want, exp)
		want = append(want, 1)
		want = binary.LittleEndian.AppendUint64(want, uint64(expAt))
		got, err := EncodeKVDeleteReq(in)
		if err != nil {
			t.Fatalf("EncodeKVDeleteReq: %v", err)
		}
		assertGolden(t, "KVDeleteReq", got, want)
		dec, err := DecodeKVDeleteReq(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVDeleteReq: dec=%+v err=%v", dec, err)
		}
	})

	t.Run("KVDeleteResp", func(t *testing.T) {
		in := KVDeleteResp{}
		want := appendOK(nil)
		got, err := EncodeKVDeleteResp(in)
		if err != nil {
			t.Fatalf("EncodeKVDeleteResp: %v", err)
		}
		assertGolden(t, "KVDeleteResp", got, want)
		dec, err := DecodeKVDeleteResp(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVDeleteResp: dec=%+v err=%v", dec, err)
		}
	})

	t.Run("KVExtendReq_and_Resp", func(t *testing.T) {
		in := KVExtendReq{Header: hdr, Key: valKey, ExpiresAtMS: 0x1929394959697989}
		want := binary.LittleEndian.AppendUint64(appendKey(appendHdr(nil), valKey), uint64(in.ExpiresAtMS))
		got, err := EncodeKVExtendReq(in)
		if err != nil {
			t.Fatalf("EncodeKVExtendReq: %v", err)
		}
		assertGolden(t, "KVExtendReq", got, want)
		dec, err := DecodeKVExtendReq(want)
		if err != nil || dec != in {
			t.Fatalf("DecodeKVExtendReq: dec=%+v err=%v", dec, err)
		}

		respIn := KVExtendResp{}
		respWant := appendOK(nil)
		respGot, err := EncodeKVExtendResp(respIn)
		if err != nil {
			t.Fatalf("EncodeKVExtendResp: %v", err)
		}
		assertGolden(t, "KVExtendResp", respGot, respWant)
		respDec, err := DecodeKVExtendResp(respWant)
		if err != nil || !reflect.DeepEqual(respDec, respIn) {
			t.Fatalf("DecodeKVExtendResp: dec=%+v err=%v", respDec, err)
		}
	})

	t.Run("KVListPushReq_and_Resp", func(t *testing.T) {
		in := KVListPushReq{
			Header: hdr,
			Key:    listKey,
			Item: kvstore.Item{
				ID:    "push-id",
				Seq:   0x1111222233334444,
				Value: []byte("push-val"),
			},
			Overwrite:   true,
			MaxItems:    0x01020304,
			MaxBytes:    0x05060708090a0b0c,
			TTL:         time.Duration(0x0d0e0f1011121314),
			ExpiresAtMS: 0x15161718191a1b1c,
		}
		want := appendKey(appendHdr(nil), listKey)
		want = appendStr(want, in.Item.ID)
		want = binary.LittleEndian.AppendUint64(want, in.Item.Seq)
		want = appendBytes(want, in.Item.Value)
		want = append(want, 1)
		want = binary.LittleEndian.AppendUint64(want, uint64(in.MaxItems))
		want = binary.LittleEndian.AppendUint64(want, uint64(in.MaxBytes))
		want = binary.LittleEndian.AppendUint64(want, uint64(in.TTL))
		want = binary.LittleEndian.AppendUint64(want, uint64(in.ExpiresAtMS))
		got, err := EncodeKVListPushReq(in)
		if err != nil {
			t.Fatalf("EncodeKVListPushReq: %v", err)
		}
		assertGolden(t, "KVListPushReq", got, want)
		dec, err := DecodeKVListPushReq(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVListPushReq: dec=%+v err=%v", dec, err)
		}

		respIn := KVListPushResp{Pushed: true}
		respWant := append(appendOK(nil), 1)
		respGot, err := EncodeKVListPushResp(respIn)
		if err != nil {
			t.Fatalf("EncodeKVListPushResp: %v", err)
		}
		assertGolden(t, "KVListPushResp", respGot, respWant)
		respDec, err := DecodeKVListPushResp(respWant)
		if err != nil || !reflect.DeepEqual(respDec, respIn) {
			t.Fatalf("DecodeKVListPushResp: dec=%+v err=%v", respDec, err)
		}
	})

	t.Run("KVListPeekReq_and_Resp", func(t *testing.T) {
		in := KVListPeekReq{
			Header: hdr,
			Key:    listKey,
			Limit:  0x123456,
			MinSeq: 0x2223242526272829,
			MaxSeq: 0x3233343536373839,
		}
		want := appendKey(appendHdr(nil), listKey)
		want = binary.LittleEndian.AppendUint64(want, uint64(in.Limit))
		want = binary.LittleEndian.AppendUint64(want, in.MinSeq)
		want = binary.LittleEndian.AppendUint64(want, in.MaxSeq)
		got, err := EncodeKVListPeekReq(in)
		if err != nil {
			t.Fatalf("EncodeKVListPeekReq: %v", err)
		}
		assertGolden(t, "KVListPeekReq", got, want)
		dec, err := DecodeKVListPeekReq(want)
		if err != nil || dec != in {
			t.Fatalf("DecodeKVListPeekReq: dec=%+v err=%v", dec, err)
		}

		respIn := KVListPeekResp{
			Items: []kvstore.Item{
				{ID: "p1", Seq: 0x4142434445464748, Value: []byte("v1")},
				{ID: "p2", Seq: 0x5152535455565758, Value: []byte("v22")},
			},
			Version:   0x6162636465666768,
			LastSeq:   0x7172737475767778,
			Truncated: true,
		}
		respWant := appendOK(nil)
		respWant = append(respWant, 1) // Truncated = true
		respWant = binary.LittleEndian.AppendUint64(respWant, respIn.Version)
		respWant = binary.LittleEndian.AppendUint64(respWant, respIn.LastSeq)
		respWant = binary.LittleEndian.AppendUint32(respWant, 2)
		for _, it := range respIn.Items {
			respWant = appendStr(respWant, it.ID)
			respWant = binary.LittleEndian.AppendUint64(respWant, it.Seq)
			respWant = appendBytes(respWant, it.Value)
		}
		respGot, err := EncodeKVListPeekResp(respIn)
		if err != nil {
			t.Fatalf("EncodeKVListPeekResp: %v", err)
		}
		assertGolden(t, "KVListPeekResp", respGot, respWant)
		respDec, err := DecodeKVListPeekResp(respWant)
		if err != nil || !reflect.DeepEqual(respDec, respIn) {
			t.Fatalf("DecodeKVListPeekResp: dec=%+v err=%v", respDec, err)
		}
	})

	t.Run("KVListRemoveReq_and_Resp", func(t *testing.T) {
		in := KVListRemoveReq{
			Header:      hdr,
			Key:         listKey,
			IDs:         []string{"r1", "r22"},
			TTL:         time.Duration(0x6162636465666768),
			ExpiresAtMS: 0x7172737475767778,
		}
		want := appendKey(appendHdr(nil), listKey)
		want = append(want, 1) // present = true
		want = binary.LittleEndian.AppendUint32(want, uint32(len(in.IDs)))
		for _, id := range in.IDs {
			want = appendStr(want, id)
		}
		want = binary.LittleEndian.AppendUint64(want, uint64(in.TTL))
		want = binary.LittleEndian.AppendUint64(want, uint64(in.ExpiresAtMS))
		got, err := EncodeKVListRemoveReq(in)
		if err != nil {
			t.Fatalf("EncodeKVListRemoveReq: %v", err)
		}
		assertGolden(t, "KVListRemoveReq", got, want)
		dec, err := DecodeKVListRemoveReq(want)
		if err != nil || !reflect.DeepEqual(dec, in) {
			t.Fatalf("DecodeKVListRemoveReq: dec=%+v err=%v", dec, err)
		}

		respIn := KVListRemoveResp{}
		respWant := appendOK(nil)
		respGot, err := EncodeKVListRemoveResp(respIn)
		if err != nil {
			t.Fatalf("EncodeKVListRemoveResp: %v", err)
		}
		assertGolden(t, "KVListRemoveResp", respGot, respWant)
		respDec, err := DecodeKVListRemoveResp(respWant)
		if err != nil || !reflect.DeepEqual(respDec, respIn) {
			t.Fatalf("DecodeKVListRemoveResp: dec=%+v err=%v", respDec, err)
		}
	})

	t.Run("KVListClearReq_and_Resp", func(t *testing.T) {
		in := KVListClearReq{Header: hdr, Key: listKey}
		want := appendKey(appendHdr(nil), listKey)
		got, err := EncodeKVListClearReq(in)
		if err != nil {
			t.Fatalf("EncodeKVListClearReq: %v", err)
		}
		assertGolden(t, "KVListClearReq", got, want)
		dec, err := DecodeKVListClearReq(want)
		if err != nil || dec != in {
			t.Fatalf("DecodeKVListClearReq: dec=%+v err=%v", dec, err)
		}

		respIn := KVListClearResp{}
		respWant := appendOK(nil)
		respGot, err := EncodeKVListClearResp(respIn)
		if err != nil {
			t.Fatalf("EncodeKVListClearResp: %v", err)
		}
		assertGolden(t, "KVListClearResp", respGot, respWant)
		respDec, err := DecodeKVListClearResp(respWant)
		if err != nil || !reflect.DeepEqual(respDec, respIn) {
			t.Fatalf("DecodeKVListClearResp: dec=%+v err=%v", respDec, err)
		}
	})

	t.Run("KVListStatReq_and_Resp", func(t *testing.T) {
		in := KVListStatReq{Header: hdr, Key: listKey}
		want := appendKey(appendHdr(nil), listKey)
		got, err := EncodeKVListStatReq(in)
		if err != nil {
			t.Fatalf("EncodeKVListStatReq: %v", err)
		}
		assertGolden(t, "KVListStatReq", got, want)
		dec, err := DecodeKVListStatReq(want)
		if err != nil || dec != in {
			t.Fatalf("DecodeKVListStatReq: dec=%+v err=%v", dec, err)
		}

		respIn := KVListStatResp{Stat: stat}
		respWant := appendOK(nil)
		respWant = binary.LittleEndian.AppendUint32(respWant, stat.Count)
		respWant = binary.LittleEndian.AppendUint64(respWant, stat.Bytes)
		respWant = binary.LittleEndian.AppendUint64(respWant, stat.LastSeq)
		respWant = binary.LittleEndian.AppendUint64(respWant, uint64(stat.ExpiresAtMS))
		respGot, err := EncodeKVListStatResp(respIn)
		if err != nil {
			t.Fatalf("EncodeKVListStatResp: %v", err)
		}
		assertGolden(t, "KVListStatResp", respGot, respWant)
		respDec, err := DecodeKVListStatResp(respWant)
		if err != nil || !reflect.DeepEqual(respDec, respIn) {
			t.Fatalf("DecodeKVListStatResp: dec=%+v err=%v", respDec, err)
		}
	})
}

func TestKVGetLargeValueShortCircuitsControlLaneBeforeEncode(t *testing.T) {
	// Unset / nil contexts report 0 (no stream limit).
	if got := tcp.MaxResponseBytes(context.Background()); got != 0 {
		t.Fatalf("MaxResponseBytes(Background) = %d, want 0", got)
	}
	if got := tcp.MaxResponseBytes(nil); got != 0 { //nolint:staticcheck // intentional nil-context guard check
		t.Fatalf("MaxResponseBytes(nil) = %d, want 0", got)
	}

	clk := sys.NewRealClock()
	coord := NewMemCoordinatorWithConfig(MemCoordinatorConfig{
		Clock:      clk,
		LeaderID:   "mem-leader",
		LeaderAddr: "mem-leader",
	})
	defer func() { _ = coord.Close() }()

	type kvGetObservation struct {
		maxResp int
		respLen int
		err     error
	}
	var (
		obsMu   sync.Mutex
		obsList []kvGetObservation
		handler atomic.Pointer[Handler]
	)

	srvTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 1,
		BulkStreamsPerNode:    1,
	})
	defer func() { _ = srvTr.Close() }()

	addr, err := srvTr.Listen("127.0.0.1:0", func(ctx context.Context, msgID uint8, payload []byte) (uint8, []byte, error) {
		hp := handler.Load()
		if hp == nil {
			return 0, nil, ErrPeerUnavailable
		}
		respID, respBytes, err := (*hp)(ctx, msgID, payload)
		if msgID == MsgKVGet {
			obsMu.Lock()
			obsList = append(obsList, kvGetObservation{
				maxResp: tcp.MaxResponseBytes(ctx),
				respLen: len(respBytes),
				err:     err,
			})
			obsMu.Unlock()
		}
		return respID, respBytes, err
	})
	if err != nil {
		t.Fatalf("tcp Listen: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := coord.Propose(ctx, Command{
		Type: CmdInit,
		Nodes: []NodeRow{{
			ID:     "n1",
			Addr:   addr,
			AZ:     "az-a",
			BootID: "n1-boot-1",
			Voter:  true,
		}},
		RF:           1,
		NumRunShards: 1,
		NumKVShards:  1,
	}); err != nil {
		t.Fatalf("CmdInit: %v", err)
	}

	node, err := NewNode(NodeConfig{
		NodeID:         "n1",
		Addr:           addr,
		AZ:             "az-a",
		BootID:         "n1-boot-1",
		Clock:          clk,
		Coordinator:    coord,
		Transport:      srvTr,
		DataDir:        t.TempDir(),
		ReportInterval: 50 * time.Millisecond,
		KeyTTL:         time.Hour,
		ClaimTTL:       time.Hour,
		KVUseMemEngine: true,
		EngineOpts: []engine.Option{
			engine.WithArenaBytes(2 << 20),
			engine.WithMaxOverflowBytes(4 << 20),
			engine.WithMaxRuns(64),
		},
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer func() { _ = node.Close() }()
	h := Handler(node.HandleRPC)
	handler.Store(&h)

	if err := node.Start(ctx); err != nil {
		t.Fatalf("node.Start: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tbl := coord.Table()
		ready := len(tbl.Shards) > 0
		for _, sr := range tbl.Shards {
			if sr.Primary != "n1" || sr.MinCommittedTerm < sr.Term {
				ready = false
				break
			}
			rep := node.Replica(sr.ShardID)
			if rep == nil || !rep.IsOpen() {
				ready = false
				break
			}
		}
		if ready {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := node.SendReport(ctx); err != nil {
		t.Fatalf("SendReport: %v", err)
	}

	clientTr := tcp.New(tcp.Config{
		ControlStreamsPerNode: 1,
		BulkStreamsPerNode:    1,
	})
	defer func() { _ = clientTr.Close() }()

	client, err := NewClient(ClientConfig{
		Transport:    clientTr,
		Seeds:        []string{addr},
		Clock:        clk,
		MaxRetries:   5,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	const eightMiB = 8 << 20
	bigVal := make([]byte, eightMiB)
	for i := range bigVal {
		bigVal[i] = byte((i*17 + 3) & 0xff)
	}
	bigKey := testKVKey(t, kvstore.KindValue, 42, "big_ns", "big_8mib")
	wantMeta, err := client.KVSet(ctx, kvstore.SetReq{
		Key:   bigKey,
		Value: bigVal,
	})
	if err != nil {
		t.Fatalf("KVSet(8MiB): %v", err)
	}

	// Build a direct control-lane MsgKVGet request and invoke it 8 times to
	// verify the handler short-circuits with tcp.ErrFrameTooLarge without
	// allocating or encoding an 8 MiB response buffer.
	tbl := coord.Table()
	sr, ok := tbl.RouteKVKey(bigKey)
	if !ok {
		t.Fatalf("RouteKVKey failed")
	}
	reqWire, err := EncodeKVGetReq(KVGetReq{
		Header: ClientHeader{
			ShardID:      sr.ShardID,
			Epoch:        sr.Epoch,
			TableVersion: tbl.Version,
		},
		Key: bigKey,
	})
	if err != nil {
		t.Fatalf("EncodeKVGetReq: %v", err)
	}

	// Warm up control connection once before measuring allocations.
	if _, _, err := clientTr.Call(ctx, addr, MsgKVGet, reqWire); !errors.Is(err, tcp.ErrFrameTooLarge) {
		t.Fatalf("warmup control Call(MsgKVGet) err = %v, want tcp.ErrFrameTooLarge", err)
	}
	obsMu.Lock()
	obsList = nil
	obsMu.Unlock()

	var msBefore, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)
	const probes = 8
	for range probes {
		if _, _, err := clientTr.Call(ctx, addr, MsgKVGet, reqWire); !errors.Is(err, tcp.ErrFrameTooLarge) {
			t.Fatalf("control Call(MsgKVGet) err = %v, want tcp.ErrFrameTooLarge", err)
		}
	}
	runtime.ReadMemStats(&msAfter)

	// Without short-circuiting, 8 x 8 MiB EncodeKVGetResp calls allocate >= 64 MiB.
	// With short-circuiting, total allocations across all 8 probes stay tiny.
	allocDelta := msAfter.TotalAlloc - msBefore.TotalAlloc
	if allocDelta >= 4<<20 {
		t.Fatalf("control-lane MsgKVGet probes allocated %d bytes across %d calls; expected short-circuit before 8 MiB response encode", allocDelta, probes)
	}

	obsMu.Lock()
	if len(obsList) != probes {
		obsMu.Unlock()
		t.Fatalf("observed %d control-lane MsgKVGet calls, want %d", len(obsList), probes)
	}
	for i, o := range obsList {
		if o.maxResp != tcp.MaxSmallFrameBytes {
			obsMu.Unlock()
			t.Fatalf("probe %d: MaxResponseBytes = %d, want %d", i, o.maxResp, tcp.MaxSmallFrameBytes)
		}
		if o.respLen != 0 || !errors.Is(o.err, tcp.ErrFrameTooLarge) {
			obsMu.Unlock()
			t.Fatalf("probe %d: respLen=%d err=%v, want (0, tcp.ErrFrameTooLarge)", i, o.respLen, o.err)
		}
	}
	obsList = nil
	obsMu.Unlock()

	// Full Client.KVGet starts on control lane (short-circuits cleanly) and falls
	// back to bulk lane to return the exact 8 MiB value.
	gotMeta, gotVal, err := client.KVGet(ctx, bigKey)
	if err != nil {
		t.Fatalf("Client.KVGet(8MiB): %v", err)
	}
	if gotMeta.Version != wantMeta.Version || !bytes.Equal(gotVal, bigVal) {
		t.Fatalf("Client.KVGet(8MiB) mismatch: ver=%d want=%d len=%d", gotMeta.Version, wantMeta.Version, len(gotVal))
	}

	obsMu.Lock()
	defer obsMu.Unlock()
	if len(obsList) != 2 {
		t.Fatalf("Client.KVGet(8MiB) observed %d RPCs, want 2 (control short-circuit + bulk)", len(obsList))
	}
	if obsList[0].maxResp != tcp.MaxSmallFrameBytes || obsList[0].respLen != 0 || !errors.Is(obsList[0].err, tcp.ErrFrameTooLarge) {
		t.Fatalf("first attempt = %+v, want control-lane short-circuit ErrFrameTooLarge", obsList[0])
	}
	if obsList[1].maxResp != tcp.MaxBulkFrameBytes || obsList[1].respLen != kvGetRespEncodedLen(eightMiB) || obsList[1].err != nil {
		t.Fatalf("second attempt = %+v, want bulk-lane encoded 8 MiB response", obsList[1])
	}
}

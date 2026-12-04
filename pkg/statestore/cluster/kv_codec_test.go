package cluster

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/statestore/cluster/tcp"
	"github.com/inngest/inngest/pkg/statestore/kvstore"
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

	// Trailing unread byte must fail with ErrInvalidMessage.
	withTrailing := append(append([]byte(nil), wire...), 0xAB)
	if _, err := decode(withTrailing); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("%s: trailing byte: got err=%v, want ErrInvalidMessage", name, err)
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
				},
				want: KVListPeekResp{
					Items: []kvstore.Item{
						{ID: "a", Seq: 1, Value: []byte("one")},
						{ID: "b", Seq: 2, Value: nil},
						{ID: "c", Seq: 3, Value: nil},
					},
				},
			},
			{
				name: "empty_items",
				in:   KVListPeekResp{Items: nil},
				want: KVListPeekResp{Items: nil},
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

	// Encode rejects NSLen > MaxPartLen or NameLen > MaxPartLen without panicking.
	badNS := validKey
	badNS.NSLen = kvstore.MaxPartLen + 1
	if _, err := EncodeKVGetReq(KVGetReq{Header: hdr, Key: badNS}); !errors.Is(err, kvstore.ErrInvalidKey) {
		t.Fatalf("EncodeKVGetReq(bad NSLen): got %v, want ErrInvalidKey", err)
	}
	badName := validKey
	badName.NameLen = kvstore.MaxPartLen + 1
	if _, err := EncodeKVSetReq(KVSetReq{Header: hdr, Key: badName}); !errors.Is(err, kvstore.ErrInvalidKey) {
		t.Fatalf("EncodeKVSetReq(bad NameLen): got %v, want ErrInvalidKey", err)
	}

	// Decode rejects NSLen > MaxPartLen on wire.
	goodWire, err := EncodeKVGetReq(KVGetReq{Header: hdr, Key: validKey})
	if err != nil {
		t.Fatalf("EncodeKVGetReq: %v", err)
	}
	nsLenOff := kvClientHeaderSize + 32 + 1 // after ClientHeader(20) + Tenant(32) + Kind(1)
	corruptNS := append([]byte(nil), goodWire...)
	corruptNS[nsLenOff] = kvstore.MaxPartLen + 1
	if _, err := DecodeKVGetReq(corruptNS); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVGetReq(oversized NSLen): got %v, want ErrInvalidMessage", err)
	}

	// Decode rejects NameLen > MaxPartLen on wire.
	nameLenOff := nsLenOff + 1 + int(validKey.NSLen)
	corruptName := append([]byte(nil), goodWire...)
	corruptName[nameLenOff] = kvstore.MaxPartLen + 1
	if _, err := DecodeKVGetReq(corruptName); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVGetReq(oversized NameLen): got %v, want ErrInvalidMessage", err)
	}

	// DecodeKVListPeekResp rejects implausible item count without OOM.
	var badPeek []byte
	badPeek = binary.LittleEndian.AppendUint16(badPeek, uint16(WireErrNone))
	badPeek = binary.LittleEndian.AppendUint32(badPeek, 1_000_000) // claims 1M items with 0 bytes remaining
	if _, err := DecodeKVListPeekResp(badPeek); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVListPeekResp(implausible count): got %v, want ErrInvalidMessage", err)
	}

	// DecodeKVListRemoveReq rejects implausible IDs slice count without OOM.
	remWire, err := EncodeKVListRemoveReq(KVListRemoveReq{Header: hdr, Key: validKey, IDs: []string{"a"}})
	if err != nil {
		t.Fatalf("EncodeKVListRemoveReq: %v", err)
	}
	idsCountOff := kvClientHeaderSize + kvKeyWireSize(validKey) + 1 // after present bool
	corruptRem := append([]byte(nil), remWire...)
	binary.LittleEndian.PutUint32(corruptRem[idsCountOff:idsCountOff+4], 0x7fffffff)
	if _, err := DecodeKVListRemoveReq(corruptRem); !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("DecodeKVListRemoveReq(implausible count): got %v, want ErrInvalidMessage", err)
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
	const headerOverhead = 2 + 4 // WireErrNone(2) + ItemCount(4)
	itemID := "it"
	perItemOverhead := kvItemMinWireSize + len(itemID)
	halfValLen := (MaxKVListPeekResponseBytes - headerOverhead - 2*perItemOverhead) / 2
	exactResp := KVListPeekResp{
		Items: []kvstore.Item{
			{ID: itemID, Seq: 1, Value: make([]byte, halfValLen)},
			{ID: itemID, Seq: 2, Value: make([]byte, MaxKVListPeekResponseBytes-headerOverhead-2*perItemOverhead-halfValLen)},
		},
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
	if decodedExact.Err.Code != WireErrNone || len(decodedExact.Items) != 2 ||
		len(decodedExact.Items[0].Value) != len(exactResp.Items[0].Value) ||
		len(decodedExact.Items[1].Value) != len(exactResp.Items[1].Value) {
		t.Fatalf("exact boundary decoded mismatch: err=%+v items=%d", decodedExact.Err, len(decodedExact.Items))
	}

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

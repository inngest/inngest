package kvstore

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"
)

func codecKey(t testing.TB, kind Kind, ns, name string) Key {
	t.Helper()
	tenant := testTenant(0xA5)
	tenant[0], tenant[31] = 0, 0xFF
	k, err := NewKey(tenant, kind, ns, name)
	if err != nil {
		t.Fatalf("NewKey(%q, %q): %v", ns, name, err)
	}
	return k
}

// codecMutations returns mutations that cover every op, both kinds, the
// shortest and longest key parts, and the edges of every meta field.
func codecMutations(t testing.TB) []Mutation {
	long := strings.Repeat("Z", MaxPartLen)
	fullMeta := Meta{
		Version:     math.MaxUint64,
		ExpiresAtMS: math.MaxInt64,
		Count:       math.MaxUint32,
		Bytes:       math.MaxUint64,
		LastSeq:     math.MaxUint64,
	}
	return []Mutation{
		{
			Op:    OpPut,
			Key:   codecKey(t, KindValue, "ns", "name"),
			Meta:  Meta{Version: 1, ValueLen: 5},
			Value: []byte("hello"),
		},
		{
			Op:    OpPut,
			Key:   codecKey(t, KindValue, "a", "b"),
			Meta:  Meta{Version: 7, ExpiresAtMS: -1},
			Value: []byte{},
		},
		{
			Op:    OpPut,
			Key:   codecKey(t, KindList, long, long),
			Meta:  withValueLen(fullMeta, 3000),
			Value: bytes.Repeat([]byte{0, 1, 2}, 1000),
		},
		{
			Op:  OpDelete,
			Key: codecKey(t, KindValue, "a-b_C", "0"),
		},
		{
			Op:  OpDelete,
			Key: codecKey(t, KindList, long, "x"),
		},
		{
			Op:   OpSetMeta,
			Key:  codecKey(t, KindValue, "ns", long),
			Meta: fullMeta,
		},
		{
			Op:   OpSetMeta,
			Key:  codecKey(t, KindList, "ns", "name"),
			Meta: Meta{Version: 2, ExpiresAtMS: 1_700_000_000_000, Count: 3, Bytes: 99, LastSeq: 12},
		},
	}
}

func withValueLen(m Meta, n uint32) Meta {
	m.ValueLen = n
	return m
}

func requireMutation(t *testing.T, got, want Mutation) {
	t.Helper()
	if got.Op != want.Op || got.Key != want.Key || got.Meta != want.Meta || !bytes.Equal(got.Value, want.Value) {
		t.Fatalf("decoded op %d key %q meta %+v with %d value bytes, want op %d key %q meta %+v with %d",
			got.Op, got.Key.PartName(), got.Meta, len(got.Value), want.Op, want.Key.PartName(), want.Meta, len(want.Value))
	}
}

func TestMutationRoundTrip(t *testing.T) {
	muts := codecMutations(t)
	var all []byte
	for i, m := range muts {
		p := AppendMutation(nil, m)
		if len(p) > maxMutationHead+len(m.Value) {
			t.Fatalf("mutation %d has a head of %d bytes, more than maxMutationHead", i, len(p)-len(m.Value))
		}
		got, err := DecodeMutations(nil, p)
		if err != nil {
			t.Fatalf("mutation %d: %v", i, err)
		}
		if len(got) != 1 {
			t.Fatalf("mutation %d decoded to %d mutations", i, len(got))
		}
		requireMutation(t, got[0], m)

		// the decoded value is a slice of the payload.
		if len(m.Value) > 0 && &got[0].Value[0] != &p[len(p)-len(m.Value)] {
			t.Fatalf("mutation %d: the decoder copied the value", i)
		}
		if cap(got[0].Value) != len(got[0].Value) {
			t.Fatalf("mutation %d: an append to the value writes into the payload", i)
		}
		all = append(all, p...)
	}

	// one payload with every mutation.
	prefix := []Mutation{{Op: OpDelete}}
	got, err := DecodeMutations(prefix, all)
	if err != nil {
		t.Fatalf("payload of %d mutations: %v", len(muts), err)
	}
	if len(got) != 1+len(muts) || got[0].Op != OpDelete {
		t.Fatalf("decoded %d mutations after a prefix of 1, want %d", len(got)-1, len(muts))
	}
	for i := range muts {
		requireMutation(t, got[1+i], muts[i])
	}
}

// TestMutationFieldsNotOnTheWire checks the fields that a payload does not
// contain.  a replica gets zero for them, whatever the primary had.
func TestMutationFieldsNotOnTheWire(t *testing.T) {
	k := codecKey(t, KindValue, "ns", "name")
	dirty := Meta{Version: 9, ExpiresAtMS: 8, ValueLen: 7, Count: 6, Bytes: 5, LastSeq: 4}

	got, err := DecodeMutations(nil, AppendMutation(nil, Mutation{Op: OpSetMeta, Key: k, Meta: dirty, Value: []byte("x")}))
	if err != nil {
		t.Fatalf("OpSetMeta: %v", err)
	}
	requireMutation(t, got[0], Mutation{Op: OpSetMeta, Key: k, Meta: withValueLen(dirty, 0)})

	got, err = DecodeMutations(nil, AppendMutation(nil, Mutation{Op: OpDelete, Key: k, Meta: dirty, Value: []byte("x")}))
	if err != nil {
		t.Fatalf("OpDelete: %v", err)
	}
	requireMutation(t, got[0], Mutation{Op: OpDelete, Key: k})

	// the value length of an OpPut is the length of the value.
	got, err = DecodeMutations(nil, AppendMutation(nil, Mutation{Op: OpPut, Key: k, Meta: dirty, Value: []byte("xy")}))
	if err != nil {
		t.Fatalf("OpPut: %v", err)
	}
	requireMutation(t, got[0], Mutation{Op: OpPut, Key: k, Meta: withValueLen(dirty, 2), Value: []byte("xy")})
}

func TestMutationCodecAllocs(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector adds allocations")
	}
	muts := codecMutations(t)
	buf := make([]byte, 0, 8192)
	dec := make([]Mutation, 0, len(muts))
	var payload []byte
	for _, m := range muts {
		payload = AppendMutation(payload, m)
	}
	if n := testing.AllocsPerRun(100, func() {
		b := buf[:0]
		for i := range muts {
			b = AppendMutation(b, muts[i])
		}
	}); n != 0 {
		t.Errorf("AppendMutation into a buffer with room allocates %v times", n)
	}
	if n := testing.AllocsPerRun(100, func() {
		if _, err := DecodeMutations(dec[:0], payload); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Errorf("DecodeMutations into a slice with room allocates %v times", n)
	}
}

func TestDecodeMutationsRejects(t *testing.T) {
	muts := codecMutations(t)

	// every proper prefix of a one-mutation payload is cut short.
	for i, m := range muts {
		p := AppendMutation(nil, m)
		for n := 0; n < len(p); n++ {
			got, err := DecodeMutations(nil, p[:n])
			if !errors.Is(err, ErrBadPayload) || len(got) != 0 {
				t.Fatalf("mutation %d cut to %d of %d bytes: %d mutations, err %v", i, n, len(p), len(got), err)
			}
		}
		// a byte after the last mutation is not a mutation.
		if _, err := DecodeMutations(nil, append(bytes.Clone(p), 0)); !errors.Is(err, ErrBadPayload) {
			t.Fatalf("mutation %d with one more byte: err %v", i, err)
		}
	}

	put := AppendMutation(nil, muts[0])
	// offsets in the payload of muts[0], which has namespace "ns" and name
	// "name".
	const (
		offOp       = 0
		offKind     = 1
		offNSLen    = 34
		offNS       = 35
		offNameLen  = 37
		offValueLen = 38 + 4 + metaWireLen
	)
	change := func(off int, b byte) []byte {
		p := bytes.Clone(put)
		p[off] = b
		return p
	}
	cases := map[string][]byte{
		"empty payload":          {},
		"op zero":                change(offOp, 0),
		"op unknown":             change(offOp, 4),
		"kind zero":              change(offKind, 0),
		"kind unknown":           change(offKind, 3),
		"empty namespace":        change(offNSLen, 0),
		"namespace too long":     change(offNSLen, MaxPartLen+1),
		"namespace length 255":   change(offNSLen, 255),
		"namespace with a slash": change(offNS, '/'),
		"namespace with a zero":  change(offNS, 0),
		"empty name":             change(offNameLen, 0),
		"name with a space":      change(offNameLen+1, ' '),
		"value longer than rest": change(offValueLen, 6),
		"value shorter, garbage": change(offValueLen, 4),
		"value length too large": change(offValueLen+3, 0xFF),
	}
	for name, p := range cases {
		prefix := []Mutation{{Op: OpDelete}}
		got, err := DecodeMutations(prefix, p)
		if !errors.Is(err, ErrBadPayload) {
			t.Errorf("%s: err %v, want ErrBadPayload", name, err)
		}
		if len(got) != 1 {
			t.Errorf("%s: %d mutations returned with the error, want the 1 that was there", name, len(got))
		}
	}

	// a valid mutation before a bad one does not make the payload valid.
	bad := append(bytes.Clone(put), change(offOp, 9)...)
	if got, err := DecodeMutations(nil, bad); !errors.Is(err, ErrBadPayload) || len(got) != 0 {
		t.Errorf("good then bad mutation: %d mutations, err %v", len(got), err)
	}
}

// FuzzDecodeMutations checks that no input makes the decoder panic, that
// it reads only the payload, and that every payload it accepts has one byte
// form.
func FuzzDecodeMutations(f *testing.F) {
	var all []byte
	for _, m := range codecMutations(f) {
		p := AppendMutation(nil, m)
		f.Add(p)
		f.Add(p[:len(p)/2])
		all = append(all, p...)
	}
	f.Add(all)
	f.Add([]byte{})
	f.Add([]byte{byte(OpPut), byte(KindValue)})

	f.Fuzz(func(t *testing.T, payload []byte) {
		// the payload sits between guard bytes, so a decoded value that
		// leaves it is seen.
		buf := make([]byte, 0, len(payload)+16)
		buf = append(buf, "GUARDxxx"...)
		buf = append(buf, payload...)
		buf = append(buf, "GUARDyyy"...)
		in := buf[8 : 8+len(payload) : 8+len(payload)]

		muts, err := DecodeMutations(nil, in)
		if err != nil {
			if !errors.Is(err, ErrBadPayload) {
				t.Fatalf("error %v is not ErrBadPayload", err)
			}
			if len(muts) != 0 {
				t.Fatalf("%d mutations returned with an error", len(muts))
			}
			return
		}
		if len(muts) == 0 {
			t.Fatalf("no mutations and no error")
		}
		var again []byte
		for i := range muts {
			m := &muts[i]
			if !validKey(&m.Key, m.Key.Kind) || (m.Key.Kind != KindValue && m.Key.Kind != KindList) {
				t.Fatalf("mutation %d has an invalid key", i)
			}
			if !ValidPart(m.Key.Namespace()) || !ValidPart(m.Key.PartName()) {
				t.Fatalf("mutation %d has an invalid key part", i)
			}
			if m.Op != OpPut && (m.Value != nil || m.Meta.ValueLen != 0) {
				t.Fatalf("mutation %d of op %d has a value", i, m.Op)
			}
			if int(m.Meta.ValueLen) != len(m.Value) || len(m.Value) > MaxValueBytes {
				t.Fatalf("mutation %d has value length %d and %d value bytes", i, m.Meta.ValueLen, len(m.Value))
			}
			again = AppendMutation(again, *m)
		}
		if !bytes.Equal(again, payload) {
			t.Fatalf("the payload decodes, but it encodes to other bytes")
		}
		if string(buf[:8]) != "GUARDxxx" || string(buf[8+len(payload):]) != "GUARDyyy" {
			t.Fatalf("the decoder wrote outside the payload")
		}
	})
}

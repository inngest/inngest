package engine

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func codecKey(t testing.TB, kind kvstore.Kind, ns, name string) kvstore.Key {
	t.Helper()
	tenant := testTenant(0xA5)
	tenant[0], tenant[31] = 0, 0xFF
	k, err := kvstore.NewKey(tenant, kind, ns, name)
	if err != nil {
		t.Fatalf("NewKey(%q, %q): %v", ns, name, err)
	}
	return k
}

func codecDirKey(t testing.TB, kind kvstore.Kind, ns, dir, name string) kvstore.Key {
	t.Helper()
	tenant := testTenant(0xA5)
	tenant[0], tenant[31] = 0, 0xFF
	k, err := kvstore.NewDirKey(tenant, kind, ns, dir, name)
	if err != nil {
		t.Fatalf("NewDirKey(%q, %q, %q): %v", ns, dir, name, err)
	}
	return k
}

// codecMutations returns mutations that cover every op, both kinds, the
// shortest and longest key parts, directories, and the edges of every meta field.
func codecMutations(t testing.TB) []Mutation {
	long := strings.Repeat("Z", kvstore.MaxPartLen)
	longDir := strings.Repeat("d:", kvstore.MaxDirectoryLen/2)
	longName := strings.Repeat("n:", kvstore.MaxNameLen/2)
	fullMeta := kvstore.Meta{
		Version:     math.MaxUint64,
		ExpiresAtMS: math.MaxInt64,
		Count:       math.MaxUint32,
		Bytes:       math.MaxUint64,
		LastSeq:     math.MaxUint64,
	}
	putItem := Mutation{
		Op:      OpPutListItem,
		Key:     codecKey(t, kvstore.KindList, "ns", "list"),
		ItemSeq: 42,
		Value:   []byte("payload"),
	}
	putItem.SetItemID("item-1")
	putItemLong := Mutation{
		Op:      OpPutListItem,
		Key:     codecDirKey(t, kvstore.KindList, long, longDir, longName),
		ItemSeq: math.MaxUint64,
		Value:   bytes.Repeat([]byte{0, 1, 2}, 100),
	}
	putItemLong.SetItemID(long)
	putItemNoID := Mutation{
		Op:      OpPutListItem,
		Key:     codecKey(t, kvstore.KindList, "trace", "t1"),
		ItemSeq: 1,
		Value:   []byte{},
	}
	delItem := Mutation{
		Op:      OpDeleteListItem,
		Key:     codecKey(t, kvstore.KindList, "ns", "list"),
		ItemSeq: 99,
	}
	delItem.SetItemID("item-99")
	delItemNoID := Mutation{
		Op:      OpDeleteListItem,
		Key:     codecKey(t, kvstore.KindList, "trace", "t1"),
		ItemSeq: 1,
	}
	return []Mutation{
		{
			Op:    OpPut,
			Key:   codecKey(t, kvstore.KindValue, "ns", "name"),
			Meta:  kvstore.Meta{Version: 1, ValueLen: 5},
			Value: []byte("hello"),
		},
		{
			Op:    OpPut,
			Key:   codecDirKey(t, kvstore.KindValue, "ns", "dir:alpha", "item:001"),
			Meta:  kvstore.Meta{Version: 3, ValueLen: 6},
			Value: []byte("dirval"),
		},
		{
			Op:    OpPut,
			Key:   codecKey(t, kvstore.KindValue, "a", "b"),
			Meta:  kvstore.Meta{Version: 7, ExpiresAtMS: -1},
			Value: []byte{},
		},
		{
			Op:    OpPut,
			Key:   codecDirKey(t, kvstore.KindList, long, longDir, longName),
			Meta:  withValueLen(fullMeta, 3000),
			Value: bytes.Repeat([]byte{0, 1, 2}, 1000),
		},
		{
			Op:  OpDelete,
			Key: codecDirKey(t, kvstore.KindValue, "a-b_C", "sub:dir", "0"),
		},
		{
			Op:  OpDelete,
			Key: codecKey(t, kvstore.KindList, long, "x"),
		},
		{
			Op:   OpSetMeta,
			Key:  codecDirKey(t, kvstore.KindValue, "ns", longDir, longName),
			Meta: withValueLen(fullMeta, kvstore.MaxValueBytes),
		},
		{
			Op:   OpSetMeta,
			Key:  codecKey(t, kvstore.KindList, "ns", "name"),
			Meta: kvstore.Meta{Version: 2, ExpiresAtMS: 1_700_000_000_000, ValueLen: 42, Count: 3, Bytes: 99, LastSeq: 12},
		},
		putItem,
		putItemLong,
		putItemNoID,
		delItem,
		delItemNoID,
		{
			Op:  OpDeleteListItems,
			Key: codecKey(t, kvstore.KindList, long, "clear"),
		},
	}
}

func withValueLen(m kvstore.Meta, n uint32) kvstore.Meta {
	m.ValueLen = n
	return m
}

func requireMutation(t *testing.T, got, want Mutation) {
	t.Helper()
	if got.Op != want.Op || got.Key != want.Key || got.Meta != want.Meta ||
		got.ItemSeq != want.ItemSeq || got.ItemIDLen != want.ItemIDLen || got.ItemID != want.ItemID ||
		!bytes.Equal(got.Value, want.Value) {
		t.Fatalf("decoded op %d key %q meta %+v seq %d id %q (%d value bytes), want op %d key %q meta %+v seq %d id %q (%d)",
			got.Op, got.Key.PartName(), got.Meta, got.ItemSeq, got.ItemIDBytes(), len(got.Value),
			want.Op, want.Key.PartName(), want.Meta, want.ItemSeq, want.ItemIDBytes(), len(want.Value))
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
	k := codecKey(t, kvstore.KindValue, "ns", "name")
	dirty := kvstore.Meta{Version: 9, ExpiresAtMS: 8, ValueLen: 7, Count: 6, Bytes: 5, LastSeq: 4}

	got, err := DecodeMutations(nil, AppendMutation(nil, Mutation{Op: OpSetMeta, Key: k, Meta: dirty, Value: []byte("x")}))
	if err != nil {
		t.Fatalf("OpSetMeta: %v", err)
	}
	// OpSetMeta carries ValueLen on the wire and drops Value bytes.
	requireMutation(t, got[0], Mutation{Op: OpSetMeta, Key: k, Meta: dirty})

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
	// offsets in the payload of muts[0], which has namespace "ns", empty dir,
	// and name "name".
	const (
		offOp       = 0
		offKind     = 1
		offNSLen    = 34
		offNS       = 35
		offDirLen   = 37
		offNameLen  = 38
		offValueLen = 39 + 4 + metaWireLen - 4
	)
	change := func(off int, b byte) []byte {
		p := bytes.Clone(put)
		p[off] = b
		return p
	}
	putDir := AppendMutation(nil, muts[1]) // ns="ns", dir="dir:alpha" (len 9)
	const (
		offDirPayloadLen = 37
		offDirPayload    = 38
	)
	changeDir := func(off int, b byte) []byte {
		p := bytes.Clone(putDir)
		p[off] = b
		return p
	}
	badSetMeta := AppendMutation(nil, Mutation{
		Op:   OpSetMeta,
		Key:  codecKey(t, kvstore.KindValue, "ns", "name"),
		Meta: kvstore.Meta{Version: 1, ValueLen: kvstore.MaxValueBytes + 1},
	})
	badListKindPut := AppendMutation(nil, Mutation{
		Op:      OpPutListItem,
		Key:     codecKey(t, kvstore.KindValue, "ns", "name"),
		ItemSeq: 1,
	})
	badListKindDel := AppendMutation(nil, Mutation{
		Op:      OpDeleteListItem,
		Key:     codecKey(t, kvstore.KindValue, "ns", "name"),
		ItemSeq: 1,
	})
	badListKindClear := AppendMutation(nil, Mutation{
		Op:  OpDeleteListItems,
		Key: codecKey(t, kvstore.KindValue, "ns", "name"),
	})
	badListSeqZero := AppendMutation(nil, Mutation{
		Op:      OpPutListItem,
		Key:     codecKey(t, kvstore.KindList, "ns", "name"),
		ItemSeq: 0,
	})
	badListDelSeqZero := AppendMutation(nil, Mutation{
		Op:      OpDeleteListItem,
		Key:     codecKey(t, kvstore.KindList, "ns", "name"),
		ItemSeq: 0,
	})
	badListItemID := Mutation{
		Op:      OpPutListItem,
		Key:     codecKey(t, kvstore.KindList, "ns", "name"),
		ItemSeq: 1,
	}
	badListItemID.SetItemID("bad/id")
	cases := map[string][]byte{
		"empty payload":              {},
		"op zero":                    change(offOp, 0),
		"op unknown":                 change(offOp, 7),
		"kind zero":                  change(offKind, 0),
		"kind unknown":               change(offKind, 3),
		"empty namespace":            change(offNSLen, 0),
		"namespace too long":         change(offNSLen, kvstore.MaxPartLen+1),
		"namespace length 255":       change(offNSLen, 255),
		"namespace with a slash":     change(offNS, '/'),
		"namespace with a zero":      change(offNS, 0),
		"dir too long":               change(offDirLen, kvstore.MaxDirectoryLen+1),
		"dir length 255":             change(offDirLen, 255),
		"dir with a slash":           changeDir(offDirPayload, '/'),
		"dir with a space":           changeDir(offDirPayload, ' '),
		"dir with a zero":            changeDir(offDirPayload, 0),
		"dir length too long":        changeDir(offDirPayloadLen, kvstore.MaxDirectoryLen+1),
		"empty name":                 change(offNameLen, 0),
		"name with a space":          change(offNameLen+1, ' '),
		"value longer than rest":     change(offValueLen, 6),
		"value shorter, garbage":     change(offValueLen, 4),
		"value length too large":     change(offValueLen+3, 0xFF),
		"setmeta valueLen too large": badSetMeta,
		"put list item wrong kind":   badListKindPut,
		"del list item wrong kind":   badListKindDel,
		"clear list wrong kind":      badListKindClear,
		"put list item seq zero":     badListSeqZero,
		"del list item seq zero":     badListDelSeqZero,
		"put list item bad id":       AppendMutation(nil, badListItemID),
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
	f.Add([]byte{byte(OpPut), byte(kvstore.KindValue)})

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
			if !validKey(&m.Key, m.Key.Kind) || (m.Key.Kind != kvstore.KindValue && m.Key.Kind != kvstore.KindList) {
				t.Fatalf("mutation %d has an invalid key", i)
			}
			if !kvstore.ValidPart(m.Key.Namespace()) || (m.Key.DirLen > 0 && !kvstore.ValidDir(m.Key.Directory())) || !kvstore.ValidName(m.Key.PartName()) {
				t.Fatalf("mutation %d has an invalid key part", i)
			}
			switch m.Op {
			case OpDelete, OpDeleteListItems:
				if m.Value != nil || m.Meta != (kvstore.Meta{}) || m.ItemSeq != 0 || m.ItemIDLen != 0 {
					t.Fatalf("mutation %d of op %d has unexpected fields", i, m.Op)
				}
			case OpSetMeta:
				if m.Value != nil || m.Meta.ValueLen > kvstore.MaxValueBytes {
					t.Fatalf("mutation %d of OpSetMeta has value or invalid valueLen %d", i, m.Meta.ValueLen)
				}
			case OpPut:
				if int(m.Meta.ValueLen) != len(m.Value) || len(m.Value) > kvstore.MaxValueBytes {
					t.Fatalf("mutation %d has value length %d and %d value bytes", i, m.Meta.ValueLen, len(m.Value))
				}
			case OpPutListItem:
				if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 || len(m.Value) > kvstore.MaxValueBytes {
					t.Fatalf("mutation %d of OpPutListItem invalid", i)
				}
				if m.ItemIDLen > 0 && !kvstore.ValidPart(string(m.ItemIDBytes())) {
					t.Fatalf("mutation %d of OpPutListItem has invalid item ID", i)
				}
			case OpDeleteListItem:
				if m.Key.Kind != kvstore.KindList || m.ItemSeq == 0 || m.Value != nil {
					t.Fatalf("mutation %d of OpDeleteListItem invalid", i)
				}
				if m.ItemIDLen > 0 && !kvstore.ValidPart(string(m.ItemIDBytes())) {
					t.Fatalf("mutation %d of OpDeleteListItem has invalid item ID", i)
				}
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

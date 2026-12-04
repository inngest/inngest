package kvstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"testing"
)

// buildList returns the list value of the items.  it pushes them one at a
// time, as a Table does.
func buildList(t testing.TB, items []Item) []byte {
	t.Helper()
	var blob []byte
	for _, it := range items {
		var v listView
		if blob != nil {
			var err error
			if v, err = parseList(blob); err != nil {
				t.Fatalf("parseList: %v", err)
			}
		}
		blob = appendListPush(nil, &v, it.ID, it.Seq, it.Value)
	}
	return blob
}

func mustParseList(t testing.TB, blob []byte) listView {
	t.Helper()
	v, err := parseList(blob)
	if err != nil {
		t.Fatalf("parseList: %v", err)
	}
	return v
}

func requireListItems(t *testing.T, blob []byte, want []Item) {
	t.Helper()
	v := mustParseList(t, blob)
	got := v.items(0, 0)
	if len(got) != len(want) {
		t.Fatalf("%d items, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].ID != want[i].ID || got[i].Seq != want[i].Seq || !bytes.Equal(got[i].Value, want[i].Value) {
			t.Fatalf("item %d is %+v, want %+v", i, got[i], want[i])
		}
	}
	if size := modelListSize(want); len(blob) != size || v.size() != size {
		t.Fatalf("list value has %d bytes and size() %d, want %d", len(blob), v.size(), size)
	}
	if int64(len(v.vals)) != modelListBytes(want) {
		t.Fatalf("list has %d value bytes, want %d", len(v.vals), modelListBytes(want))
	}
}

func TestListCodec(t *testing.T) {
	items := []Item{
		{ID: "a", Seq: 1, Value: []byte("one")},
		{ID: "0123456789abcdef0123456789abcdef", Seq: 2, Value: []byte{}},
		{ID: "c", Seq: 5, Value: bytes.Repeat([]byte{7}, 700)},
		{ID: "d-_", Seq: 6, Value: []byte{0}},
	}
	blob := buildList(t, items)
	requireListItems(t, blob, items)
	v := mustParseList(t, blob)

	// every prefix that a Table builds is a valid list.
	for n := 1; n <= len(items); n++ {
		requireListItems(t, buildList(t, items[:n]), items[:n])
	}

	// find reads the directory only.
	for _, it := range items {
		e, ok := v.find(it.ID)
		if !ok || e.seq != it.Seq || int(e.n) != len(it.Value) {
			t.Fatalf("find(%s) returned %+v, %v", it.ID, e, ok)
		}
	}
	if _, ok := v.find("zz"); ok {
		t.Fatalf("find returned an id that is not in the list")
	}

	// items applies the limit and the arrival number bound.
	for _, c := range []struct {
		limit  int
		maxSeq uint64
		want   int
	}{
		{0, 0, 4}, {-1, 0, 4}, {2, 0, 2}, {9, 0, 4}, {0, 1, 1}, {0, 4, 2}, {0, 5, 3}, {1, 5, 1}, {0, 99, 4},
	} {
		got := v.items(c.limit, c.maxSeq)
		if len(got) != c.want {
			t.Fatalf("items(%d, %d) returned %d items, want %d", c.limit, c.maxSeq, len(got), c.want)
		}
	}

	// the copies do not use the memory of the list value.
	got := v.items(0, 0)
	clear(blob)
	if got[0].ID != "a" || string(got[0].Value) != "one" || got[2].Value[699] != 7 {
		t.Fatalf("items returned slices of the list value")
	}
	blob = buildList(t, items)
	v = mustParseList(t, blob)

	// replace keeps the position and the arrival number.
	for i, val := range [][]byte{[]byte("longer value"), {}, []byte("x")} {
		want := append([]Item(nil), items...)
		want[i].Value = val
		requireListItems(t, appendListReplace(nil, &v, items[i].ID, val), want)
	}

	// drop removes the items and closes the gaps in the values.
	drop := []string{"c", "unknown", "a", "c"}
	n, dirBytes, valBytes := v.countDrop(drop)
	if n != 2 || dirBytes != listEntryLen(1)*2 || valBytes != 703 {
		t.Fatalf("countDrop returned %d, %d, %d", n, dirBytes, valBytes)
	}
	requireListItems(t, appendListDrop(nil, &v, drop, n, dirBytes), []Item{items[1], items[3]})

	// the builders append after bytes that are in the buffer.
	out := appendListPush([]byte("head"), &v, "e", 9, []byte("five"))
	if string(out[:4]) != "head" {
		t.Fatalf("appendListPush wrote over its buffer")
	}
	requireListItems(t, out[4:], append(append([]Item(nil), items...), Item{ID: "e", Seq: 9, Value: []byte("five")}))
}

func TestParseListRejects(t *testing.T) {
	good := buildList(t, []Item{
		{ID: "a", Seq: 1, Value: []byte("one")},
		{ID: "bb", Seq: 2, Value: []byte("three")},
	})
	mustParseList(t, good)

	for n := 0; n < len(good); n++ {
		if _, err := parseList(good[:n]); !errors.Is(err, errBadList) {
			t.Fatalf("list cut to %d of %d bytes: err %v", n, len(good), err)
		}
	}

	// offsets in good.  the first entry is at 8 and has 18 bytes.
	const (
		offCount  = 0
		offDirLen = 4
		offID1Len = 8
		offID1    = 9
		offSeq1   = 10
		offOff1   = 18
		offLen1   = 22
		offSeq2   = 26 + 3
		offOff2   = offSeq2 + 8
	)
	change := func(off int, b byte) []byte {
		p := bytes.Clone(good)
		p[off] = b
		return p
	}
	zeroCount := bytes.Clone(good)
	binary.LittleEndian.PutUint32(zeroCount[offCount:], 0)
	cases := map[string][]byte{
		"no items":                  zeroCount,
		"count too high":            change(offCount, 3),
		"count too low":             change(offCount, 1),
		"directory too long":        change(offDirLen, 255),
		"directory too short":       change(offDirLen, 30),
		"empty id":                  change(offID1Len, 0),
		"id with a bad byte":        change(offID1, '/'),
		"arrival number zero":       change(offSeq1, 0),
		"arrival numbers equal":     change(offSeq2, 1),
		"first offset not zero":     change(offOff1, 1),
		"gap before second value":   change(offOff2, 4),
		"value length past the end": change(offLen1, 9),
		"byte after the values":     append(bytes.Clone(good), 0),
	}
	for name, p := range cases {
		if _, err := parseList(p); !errors.Is(err, errBadList) {
			t.Errorf("%s: err %v, want errBadList", name, err)
		}
	}
}

// FuzzParseList checks that no input makes the parser panic and that every
// list value it accepts has one byte form.
func FuzzParseList(f *testing.F) {
	var items []Item
	for i := range 5 {
		items = append(items, Item{
			ID:    fmt.Sprintf("id-%d", i),
			Seq:   uint64(2*i + 1),
			Value: bytes.Repeat([]byte{byte(i)}, i*9),
		})
		blob := buildList(f, items)
		f.Add(blob)
		f.Add(blob[:len(blob)-1])
	}
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, blob []byte) {
		v, err := parseList(blob)
		if err != nil {
			return
		}
		got := v.items(0, 0)
		if len(got) != v.count || len(got) == 0 {
			t.Fatalf("%d items from a list with count %d", len(got), v.count)
		}
		if again := buildList(t, got); !bytes.Equal(again, blob) {
			t.Fatalf("the list parses, but its items encode to other bytes")
		}
		for _, it := range got {
			if !ValidPart(it.ID) {
				t.Fatalf("item id %q is not valid", it.ID)
			}
			if e, ok := v.find(it.ID); !ok || e.seq > it.Seq {
				t.Fatalf("find(%q) returned %+v, %v", it.ID, e, ok)
			}
		}
		// an edit of a list that parses does not panic and parses again.
		id := got[len(got)/2].ID
		if _, err := parseList(appendListReplace(nil, &v, id, []byte("fuzz"))); err != nil {
			t.Fatalf("replace made a bad list: %v", err)
		}
		n, dirBytes, _ := v.countDrop([]string{id})
		if n < v.count {
			if _, err := parseList(appendListDrop(nil, &v, []string{id}, n, dirBytes)); err != nil {
				t.Fatalf("drop made a bad list: %v", err)
			}
		}
	})
}

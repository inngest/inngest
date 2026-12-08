package engine

import (
	"bytes"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

var _ Engine = (*MemEngine)(nil)

func memPut(k kvstore.Key, version uint64, val string) Mutation {
	return Mutation{
		Op:  OpPut,
		Key: k,
		Meta: kvstore.Meta{
			Version:  version,
			ValueLen: uint32(len(val)),
		},
		Value: []byte(val),
	}
}

func mustApply(t *testing.T, e Engine, lsn uint64, muts ...Mutation) {
	t.Helper()
	if err := e.Apply(muts, lsn); err != nil {
		t.Fatalf("Apply at LSN %d: %v", lsn, err)
	}
}

func requireRow(t *testing.T, e Engine, k kvstore.Key, version uint64, val string) {
	t.Helper()
	meta, pin, ok, err := e.Get(k)
	if err != nil || !ok {
		t.Fatalf("Get %q: ok=%v err=%v", k.PartName(), ok, err)
	}
	defer pin.Release()
	if meta.Version != version || string(pin.Bytes) != val {
		t.Fatalf("key %q is version %d value %q, want version %d value %q", k.PartName(), meta.Version, pin.Bytes, version, val)
	}
	m2, ok, err := e.GetMeta(k)
	if err != nil || !ok || m2 != meta {
		t.Fatalf("GetMeta %q returned %+v ok=%v err=%v, want %+v", k.PartName(), m2, ok, err, meta)
	}
}

func requireNoRow(t *testing.T, e Engine, k kvstore.Key) {
	t.Helper()
	if _, ok, err := e.GetMeta(k); ok || err != nil {
		t.Fatalf("GetMeta %q: ok=%v err=%v, want no record", k.PartName(), ok, err)
	}
	if _, _, ok, err := e.Get(k); ok || err != nil {
		t.Fatalf("Get %q: ok=%v err=%v, want no record", k.PartName(), ok, err)
	}
}

func TestMemEngineApply(t *testing.T) {
	e := NewMemEngine()
	a, b := valueKey(t, 1, "a"), valueKey(t, 1, "b")
	if e.AppliedLSN() != 0 {
		t.Fatalf("a new engine has applied LSN %d", e.AppliedLSN())
	}
	requireNoRow(t, e, a)

	// the engine copies the value, so the caller can use its buffer again.
	buf := []byte("first")
	mustApply(t, e, 3, Mutation{Op: OpPut, Key: a, Meta: kvstore.Meta{Version: 1, ValueLen: 5}, Value: buf})
	copy(buf, "XXXXX")
	requireRow(t, e, a, 1, "first")
	if e.AppliedLSN() != 3 {
		t.Fatalf("applied LSN %d, want 3", e.AppliedLSN())
	}

	// a value that a reader has stays valid after a later Apply.
	_, pin, _, _ := e.Get(a)
	mustApply(t, e, 4, memPut(a, 2, "second"), memPut(b, 1, "bee"))
	if string(pin.Bytes) != "first" {
		t.Fatalf("an Apply changed bytes that a reader has, now %q", pin.Bytes)
	}
	pin.Release()
	requireRow(t, e, a, 2, "second")

	// OpSetMeta writes the meta as given and keeps the value.
	mustApply(t, e, 5, Mutation{Op: OpSetMeta, Key: a, Meta: kvstore.Meta{Version: 2, ExpiresAtMS: 99}})
	meta, pin, ok, err := e.Get(a)
	if err != nil || !ok || meta != (kvstore.Meta{Version: 2, ExpiresAtMS: 99}) || string(pin.Bytes) != "second" {
		t.Fatalf("after OpSetMeta: meta %+v value %q ok=%v err=%v", meta, pin.Bytes, ok, err)
	}

	mustApply(t, e, 9, Mutation{Op: OpDelete, Key: a}, Mutation{Op: OpDelete, Key: valueKey(t, 1, "none")})
	requireNoRow(t, e, a)
	requireRow(t, e, b, 1, "bee")

	// one batch can write a key more than once.
	mustApply(t, e, 10, memPut(a, 1, "x"), Mutation{Op: OpDelete, Key: a}, memPut(a, 1, "y"),
		Mutation{Op: OpSetMeta, Key: a, Meta: kvstore.Meta{Version: 1, ExpiresAtMS: 5, ValueLen: 1}})
	meta, _, _ = e.GetMeta(a)
	if meta != (kvstore.Meta{Version: 1, ExpiresAtMS: 5, ValueLen: 1}) {
		t.Fatalf("meta %+v", meta)
	}
	requireRow(t, e, a, 1, "y")
}

// TestMemEngineApplyIsAtomic checks that a batch with a bad mutation
// changes nothing, not the records before the bad one and not the LSN.
func TestMemEngineApplyIsAtomic(t *testing.T) {
	e := NewMemEngine()
	a, b, c := valueKey(t, 1, "a"), valueKey(t, 1, "b"), valueKey(t, 1, "c")
	mustApply(t, e, 5, memPut(a, 1, "one"), memPut(b, 1, "bee"))
	before := dumpEngine(t, e)

	bad := [][]Mutation{
		{memPut(a, 2, "two"), {Op: OpDelete, Key: b}, memPut(c, 1, "new"), {Op: OpSetMeta, Key: valueKey(t, 1, "none")}},
		{memPut(c, 1, "new"), {Op: OpDelete, Key: a}, {Op: OpSetMeta, Key: a, Meta: kvstore.Meta{Version: 1}}},
		{memPut(a, 2, "two"), {Op: 9, Key: b}},
	}
	for i, muts := range bad {
		if err := e.Apply(muts, 6); err == nil {
			t.Fatalf("bad batch %d was applied", i)
		}
		if e.AppliedLSN() != 5 {
			t.Fatalf("bad batch %d moved the applied LSN to %d", i, e.AppliedLSN())
		}
		requireSameRows(t, "after a bad batch", before, dumpEngine(t, e))
	}

	// an LSN that is not above the applied LSN is refused.
	for _, lsn := range []uint64{0, 4, 5} {
		if err := e.Apply([]Mutation{memPut(a, 2, "two")}, lsn); err == nil {
			t.Fatalf("Apply at LSN %d after LSN 5 returned no error", lsn)
		}
	}
	requireSameRows(t, "after refused LSNs", before, dumpEngine(t, e))

	// a failed Apply leaves nothing for Crash to restore wrongly.
	if lsn, err := e.Flush(); err != nil || lsn != 5 {
		t.Fatalf("Flush returned %d, %v", lsn, err)
	}
	_ = e.Apply(bad[0], 6)
	e.Crash()
	requireSameRows(t, "after a bad batch and a crash", before, dumpEngine(t, e))
}

func TestMemEngineCrashLosesUnflushed(t *testing.T) {
	e := NewMemEngine()
	a, b, c, d := valueKey(t, 1, "a"), valueKey(t, 1, "b"), valueKey(t, 1, "c"), valueKey(t, 1, "d")

	// a crash before the first flush leaves an empty engine.
	mustApply(t, e, 1, memPut(a, 1, "lost"))
	e.Crash()
	if e.AppliedLSN() != 0 || len(dumpEngine(t, e)) != 0 {
		t.Fatalf("a crash with no flush left applied LSN %d and %d keys", e.AppliedLSN(), len(dumpEngine(t, e)))
	}

	mustApply(t, e, 1, memPut(a, 1, "a1"))
	mustApply(t, e, 2, memPut(b, 1, "b1"), memPut(c, 1, "c1"))
	mustApply(t, e, 3, memPut(a, 2, "a2"))
	if lsn, err := e.Flush(); err != nil || lsn != 3 {
		t.Fatalf("Flush returned %d, %v", lsn, err)
	}
	flushed := dumpEngine(t, e)

	// an overwrite, a delete, a meta write and a new key, all not flushed.
	mustApply(t, e, 4, memPut(a, 3, "a3"), Mutation{Op: OpDelete, Key: b})
	mustApply(t, e, 5, Mutation{Op: OpSetMeta, Key: c, Meta: kvstore.Meta{Version: 1, ExpiresAtMS: 7}}, memPut(d, 1, "d1"))
	requireRow(t, e, a, 3, "a3")
	requireNoRow(t, e, b)
	requireRow(t, e, d, 1, "d1")

	e.Crash()
	if e.AppliedLSN() != 3 {
		t.Fatalf("applied LSN %d after the crash, want the flushed LSN 3", e.AppliedLSN())
	}
	requireSameRows(t, "after the crash", flushed, dumpEngine(t, e))

	// the lost records can be applied again from the WAL.
	mustApply(t, e, 4, memPut(a, 3, "a3"), Mutation{Op: OpDelete, Key: b})
	if lsn, err := e.Flush(); err != nil || lsn != 4 {
		t.Fatalf("Flush returned %d, %v", lsn, err)
	}
	mustApply(t, e, 5, memPut(d, 1, "d1"))
	e.Crash()
	e.Crash()
	if e.AppliedLSN() != 4 {
		t.Fatalf("applied LSN %d, want 4", e.AppliedLSN())
	}
	requireRow(t, e, a, 3, "a3")
	requireNoRow(t, e, b)
	requireNoRow(t, e, d)

	// a flush with nothing new keeps the LSN.
	if lsn, err := e.Flush(); err != nil || lsn != 4 {
		t.Fatalf("Flush returned %d, %v", lsn, err)
	}
}

func TestMemEngineScanMeta(t *testing.T) {
	e := NewMemEngine()
	var muts []Mutation
	want := make(map[kvstore.Key]uint64)
	for tenant := byte(1); tenant <= 3; tenant++ {
		for i, name := range []string{"a", "b", "ab", "B"} {
			k := valueKey(t, tenant, name)
			if i%2 == 0 {
				k = listKey(t, tenant, name)
			}
			version := uint64(tenant)*10 + uint64(i)
			muts = append(muts, memPut(k, version, name))
			want[k] = version
		}
	}
	mustApply(t, e, 1, muts...)

	if _, err := e.ScanMeta(nil, 0, func(kvstore.Key, kvstore.Meta) bool { return true }); err == nil {
		t.Fatalf("a scan with limit 0 returned no error")
	}

	// each page size reads every record once, in the same order.
	var order []kvstore.Key
	for _, limit := range []int{1, 2, 5, 12, 13, 100} {
		var got []kvstore.Key
		var cursor []byte
		calls := 0
		for {
			n := 0
			next, err := e.ScanMeta(cursor, limit, func(k kvstore.Key, m kvstore.Meta) bool {
				if m.Version != want[k] {
					t.Fatalf("scan gave version %d for a key with version %d", m.Version, want[k])
				}
				got = append(got, k)
				n++
				return true
			})
			if err != nil {
				t.Fatalf("ScanMeta: %v", err)
			}
			if n > limit {
				t.Fatalf("a scan with limit %d read %d records", limit, n)
			}
			calls++
			if next == nil {
				break
			}
			cursor = next
		}
		if len(got) != len(want) {
			t.Fatalf("limit %d: %d records in %d calls, want %d", limit, len(got), calls, len(want))
		}
		if order == nil {
			order = got
		}
		for i := range got {
			if got[i] != order[i] {
				t.Fatalf("limit %d: record %d is not the one that limit 1 gave", limit, i)
			}
		}
	}

	// a scan that fn stops continues after the last record that fn saw.
	n := 0
	cursor, err := e.ScanMeta(nil, 100, func(kvstore.Key, kvstore.Meta) bool {
		n++
		return n < 4
	})
	if err != nil || cursor == nil || n != 4 {
		t.Fatalf("stopped scan: %d records, cursor %v, err %v", n, cursor, err)
	}
	var rest []kvstore.Key
	if _, err := e.ScanMeta(cursor, 100, func(k kvstore.Key, _ kvstore.Meta) bool {
		rest = append(rest, k)
		return true
	}); err != nil {
		t.Fatalf("ScanMeta: %v", err)
	}
	if len(rest) != len(order)-4 || rest[0] != order[4] {
		t.Fatalf("the scan after a stop read %d records", len(rest))
	}

	// fn can call the engine.
	if _, err := e.ScanMeta(nil, 100, func(k kvstore.Key, _ kvstore.Meta) bool {
		_, pin, ok, err := e.Get(k)
		pin.Release()
		return ok && err == nil
	}); err != nil {
		t.Fatalf("ScanMeta: %v", err)
	}
}

func TestMemEngineClose(t *testing.T) {
	e := NewMemEngine()
	a := valueKey(t, 1, "a")
	mustApply(t, e, 1, memPut(a, 1, "x"))
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := e.Apply([]Mutation{memPut(a, 2, "y")}, 2); err == nil {
		t.Fatalf("Apply after Close returned no error")
	}
	if _, _, err := e.GetMeta(a); err == nil {
		t.Fatalf("GetMeta after Close returned no error")
	}
	if _, _, _, err := e.Get(a); err == nil {
		t.Fatalf("Get after Close returned no error")
	}
	if _, err := e.Flush(); err == nil {
		t.Fatalf("Flush after Close returned no error")
	}
	if _, err := e.ScanMeta(nil, 1, func(kvstore.Key, kvstore.Meta) bool { return true }); err == nil {
		t.Fatalf("ScanMeta after Close returned no error")
	}
	lk := listKey(t, 1, "l")
	if _, _, _, err := e.GetListItemSeq(lk, "a"); err == nil {
		t.Fatalf("GetListItemSeq after Close returned no error")
	}
	if err := e.ScanListItems(lk, 0, kvstore.NoMaxSeq, func(uint64, string, []byte) bool { return true }); err == nil {
		t.Fatalf("ScanListItems after Close returned no error")
	}
	if _, _, err := e.ScanListWithMeta(lk, 0, kvstore.NoMaxSeq, nil, func(uint64, string, []byte) bool { return true }); err == nil {
		t.Fatalf("ScanListWithMeta after Close returned no error")
	}
}

func TestMemEngineListItemsAndCrash(t *testing.T) {
	e := NewMemEngine()
	lk := listKey(t, 1, "inbox")

	putItem := func(seq uint64, id, val string) Mutation {
		m := Mutation{Op: OpPutListItem, Key: lk, ItemSeq: seq, Value: []byte(val)}
		m.SetItemID(id)
		return m
	}
	delItem := func(seq uint64, id string) Mutation {
		m := Mutation{Op: OpDeleteListItem, Key: lk, ItemSeq: seq}
		m.SetItemID(id)
		return m
	}

	mustApply(t, e, 1,
		putItem(10, "b", "val-b"),
		putItem(5, "a", "val-a"),
		putItem(15, "", "trace-only"),
		Mutation{Op: OpSetMeta, Key: lk, Meta: kvstore.Meta{Version: 1, Count: 3, Bytes: 20, LastSeq: 15}},
	)
	if _, err := e.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// ScanListItems returns ascending seq order and respects minSeq, maxSeq and early stop.
	var seqs []uint64
	if err := e.ScanListItems(lk, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
		seqs = append(seqs, seq)
		return true
	}); err != nil {
		t.Fatalf("ScanListItems: %v", err)
	}
	if len(seqs) != 3 || seqs[0] != 5 || seqs[1] != 10 || seqs[2] != 15 {
		t.Fatalf("ScanListItems order = %v, want [5 10 15]", seqs)
	}

	seqs = seqs[:0]
	if err := e.ScanListItems(lk, 0, 10, func(seq uint64, id string, val []byte) bool {
		seqs = append(seqs, seq)
		return true
	}); err != nil {
		t.Fatalf("ScanListItems(0, 10): %v", err)
	}
	if len(seqs) != 2 || seqs[0] != 5 || seqs[1] != 10 {
		t.Fatalf("ScanListItems(0, 10) = %v, want [5 10]", seqs)
	}

	seqs = seqs[:0]
	if err := e.ScanListItems(lk, 6, 15, func(seq uint64, id string, val []byte) bool {
		seqs = append(seqs, seq)
		return true
	}); err != nil {
		t.Fatalf("ScanListItems(6, 15): %v", err)
	}
	if len(seqs) != 2 || seqs[0] != 10 || seqs[1] != 15 {
		t.Fatalf("ScanListItems(6, 15) = %v, want [10 15]", seqs)
	}

	// maxSeq == 0 or minSeq > maxSeq returns nothing.
	for _, bounds := range [][2]uint64{{0, 0}, {11, 10}} {
		called := false
		if err := e.ScanListItems(lk, bounds[0], bounds[1], func(uint64, string, []byte) bool {
			called = true
			return true
		}); err != nil {
			t.Fatalf("ScanListItems(%d, %d): %v", bounds[0], bounds[1], err)
		}
		if called {
			t.Fatalf("ScanListItems(%d, %d) visited an item", bounds[0], bounds[1])
		}
	}

	// ScanListWithMeta reads meta and items together and honors checkMeta.
	seqs = seqs[:0]
	gotMeta, found, err := e.ScanListWithMeta(lk, 6, 15, func(m kvstore.Meta) bool {
		return m.Version == 1
	}, func(seq uint64, id string, val []byte) bool {
		seqs = append(seqs, seq)
		return true
	})
	if err != nil || !found || gotMeta.Version != 1 {
		t.Fatalf("ScanListWithMeta = (%+v, %v, %v)", gotMeta, found, err)
	}
	if len(seqs) != 2 || seqs[0] != 10 || seqs[1] != 15 {
		t.Fatalf("ScanListWithMeta(6, 15) = %v, want [10 15]", seqs)
	}
	gotMeta, found, err = e.ScanListWithMeta(lk, 6, 15, func(m kvstore.Meta) bool {
		return false
	}, func(uint64, string, []byte) bool {
		t.Fatalf("ScanListWithMeta visited item when checkMeta returned false")
		return true
	})
	if err != nil || !found || gotMeta.Version != 1 {
		t.Fatalf("ScanListWithMeta(checkMeta=false) = (%+v, %v, %v)", gotMeta, found, err)
	}

	// ID index lookup returns seq and value length.
	if seq, valLen, ok, err := e.GetListItemSeq(lk, "b"); err != nil || !ok || seq != 10 || valLen != 5 {
		t.Fatalf("GetListItemSeq(b) = (%d, %d, %v, %v)", seq, valLen, ok, err)
	}
	if _, _, ok, err := e.GetListItemSeq(lk, "missing"); err != nil || ok {
		t.Fatalf("GetListItemSeq(missing) = (%v, %v)", ok, err)
	}

	// Unflushed delete + clear rolled back by Crash.
	flushed := dumpEngine(t, e)
	mustApply(t, e, 2, delItem(5, "a"), Mutation{Op: OpDeleteListItems, Key: lk}, Mutation{Op: OpDelete, Key: lk})
	if _, _, ok, _ := e.GetListItemSeq(lk, "b"); ok {
		t.Fatalf("expected item b gone after OpDeleteListItems")
	}
	e.Crash()
	requireSameRows(t, "after crash on list", flushed, dumpEngine(t, e))

	// Atomic rollback on bad mutation mid-batch after list changes.
	badBatch := []Mutation{
		putItem(20, "c", "val-c"),
		{Op: OpDeleteListItems, Key: lk},
		{Op: OpSetMeta, Key: valueKey(t, 1, "no-such-val")},
	}
	if err := e.Apply(badBatch, 3); err == nil {
		t.Fatalf("expected error on bad batch")
	}
	requireSameRows(t, "after failed batch on list", flushed, dumpEngine(t, e))
}

func TestMemEngineEmptyValue(t *testing.T) {
	e := NewMemEngine()
	a := valueKey(t, 1, "a")
	mustApply(t, e, 1, Mutation{Op: OpPut, Key: a, Meta: kvstore.Meta{Version: 1}, Value: []byte{}})
	mustApply(t, e, 2, Mutation{Op: OpPut, Key: valueKey(t, 1, "b"), Meta: kvstore.Meta{Version: 1}})
	for _, name := range []string{"a", "b"} {
		_, pin, ok, err := e.Get(valueKey(t, 1, name))
		if err != nil || !ok || !bytes.Equal(pin.Bytes, nil) {
			t.Fatalf("empty value %s: %q ok=%v err=%v", name, pin.Bytes, ok, err)
		}
	}
}

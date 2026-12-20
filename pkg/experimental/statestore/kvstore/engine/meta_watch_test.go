package engine

import "testing"

func TestMetaWatchOverlappingReads(t *testing.T) {
	k := listKey(t, 1, "list")
	var st stripe
	st.mu.Lock()
	defer st.mu.Unlock()
	write := func(op Op, id string, seq uint64) {
		r := rec{key: k, keyHash: k.KeyHash(), op: op, itemSeq: seq}
		r.itemIDLen = uint8(copy(r.itemID[:], id))
		st.recordWrite(&r)
	}
	first := newListRead(&k, []string{"a", "b", "c", "d", "e"})
	defer first.release()
	w := st.watchLocked(first)
	write(OpPutListItem, "a", 1)
	second := newListRead(&k, []string{"a", "b", "b", "d"})
	defer second.release()
	if st.watchLocked(second) != w {
		t.Fatal("separate watches for one key")
	}
	start := w.version
	write(OpPutListItem, "b", 2)
	write(OpPutListItem, "absent", 3)
	write(OpSetMeta, "", 0)
	if len(w.shared) != 5 {
		t.Fatalf("watch retained %d IDs", len(w.shared))
	}
	third := newListRead(&k, []string{"a", "b", "c"})
	defer third.release()
	st.watchLocked(third)
	later := w.version
	st.unwatchLocked(w, second, start)
	if second.find("a").change.known || second.find("b").change.seq != 2 || second.op != OpSetMeta {
		t.Fatalf("second reader saw changes from before registration or lost a write")
	}
	st.unwatchLocked(w, first, 0)
	if first.find("a").change.seq != 1 || first.find("b").change.seq != 2 || len(w.shared) != 3 {
		t.Fatal("promotion lost prior changes or retained unused IDs")
	}
	write(OpDeleteListItems, "", 0)
	write(OpPutListItem, "c", 4)
	write(OpSetMeta, "", 0)
	fourth := newListRead(&k, []string{"b", "c"})
	defer fourth.release()
	st.watchLocked(fourth)
	end := w.version
	st.unwatchLocked(w, third, later)
	if b := third.find("b").change; !b.known || b.found || third.find("c").change.seq != 4 {
		t.Fatal("clear crossed recreation")
	}
	st.unwatchLocked(w, fourth, end)
	if fourth.op != 0 || fourth.find("b").change.known || fourth.find("c").change.known || len(st.readers) != 0 {
		t.Fatal("last reader inherited a clear or retained the watch")
	}
}

func TestMetaWatchHashCollision(t *testing.T) {
	k := listKey(t, 1, "list")
	other := listKey(t, 2, "list")
	h := k.KeyHash()
	first := newListRead(&k, []string{"id"})
	defer first.release()
	var st stripe
	st.mu.Lock()
	defer st.mu.Unlock()
	w := st.watchLocked(first)
	collision := &metaWatch{key: other, next: w, users: 1}
	st.readers[h] = collision
	st.recordWrite(&rec{key: k, keyHash: h, op: OpDelete})
	st.unwatchLocked(w, first, 0)
	if first.op != OpDelete || collision.version != 0 || st.readers[h] != collision || collision.next != nil {
		t.Fatal("hash collision crossed key boundaries")
	}
}

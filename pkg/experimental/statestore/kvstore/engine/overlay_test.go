package engine

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func assertKeyChainInvariants(t *testing.T, tbl *Table, k kvstore.Key, wantLen int) {
	t.Helper()
	st := tbl.stripeOf(&k)
	st.mu.Lock()
	defer st.mu.Unlock()

	head := st.getLocked(&k)
	if wantLen == 0 {
		if head != nil {
			t.Fatalf("st.recs[%v] = %p, want nil", k, head)
		}
		return
	}
	if head == nil {
		t.Fatalf("st.recs[%v] = nil, want chain of len %d", k, wantLen)
	}
	if head.newer != nil {
		t.Fatalf("head.newer = %p, want nil", head.newer)
	}
	count := 0
	var prev *rec
	for p := head; p != nil; p = p.older {
		if p.newer != prev {
			t.Fatalf("chain broken at index %d: p.newer=%p, want %p", count, p.newer, prev)
		}
		if prev != nil && p.lsn > prev.lsn {
			t.Fatalf("chain LSN order violated at index %d: older lsn %d > newer lsn %d", count, p.lsn, prev.lsn)
		}
		prev = p
		count++
		if count > wantLen+1 {
			t.Fatalf("cycle or excess length in chain: reached %d > %d", count, wantLen)
		}
	}
	if count != wantLen {
		t.Fatalf("chain len = %d, want %d", count, wantLen)
	}
}

func TestApplyMetadataOnlyDeletesRespectBatchBytesAndCap(t *testing.T) {
	t.Run("65536_deletes_respect_maxApplyBatchMutations_and_scratch_cap", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := &spyEngine{MemEngine: NewMemEngine()}
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{
			Engine:          eng,
			Log:             log,
			Clock:           clk,
			OverlayBytes:    128 << 20,
			ApplyBatchBytes: DefaultApplyBatchBytes,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		const totalDeletes = 65536
		var buf []byte
		for i := range totalDeletes {
			k := valueKey(t, 1, fmt.Sprintf("del-%06d", i))
			buf = AppendMutation(buf[:0], Mutation{Op: OpDelete, Key: k})
			if err := tbl.AddReplicated(uint64(i+1), buf); err != nil {
				t.Fatalf("AddReplicated(%d): %v", i+1, err)
			}
		}

		mustCommit(t, tbl, totalDeletes)

		if eng.AppliedLSN() != totalDeletes {
			t.Fatalf("AppliedLSN = %d, want %d", eng.AppliedLSN(), totalDeletes)
		}
		if tbl.OverlayBytes() != 0 {
			t.Fatalf("OverlayBytes = %d, want 0", tbl.OverlayBytes())
		}
		wantBatches := totalDeletes / maxApplyBatchMutations
		if len(eng.applies) != wantBatches {
			t.Fatalf("Apply call count = %d, want %d", len(eng.applies), wantBatches)
		}
		for i, a := range eng.applies {
			if a.muts > maxApplyBatchMutations {
				t.Fatalf("batch %d had %d mutations > maxApplyBatchMutations (%d)", i, a.muts, maxApplyBatchMutations)
			}
			if a.muts*applyMutationOverhead > DefaultApplyBatchBytes {
				t.Fatalf("batch %d overhead %d > DefaultApplyBatchBytes (%d)", i, a.muts*applyMutationOverhead, DefaultApplyBatchBytes)
			}
		}
		if cap(tbl.batch) > 2*maxApplyBatchMutations {
			t.Fatalf("cap(tbl.batch) = %d exceeds 2*maxApplyBatchMutations (%d)", cap(tbl.batch), 2*maxApplyBatchMutations)
		}
	})

	t.Run("small_batchBytes_splits_metadata_only_deletes", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := &spyEngine{MemEngine: NewMemEngine()}
		log := newFakeLog()
		const batchBytes = 4 * applyMutationOverhead
		tbl, err := NewTable(TableOptions{
			Engine:          eng,
			Log:             log,
			Clock:           clk,
			ApplyBatchBytes: batchBytes,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		const total = 20
		var buf []byte
		for i := range total {
			k := valueKey(t, 1, fmt.Sprintf("small-del-%02d", i))
			buf = AppendMutation(buf[:0], Mutation{Op: OpDelete, Key: k})
			if err := tbl.AddReplicated(uint64(i+1), buf); err != nil {
				t.Fatalf("AddReplicated(%d): %v", i+1, err)
			}
		}
		mustCommit(t, tbl, total)

		if len(eng.applies) != 5 {
			t.Fatalf("Apply call count = %d, want 5 (4 deletes per batch)", len(eng.applies))
		}
		for i, a := range eng.applies {
			if a.muts != 4 {
				t.Fatalf("batch %d had %d mutations, want 4", i, a.muts)
			}
		}
	})

	t.Run("oversized_single_LSN_is_atomic_and_releases_scratch", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := &spyEngine{MemEngine: NewMemEngine()}
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{
			Engine:          eng,
			Log:             log,
			Clock:           clk,
			OverlayBytes:    128 << 20,
			ApplyBatchBytes: DefaultApplyBatchBytes,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		const singleLSNCount = 2*maxApplyBatchMutations + 16
		var buf []byte
		for i := range singleLSNCount {
			k := valueKey(t, 1, fmt.Sprintf("single-lsn-%05d", i))
			buf = AppendMutation(buf, Mutation{Op: OpDelete, Key: k})
		}
		if err := tbl.AddReplicated(1, buf); err != nil {
			t.Fatalf("AddReplicated: %v", err)
		}
		mustCommit(t, tbl, 1)

		if len(eng.applies) != 1 || eng.applies[0].muts != singleLSNCount {
			t.Fatalf("applies = %+v, want single atomic apply of %d mutations", eng.applies, singleLSNCount)
		}
		if cap(tbl.batch) != 0 {
			t.Fatalf("expected oversized tbl.batch scratch to be released, got cap=%d", cap(tbl.batch))
		}
	})
}

func TestHotKeyUnlinkIsO1DoublyLinked(t *testing.T) {
	t.Run("10000_hot_key_mutations_drain_linearly_and_preserve_invariants", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := NewMemEngine()
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{
			Engine:          eng,
			Log:             log,
			Clock:           clk,
			OverlayBytes:    128 << 20,
			ApplyBatchBytes: 256 * applyMutationOverhead,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		const total = 10_000
		k := valueKey(t, 1, "hot-key")
		val := []byte("v")
		for i := range total {
			mustSet(t, tbl, kvstore.SetReq{Key: k, Value: val})
			if i == 0 || i == 99 || i == total-1 {
				assertKeyChainInvariants(t, tbl, k, i+1)
			}
		}

		// Drain incrementally in chunks from the oldest end and verify invariants.
		start := time.Now()
		for _, target := range []uint64{1000, 3500, 7000, total} {
			mustCommit(t, tbl, target)
			assertKeyChainInvariants(t, tbl, k, int(total-target))
		}
		elapsed := time.Since(start)
		if tbl.OverlayBytes() != 0 {
			t.Fatalf("OverlayBytes = %d, want 0", tbl.OverlayBytes())
		}
		meta, got, err := tbl.Get(bg, k, nil)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if meta.Version != total || string(got) != "v" {
			t.Fatalf("Get = (ver=%d, val=%q), want (ver=%d, val=%q)", meta.Version, got, total, "v")
		}
		// Quadratic unlink of 10k nodes takes seconds under -race; O(1) takes milliseconds.
		if elapsed > 10*time.Second {
			t.Fatalf("draining %d hot-key mutations took %v (expected linear time)", total, elapsed)
		}
	})

	t.Run("truncate_and_stageBatch_and_replicated_maintain_doubly_linked_invariants", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := NewMemEngine()
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{
			Engine:          eng,
			Log:             log,
			Clock:           clk,
			OverlayBytes:    16 << 20,
			ApplyBatchBytes: DefaultApplyBatchBytes,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		// Multi-mutation list batches via stageBatchLocked (2 recs per Push: OpPutListItem + OpSetMeta).
		lk := listKey(t, 1, "hot-list")
		for i := range 5 {
			mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: fmt.Sprintf("i%d", i), Value: []byte("x")}})
		}
		assertKeyChainInvariants(t, tbl, lk, 10)

		// Commit first 2 LSNs (4 records from oldest end).
		mustCommit(t, tbl, 2)
		assertKeyChainInvariants(t, tbl, lk, 6)

		// Truncate back to LSN 3 (drops LSNs 4 and 5 = 4 newest records, keeping LSN 3 = 2 records).
		tbl.Truncate(3)
		assertKeyChainInvariants(t, tbl, lk, 2)

		// Truncate to LSN 2 (drops remaining overlay records for lk).
		tbl.Truncate(2)
		assertKeyChainInvariants(t, tbl, lk, 0)

		// Verify replicated mutations also maintain doubly-linked pointers across Apply and Truncate.
		vk := valueKey(t, 1, "rep-hot")
		var wire []byte
		for lsn := uint64(3); lsn <= 8; lsn++ {
			wire = AppendMutation(wire[:0], Mutation{
				Op:    OpPut,
				Key:   vk,
				Meta:  kvstore.Meta{Version: lsn, ValueLen: 1},
				Value: []byte("r"),
			})
			if err := tbl.AddReplicated(lsn, wire); err != nil {
				t.Fatalf("AddReplicated(%d): %v", lsn, err)
			}
		}
		assertKeyChainInvariants(t, tbl, vk, 6)

		// Apply prefix [3..4], then Truncate suffix [7..8], leaving [5..6].
		mustCommit(t, tbl, 4)
		assertKeyChainInvariants(t, tbl, vk, 4)
		tbl.Truncate(6)
		assertKeyChainInvariants(t, tbl, vk, 2)
		mustCommit(t, tbl, 6)
		assertKeyChainInvariants(t, tbl, vk, 0)
		if tbl.OverlayBytes() != 0 {
			t.Fatalf("OverlayBytes = %d, want 0", tbl.OverlayBytes())
		}
	})
}

func TestOverlay128ByteNameAndHashCollisionChain(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	// Verify 128-byte names round-trip through overlay, WAL codec, and commit.
	ns := strings.Repeat("n", kvstore.MaxNamespaceLen)
	name128 := strings.Repeat("k", kvstore.MaxNameLen)
	k128, err := kvstore.NewKey([32]byte{7}, kvstore.KindValue, ns, name128)
	if err != nil {
		t.Fatalf("NewKey(128): %v", err)
	}
	if _, err := kvstore.NewKey([32]byte{7}, kvstore.KindValue, ns, name128+"x"); err != kvstore.ErrInvalidKey {
		t.Fatalf("NewKey(129): got %v, want ErrInvalidKey", err)
	}
	if _, err := kvstore.NewKey([32]byte{7}, kvstore.KindValue, ns+"x", "ok"); err != kvstore.ErrInvalidKey {
		t.Fatalf("NewKey(33-byte ns): got %v, want ErrInvalidKey", err)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: k128, Value: []byte("v128"), TTL: time.Hour})
	assertKeyChainInvariants(t, tbl, k128, 1)
	mustCommit(t, tbl, 1)
	assertKeyChainInvariants(t, tbl, k128, 0)
	_, gotVal, err := tbl.Get(bg, k128, nil)
	if err != nil || string(gotVal) != "v128" {
		t.Fatalf("Get(128-byte key) = %q, %v; want v128, nil", gotVal, err)
	}

	// Verify intrusive hash-collision chaining in stripe.recs handles distinct
	// keys forced into the same 64-bit bucket across link, replace, and unlink.
	st := &stripe{recs: make(map[uint64]*rec)}
	kA := valueKey(t, 1, "collide-a")
	kB := valueKey(t, 1, "collide-b")
	const forcedHash uint64 = 0xdeadbeef

	linkForced := func(r *rec) {
		r.keyHash = forcedHash
		head := st.recs[forcedHash]
		for cur := head; cur != nil; cur = cur.hashNext {
			if cur.key == r.key {
				r.older = cur
				r.newer = nil
				cur.newer = r
				r.hashPrev = cur.hashPrev
				r.hashNext = cur.hashNext
				if cur.hashPrev != nil {
					cur.hashPrev.hashNext = r
				} else {
					st.recs[forcedHash] = r
				}
				if cur.hashNext != nil {
					cur.hashNext.hashPrev = r
				}
				cur.hashPrev = nil
				cur.hashNext = nil
				return
			}
		}
		r.hashNext = head
		if head != nil {
			head.hashPrev = r
		}
		st.recs[forcedHash] = r
	}
	findForced := func(k kvstore.Key) *rec {
		for cur := st.recs[forcedHash]; cur != nil; cur = cur.hashNext {
			if cur.key == k {
				return cur
			}
		}
		return nil
	}

	rA1 := &rec{lsn: 1, key: kA}
	rB1 := &rec{lsn: 2, key: kB}
	rA2 := &rec{lsn: 3, key: kA}
	linkForced(rA1)
	linkForced(rB1)
	linkForced(rA2)
	if findForced(kA) != rA2 || findForced(kB) != rB1 {
		t.Fatalf("unexpected collision chain lookup: A=%p B=%p", findForced(kA), findForced(kB))
	}

	// Unlink head rA2 -> promotes rA1 in place while preserving rB1.
	st.unlinkHeadLocked(rA2)
	rA1.newer = nil
	if findForced(kA) != rA1 || findForced(kB) != rB1 {
		t.Fatalf("after unlinking rA2: A=%p B=%p", findForced(kA), findForced(kB))
	}
	// Unlink rB1 -> leaves only rA1.
	st.unlinkHeadLocked(rB1)
	if findForced(kA) != rA1 || findForced(kB) != nil {
		t.Fatalf("after unlinking rB1: A=%p B=%p", findForced(kA), findForced(kB))
	}
	// Unlink rA1 -> deletes bucket completely.
	st.unlinkHeadLocked(rA1)
	if len(st.recs) != 0 {
		t.Fatalf("expected empty bucket map, got len=%d", len(st.recs))
	}
}

func TestOverlayStructCosts(t *testing.T) {
	const mallocHeader = 8
	if sz := int(unsafe.Sizeof(rec{})) + mallocHeader; sz > recCost {
		t.Fatalf("record with allocation header = %d bytes, exceeds recCost %d", sz, recCost)
	}
	if sz := int(unsafe.Sizeof(Mutation{})); sz > applyMutationOverhead {
		t.Fatalf("unsafe.Sizeof(Mutation{}) = %d exceeds applyMutationOverhead %d", sz, applyMutationOverhead)
	}
}

func assertDirIndexInvariants(t *testing.T, tbl *Table, dirKey kvstore.Key, wantKeys int) {
	t.Helper()
	st := tbl.stripeOf(&dirKey)
	st.mu.Lock()
	defer st.mu.Unlock()

	dh := dirKey.RouteHash()
	head := st.dirRecs[dh]
	if wantKeys == 0 {
		if head != nil {
			t.Fatalf("st.dirRecs[%x] = %p, want nil", dh, head)
		}
		return
	}
	if head == nil {
		t.Fatalf("st.dirRecs[%x] = nil, want %d keys", dh, wantKeys)
	}
	if head.dirPrev != nil {
		t.Fatalf("dir head.dirPrev = %p, want nil", head.dirPrev)
	}
	count := 0
	var prev *rec
	seen := make(map[kvstore.Key]bool)
	for cur := head; cur != nil; cur = cur.dirNext {
		if cur.dirPrev != prev {
			t.Fatalf("dir chain broken at index %d: dirPrev=%p, want %p", count, cur.dirPrev, prev)
		}
		if cur.newer != nil {
			t.Fatalf("non-head record linked in dirRecs at index %d", count)
		}
		if cur.dirHash != dh {
			t.Fatalf("dir record has dirHash %x, want %x", cur.dirHash, dh)
		}
		if seen[cur.key] {
			t.Fatalf("duplicate key %q in dirRecs", cur.key.PartName())
		}
		seen[cur.key] = true
		if got := st.getLocked(&cur.key); got != cur {
			t.Fatalf("st.getLocked(%q) = %p, want %p", cur.key.PartName(), got, cur)
		}
		prev = cur
		count++
		if count > wantKeys+1 {
			t.Fatalf("cycle or excess length in dirRecs: reached %d > %d", count, wantKeys)
		}
	}
	if count != wantKeys {
		t.Fatalf("dirRecs len = %d, want %d", count, wantKeys)
	}
}

func TestDirectoryOverlayIndexInvariants(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	// Flat keys must never initialize or touch st.dirRecs.
	flat := valueKey(t, 1, "flat-only")
	mustSet(t, tbl, kvstore.SetReq{Key: flat, Value: []byte("v")})
	flatStripe := tbl.stripeOf(&flat)
	flatStripe.mu.Lock()
	if flatStripe.dirRecs != nil {
		flatStripe.mu.Unlock()
		t.Fatalf("flat key write initialized st.dirRecs")
	}
	flatStripe.mu.Unlock()
	mustCommit(t, tbl, log.last())

	tenant := testTenant(1)
	dirKey, err := kvstore.DirRouteKey(tenant, kvstore.KindValue, "ns", "dir:alpha")
	if err != nil {
		t.Fatalf("DirRouteKey: %v", err)
	}
	dirStripe := tbl.stripeOf(&dirKey)

	keys := make([]kvstore.Key, 20)
	for i := range keys {
		k, err := kvstore.NewDirKey(tenant, kvstore.KindValue, "ns", "dir:alpha", fmt.Sprintf("k:%02d", i))
		if err != nil {
			t.Fatalf("NewDirKey: %v", err)
		}
		if tbl.stripeOf(&k) != dirStripe {
			t.Fatalf("key %d routed to different stripe than dirKey", i)
		}
		keys[i] = k
		mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte(fmt.Sprintf("v%d", i)), TTL: time.Hour})
	}
	assertDirIndexInvariants(t, tbl, dirKey, len(keys))

	// Distinct keys in the same directory must use distinct KeyHash buckets in st.recs.
	if keys[0].KeyHash() == keys[1].KeyHash() {
		t.Fatalf("distinct keys in same directory unexpectedly shared KeyHash")
	}

	// Overwrite several keys (splicing in place) and extend one.
	for _, idx := range []int{0, 10, 19} {
		mustSet(t, tbl, kvstore.SetReq{Key: keys[idx], Value: []byte("updated"), TTL: time.Hour})
	}
	if err := tbl.Extend(bg, keys[5], clk.NowMS()+2*time.Hour.Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	assertDirIndexInvariants(t, tbl, dirKey, len(keys))

	// Partial commit drops oldest records while keeping overwritten keys in dirRecs.
	mustCommit(t, tbl, 1+10) // flat (1) + first 10 initial writes (2..11)
	// keys[0] was overwritten later, keys[5] was extended later, so keys[1..4, 6..9] (8 keys) left dirRecs.
	assertDirIndexInvariants(t, tbl, dirKey, len(keys)-8)

	// Truncate back to LSN 21 (drops overwrites at 22..24 and extend at 25):
	// keys[0] and keys[5] had their earlier LSNs already committed, so they leave dirRecs;
	// keys[10] and keys[19] promote their earlier LSNs back into dirRecs.
	tbl.Truncate(21)
	assertDirIndexInvariants(t, tbl, dirKey, 10) // keys[10..19]

	// Commit remaining records -> dirRecs empties completely.
	mustCommit(t, tbl, 21)
	assertDirIndexInvariants(t, tbl, dirKey, 0)
	dirStripe.mu.Lock()
	if len(dirStripe.dirRecs) != 0 {
		dirStripe.mu.Unlock()
		t.Fatalf("expected empty dirRecs map after draining, got len=%d", len(dirStripe.dirRecs))
	}
	dirStripe.mu.Unlock()

	// AddReplicated + partial Commit + Truncate maintains dirRecs invariants.
	var wire []byte
	for i := range 4 {
		wire = AppendMutation(wire[:0], Mutation{
			Op:    OpPut,
			Key:   keys[i],
			Meta:  kvstore.Meta{Version: uint64(100 + i), ValueLen: 1},
			Value: []byte("r"),
		})
		if err := tbl.AddReplicated(uint64(22+i), wire); err != nil {
			t.Fatalf("AddReplicated: %v", err)
		}
	}
	assertDirIndexInvariants(t, tbl, dirKey, 4)
	mustCommit(t, tbl, 23)
	assertDirIndexInvariants(t, tbl, dirKey, 2)
	tbl.Truncate(24)
	assertDirIndexInvariants(t, tbl, dirKey, 1)
	tbl.Truncate(23)
	assertDirIndexInvariants(t, tbl, dirKey, 0)
	if tbl.OverlayBytes() != 0 {
		t.Fatalf("OverlayBytes = %d, want 0", tbl.OverlayBytes())
	}
}

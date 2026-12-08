package engine

import (
	"fmt"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func assertKeyChainInvariants(t *testing.T, tbl *Table, k kvstore.Key, wantLen int) {
	t.Helper()
	st := tbl.stripeOf(&k)
	st.mu.Lock()
	defer st.mu.Unlock()

	head := st.recs[k]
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

package kvstore

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/inngest/inngest/pkg/statestore"
)

func TestPeekBounded(t *testing.T) {
	t.Run("engine only truncation, exact fit, and ErrTooLarge", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "engine-list")

		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "a", Value: bytes.Repeat([]byte("a"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "b", Value: bytes.Repeat([]byte("b"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "c", Value: bytes.Repeat([]byte("c"), 10)}})
		mustCommit(t, tbl, log.last())

		all, err := tbl.Peek(bg, k, 0, NoMaxSeq)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		if len(all) != 3 {
			t.Fatalf("Peek returned %d items, want 3", len(all))
		}

		// maxBytes <= 0 matches Peek exactly.
		for _, mb := range []int{0, -1} {
			got, err := tbl.PeekBounded(bg, k, 0, NoMaxSeq, mb)
			if err != nil {
				t.Fatalf("PeekBounded(maxBytes=%d): %v", mb, err)
			}
			wantItems(t, got, all)
		}

		// maxBytes covering all items matches Peek.
		got, err := tbl.PeekBounded(bg, k, 0, NoMaxSeq, 30)
		if err != nil {
			t.Fatalf("PeekBounded(30): %v", err)
		}
		wantItems(t, got, all)

		// Truncates before adding the item that would push total past maxBytes.
		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 25)
		if err != nil {
			t.Fatalf("PeekBounded(25): %v", err)
		}
		wantItems(t, got, all[:2])

		// Exact single-item fit returns 1 item.
		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 10)
		if err != nil {
			t.Fatalf("PeekBounded(10): %v", err)
		}
		wantItems(t, got, all[:1])

		// First item exceeding maxBytes returns ErrTooLarge.
		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 9)
		if !errors.Is(err, ErrTooLarge) || got != nil {
			t.Fatalf("PeekBounded(9) = (%v, %v), want (nil, ErrTooLarge)", got, err)
		}
	})

	t.Run("overlay cleared barrier", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "cleared-list")

		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "old", Value: bytes.Repeat([]byte("o"), 100)}})
		mustCommit(t, tbl, log.last())
		if err := tbl.Clear(bg, k); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "n1", Value: bytes.Repeat([]byte("1"), 8)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "n2", Value: bytes.Repeat([]byte("2"), 8)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "n3", Value: bytes.Repeat([]byte("3"), 8)}})

		all, err := tbl.Peek(bg, k, 0, NoMaxSeq)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		got, err := tbl.PeekBounded(bg, k, 0, NoMaxSeq, 16)
		if err != nil {
			t.Fatalf("PeekBounded(16): %v", err)
		}
		wantItems(t, got, all[:2])

		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 7)
		if !errors.Is(err, ErrTooLarge) || got != nil {
			t.Fatalf("PeekBounded(7) = (%v, %v), want (nil, ErrTooLarge)", got, err)
		}
	})

	t.Run("merged overlay and engine edge cases", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "merged-list")

		// Engine has: e1 (6B), e2 (6B), e3 (20B).
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "e1", Value: bytes.Repeat([]byte("1"), 6)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "e2", Value: bytes.Repeat([]byte("2"), 6)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "e3", Value: bytes.Repeat([]byte("3"), 20)}})
		mustCommit(t, tbl, log.last())

		// Overlay appends o4 (2B).
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "o4", Value: bytes.Repeat([]byte("4"), 2)}})

		all, err := tbl.Peek(bg, k, 0, NoMaxSeq)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		if len(all) != 4 {
			t.Fatalf("Peek returned %d items, want 4", len(all))
		}

		// Budget 15: e1 (6) + e2 (6) = 12 fits; e3 (20) exceeds; o4 (2) MUST NOT be returned out of order.
		got, err := tbl.PeekBounded(bg, k, 0, NoMaxSeq, 15)
		if err != nil {
			t.Fatalf("PeekBounded(15): %v", err)
		}
		wantItems(t, got, all[:2])

		// Overwrite e2 in overlay with a 25B value: budget 10 must return only e1 (not stale 6B e2).
		mustPush(t, tbl, PushReq{
			Key:       k,
			Item:      Item{ID: "e2", Value: bytes.Repeat([]byte("X"), 25)},
			Overwrite: true,
		})
		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 10)
		if err != nil {
			t.Fatalf("PeekBounded(10) after large overwrite of e2: %v", err)
		}
		wantItems(t, got, all[:1])

		// Overwrite e1 with 25B (first item is now oversized in overlay): budget 10 returns ErrTooLarge.
		mustPush(t, tbl, PushReq{
			Key:       k,
			Item:      Item{ID: "e1", Value: bytes.Repeat([]byte("Y"), 25)},
			Overwrite: true,
		})
		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 10)
		if !errors.Is(err, ErrTooLarge) || got != nil {
			t.Fatalf("PeekBounded(10) with oversized first overlay item = (%v, %v), want (nil, ErrTooLarge)", got, err)
		}

		// Delete oversized e1, e2, e3 in overlay: now o4 (2B) is first and fits budget 10.
		if err := tbl.Remove(bg, RemoveReq{Key: k, IDs: []string{"e1", "e2", "e3"}}); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		got, err = tbl.PeekBounded(bg, k, 0, NoMaxSeq, 10)
		if err != nil {
			t.Fatalf("PeekBounded(10) after removing oversized items: %v", err)
		}
		wantItems(t, got, all[3:4])
	})

	t.Run("empty values fit any positive maxBytes", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "empty-vals")

		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "a", Value: nil}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "b", Value: []byte{}}})
		mustCommit(t, tbl, log.last())
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "c", Value: []byte("1")}})

		got, err := tbl.PeekBounded(bg, k, 0, NoMaxSeq, 1)
		if err != nil {
			t.Fatalf("PeekBounded(1): %v", err)
		}
		if len(got) != 3 {
			t.Fatalf("PeekBounded(1) returned %d items, want 3", len(got))
		}
	})
}

type spyListEngine struct {
	*MemEngine
	getMetaCalls  int
	getSeqCalls   int
	lastScanMin   uint64
	lastScanMax   uint64
	scanListCalls int
}

func (e *spyListEngine) GetMeta(k Key) (Meta, bool, error) {
	e.getMetaCalls++
	return e.MemEngine.GetMeta(k)
}

func (e *spyListEngine) GetListItemSeq(k Key, itemID string) (uint64, uint32, bool, error) {
	e.getSeqCalls++
	return e.MemEngine.GetListItemSeq(k, itemID)
}

func (e *spyListEngine) ScanListItems(k Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	e.scanListCalls++
	e.lastScanMin = minSeq
	e.lastScanMax = maxSeq
	return e.MemEngine.ScanListItems(k, minSeq, maxSeq, fn)
}

func TestRemoveMaxIDsBound(t *testing.T) {
	clk := newFakeClock(1000)
	eng := &spyListEngine{MemEngine: NewMemEngine()}
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := listKey(t, 1, "max-remove-ids")
	mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "keep", Value: []byte("v")}})
	mustCommit(t, tbl, log.last())

	eng.getMetaCalls = 0
	eng.getSeqCalls = 0

	// Exceeding MaxRemoveIDs is rejected before scanning IDs or reading the engine.
	tooMany := make([]string, MaxRemoveIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("id_%d", i)
	}
	tooMany[len(tooMany)-1] = "invalid key!" // never reached when count check runs first
	if err := tbl.Remove(bg, RemoveReq{Key: k, IDs: tooMany}); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("Remove(%d IDs): got %v, want statestore.ErrInvalidArg", len(tooMany), err)
	}
	if eng.getMetaCalls != 0 || eng.getSeqCalls != 0 {
		t.Fatalf("Remove over MaxRemoveIDs touched engine: getMeta=%d getSeq=%d", eng.getMetaCalls, eng.getSeqCalls)
	}

	// Exact MaxRemoveIDs boundary succeeds cleanly.
	exact := tooMany[:MaxRemoveIDs]
	exact[0] = "keep"
	if err := tbl.Remove(bg, RemoveReq{Key: k, IDs: exact}); err != nil {
		t.Fatalf("Remove(%d IDs): %v", len(exact), err)
	}
	mustCommit(t, tbl, log.last())
	stat, err := tbl.Stat(bg, k)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if stat.Count != 0 {
		t.Fatalf("expected list to be emptied after exact MaxRemoveIDs remove, got count=%d", stat.Count)
	}
}

func TestPeekRangeBounded(t *testing.T) {
	t.Run("range pagination with per-item overhead across engine, overlay, and cleared barrier", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := &spyListEngine{MemEngine: NewMemEngine()}
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		k := listKey(t, 1, "range-list")

		// Engine has items a, b, c (each ID len 2, val len 10 => cost 16+2+10 = 28 with overhead 16).
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "i1", Value: bytes.Repeat([]byte("1"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "i2", Value: bytes.Repeat([]byte("2"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "i3", Value: bytes.Repeat([]byte("3"), 10)}})
		mustCommit(t, tbl, log.last())

		all, err := tbl.Peek(bg, k, 0, NoMaxSeq)
		if err != nil || len(all) != 3 {
			t.Fatalf("Peek: items=%d err=%v", len(all), err)
		}

		// Budget 60 fits 2 items (28+28=56 <= 60) and truncates before item 3 (84 > 60).
		p1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, NoMaxSeq, 60, 16)
		if err != nil || !trunc {
			t.Fatalf("page 1: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, p1, all[:2])

		// Page 2 resumes from p1[1].Seq + 1 and passes minSeq down to engine.ScanListItems.
		nextMin := p1[len(p1)-1].Seq + 1
		p2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, nextMin, NoMaxSeq, 60, 16)
		if err != nil || trunc {
			t.Fatalf("page 2: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, p2, all[2:3])
		if eng.lastScanMin != nextMin {
			t.Fatalf("ScanListItems minSeq=%d, want %d", eng.lastScanMin, nextMin)
		}

		// Limit reached before byte cap reports truncated == false.
		lim, trunc, err := tbl.PeekRangeBounded(bg, k, 2, 0, NoMaxSeq, 60, 16)
		if err != nil || trunc {
			t.Fatalf("limit hit: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, lim, all[:2])

		// Exact fit reports truncated == false.
		exact, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, NoMaxSeq, 84, 16)
		if err != nil || trunc {
			t.Fatalf("exact fit: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, exact, all)

		// First item exceeding maxBytes due to perItemOverhead returns ErrTooLarge.
		if got, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, NoMaxSeq, 27, 16); !errors.Is(err, ErrTooLarge) || trunc || got != nil {
			t.Fatalf("first item too large: got=(%v, %v, %v), want (nil, false, ErrTooLarge)", got, trunc, err)
		}

		// minSeq > maxSeq returns empty without touching engine.
		beforeScans := eng.scanListCalls
		if got, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 10, 5, 60, 16); err != nil || trunc || len(got) != 0 {
			t.Fatalf("minSeq > maxSeq: got=(%v, %v, %v)", got, trunc, err)
		}
		if eng.scanListCalls != beforeScans {
			t.Fatalf("minSeq > maxSeq should not scan engine")
		}

		// Merged overlay + engine path: append i4 in overlay and overwrite i2.
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "i4", Value: bytes.Repeat([]byte("4"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "i2", Value: bytes.Repeat([]byte("X"), 10)}, Overwrite: true})
		mergedAll, err := tbl.Peek(bg, k, 0, NoMaxSeq)
		if err != nil || len(mergedAll) != 4 {
			t.Fatalf("Peek(merged): len=%d err=%v", len(mergedAll), err)
		}
		var collected []Item
		var curMin uint64
		pages := 0
		for {
			page, more, err := tbl.PeekRangeBounded(bg, k, 0, curMin, NoMaxSeq, 60, 16)
			if err != nil {
				t.Fatalf("merged page %d: %v", pages, err)
			}
			collected = append(collected, page...)
			pages++
			if !more {
				break
			}
			curMin = page[len(page)-1].Seq + 1
		}
		if pages != 2 {
			t.Fatalf("merged pagination took %d pages, want 2", pages)
		}
		wantItems(t, collected, mergedAll)

		// Overlay cleared barrier path.
		if err := tbl.Clear(bg, k); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "c1", Value: bytes.Repeat([]byte("a"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "c2", Value: bytes.Repeat([]byte("b"), 10)}})
		mustPush(t, tbl, PushReq{Key: k, Item: Item{ID: "c3", Value: bytes.Repeat([]byte("c"), 10)}})
		clearedAll, err := tbl.Peek(bg, k, 0, NoMaxSeq)
		if err != nil || len(clearedAll) != 3 {
			t.Fatalf("Peek(cleared): len=%d err=%v", len(clearedAll), err)
		}
		cp1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, NoMaxSeq, 60, 16)
		if err != nil || !trunc {
			t.Fatalf("cleared page 1: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, cp1, clearedAll[:2])
		cp2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, cp1[len(cp1)-1].Seq+1, NoMaxSeq, 60, 16)
		if err != nil || trunc {
			t.Fatalf("cleared page 2: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, cp2, clearedAll[2:3])
	})

	t.Run("four 8MiB items paginate cleanly under 32MiB wire budget", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 2, "four-8mib")

		payload := bytes.Repeat([]byte{0x7E}, MaxValueBytes)
		for i := range 4 {
			mustPush(t, tbl, PushReq{
				Key:  k,
				Item: Item{ID: fmt.Sprintf("chunk_%d", i), Value: payload},
			})
		}
		mustCommit(t, tbl, log.last())

		const wireBudget = (32 << 20) - 7
		const overhead = 16
		p1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, NoMaxSeq, wireBudget, overhead)
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if len(p1) != 3 || !trunc {
			t.Fatalf("page 1 = (%d items, truncated=%v), want (3, true)", len(p1), trunc)
		}

		p2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, p1[len(p1)-1].Seq+1, NoMaxSeq, wireBudget, overhead)
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		if len(p2) != 1 || trunc {
			t.Fatalf("page 2 = (%d items, truncated=%v), want (1, false)", len(p2), trunc)
		}
		if p2[0].ID != "chunk_3" {
			t.Fatalf("page 2 item ID = %q, want chunk_3", p2[0].ID)
		}
	})

	t.Run("many 1-byte items stop at wire budget with overhead", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := NewMemEngine()
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		k := listKey(t, 3, "many-tiny")

		// Seed 700,000 1-byte items with 32-byte IDs directly in MemEngine so
		// total encoded wire size is 700,000 * (16 + 32 + 1) = 34.3 MiB > 32 MiB.
		const totalItems = 700_000
		const batchSize = 10_000
		prefix := strings.Repeat("k", MaxPartLen-7)
		oneByte := []byte{'x'}
		var lsn uint64
		for base := 0; base < totalItems; base += batchSize {
			muts := make([]Mutation, batchSize+1)
			for i := range batchSize {
				seq := uint64(base + i + 1)
				muts[i] = Mutation{
					Op:      OpPutListItem,
					Key:     k,
					ItemSeq: seq,
					Value:   oneByte,
				}
				muts[i].SetItemID(fmt.Sprintf("%s%07d", prefix, seq))
			}
			lsn++
			muts[batchSize] = Mutation{
				Op:  OpSetMeta,
				Key: k,
				Meta: Meta{
					Version: lsn,
					Count:   uint32(base + batchSize),
					Bytes:   uint64(base + batchSize),
					LastSeq: uint64(base + batchSize),
				},
			}
			if err := eng.Apply(muts, lsn); err != nil {
				t.Fatalf("eng.Apply: %v", err)
			}
		}

		const wireBudget = (32 << 20) - 7
		const overhead = 16
		p1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, NoMaxSeq, wireBudget, overhead)
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		wantPage1 := wireBudget / (overhead + MaxPartLen + 1)
		if len(p1) != wantPage1 || !trunc {
			t.Fatalf("page 1 = (%d items, truncated=%v), want (%d, true)", len(p1), trunc, wantPage1)
		}

		p2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, p1[len(p1)-1].Seq+1, NoMaxSeq, wireBudget, overhead)
		if err != nil {
			t.Fatalf("page 2: %v", err)
		}
		if len(p2) != totalItems-wantPage1 || trunc {
			t.Fatalf("page 2 = (%d items, truncated=%v), want (%d, false)", len(p2), trunc, totalItems-wantPage1)
		}
		if p2[0].Seq != uint64(wantPage1+1) || p2[len(p2)-1].Seq != totalItems {
			t.Fatalf("page 2 seq range = [%d, %d], want [%d, %d]", p2[0].Seq, p2[len(p2)-1].Seq, wantPage1+1, totalItems)
		}
	})
}

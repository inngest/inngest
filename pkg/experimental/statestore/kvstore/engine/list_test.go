package engine

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore"
	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

func TestPeekBounded(t *testing.T) {
	t.Run("engine only truncation, exact fit, and ErrTooLarge", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "engine-list")

		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "a", Value: bytes.Repeat([]byte("a"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "b", Value: bytes.Repeat([]byte("b"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "c", Value: bytes.Repeat([]byte("c"), 10)}})
		mustCommit(t, tbl, log.last())

		all, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		if len(all) != 3 {
			t.Fatalf("Peek returned %d items, want 3", len(all))
		}

		// maxBytes <= 0 matches Peek exactly.
		for _, mb := range []int{0, -1} {
			got, err := tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, mb)
			if err != nil {
				t.Fatalf("PeekBounded(maxBytes=%d): %v", mb, err)
			}
			wantItems(t, got, all)
		}

		// maxBytes covering all items matches Peek.
		got, err := tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 30)
		if err != nil {
			t.Fatalf("PeekBounded(30): %v", err)
		}
		wantItems(t, got, all)

		// Truncates before adding the item that would push total past maxBytes.
		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 25)
		if err != nil {
			t.Fatalf("PeekBounded(25): %v", err)
		}
		wantItems(t, got, all[:2])

		// Exact single-item fit returns 1 item.
		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 10)
		if err != nil {
			t.Fatalf("PeekBounded(10): %v", err)
		}
		wantItems(t, got, all[:1])

		// First item exceeding maxBytes returns ErrTooLarge.
		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 9)
		if !errors.Is(err, kvstore.ErrTooLarge) || got != nil {
			t.Fatalf("PeekBounded(9) = (%v, %v), want (nil, ErrTooLarge)", got, err)
		}
	})

	t.Run("overlay cleared barrier", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "cleared-list")

		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "old", Value: bytes.Repeat([]byte("o"), 100)}})
		mustCommit(t, tbl, log.last())
		if err := tbl.Clear(bg, k); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "n1", Value: bytes.Repeat([]byte("1"), 8)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "n2", Value: bytes.Repeat([]byte("2"), 8)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "n3", Value: bytes.Repeat([]byte("3"), 8)}})

		all, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		got, err := tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 16)
		if err != nil {
			t.Fatalf("PeekBounded(16): %v", err)
		}
		wantItems(t, got, all[:2])

		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 7)
		if !errors.Is(err, kvstore.ErrTooLarge) || got != nil {
			t.Fatalf("PeekBounded(7) = (%v, %v), want (nil, ErrTooLarge)", got, err)
		}
	})

	t.Run("merged overlay and engine edge cases", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "merged-list")

		// Engine has: e1 (6B), e2 (6B), e3 (20B).
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "e1", Value: bytes.Repeat([]byte("1"), 6)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "e2", Value: bytes.Repeat([]byte("2"), 6)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "e3", Value: bytes.Repeat([]byte("3"), 20)}})
		mustCommit(t, tbl, log.last())

		// Overlay appends o4 (2B).
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "o4", Value: bytes.Repeat([]byte("4"), 2)}})

		all, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
		if err != nil {
			t.Fatalf("Peek: %v", err)
		}
		if len(all) != 4 {
			t.Fatalf("Peek returned %d items, want 4", len(all))
		}

		// Budget 15: e1 (6) + e2 (6) = 12 fits; e3 (20) exceeds; o4 (2) MUST NOT be returned out of order.
		got, err := tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 15)
		if err != nil {
			t.Fatalf("PeekBounded(15): %v", err)
		}
		wantItems(t, got, all[:2])

		// Overwrite e2 in overlay with a 25B value: budget 10 must return only e1 (not stale 6B e2).
		mustPush(t, tbl, kvstore.PushReq{
			Key:       k,
			Item:      kvstore.Item{ID: "e2", Value: bytes.Repeat([]byte("X"), 25)},
			Overwrite: true,
		})
		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 10)
		if err != nil {
			t.Fatalf("PeekBounded(10) after large overwrite of e2: %v", err)
		}
		wantItems(t, got, all[:1])

		// Overwrite e1 with 25B (first item is now oversized in overlay): budget 10 returns ErrTooLarge.
		mustPush(t, tbl, kvstore.PushReq{
			Key:       k,
			Item:      kvstore.Item{ID: "e1", Value: bytes.Repeat([]byte("Y"), 25)},
			Overwrite: true,
		})
		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 10)
		if !errors.Is(err, kvstore.ErrTooLarge) || got != nil {
			t.Fatalf("PeekBounded(10) with oversized first overlay item = (%v, %v), want (nil, ErrTooLarge)", got, err)
		}

		// Delete oversized e1, e2, e3 in overlay: now o4 (2B) is first and fits budget 10.
		if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"e1", "e2", "e3"}}); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		got, err = tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 10)
		if err != nil {
			t.Fatalf("PeekBounded(10) after removing oversized items: %v", err)
		}
		wantItems(t, got, all[3:4])
	})

	t.Run("empty values fit any positive maxBytes", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 1, "empty-vals")

		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "a", Value: nil}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "b", Value: []byte{}}})
		mustCommit(t, tbl, log.last())
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "c", Value: []byte("1")}})

		got, err := tbl.PeekBounded(bg, k, 0, kvstore.NoMaxSeq, 1)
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

func (e *spyListEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	e.getMetaCalls++
	return e.MemEngine.GetMeta(k)
}

func (e *spyListEngine) GetListItemSeq(k kvstore.Key, itemID string) (uint64, uint32, bool, error) {
	e.getSeqCalls++
	return e.MemEngine.GetListItemSeq(k, itemID)
}

func (e *spyListEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	e.scanListCalls++
	e.lastScanMin = minSeq
	e.lastScanMax = maxSeq
	return e.MemEngine.ScanListItems(k, minSeq, maxSeq, fn)
}

func (e *spyListEngine) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (kvstore.Meta, bool, error) {
	e.scanListCalls++
	e.lastScanMin = minSeq
	e.lastScanMax = maxSeq
	return e.MemEngine.ScanListWithMeta(k, minSeq, maxSeq, checkMeta, fn)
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
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "keep", Value: []byte("v")}})
	mustCommit(t, tbl, log.last())

	eng.getMetaCalls = 0
	eng.getSeqCalls = 0

	// Exceeding MaxRemoveIDs is rejected before scanning IDs or reading the engine.
	tooMany := make([]string, kvstore.MaxRemoveIDs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("id_%d", i)
	}
	tooMany[len(tooMany)-1] = "invalid key!" // never reached when count check runs first
	if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: tooMany}); !errors.Is(err, statestore.ErrInvalidArg) {
		t.Fatalf("Remove(%d IDs): got %v, want statestore.ErrInvalidArg", len(tooMany), err)
	}
	if eng.getMetaCalls != 0 || eng.getSeqCalls != 0 {
		t.Fatalf("Remove over MaxRemoveIDs touched engine: getMeta=%d getSeq=%d", eng.getMetaCalls, eng.getSeqCalls)
	}

	// Exact MaxRemoveIDs boundary succeeds cleanly.
	exact := tooMany[:kvstore.MaxRemoveIDs]
	exact[0] = "keep"
	if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: exact}); err != nil {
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
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "i1", Value: bytes.Repeat([]byte("1"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "i2", Value: bytes.Repeat([]byte("2"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "i3", Value: bytes.Repeat([]byte("3"), 10)}})
		mustCommit(t, tbl, log.last())

		all, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
		if err != nil || len(all) != 3 {
			t.Fatalf("Peek: items=%d err=%v", len(all), err)
		}

		// Budget 60 fits 2 items (28+28=56 <= 60) and truncates before item 3 (84 > 60).
		p1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, 60, 16)
		if err != nil || !trunc {
			t.Fatalf("page 1: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, p1, all[:2])

		// Page 2 resumes from p1[1].Seq + 1 and passes minSeq down to engine.ScanListItems.
		nextMin := p1[len(p1)-1].Seq + 1
		p2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, nextMin, kvstore.NoMaxSeq, 60, 16)
		if err != nil || trunc {
			t.Fatalf("page 2: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, p2, all[2:3])
		if eng.lastScanMin != nextMin {
			t.Fatalf("ScanListItems minSeq=%d, want %d", eng.lastScanMin, nextMin)
		}

		// Limit reached before byte cap reports truncated == false.
		lim, trunc, err := tbl.PeekRangeBounded(bg, k, 2, 0, kvstore.NoMaxSeq, 60, 16)
		if err != nil || trunc {
			t.Fatalf("limit hit: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, lim, all[:2])

		// Exact fit reports truncated == false.
		exact, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, 84, 16)
		if err != nil || trunc {
			t.Fatalf("exact fit: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, exact, all)

		// First item exceeding maxBytes due to perItemOverhead returns ErrTooLarge.
		if got, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, 27, 16); !errors.Is(err, kvstore.ErrTooLarge) || trunc || got != nil {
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
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "i4", Value: bytes.Repeat([]byte("4"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "i2", Value: bytes.Repeat([]byte("X"), 10)}, Overwrite: true})
		mergedAll, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
		if err != nil || len(mergedAll) != 4 {
			t.Fatalf("Peek(merged): len=%d err=%v", len(mergedAll), err)
		}
		var collected []kvstore.Item
		var curMin uint64
		pages := 0
		for {
			page, more, err := tbl.PeekRangeBounded(bg, k, 0, curMin, kvstore.NoMaxSeq, 60, 16)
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
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "c1", Value: bytes.Repeat([]byte("a"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "c2", Value: bytes.Repeat([]byte("b"), 10)}})
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "c3", Value: bytes.Repeat([]byte("c"), 10)}})
		clearedAll, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
		if err != nil || len(clearedAll) != 3 {
			t.Fatalf("Peek(cleared): len=%d err=%v", len(clearedAll), err)
		}
		cp1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, 60, 16)
		if err != nil || !trunc {
			t.Fatalf("cleared page 1: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, cp1, clearedAll[:2])
		cp2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, cp1[len(cp1)-1].Seq+1, kvstore.NoMaxSeq, 60, 16)
		if err != nil || trunc {
			t.Fatalf("cleared page 2: trunc=%v err=%v", trunc, err)
		}
		wantItems(t, cp2, clearedAll[2:3])
	})

	t.Run("four 8MiB items paginate cleanly under 32MiB wire budget", func(t *testing.T) {
		clk := newFakeClock(1000)
		tbl, _, log := newTestTable(t, clk)
		k := listKey(t, 2, "four-8mib")

		payload := bytes.Repeat([]byte{0x7E}, kvstore.MaxValueBytes)
		for i := range 4 {
			mustPush(t, tbl, kvstore.PushReq{
				Key:  k,
				Item: kvstore.Item{ID: fmt.Sprintf("chunk_%d", i), Value: payload},
			})
		}
		mustCommit(t, tbl, log.last())

		const wireBudget = (32 << 20) - 7
		const overhead = 16
		p1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, wireBudget, overhead)
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		if len(p1) != 3 || !trunc {
			t.Fatalf("page 1 = (%d items, truncated=%v), want (3, true)", len(p1), trunc)
		}

		p2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, p1[len(p1)-1].Seq+1, kvstore.NoMaxSeq, wireBudget, overhead)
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
		prefix := strings.Repeat("k", kvstore.MaxPartLen-7)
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
				Meta: kvstore.Meta{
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
		p1, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, wireBudget, overhead)
		if err != nil {
			t.Fatalf("page 1: %v", err)
		}
		wantPage1 := wireBudget / (overhead + kvstore.MaxPartLen + 1)
		if len(p1) != wantPage1 || !trunc {
			t.Fatalf("page 1 = (%d items, truncated=%v), want (%d, true)", len(p1), trunc, wantPage1)
		}

		p2, trunc, err := tbl.PeekRangeBounded(bg, k, 0, p1[len(p1)-1].Seq+1, kvstore.NoMaxSeq, wireBudget, overhead)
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

type atomicPeekProbeEngine struct {
	Engine
	mem          *MemEngine
	beforeScan   func()
	getMetaCalls atomic.Int64
	scanCalls    atomic.Int64
	snapCalls    atomic.Int64
}

func newAtomicPeekProbeEngine() *atomicPeekProbeEngine {
	m := NewMemEngine()
	return &atomicPeekProbeEngine{Engine: m, mem: m}
}

func (e *atomicPeekProbeEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	e.getMetaCalls.Add(1)
	return e.mem.GetMeta(k)
}

func (e *atomicPeekProbeEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	e.scanCalls.Add(1)
	if f := e.beforeScan; f != nil {
		e.beforeScan = nil
		f()
	}
	return e.mem.ScanListItems(k, minSeq, maxSeq, fn)
}

func (e *atomicPeekProbeEngine) ScanListWithMeta(
	k kvstore.Key,
	minSeq, maxSeq uint64,
	checkMeta func(kvstore.Meta) bool,
	fn func(seq uint64, itemID string, val []byte) bool,
) (kvstore.Meta, bool, error) {
	e.snapCalls.Add(1)
	if f := e.beforeScan; f != nil {
		e.beforeScan = nil
		f()
	}
	return e.mem.ScanListWithMeta(k, minSeq, maxSeq, checkMeta, fn)
}

func TestPeekAtomicMetaAndItemsNoExpiredLeak(t *testing.T) {
	t.Run("deterministic overwrite with elapsed expiry before engine scan", func(t *testing.T) {
		clk := newFakeClock(10_000)
		eng := newAtomicPeekProbeEngine()
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		k := listKey(t, 1, "atomic-peek")

		// Seed a live committed list in the engine.
		mustPush(t, tbl, kvstore.PushReq{
			Key:         k,
			Item:        kvstore.Item{ID: "live", Value: []byte("live-val")},
			ExpiresAtMS: 20_000,
		})
		mustCommit(t, tbl, log.last())

		eng.getMetaCalls.Store(0)
		eng.scanCalls.Store(0)
		eng.snapCalls.Store(0)

		// Right as Peek enters the engine read, overwrite and commit the list
		// with an already-expired timestamp and a new item payload.
		eng.beforeScan = func() {
			if eng.getMetaCalls.Load() != 0 {
				t.Errorf("Peek called GetMeta before ScanListWithMeta (%d times)", eng.getMetaCalls.Load())
			}
			mustPush(t, tbl, kvstore.PushReq{
				Key:         k,
				Item:        kvstore.Item{ID: "expired-item", Value: []byte("should-not-leak")},
				ExpiresAtMS: 9_999,
			})
			mustCommit(t, tbl, log.last())
			eng.getMetaCalls.Store(0)
		}

		items, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
		if err != nil {
			t.Fatalf("PeekRangeBounded: %v", err)
		}
		if trunc || len(items) != 0 {
			t.Fatalf("PeekRangeBounded = (%v, trunc=%v), want empty non-truncated slice", items, trunc)
		}
		if eng.snapCalls.Load() != 1 || eng.getMetaCalls.Load() != 0 || eng.scanCalls.Load() != 0 {
			t.Fatalf("expected single ScanListWithMeta without split GetMeta/ScanListItems, got snap=%d getMeta=%d scan=%d",
				eng.snapCalls.Load(), eng.getMetaCalls.Load(), eng.scanCalls.Load())
		}
	})

	t.Run("concurrent overwrite between live and expired never leaks expired items", func(t *testing.T) {
		clk := newFakeClock(50_000)
		eng := NewMemEngine()
		log := newFakeLog()
		log.blocking = true
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		k := listKey(t, 2, "concurrent-expiry")

		var stopCommit atomic.Bool
		commitDone := make(chan struct{})
		go func() {
			defer close(commitDone)
			for {
				last := stopCommit.Load()
				c := log.commitTo(log.last())
				if err := tbl.Commit(c); err != nil {
					t.Errorf("Commit(%d): %v", c, err)
					return
				}
				if last {
					return
				}
			}
		}()
		defer func() {
			stopCommit.Store(true)
			<-commitDone
		}()

		// Seed initial committed state so readers hit the r == nil engine path.
		mustPush(t, tbl, kvstore.PushReq{
			Key:         k,
			Item:        kvstore.Item{ID: "live", Value: []byte("ok")},
			ExpiresAtMS: 100_000,
		})

		var stop atomic.Bool
		var wg sync.WaitGroup
		errCh := make(chan error, 4)

		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for !stop.Load() {
					items, err := tbl.Peek(bg, k, 0, kvstore.NoMaxSeq)
					if err != nil {
						errCh <- err
						return
					}
					for _, it := range items {
						if it.ID == "expired" {
							errCh <- fmt.Errorf("Peek leaked expired item: %+v", it)
							return
						}
					}
				}
			}()
		}

		for i := range 300 {
			if i%2 == 0 {
				if err := tbl.Clear(bg, k); err != nil {
					t.Fatalf("Clear: %v", err)
				}
				mustPush(t, tbl, kvstore.PushReq{
					Key:         k,
					Item:        kvstore.Item{ID: "expired", Value: []byte("bad")},
					ExpiresAtMS: 49_999,
				})
			} else {
				mustPush(t, tbl, kvstore.PushReq{
					Key:         k,
					Item:        kvstore.Item{ID: "live", Value: []byte("ok")},
					ExpiresAtMS: 100_000,
				})
			}
		}
		stop.Store(true)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}

func TestPeekRangeBoundedDetectsTruncateRecommitABA(t *testing.T) {
	clk := newFakeClock(10_000)
	eng := newAtomicPeekProbeEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := listKey(t, 1, "aba-list")

	// Seed LSN 1 in the engine.
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "e1", Value: []byte("base")}})
	mustCommit(t, tbl, log.last())
	if eng.AppliedLSN() != 1 || tbl.committed.Load() != 1 {
		t.Fatalf("unexpected initial state: applied=%d committed=%d", eng.AppliedLSN(), tbl.committed.Load())
	}

	// Stage LSN 2 and raise the in-memory commit point without applying to the
	// engine so PeekRangeBounded enters the r != nil overlay-merge path.
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "old_overlay", Value: []byte("pre-truncate")}})
	if log.last() != 2 {
		t.Fatalf("log.last() = %d, want 2", log.last())
	}
	tbl.AdvanceCommit(2)
	if eng.AppliedLSN() != 1 || tbl.committed.Load() != 2 {
		t.Fatalf("unexpected pre-ABA state: applied=%d committed=%d", eng.AppliedLSN(), tbl.committed.Load())
	}

	// Pause PeekRangeBounded inside mergeOverlayAndEngine (right after it
	// snapshotted the pre-truncate overlay record and released the stripe lock),
	// then Truncate back to LSN 1 and re-commit a different LSN 2 so tbl.committed
	// returns to the exact same value (2) it had before the Truncate.
	hookRan := false
	eng.beforeScan = func() {
		hookRan = true
		tbl.Truncate(1)
		log.mu.Lock()
		log.committed = 1
		log.mu.Unlock()
		log.truncateTo(1)
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "new_committed", Value: []byte("post-truncate")}})
		if log.last() != 2 {
			t.Errorf("post-truncate log.last() = %d, want 2", log.last())
		}
		mustCommit(t, tbl, 2)
		if got := tbl.committed.Load(); got != 2 {
			t.Errorf("committed after Truncate+re-commit = %d, want 2 (ABA)", got)
		}
	}

	items, trunc, err := tbl.PeekRangeBounded(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil {
		t.Fatalf("PeekRangeBounded: %v", err)
	}
	if trunc {
		t.Fatalf("expected non-truncated result, got trunc=true")
	}
	if !hookRan {
		t.Fatalf("expected ScanListItems hook to run on overlay-merge path")
	}
	if eng.scanCalls.Load() != 1 || eng.snapCalls.Load() != 1 {
		t.Fatalf("expected 1 stale overlay merge scan followed by 1 engine retry, got scan=%d snap=%d",
			eng.scanCalls.Load(), eng.snapCalls.Load())
	}

	gotIDs := make([]string, len(items))
	for i, it := range items {
		gotIDs[i] = it.ID
		if it.ID == "old_overlay" {
			t.Fatalf("PeekRangeBounded returned pre-truncate overlay item %+v in hybrid list %+v", it, items)
		}
	}
	if len(gotIDs) != 2 || gotIDs[0] != "e1" || gotIDs[1] != "new_committed" {
		t.Fatalf("PeekRangeBounded IDs = %v, want [e1 new_committed]", gotIDs)
	}
	if !bytes.Equal(items[1].Value, []byte("post-truncate")) {
		t.Fatalf("item[1].Value = %q, want post-truncate", items[1].Value)
	}
}

func TestPeekRangeBoundedWithVersionMonotonicAcrossClearAndRecreate(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, _, log := newTestTable(t, clk)
	k := listKey(t, 1, "ver-list")

	// Missing list returns version 0.
	items, ver0, trunc, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil || trunc || len(items) != 0 || ver0 != 0 {
		t.Fatalf("missing list = (%v, ver=%d, trunc=%v, err=%v), want empty ver=0", items, ver0, trunc, err)
	}

	// Overlay-only list returns non-zero version.
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "a", Value: []byte("1")}})
	items, ver1, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(items) != 1 || ver1 == 0 {
		t.Fatalf("overlay push 1 = (len=%d, ver=%d, err=%v), want len=1 ver>0", len(items), ver1, err)
	}

	// Engine-only list preserves the exact same version after Commit.
	mustCommit(t, tbl, log.last())
	items, ver1Eng, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(items) != 1 || ver1Eng != ver1 {
		t.Fatalf("engine peek = (len=%d, ver=%d, err=%v), want len=1 ver=%d", len(items), ver1Eng, err, ver1)
	}

	// Merged overlay + engine increments version strictly.
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "b", Value: []byte("2")}})
	items, ver2, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(items) != 2 || ver2 <= ver1 {
		t.Fatalf("merged peek = (len=%d, ver=%d, err=%v), want len=2 ver>%d", len(items), ver2, err, ver1)
	}

	// Clear resets visible version to 0 (both overlay and after commit).
	if err := tbl.Clear(bg, k); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	items, verCleared, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(items) != 0 || verCleared != 0 {
		t.Fatalf("cleared overlay peek = (len=%d, ver=%d, err=%v), want empty ver=0", len(items), verCleared, err)
	}

	// Recreate on overlay cleared-barrier gets a strictly higher version than before Clear.
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "new1", Value: []byte("3")}})
	items, ver3, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, 0, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(items) != 1 || items[0].ID != "new1" || ver3 <= ver2 {
		t.Fatalf("recreated overlay peek = (items=%v, ver=%d, err=%v), want [new1] ver>%d", items, ver3, err, ver2)
	}

	// Empty sequence range on a live list still returns the live version so
	// paginated callers notice version changes even when a page returns 0 items.
	emptyInRange, verEmptyRange, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, items[0].Seq+1, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(emptyInRange) != 0 || verEmptyRange != ver3 {
		t.Fatalf("empty range overlay peek = (len=%d, ver=%d, err=%v), want len=0 ver=%d", len(emptyInRange), verEmptyRange, err, ver3)
	}
	mustCommit(t, tbl, log.last())
	emptyInRangeEng, verEmptyRangeEng, _, err := tbl.PeekRangeBoundedWithVersion(bg, k, 0, items[0].Seq+1, kvstore.NoMaxSeq, 0, 0)
	if err != nil || len(emptyInRangeEng) != 0 || verEmptyRangeEng != ver3 {
		t.Fatalf("empty range engine peek = (len=%d, ver=%d, err=%v), want len=0 ver=%d", len(emptyInRangeEng), verEmptyRangeEng, err, ver3)
	}
}

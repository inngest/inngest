package kvstore

import (
	"bytes"
	"errors"
	"testing"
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

package coldstore

import (
	"cmp"
	"context"
	"math"
	"slices"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
)

func TestGroupItemsMatchesFilteredScan(t *testing.T) {
	ctx := context.Background()
	h := newTestHarness(t, true, 64<<20, coldlog.ReadBufferPoolConfig{MaxNodeBytes: 64 << 20}, func(c *Config) {
		c.DeferAutoSSTFlush = true
	})
	defer h.close()
	const queueID = 7
	base := h.clk.NowMS() + 60_000
	put := func(key, seq, group uint64) {
		t.Helper()
		if _, err := h.store.PutDirectCold(ctx, SpillEntry{
			QueueID:    queueID,
			AtMS:       base + int64(key%50),
			ItemKey:    makeTestItemKey(key),
			EnqueueSeq: seq,
			WALSeq:     seq,
			GroupID:    makeTestGroupID(group),
			Payload:    makePayload(seq, 100),
		}); err != nil {
			t.Fatal(err)
		}
	}
	sortItems := func(items []ColdItem) {
		slices.SortFunc(items, func(a, b ColdItem) int {
			if c := cmp.Compare(a.QueueID, b.QueueID); c != 0 {
				return c
			}
			if c := a.ItemKey.Compare(b.ItemKey); c != 0 {
				return c
			}
			return cmp.Compare(a.EnqueueSeq, b.EnqueueSeq)
		})
	}
	check := func(stage string) {
		t.Helper()
		all, err := h.store.ScanDueOrder(ctx, queueID, math.MaxInt64, 10_000)
		if err != nil {
			t.Fatal(err)
		}
		for group := uint64(1); group <= 5; group++ {
			gid := makeTestGroupID(group)
			var want []ColdItem
			for _, it := range all {
				if it.GroupID == gid {
					want = append(want, it)
				}
			}
			got, err := h.store.GroupItems(ctx, gid)
			if err != nil {
				t.Fatal(err)
			}
			sortItems(want)
			sortItems(got)
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Fatalf("%s: group %d has %d items, want %d", stage, group, len(got), len(want))
			}
		}
	}

	var seq uint64
	for key := uint64(1); key <= 600; key++ {
		seq++
		put(key, seq, key%6) // group 0 means no group
	}
	check("memory")
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	check("index")
	// A newer version in memory with a new EnqueueSeq belongs to its new group.
	for key := uint64(1); key <= 100; key++ {
		if err := h.store.DeleteItem(ctx, queueID, base+int64(key%50), makeTestItemKey(key), key); err != nil {
			t.Fatal(err)
		}
		seq++
		put(key, seq, key%5+1)
	}
	check("memory over index")
	if err := h.store.CancelGroup(ctx, 0, makeTestGroupID(2), seq); err != nil {
		t.Fatal(err)
	}
	for key := uint64(601); key <= 620; key++ {
		seq++
		put(key, seq, 2)
	}
	check("after cancel")
}

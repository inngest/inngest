package coldstore

import (
	"context"
	"math"
	"slices"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/coldlog"
)

func TestScanDueOrderGroupMatchesFilteredScan(t *testing.T) {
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
			QueueID:     queueID,
			AtMS:        base + int64(key%50),
			ItemKey:     makeTestItemKey(key),
			EnqueueSeq:  seq,
			WALSeq:      seq,
			GroupIDHash: group,
			Payload:     makePayload(seq, 100),
		}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stage string) {
		t.Helper()
		all, err := h.store.ScanDueOrder(ctx, queueID, math.MaxInt64, 10_000)
		if err != nil {
			t.Fatal(err)
		}
		for group := uint64(1); group <= 5; group++ {
			var want []ColdItem
			for _, it := range all {
				if it.GroupIDHash == 0 || it.GroupIDHash == group {
					want = append(want, it)
				}
			}
			got, err := h.store.ScanDueOrderGroup(ctx, queueID, group, 10_000)
			if err != nil {
				t.Fatal(err)
			}
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Fatalf("%s: group %d has %d items, want %d", stage, group, len(got), len(want))
			}
			few, err := h.store.ScanDueOrderGroup(ctx, queueID, group, 3)
			if err != nil || !slices.Equal(few, want[:3]) {
				t.Fatalf("%s: group %d with limit 3 = %d items, %v", stage, group, len(few), err)
			}
		}
	}

	var seq uint64
	for key := uint64(1); key <= 600; key++ {
		seq++
		put(key, seq, key%6) // group hash 0 means unknown
	}
	check("memory")
	if _, err := h.store.FlushPendingSST(ctx); err != nil {
		t.Fatal(err)
	}
	check("index")
	// a newer version in memory moves the item to another group.  the old row
	// in the index must not be returned for the old group.
	for key := uint64(1); key <= 100; key++ {
		seq++
		put(key, seq, key%5+1)
	}
	check("memory over index")
	if err := h.store.CancelGroup(ctx, 0, 2, seq); err != nil {
		t.Fatal(err)
	}
	for key := uint64(601); key <= 620; key++ {
		seq++
		put(key, seq, 2)
	}
	check("after cancel")
}

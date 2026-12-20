package main

import (
	"path/filepath"
	"testing"
	"time"
)

func TestLookupAfterReopen(t *testing.T) {
	const n = 2*segmentItems + 1
	for _, mode := range []string{"manifest", "point", "sst", "compact", "schedule"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "index")
			var idx *index
			switch mode {
			case "manifest":
				idx = manifest(path, n, time.Now())
			case "compact":
				idx = compact(path, n, time.Now())
			default:
				idx = disk(dir, n, mode, time.Now())
			}
			defer idx.close()
			if mode == "schedule" {
				return
			}
			for i := range 2 * n {
				var want uint64
				if i < n {
					want = reference(i)
				}
				if got := idx.find(item(i)); got != want {
					t.Fatalf("item %d got %x want %x", i, got, want)
				}
			}
			relocate(idx, n, 5, []int{0, segmentItems - 1, segmentItems, segmentItems + 1, n - 1})
		})
	}
}

func TestFilters(t *testing.T) {
	const n = 3*segmentItems + 1
	global, parts := filters(n)
	for i := range n {
		if !global.probe(item(i), false) || !parts[i/segmentItems].probe(item(i), false) {
			t.Fatalf("filter missed item %d", i)
		}
	}
}

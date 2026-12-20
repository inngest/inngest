package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLargeManifestMiss(t *testing.T) {
	if os.Getenv("LOOKUP_STRESS") != "1" {
		t.Skip("set LOOKUP_STRESS=1 for the 100M index with 3 GiB of scratch space")
	}
	const n, count = 100_000_000, 10_000
	idx := manifest(filepath.Join(t.TempDir(), "exact"), n, time.Now())
	defer idx.close()
	fmt.Printf("items=%d segments=%d index_written_bytes=%d resident_array_bytes=%d\n", n, (n+segmentItems-1)/segmentItems, idx.written, idx.memory)
	benchmark("negative_exact", count, func(i int) { verify(idx, item(n+i), 0) })
	fmt.Printf("segment_filter_checks=%d exact_segment_reads=%d\n", idx.checks, idx.candidates)
}

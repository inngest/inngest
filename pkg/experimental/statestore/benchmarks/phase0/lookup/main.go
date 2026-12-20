package main

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

func reportBuild(start time.Time, n int) {
	elapsed := time.Since(start)
	fmt.Printf("build=%v items/s=%.0f ", elapsed, float64(n)/elapsed.Seconds())
}

func benchmark(name string, count int, f func(int)) {
	times := make([]int64, count)
	start := time.Now()
	for i := range times {
		t := time.Now()
		f(i)
		times[i] = time.Since(t).Nanoseconds()
	}
	elapsed := time.Since(start)
	slices.Sort(times)
	fmt.Printf("%-20s n=%d ops/s=%.0f ns_p50=%d ns_p99=%d\n", name, count, float64(count)/elapsed.Seconds(), times[(count-1)/2], times[(count*99-1)/100])
}

func verify(idx *index, k key, want uint64) {
	if got := idx.find(k); got != want {
		panic(fmt.Sprintf("key=%x have=%d want=%d", k, got, want))
	}
}

func fanout(n, count int) {
	begin := time.Now()
	g, parts := filters(n)
	reportBuild(begin, n)
	fmt.Printf("segments=%d\n", len(parts))
	positive, candidates := 0, 0
	benchmark("negative", count, func(i int) {
		k := item(n + i)
		if g.probe(k, false) {
			positive++
			for _, p := range parts {
				if p.probe(k, false) {
					candidates++
				}
			}
		}
	})
	fmt.Printf("global_false_positives=%d candidates=%d", positive, candidates)
	if positive > 0 {
		fmt.Printf(" candidates_per_global_hit=%.2f", float64(candidates)/float64(positive))
	}
	fmt.Println()
}

func run(mode string, n, count int) {
	fmt.Printf("\n=== %s n=%d ===\n", mode, n)
	if mode == "fanout" {
		fanout(n, count)
		return
	}
	dir, err := os.MkdirTemp("", "coldlookup")
	check(err)
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "index")
	begin := time.Now()
	var idx *index
	switch mode {
	case "manifest":
		idx = manifest(file, n, begin)
	case "compact":
		idx = compact(file, n, begin)
	case "point", "sst", "schedule":
		idx = disk(dir, n, mode, begin)
	default:
		panic("unknown mode " + mode)
	}
	defer idx.close()
	fmt.Printf("index_written_bytes=%d index_bytes_per_item=%.2f", idx.written, float64(idx.written)/float64(n))
	if idx.memory >= 0 {
		fmt.Printf(" resident_array_bytes=%d", idx.memory)
	}
	fmt.Println()
	if mode == "schedule" {
		return
	}
	rng := rand.New(rand.NewPCG(234, 456))
	ids := make([]int, count)
	for i := range ids {
		ids[i] = rng.IntN(n)
	}
	benchmark("miss", count, func(i int) { verify(idx, item(n+i), 0) })
	fmt.Printf("segment_filter_checks=%d exact_segment_reads=%d\n", idx.checks, idx.candidates)
	idx.checks, idx.candidates = 0, 0
	benchmark("duplicate_probe", count, func(i int) {
		id := ids[i]
		verify(idx, item(id), reference(id))
	})
	fmt.Printf("segment_filter_checks=%d exact_segment_reads=%d\n", idx.checks, idx.candidates)

	cancel := make(map[key]bool, count)
	benchmark("cancel_overlay", count, func(i int) {
		id := ids[i]
		k := item(id)
		verify(idx, k, reference(id))
		cancel[k] = true
	})
	// the delta shadows immutable entries.  a failed cancellation check would allow delivery of a canceled job.
	lookup := func(k key) uint64 {
		if cancel[k] {
			return 0
		}
		return idx.find(k)
	}
	for k := range cancel {
		if lookup(k) != 0 {
			panic("cancel did not hide item")
		}
	}
	fmt.Printf("distinct_canceled=%d\n", len(cancel))
	relocate(idx, n, count, ids)
}

func main() {
	n := flag.Int("items", 250000, "cold items")
	samples := flag.Int("samples", 10000, "lookups per test")
	modes := flag.String("modes", "manifest,point,sst,compact,schedule", "comma-separated list, or fanout for Bloom-only tests")
	flag.Parse()
	if *n <= 0 || *n > 1<<30 || *samples <= 0 {
		panic("invalid sizes")
	}
	fmt.Printf("%s %s/%s GOMAXPROCS=%d item_bytes=%d segment_items=%d\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0), itemBytes, segmentItems)
	for _, mode := range strings.Split(*modes, ",") {
		runtime.GC()
		run(mode, *n, *samples)
	}
	fmt.Println("Errors=0 VIOL=0")
}

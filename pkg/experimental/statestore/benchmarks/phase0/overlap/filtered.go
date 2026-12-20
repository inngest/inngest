package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/hybrid/point"
)

// the one byte key cannot match a 16 byte item ID.  flush it after the data
// so the next process can reject a filter for a different set of keys.
var bloomKey = []byte{0}

func saveFilter(dir string, db *pebble.DB, p point.Position, f point.Filter) uint64 {
	check(db.Flush())
	b, err := json.Marshal(p)
	check(err)
	check(db.Set(bloomKey, b, pebble.NoSync))
	check(db.Flush())
	start := time.Now()
	n := f.Save(filepath.Join(dir, "filter"), p)
	fmt.Printf("filter_checkpoint=%d filter_bytes=%d save_ms=%.3f\n", p.Through, n, float64(time.Since(start))/1e6)
	return uint64(n)
}

func loadFilter(dir string, db *pebble.DB, capacity int) point.Filter {
	b, c, err := db.Get(bloomKey)
	if err == pebble.ErrNotFound {
		return nil
	}
	check(err)
	defer c.Close()
	var p point.Position
	if json.Unmarshal(b, &p) != nil || p.Capacity != capacity {
		return nil
	}
	f, through := point.Load(filepath.Join(dir, "filter"), p)
	if through != p.Through {
		return nil
	}
	return f
}

func filteredQuery(label string, w point.Workload, moves int, f point.Filter, db *pebble.DB) {
	before := db.Metrics().BlockCache
	gets := 0
	w.Probe(label, moves, f, func(i int) point.Key { return item(i) }, func(k point.Key) uint64 {
		gets++
		value, c, err := db.Get(k[:])
		if err == pebble.ErrNotFound {
			return 0
		}
		check(err)
		v := be.Uint64(value)
		check(c.Close())
		return v
	}, func() {
		after := db.Metrics().BlockCache
		fmt.Printf("gets=%d block_cache_hits=%d block_cache_misses=%d\n", gets, after.Hits-before.Hits, after.Misses-before.Misses)
		before = after
		gets = 0
	})
}

func runFiltered(n, segments, probes int) {
	w := point.New(n, probes)
	dir, err := os.MkdirTemp("", "point-sst-")
	check(err)
	defer os.RemoveAll(dir)
	fmt.Printf("base=%d chunk=%d waves=%d final=%d probes=%d segments_per_sst=%d cache_B=%d\n", n, w.Chunk, point.Waves, w.Total, probes, segments, cacheBytes)
	p := point.Initial(w.Total)
	db := open(dir)
	var tableBytes uint64
	accountTables := func() {
		for _, level := range db.Metrics().Levels {
			tableBytes += level.TableBytesIngested + level.TableBytesFlushed + level.TableBytesCompacted
		}
	}
	cpu, _ := usage()
	t := &tracker{start: time.Now(), cpu: cpu}
	f := point.NewFilter(w.Total)
	build(dir, db, t, n, segments, false)
	for i := range n {
		f.Add(item(i))
	}
	filterBytes := saveFilter(dir, db, p, f)
	settle(db, t)
	t.report(db, "filtered_base", n, n*24)

	reopen := func(label string) {
		accountTables()
		check(db.Close())
		f = nil
		runtime.GC()
		start := time.Now()
		db = open(dir)
		f = loadFilter(dir, db, w.Total)
		if f == nil {
			panic("missing filter")
		}
		fmt.Printf("restart=%s through=%d open_ms=%.3f\n", label, p.Through, float64(time.Since(start))/1e6)
	}
	reopen("base")
	for stage, label := range []string{"inserts", "moves"} {
		cpu, _ = usage()
		t = &tracker{start: time.Now(), cpu: cpu}
		if stage == 0 {
			// invalidate the old snapshot before ingesting IDs absent from its bit set.
			check(db.Delete(bloomKey, pebble.NoSync))
			check(db.Flush())
		}
		buf := make([]row, min(w.Chunk, segments*segmentItems))
		for wave := range point.Waves {
			for lo := 0; lo < w.Chunk; lo += len(buf) {
				rows := buf[:min(len(buf), w.Chunk-lo)]
				for j := range rows {
					i := w.Index(stage*point.Waves+wave, lo+j)
					k := item(i)
					rows[j] = row{k, w.Ref(i, stage*point.Waves)}
					if stage == 0 {
						f.Add(k)
					}
				}
				ingest(db, filepath.Join(dir, "wave.sst"), rows, false)
				t.sample(db)
			}
		}
		check(db.Flush())
		if stage == 0 {
			p.Through = point.Waves
			filterBytes += saveFilter(dir, db, p, f)
		}
		settle(db, t)
		t.report(db, label, point.Waves*w.Chunk, point.Waves*w.Chunk*24)
		reopen(label)
		filteredQuery(label, w, stage*point.Waves, f, db)
	}
	it, err := db.NewIter(nil)
	check(err)
	count := 0
	for ok := it.First(); ok; ok = it.Next() {
		if len(it.Key()) == 1 {
			continue
		}
		ref := be.Uint64(it.Value())
		i := (int((ref&^point.Moved)>>32)-1)*segmentItems + int(uint32(ref))/1229
		if i < 0 || i >= w.Total || item(i) != key(it.Key()) || ref != w.Ref(i, point.Waves) || !f.MayContain(item(i)) {
			panic("bad item after reopen")
		}
		count++
	}
	check(it.Error())
	check(it.Close())
	accountTables()
	check(db.Close())
	if count != w.Total {
		panic("wrong item count")
	}
	cpu, rss := usage()
	fmt.Printf("verified_rows=%d total_cpu_s=%.3f peak_rss_B=%d table_B=%d bloom_B=%d direct_written_B=%d errors=0\n", count, cpu, rss, tableBytes, filterBytes, tableBytes+filterBytes)
}

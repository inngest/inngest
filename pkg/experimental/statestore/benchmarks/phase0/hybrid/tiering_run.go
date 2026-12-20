package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/hybrid/point"
)

// the copied payload segments retain their slot offsets.  a packed segment
// with new offsets would need a different translation for each moved item.
func moveSegments(dir string, w point.Workload) {
	m := start()
	var cost int
	var data []byte
	for wave := range point.Waves {
		for j := 0; j < w.Chunk; j += segmentItems {
			id := w.Index(point.Waves+wave, j)
			data = be.AppendUint32(data, uint32(reference(id)>>32))
			data = be.AppendUint32(data, uint32(w.Ref(id, point.Waves)>>32))
		}
		cost += point.Publish(filepath.Join(dir, "segments"), data)
	}
	m.report("indirect_moves", point.Waves*w.Chunk, uint64(cost))
}

func loadSegments(dir string, w point.Workload) map[uint32]uint32 {
	b, err := os.ReadFile(filepath.Join(dir, "segments"))
	check(err)
	if len(b) != 8*point.Waves*w.Chunk/segmentItems {
		panic("partial segment table")
	}
	m := make(map[uint32]uint32)
	for i := 0; i < len(b); i += 8 {
		m[be.Uint32(b[i:])] = be.Uint32(b[i+4:])
	}
	return m
}

func (t *tiered) queries(label string, w point.Workload, moves int, segments map[uint32]uint32) {
	p := probe{buffer: make([]byte, 32<<10)}
	translations := 0
	w.Probe(label, moves, t.filter, func(i int) point.Key { return item(i) }, func(k point.Key) uint64 {
		v := t.exact(k, &p)
		if segments != nil && v != 0 {
			translations++
			if s, ok := segments[uint32(v>>32)]; ok {
				v = uint64(s)<<32 | uint64(uint32(v))
			}
		}
		return v
	}, func() {
		fmt.Printf("files=%d preads=%d requested_B=%d fallbacks=%d translations=%d\n", p.passes, p.reads, p.bytes, p.fallback, translations)
		p = probe{buffer: p.buffer}
		translations = 0
	})
}

func (t *tiered) wave(dir string, w point.Workload, wave int, cost *writes) {
	batch := make(rows, w.Chunk)
	for j := range batch {
		i := w.Index(wave, j)
		k := item(i)
		copy(batch[j][:16], k[:])
		be.PutUint64(batch[j][16:], w.Ref(i, point.Waves))
		if wave < point.Waves {
			t.filter.Add(k)
		}
	}
	insertRun(dir, &t.catalog, batch, cost)
}

func runTiers(w point.Workload) {
	dir, err := os.MkdirTemp("", "hybrid-point-")
	check(err)
	defer os.RemoveAll(dir)
	fmt.Printf("base=%d chunk=%d waves=%d final=%d probes=%d window=32768\n", w.Base, w.Chunk, point.Waves, w.Total, w.Samples)
	path := filepath.Join(dir, "filter")
	m := start()
	c := catalog{Position: point.Initial(w.Total), Base: w.Base}
	check(os.Mkdir(c.base(dir), 0700))
	build(c.base(dir), w.Base)
	f := point.NewFilter(w.Total)
	for i := range w.Base {
		f.Add(item(i))
	}
	cost := writes{Initial: 2 * w.Base * rowBytes, Metadata: publishCatalog(dir, c), Filter: f.Save(path, c.Position)}
	cost.report(m, "filtered_base", w.Base)
	total := cost.total()
	f = nil

	reopen := func(label string) *tiered {
		runtime.GC()
		stamp := start()
		t := openTiers(dir)
		stamp.report("open_"+label, t.Base, 0)
		return t
	}

	t := reopen("base")
	if t.filter == nil {
		panic("base Bloom mismatch")
	}
	m = start()
	cost = writes{}
	for wave := range point.Waves {
		t.wave(dir, w, wave, &cost)
	}
	cost.report(m, "inserts", w.Chunk*point.Waves)
	total += cost.total()
	t.close()
	t = reopen("insert_replay")
	if t.filter == nil || t.replayed != w.Chunk*point.Waves*rowBytes {
		panic("missing insertion replay")
	}
	t.queries("inserts", w, 0, nil)
	m = start()
	saved := t.filter.Save(path, t.Position)
	m.report("snapshot", w.Total, uint64(saved))
	total += uint64(saved)
	t.close()

	moveSegments(dir, w)
	t = reopen("indirect_moves")
	m = start()
	table := loadSegments(dir, w)
	m.report("indirect_map_open", len(table), 0)
	t.queries("indirect_moves", w, point.Waves, table)
	t.close()

	// the reference update experiment starts at the same insert checkpoint.
	// its exact lookups do not consult the segment table.
	t = reopen("insert_checkpoint")
	cost = writes{}
	m = start()
	for wave := point.Waves; wave < 2*point.Waves-1; wave++ {
		t.wave(dir, w, wave, &cost)
	}
	cost.report(m, "moves_first_seven", w.Chunk*(point.Waves-1))
	t.close()
	t = reopen("max_runs")
	if len(t.files) != 4 {
		panic("expected four live runs")
	}
	t.queries("max_runs", w, point.Waves-1, nil)
	m = start()
	last := writes{}
	t.wave(dir, w, 2*point.Waves-1, &last)
	last.report(m, "moves_last", w.Chunk)
	total += cost.total() + last.total()
	fmt.Printf("moves_written_B=%d moves_logical_B=%d moves_wa=%.4f\n", cost.total()+last.total(), w.Chunk*point.Waves*rowBytes, float64(cost.total()+last.total())/float64(w.Chunk*point.Waves*rowBytes))
	t.close()
	t = reopen("moves")
	t.queries("moves", w, point.Waves, nil)
	c = t.catalog
	t.close()

	m = start()
	cost = writes{}
	compactBase(dir, c, &cost)
	cost.report(m, "compact", w.Total)
	total += cost.total()
	t = reopen("stale_generation")
	if t.filter != nil {
		panic("stale filter trusted")
	}
	t.queries("exact_fallback", w, point.Waves, nil)
	m = start()
	t.rebuild()
	saved = t.filter.Save(path, t.Position)
	total += uint64(saved)
	m.report("rebuild", w.Total, uint64(saved))
	t.close()
	t = reopen("compact")
	if t.filter == nil {
		panic("missing rebuilt filter")
	}
	t.queries("compact", w, point.Waves, nil)
	count := 0
	buf := make([]byte, rowBytes*8192)
	for p := range t.base {
		var prev key
		scan(t.base[p].f, buf, func(k key, ref uint64) {
			i := (int((ref&^point.Moved)>>32)-1)*segmentItems + int(uint32(ref))/itemBytes
			if i < 0 || i >= w.Total || item(i) != k || ref != w.Ref(i, point.Waves) || int(k[0]) != p || !t.filter.MayContain(k) || be.Uint64(k[:]) <= be.Uint64(prev[:]) {
				panic("invalid final row")
			}
			count++
			prev = k
		})
	}
	t.close()
	if count != w.Total {
		panic("wrong final row count")
	}
	cpu, rss := usage()
	fmt.Printf("verified_rows=%d total_cpu_s=%.3f peak_rss_B=%d direct_written_B=%d errors=0\n", count, cpu, rss, total)
}

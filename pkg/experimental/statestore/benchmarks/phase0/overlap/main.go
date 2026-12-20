package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
)

const (
	segmentItems = (4 << 20) / 1229
	deadline     = 1800000000000
	cacheBytes   = 128 << 20
)

var be = binary.BigEndian

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func mix(v uint64) uint64 {
	v += 0x9e3779b97f4a7c15
	v = (v ^ (v >> 30)) * 0xbf58476d1ce4e5b9
	v = (v ^ (v >> 27)) * 0x94d049bb133111eb
	return v ^ (v >> 31)
}

type key [16]byte

func item(i int) (k key) {
	be.PutUint64(k[:], mix(uint64(i)))
	be.PutUint64(k[8:], mix(uint64(i)^0xa713d84b0e))
	return k
}

func reference(i int) uint64 {
	return uint64(i/segmentItems+1)<<32 | uint64(i%segmentItems*1229)
}

type row struct {
	k   key
	ref uint64
}

func entries(r row, visit func([]byte, []byte), schedule bool) {
	var value [8]byte
	be.PutUint64(value[:], r.ref)
	if !schedule {
		visit(r.k[:], value[:])
		return
	}
	var order [32]byte
	copy(order[:8], r.k[:8])
	be.PutUint64(order[8:], deadline)
	copy(order[16:], r.k[:])
	visit(order[:], value[:])
	var due [16]byte
	be.PutUint64(due[:], deadline)
	copy(due[8:], r.k[:8])
	visit(due[:], nil)
}

func open(dir string) *pebble.DB {
	return openWithListener(dir, nil)
}

func openWithListener(dir string, listener *pebble.EventListener) *pebble.DB {
	c := pebble.NewCache(cacheBytes)
	defer c.Unref()
	opt := &pebble.Options{EventListener: listener, Cache: c, DisableWAL: true, MemTableSize: 4 << 20, L0CompactionThreshold: 6, L0CompactionFileThreshold: 64}
	opt.EnsureDefaults()
	opt.Experimental.L0CompactionConcurrency = 6
	for i := range opt.Levels {
		opt.Levels[i].Compression = func() *sstable.CompressionProfile { return sstable.NoCompression }
		opt.Levels[i].FilterPolicy = bloom.FilterPolicy(10)
	}
	db, err := pebble.Open(filepath.Join(dir, "db"), opt)
	check(err)
	return db
}

func ingest(db *pebble.DB, path string, rows []row, schedule bool) {
	slices.SortFunc(rows, func(a, b row) int { return bytes.Compare(a.k[:], b.k[:]) })
	f, err := vfs.Default.Create(path, vfs.WriteCategoryUnspecified)
	check(err)
	opt := &pebble.Options{}
	opt.EnsureDefaults()
	opt.Levels[0].Compression = func() *sstable.CompressionProfile { return sstable.NoCompression }
	opt.Levels[0].FilterPolicy = bloom.FilterPolicy(10)
	w := sstable.NewWriter(objstorageprovider.NewFileWritable(f), opt.MakeWriterOptions(0, db.TableFormat()))
	var due [16]byte
	var order [32]byte
	var value [8]byte
	be.PutUint64(due[:], deadline)
	be.PutUint64(order[8:], deadline)
	j := 0
	// every queue has one deadline.  merge the two ordered key sets to produce one SST.
	for _, r := range rows {
		be.PutUint64(value[:], r.ref)
		if !schedule {
			check(w.Set(r.k[:], value[:]))
			continue
		}
		copy(order[:8], r.k[:8])
		copy(order[16:], r.k[:])
		for j < len(rows) {
			copy(due[8:], rows[j].k[:8])
			if bytes.Compare(due[:], order[:]) > 0 {
				break
			}
			check(w.Set(due[:], nil))
			j++
		}
		check(w.Set(order[:], value[:]))
	}
	if schedule {
		for ; j < len(rows); j++ {
			copy(due[8:], rows[j].k[:8])
			check(w.Set(due[:], nil))
		}
	}
	check(w.Close())
	check(db.Ingest(context.Background(), []string{path}))
}

func usage() (float64, int64) {
	var r syscall.Rusage
	check(syscall.Getrusage(syscall.RUSAGE_SELF, &r))
	rss := r.Maxrss
	if runtime.GOOS == "linux" {
		rss *= 1024
	}
	return float64(r.Utime.Nano()+r.Stime.Nano()) / 1e9, rss
}

type tracker struct {
	debt, disk uint64
	l0         int32
	start      time.Time
	cpu        float64
}

func (t *tracker) sample(db *pebble.DB) *pebble.Metrics {
	m := db.Metrics()
	t.debt = max(t.debt, m.Compact.EstimatedDebt)
	t.disk = max(t.disk, m.DiskSpaceUsage())
	t.l0 = max(t.l0, m.Levels[0].Sublevels)
	return m
}

func (t *tracker) report(db *pebble.DB, phase string, n, logical int) {
	m := t.sample(db)
	var f, i, c uint64
	for _, l := range m.Levels {
		f += l.TableBytesFlushed
		i += l.TableBytesIngested
		c += l.TableBytesCompacted
	}
	cpu, rss := usage()
	wall := time.Since(t.start).Seconds()
	fmt.Printf("phase=%s elapsed_s=%.3f cpu_s=%.3f items_per_s=%.0f logical_B=%d ingested_B=%d flushed_B=%d compacted_B=%d write_amp=%.3f debt_B=%d max_debt_B=%d l0=%d max_l0=%d compactions=%d active=%d disk_B=%d max_disk_B=%d peak_rss_B=%d\n", phase, wall, cpu-t.cpu, float64(n)/wall, logical, i, f, c, float64(i+f+c)/float64(logical), m.Compact.EstimatedDebt, t.debt, m.Levels[0].Sublevels, t.l0, m.Compact.Count, m.Compact.NumInProgress, m.DiskSpaceUsage(), t.disk, rss)
}

func settle(db *pebble.DB, t *tracker) {
	until := time.Now().Add(2 * time.Minute)
	idle := 0
	for time.Now().Before(until) && idle < 3 {
		time.Sleep(100 * time.Millisecond)
		if t.sample(db).Compact.NumInProgress == 0 {
			idle++
		} else {
			idle = 0
		}
	}
}

func build(dir string, db *pebble.DB, t *tracker, n, segments int, schedule bool) {
	chunk := segments * segmentItems
	if chunk == 0 {
		chunk = 512
	}
	buffer := make([]row, min(n, chunk))
	next := n / 10
	for lo := 0; lo < n; lo += chunk {
		rows := buffer[:min(n-lo, chunk)]
		for i := range rows {
			rows[i] = row{item(lo + i), reference(lo + i)}
		}
		if segments > 0 {
			ingest(db, filepath.Join(dir, "new.sst"), rows, schedule)
		} else {
			batch := db.NewBatch()
			for _, r := range rows {
				entries(r, func(k, v []byte) { check(batch.Set(k, v, nil)) }, schedule)
			}
			check(batch.Commit(pebble.NoSync))
			check(batch.Close())
		}
		if segments > 0 || lo%65536 == 0 {
			t.sample(db)
		}
		if lo+len(rows) >= next {
			fmt.Printf("items=%d elapsed_s=%.3f disk_B=%d\n", lo+len(rows), time.Since(t.start).Seconds(), t.sample(db).DiskSpaceUsage())
			next += max(1, n/10)
		}
	}
	check(db.Flush())
}

func relocation(db *pebble.DB, n int, t *tracker) int {
	mutations := 0
	for start := 0; start < n; start += 51200 {
		batch := db.NewBatch()
		for i := start; i < min(start+51200, n); i += 100 {
			k := item(i)
			if i%500 == 0 {
				check(batch.Delete(k[:], nil))
				mutations += 16
			} else {
				var val [8]byte
				be.PutUint64(val[:], reference(i)^(1<<63))
				check(batch.Set(k[:], val[:], nil))
				mutations += 24
			}
		}
		check(batch.Commit(pebble.NoSync))
		check(batch.Close())
		if start%1024000 == 0 {
			t.sample(db)
		}
	}
	check(db.Flush())
	return mutations
}

func lookup(db *pebble.DB, k []byte, v []byte, found bool) time.Duration {
	start := time.Now()
	got, closer, err := db.Get(k)
	elapsed := time.Since(start)
	if !found && err == pebble.ErrNotFound {
		return elapsed
	}
	check(err)
	if !found || !bytes.Equal(got, v) {
		panic(fmt.Sprintf("key %x got %x expected %x found %v", k, got, v, found))
	}
	check(closer.Close())
	return elapsed
}

var forced = flag.String("forced", "", "file of absent 16-byte IDs selected by a separate global Bloom filter")

func probe(db *pebble.DB, n, probes int, schedule, updated bool) {
	rng := rand.New(rand.NewPCG(234, 456))
	for _, miss := range []bool{true, false} {
		times := make([]time.Duration, 0, probes)
		for i := range probes {
			id := n + i
			if !miss {
				id = rng.IntN(n)
			}
			r := row{item(id), reference(id)}
			if !miss && updated && id%100 == 0 {
				r.ref ^= 1 << 63
			}
			entries(r, func(k, v []byte) {
				ok := !miss && !(updated && id%500 == 0)
				d := lookup(db, k, v, ok)
				if len(k) != 16 || !schedule {
					times = append(times, d)
				}
			}, schedule)
		}
		slices.Sort(times)
		fmt.Printf("probe_missing=%t updated=%t probes=%d p50_ns=%d p99_ns=%d\n", miss, updated, probes, times[len(times)/2], times[(len(times)*99-1)/100])
	}
	if !schedule && *forced != "" {
		absent, err := os.ReadFile(*forced)
		check(err)
		if len(absent) != probes*16 {
			panic("unexpected forced miss count")
		}
		times := make([]time.Duration, probes)
		for i := range probes {
			times[i] = lookup(db, absent[i*16:i*16+16], nil, false)
		}
		slices.Sort(times)
		fmt.Printf("probe_forced_absent=true updated=%t probes=%d p50_ns=%d p99_ns=%d\n", updated, probes, times[len(times)/2], times[(len(times)*99-1)/100])
	}
}

func run(n, segments, probes int, schedule bool) {
	dir, err := os.MkdirTemp("", "pebble-overlap-")
	check(err)
	defer os.RemoveAll(dir)
	fmt.Printf("go=%s os=%s cores=%d n=%d schedule=%t segments_per_sst=%d items_per_segment=%d cache_B=%d go_limit_B=%d\n", runtime.Version(), runtime.GOOS, runtime.GOMAXPROCS(0), n, schedule, segments, segmentItems, cacheBytes, debug.SetMemoryLimit(-1))
	db := open(dir)
	cpu, _ := usage()
	t := &tracker{start: time.Now(), cpu: cpu}
	logical := 24 * n
	expected := n
	if schedule {
		logical = 56 * n
		expected *= 2
	}
	build(dir, db, t, n, segments, schedule)
	t.report(db, "flushed", n, logical)
	settle(db, t)
	t.report(db, "settled", n, logical)
	check(db.Close())
	start := time.Now()
	db = open(dir)
	fmt.Printf("open_ms=%.3f\n", float64(time.Since(start))/1e6)
	probe(db, n, probes, schedule, false)
	if !schedule {
		cpu, _ = usage()
		t = &tracker{start: time.Now(), cpu: cpu}
		extra := relocation(db, n, t)
		expected -= (n + 499) / 500
		t.report(db, "delta_flush", (n+99)/100, extra)
		settle(db, t)
		t.report(db, "delta_settled", (n+99)/100, extra)
		check(db.Close())
		start = time.Now()
		db = open(dir)
		fmt.Printf("reopen_delta_ms=%.3f\n", float64(time.Since(start))/1e6)
		probe(db, n, probes, schedule, true)
	}
	it, err := db.NewIter(nil)
	check(err)
	count := 0
	for ok := it.First(); ok; ok = it.Next() {
		count++
	}
	check(it.Error())
	check(it.Close())
	check(db.Close())
	if count != expected {
		panic(fmt.Sprintf("expected %d got %d", expected, count))
	}
	cpu, rss := usage()
	fmt.Printf("verified_rows=%d total_cpu_s=%.3f peak_rss_B=%d errors=0\n", count, cpu, rss)
}
func main() {
	n := flag.Int("n", 100000, "items")
	seg := flag.Int("segments", 128, "segments per SST or zero for 512-item batches")
	probes := flag.Int("probes", 10000, "probes")
	schedule := flag.Bool("schedule", false, "store two scheduling keys per item")
	filtered := flag.Bool("point-bloom", false, "compare inserts and whole segment moves with the shared global filter")
	flag.Parse()
	if *n < 1 || *probes < 1 || *seg < 0 || *seg > 512 {
		panic("invalid arguments")
	}
	if *filtered {
		if *schedule || *seg == 0 {
			panic("point-bloom needs point SSTs")
		}
		runFiltered(*n, *seg, *probes)
		return
	}
	run(*n, *seg, *probes, *schedule)
}

package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/bloom"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
)

const (
	itemBytes    = 1229
	segmentItems = (4 << 20) / itemBytes
	rowBytes     = 24
)

type key [16]byte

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

func item(i int) (k key) {
	be.PutUint64(k[:], mix(uint64(i)))
	be.PutUint64(k[8:], mix(uint64(i)^0xa713d84b0e))
	return k
}

func reference(i int) uint64 {
	return uint64(i/segmentItems+1)<<32 | uint64(i%segmentItems*itemBytes)
}

type rows []byte

func (r rows) Len() int           { return len(r) / rowBytes }
func (r rows) at(i int) []byte    { return r[i*rowBytes : (i+1)*rowBytes] }
func (r rows) Less(i, j int) bool { return bytes.Compare(r.at(i)[:16], r.at(j)[:16]) < 0 }
func (r rows) Swap(i, j int) {
	a, b := (*[rowBytes]byte)(r.at(i)), (*[rowBytes]byte)(r.at(j))
	*a, *b = *b, *a
}
func (r rows) find(k key) uint64 {
	pos := sort.Search(r.Len(), func(i int) bool { return bytes.Compare(r.at(i)[:16], k[:]) >= 0 })
	if pos < r.Len() && bytes.Equal(r.at(pos)[:16], k[:]) {
		return be.Uint64(r.at(pos)[16:])
	}
	return 0
}

func sorted(first, n int) rows {
	b := make(rows, n*rowBytes)
	for i := range n {
		k := item(first + i)
		copy(b.at(i), k[:])
		be.PutUint64(b.at(i)[16:], reference(first+i))
	}
	sort.Sort(b)
	return b
}

type filter []uint64

func makeFilter(n int) filter { return make(filter, (10*n+63)/64) }
func (f filter) probe(k key, add bool) bool {
	a, b := be.Uint64(k[:]), be.Uint64(k[8:])|1
	for range 4 {
		pos := a % uint64(64*len(f))
		mask := uint64(1) << (pos % 64)
		if add {
			f[pos/64] |= mask
		} else if f[pos/64]&mask == 0 {
			return false
		}
		a += b
	}
	return true
}

type index struct {
	find               func(key) uint64
	close              func()
	memory             int
	written            uint64
	candidates, checks int
}

// filters rebuilds both levels from the same IDs.  the first level rejects absent IDs before the segment scan.
func filters(n int) (filter, []filter) {
	g := makeFilter(n)
	parts := make([]filter, (n+segmentItems-1)/segmentItems)
	for p := range parts {
		start := p * segmentItems
		parts[p] = makeFilter(min(segmentItems, n-start))
		for i := start; i < min(start+segmentItems, n); i++ {
			k := item(i)
			g.probe(k, true)
			parts[p].probe(k, true)
		}
	}
	return g, parts
}

func manifest(path string, n int, begin time.Time) *index {
	f, err := os.Create(path)
	check(err)
	dir := path + ".segments"
	db, err := pebble.Open(dir, opts())
	check(err)
	for start := 0; start < n; start += segmentItems {
		b := sorted(start, min(segmentItems, n-start))
		_, err = f.Write(b)
		check(err)
		part := makeFilter(b.Len())
		for i := range b.Len() {
			part.probe(key(b.at(i)[:16]), true)
		}
		data := make([]byte, len(part)*8+16)
		be.PutUint64(data, uint64(start*rowBytes))
		be.PutUint64(data[8:], uint64(len(b)))
		for i, v := range part {
			be.PutUint64(data[16+8*i:], v)
		}
		var k [8]byte
		be.PutUint64(k[:], uint64(start/segmentItems))
		check(db.Set(k[:], data, pebble.NoSync))
	}
	check(db.Flush())
	written := pebbleWrites(db)
	check(db.Close())
	check(f.Sync())
	check(f.Close())
	reportBuild(begin, n)
	start := time.Now()
	db, err = pebble.Open(dir, opts())
	check(err)
	f2, err := os.Open(path)
	check(err)
	g := makeFilter(n)
	parts := make([]filter, (n+segmentItems-1)/segmentItems)
	scratch := make(rows, segmentItems*rowBytes)
	mem := len(g) * 8
	read := func(p int) rows {
		buf := scratch[:rowBytes*min(segmentItems, n-p*segmentItems)]
		_, err := f2.ReadAt(buf, int64(p*segmentItems*rowBytes))
		check(err)
		return buf
	}
	for p := range parts {
		b := read(p)
		parts[p] = makeFilter(b.Len())
		mem += len(parts[p]) * 8
		var id [8]byte
		be.PutUint64(id[:], uint64(p))
		data, c, err := db.Get(id[:])
		check(err)
		if int(be.Uint64(data)) != p*rowBytes*segmentItems || int(be.Uint64(data[8:])) != len(b) {
			panic("bad manifest range")
		}
		for j := range parts[p] {
			parts[p][j] = be.Uint64(data[16+8*j:])
		}
		check(c.Close())
		for i := range b.Len() {
			k := key(b.at(i)[:16])
			g.probe(k, true)
		}
	}
	check(db.Close())
	fmt.Printf("reopen_and_rebuild=%v ", time.Since(start))
	idx := &index{memory: mem, written: written + uint64(n)*rowBytes, close: func() { check(f2.Close()) }}
	idx.find = func(k key) uint64 {
		if !g.probe(k, false) {
			return 0
		}
		for p, f := range parts {
			idx.checks++
			if f.probe(k, false) {
				idx.candidates++
				if v := read(p).find(k); v != 0 {
					return v
				}
			}
		}
		return 0
	}
	return idx
}

func compact(path string, n int, begin time.Time) *index {
	f, err := os.Create(path)
	check(err)
	_, err = f.Write(sorted(0, n))
	check(err)
	check(f.Sync())
	check(f.Close())
	reportBuild(begin, n)
	start := time.Now()
	buf, err := os.ReadFile(path)
	check(err)
	b := rows(buf)
	g := makeFilter(n)
	var prefix [65537]uint32
	for i := range n {
		k := key(b.at(i)[:16])
		g.probe(k, true)
		prefix[int(be.Uint16(k[:]))+1]++
	}
	for i := 1; i < len(prefix); i++ {
		prefix[i] += prefix[i-1]
	}
	fmt.Printf("reopen_and_rebuild=%v ", time.Since(start))
	return &index{memory: len(b) + len(g)*8 + len(prefix)*4, written: uint64(len(b)), close: func() {}, find: func(k key) uint64 {
		if !g.probe(k, false) {
			return 0
		}
		p := int(be.Uint16(k[:]))
		return b[int(prefix[p])*rowBytes : int(prefix[p+1])*rowBytes].find(k)
	}}
}

func opts() *pebble.Options {
	o := &pebble.Options{DisableWAL: true, MemTableSize: 4 << 20, L0CompactionThreshold: 6, L0CompactionFileThreshold: 64}
	o.EnsureDefaults()
	o.Experimental.L0CompactionConcurrency = 6
	for i := range o.Levels {
		o.Levels[i].Compression = func() *sstable.CompressionProfile { return sstable.NoCompression }
		o.Levels[i].FilterPolicy = bloom.FilterPolicy(10)
	}
	return o
}

func ingest(db *pebble.DB, path string, n int) {
	b := sorted(0, n)
	f, err := vfs.Default.Create(path, vfs.WriteCategoryUnspecified)
	check(err)
	w := sstable.NewWriter(objstorageprovider.NewFileWritable(f), opts().MakeWriterOptions(0, db.TableFormat()))
	for i := range n {
		row := b.at(i)
		check(w.Set(row[:16], row[16:]))
	}
	check(w.Close())
	check(db.Ingest(context.Background(), []string{path}))
}

func puts(db *pebble.DB, n int, schedule bool) {
	for start := 0; start < n; start += 512 {
		func() {
			b := db.NewBatch()
			defer b.Close()
			var v [8]byte
			var order [32]byte
			var due [16]byte
			for i := start; i < min(n, start+512); i++ {
				k := item(i)
				be.PutUint64(v[:], reference(i))
				if !schedule {
					check(b.Set(k[:], v[:], nil))
					continue
				}
				// one queue per item makes every eligibility key distinct at the same cron deadline.
				be.PutUint64(order[:], be.Uint64(k[:]))
				be.PutUint64(order[8:], 1800000000000)
				copy(order[16:], k[:])
				copy(due[:], order[8:16])
				copy(due[8:], order[:8])
				check(b.Set(order[:], v[:], nil))
				check(b.Set(due[:], nil, nil))
			}
			check(b.Commit(pebble.NoSync))
		}()
	}
}

func disk(path string, n int, mode string, begin time.Time) *index {
	dir := filepath.Join(path, "db")
	db, err := pebble.Open(dir, opts())
	check(err)
	if mode == "sst" {
		ingest(db, filepath.Join(path, "ext.sst"), n)
	} else {
		puts(db, n, mode == "schedule")
	}
	check(db.Flush())
	written := pebbleWrites(db)
	check(db.Close())
	reportBuild(begin, n)
	start := time.Now()
	db, err = pebble.Open(dir, opts())
	check(err)
	fmt.Printf("reopen=%v ", time.Since(start))
	idx := &index{memory: -1, written: written, close: func() { check(db.Close()) }}
	idx.find = func(k key) uint64 {
		b, c, err := db.Get(k[:])
		if err == pebble.ErrNotFound {
			return 0
		}
		check(err)
		v := be.Uint64(b)
		check(c.Close())
		return v
	}
	if mode == "schedule" {
		it, err := db.NewIter(nil)
		check(err)
		count := 0
		for ok := it.First(); ok; ok = it.Next() {
			count++
		}
		check(it.Error())
		check(it.Close())
		if count != 2*n {
			panic("scheduling row count")
		}
	}
	return idx
}

// total metrics add external SST bytes to flushed bytes.  summing each level counts the ingest once.
func pebbleWrites(db *pebble.DB) uint64 {
	var flushed, compacted, ingested uint64
	for _, l := range db.Metrics().Levels {
		flushed += l.TableBytesFlushed
		compacted += l.TableBytesCompacted
		ingested += l.TableBytesIngested
	}
	fmt.Printf("flushed=%d compacted=%d ingested=%d ", flushed, compacted, ingested)
	return flushed + compacted + ingested
}

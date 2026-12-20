// Package point supplies the same insert stream and negative filter to both exact indexes.
package point

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	randv2 "math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	SegmentItems = (4 << 20) / 1229
	Waves        = 8
	Moved        = uint64(1) << 63
)

type Key = [16]byte
type Filter []byte

var be = binary.BigEndian
var CRC = crc32.MakeTable(crc32.Castagnoli)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func NewFilter(n int) Filter { return make(Filter, (n*10+63)/64*8) }

func (f Filter) probe(k Key, add bool) bool {
	a, b := be.Uint64(k[:]), be.Uint64(k[8:])|1
	for range 4 {
		p := a % uint64(len(f)*8)
		mask := byte(1) << (p % 8)
		if add {
			f[p/8] |= mask
		} else if f[p/8]&mask == 0 {
			return false
		}
		a += b
	}
	return true
}
func (f Filter) Add(k Key) { f.probe(k, true) }

// MayContain permits all exact lookups when the snapshot is unavailable.
func (f Filter) MayContain(k Key) bool { return f == nil || f.probe(k, false) }

type Position struct {
	ID                  [16]byte
	Generation, Through uint64
	Capacity            int
}

func Initial(n int) Position {
	p := Position{Generation: 1, Capacity: n}
	_, err := rand.Read(p.ID[:])
	check(err)
	return p
}

func Publish(path string, parts ...[]byte) int {
	f, err := os.Create(path + ".tmp")
	check(err)
	n := 0
	for _, b := range parts {
		m, err := f.Write(b)
		check(err)
		n += m
	}
	check(f.Sync())
	check(f.Close())
	check(os.Rename(path+".tmp", path))
	dir, err := os.Open(filepath.Dir(path))
	check(err)
	check(dir.Sync())
	check(dir.Close())
	return n
}

func (f Filter) Save(path string, p Position) int {
	h := make([]byte, 48)
	copy(h, "BLM1")
	copy(h[4:], p.ID[:])
	be.PutUint64(h[20:], p.Generation)
	be.PutUint64(h[28:], p.Through)
	be.PutUint64(h[36:], uint64(p.Capacity))
	be.PutUint32(h[44:], crc32.Update(crc32.Checksum(h[:44], CRC), CRC, f))
	return Publish(path, h, f)
}

// Load accepts an older replay position only within the same base generation.
// the caller must replay the entire suffix before checking any negatives.
func Load(path string, current Position) (Filter, uint64) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	var h [48]byte
	if _, err := io.ReadFull(f, h[:]); err != nil {
		return nil, 0
	}
	through := be.Uint64(h[28:])
	if string(h[:4]) != "BLM1" || Key(h[4:]) != current.ID || be.Uint64(h[20:]) != current.Generation || through > current.Through || be.Uint64(h[36:]) != uint64(current.Capacity) {
		return nil, 0
	}
	b := NewFilter(current.Capacity)
	if _, err := io.ReadFull(f, b); err != nil {
		return nil, 0
	}
	if _, err := f.Read(make([]byte, 1)); err != io.EOF || be.Uint32(h[44:]) != crc32.Update(crc32.Checksum(h[:44], CRC), CRC, b) {
		return nil, 0
	}
	return b, through
}

type Workload struct{ Base, Chunk, Total, Samples int }

func New(base, samples int) Workload {
	chunk := base / 100 / SegmentItems * SegmentItems
	if chunk < SegmentItems || chunk > 1_000_000 || samples <= 0 {
		panic("expected 341200 to 100M initial items and positive sample count")
	}
	return Workload{base, chunk, base + Waves*chunk, samples}
}

// Index enumerates disjoint inserts followed by whole segment relocations.
// each relocation batch moves every hundredth segment and preserves its slot offsets.
func (w Workload) Index(wave, j int) int {
	if wave < Waves {
		return w.Base + wave*w.Chunk + j
	}
	return ((j/SegmentItems)*100+wave-Waves)*SegmentItems + j%SegmentItems
}
func (w Workload) Ref(i, moves int) uint64 {
	seg := i / SegmentItems
	ref := uint64(seg+1)<<32 | uint64((i%SegmentItems)*1229)
	if i < w.Chunk*100 && seg%100 < moves {
		ref |= Moved
	}
	return ref
}

// Probe times the same deterministic IDs for both indexes.  forced misses are
// absent IDs that the completed filter passed to the exact index.
func (w Workload) Probe(label string, moves int, f Filter, item func(int) Key, lookup func(Key) uint64, report func()) {
	rng := randv2.New(randv2.NewPCG(234, 456))
	for _, kind := range []string{"miss", "sample", "insert", "moved", "forced"} {
		if kind == "moved" && moves == 0 || kind == "forced" && f == nil {
			continue
		}
		lat := make([]int64, w.Samples)
		passes := 0
		next := w.Total
		for j := range w.Samples {
			id := w.Total + j
			switch kind {
			case "sample":
				id = rng.IntN(w.Total)
			case "insert":
				id = w.Base + rng.IntN(w.Total-w.Base)
			case "moved":
				id = w.Index(Waves+rng.IntN(moves), rng.IntN(w.Chunk))
			case "forced":
				for !f.MayContain(item(next)) {
					next++
				}
				id = next
				next++
			}
			k := item(id)
			t := time.Now()
			var got uint64
			if f.MayContain(k) {
				passes++
				got = lookup(k)
			}
			lat[j] = time.Since(t).Nanoseconds()
			var expected uint64
			if id < w.Total {
				expected = w.Ref(id, moves)
			}
			if got != expected {
				panic(fmt.Sprintf("%s %s id=%d got=%x want=%x", label, kind, id, got, expected))
			}
		}
		slices.Sort(lat)
		fmt.Printf("query=%s kind=%s samples=%d passes=%d p50_ns=%d p99_ns=%d p999_ns=%d ", label, kind, w.Samples, passes, lat[(w.Samples-1)/2], lat[(w.Samples*99-1)/100], lat[(w.Samples*999-1)/1000])
		report()
	}
}

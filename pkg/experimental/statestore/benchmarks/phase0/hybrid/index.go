package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const (
	bucketCount  = 256
	rowBytes     = 24
	itemBytes    = 1229
	segmentItems = (4 << 20) / itemBytes
	deltaCap     = 1_000_000
	relocation   = uint64(1) << 63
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
	return
}

func reference(i int) uint64 {
	return uint64(i/segmentItems+1)<<32 | uint64(i%segmentItems*itemBytes)
}

func updated(i int) uint64 {
	if i%500 == 0 {
		return 0
	}
	if i%100 == 0 {
		return reference(i) ^ relocation
	}
	return reference(i)
}

type filter []uint64

func (f filter) probe(k key, add bool) bool {
	a, b := be.Uint64(k[:]), be.Uint64(k[8:])|1
	for range 4 {
		p := a % uint64(64*len(f))
		mask := uint64(1) << (p % 64)
		if add {
			f[p/64] |= mask
		} else if f[p/64]&mask == 0 {
			return false
		}
		a += b
	}
	return true
}

type bucket struct {
	mu    sync.RWMutex
	f     *os.File
	count int
	delta map[key]uint64
}
type store struct {
	buckets   [bucketCount]bucket
	filter    filter
	deltaSize int
	dir       string
}

func name(dir string, p int) string { return filepath.Join(dir, fmt.Sprintf("bucket-%03d", p)) }
func write(w *bufio.Writer, k key, ref uint64) {
	if w.Available() < rowBytes {
		check(w.Flush())
	}
	row := w.AvailableBuffer()[:rowBytes]
	copy(row[:16], k[:])
	be.PutUint64(row[16:], ref)
	_, err := w.Write(row[:])
	check(err)
}

// the key and reference stay together on disk.  the sort uses fixed size rows so it needs one bucket of scratch space.
type row [rowBytes]byte
type rows []row

func (r rows) Len() int { return len(r) }
func (r rows) Less(i, j int) bool {
	return be.Uint64(r[i][:8]) < be.Uint64(r[j][:8]) || (be.Uint64(r[i][:8]) == be.Uint64(r[j][:8]) && be.Uint64(r[i][8:]) < be.Uint64(r[j][8:]))
}
func (r rows) Swap(i, j int) { r[i], r[j] = r[j], r[i] }

func syncDir(dir string) {
	f, err := os.Open(dir)
	check(err)
	defer f.Close()
	check(f.Sync())
}

func build(dir string, n int) {
	begin := time.Now()
	var files [bucketCount]*os.File
	var writers [bucketCount]*bufio.Writer
	var sizes [bucketCount]int
	for p := range bucketCount {
		f, err := os.OpenFile(name(dir, p)+".unsorted", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		check(err)
		files[p] = f
		writers[p] = bufio.NewWriterSize(f, 64<<10)
	}
	for i := range n {
		k := item(i)
		write(writers[k[0]], k, reference(i))
		sizes[k[0]]++
	}
	for p, w := range writers {
		check(w.Flush())
		check(files[p].Close())
	}
	largest := 0
	for _, count := range sizes {
		largest = max(largest, count)
	}
	fmt.Printf("partition_time=%v scratch_bytes=%d max_bucket_bytes=%d\n", time.Since(begin), n*rowBytes, largest*rowBytes)
	jobs := make(chan int, bucketCount)
	for p := range bucketCount {
		jobs <- p
	}
	close(jobs)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			r := make(rows, largest)
			buf := make([]byte, largest*rowBytes)
			for p := range jobs {
				path := name(dir, p)
				batch := r[:sizes[p]]
				b := buf[:len(batch)*rowBytes]
				f, err := os.Open(path + ".unsorted")
				check(err)
				_, err = io.ReadFull(f, b)
				check(err)
				check(f.Close())
				for i := range batch {
					batch[i] = row(b[i*rowBytes:])
				}
				sort.Sort(batch)
				for i := range batch {
					copy(b[i*rowBytes:], batch[i][:])
				}
				f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				check(err)
				_, err = f.Write(b)
				check(err)
				check(f.Sync())
				check(f.Close())
				check(os.Remove(path + ".unsorted"))
			}
		})
	}
	wg.Wait()
	syncDir(dir)
}

func scan(f *os.File, buf []byte, fn func(key, uint64)) uint64 {
	var off int64
	for {
		n, err := f.ReadAt(buf, off)
		if err != io.EOF {
			check(err)
		}
		if n%rowBytes != 0 {
			panic("partial row")
		}
		for i := 0; i < n; i += rowBytes {
			fn(key(buf[i:]), be.Uint64(buf[i+16:]))
		}
		off += int64(n)
		if err == io.EOF {
			return uint64(off)
		}
	}
}

func openStore(dir string, n int) *store {
	s := &store{dir: dir, filter: make(filter, (n*10+63)/64)}
	buf := make([]byte, 8192*rowBytes)
	count := 0
	for p := range bucketCount {
		b := &s.buckets[p]
		f, err := os.Open(name(dir, p))
		check(err)
		b.f = f
		read := scan(f, buf, func(k key, v uint64) { s.filter.probe(k, true) })
		b.count = int(read) / rowBytes
		count += b.count
	}
	if count != n {
		panic("wrong number of base rows")
	}
	f, err := os.Open(filepath.Join(dir, "delta"))
	if err == nil {
		defer f.Close()
		scan(f, buf, s.stage)
	} else if !os.IsNotExist(err) {
		check(err)
	}
	fmt.Printf("base_rows=%d bloom_bytes=%d delta_rows=%d\n", count, len(s.filter)*8, s.deltaSize)
	return s
}

func (s *store) close() {
	for i := range s.buckets {
		check(s.buckets[i].f.Close())
	}
}

type probe struct {
	buffer                         []byte
	reads, bytes, passes, fallback int
}

func (s *store) lookup(k key, p *probe) uint64 {
	if !s.filter.probe(k, false) {
		return 0
	}
	p.passes++
	b := &s.buckets[k[0]]
	b.mu.RLock()
	defer b.mu.RUnlock()
	if v, ok := b.delta[k]; ok {
		return v
	}
	return lookupWindow(b.f, b.count, k, p, 8)
}

// a bucket uses the first byte to select the file.  a run spans all hashes
// and uses all 64 high bits to estimate the row position.
func lookupWindow(f *os.File, count int, k key, p *probe, prefixBits int) uint64 {
	guess, _ := bits.Mul64(be.Uint64(k[:])<<prefixBits, uint64(count))
	lo, hi := 0, count
	for round := 0; lo < hi; round++ {
		width := min(len(p.buffer)/rowBytes, hi-lo)
		from := max(lo, min(hi-width, int(guess)-width/2))
		to := from + width
		data := p.buffer[:width*rowBytes]
		_, err := f.ReadAt(data, int64(from*rowBytes))
		check(err)
		p.reads++
		p.bytes += len(data)
		if round == 1 {
			p.fallback++
		}
		i := sort.Search(width, func(i int) bool {
			r := data[i*rowBytes:]
			return be.Uint64(r) > be.Uint64(k[:]) || (be.Uint64(r) == be.Uint64(k[:]) && be.Uint64(r[8:]) >= be.Uint64(k[8:]))
		})
		if i < width && key(data[i*rowBytes:]) == k {
			return be.Uint64(data[i*rowBytes+16:])
		}
		switch i {
		case 0:
			hi = from
		case width:
			lo = to
		default:
			return 0
		}
		// near misses often fall in the adjacent window.  if that window also misses, use binary search for skewed buckets.
		if round == 0 {
			if i == 0 {
				guess = uint64(hi)
			} else {
				guess = uint64(lo)
			}
		} else {
			guess = uint64((lo + hi) / 2)
		}
	}
	return 0
}

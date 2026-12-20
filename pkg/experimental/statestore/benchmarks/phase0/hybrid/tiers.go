package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/inngest/inngest/pkg/experimental/statestore/benchmarks/phase0/hybrid/point"
)

type runFile struct {
	First, Last uint64
	Count       int
	CRC         uint32
}

type catalog struct {
	point.Position
	Base int
	Runs []runFile
}

func (c catalog) base(dir string) string {
	return filepath.Join(dir, fmt.Sprintf("base-%d", c.Generation))
}
func (r runFile) path(dir string) string {
	return filepath.Join(dir, fmt.Sprintf("run-%02d-%02d", r.First, r.Last))
}

func publishCatalog(dir string, c catalog) int {
	b, err := json.Marshal(c)
	check(err)
	return point.Publish(filepath.Join(dir, "manifest"), b, be.AppendUint32(nil, crc32.Checksum(b, point.CRC)))
}

func readCatalog(dir string) catalog {
	b, err := os.ReadFile(filepath.Join(dir, "manifest"))
	check(err)
	if len(b) < 4 || crc32.Checksum(b[:len(b)-4], point.CRC) != be.Uint32(b[len(b)-4:]) {
		panic("invalid manifest checksum")
	}
	var c catalog
	check(json.Unmarshal(b[:len(b)-4], &c))
	if c.Generation == 0 || c.Base <= 0 || c.Base > c.Capacity || c.Through > point.Waves*2 || len(c.Runs) > 4 {
		panic("invalid manifest")
	}
	var through uint64
	for _, r := range c.Runs {
		if r.First != through+1 || r.Last < r.First || r.Last > c.Through || r.Count < 1 || r.Count > deltaCap*int(r.Last-r.First+1) {
			panic("invalid run coverage")
		}
		through = r.Last
	}
	if through != c.Through {
		panic("missing replay suffix")
	}
	return c
}

type runWriter struct {
	f     *os.File
	b     *bufio.Writer
	h     hash.Hash32
	count int
}

func newWriter(path string) *runWriter {
	f, err := os.Create(path)
	check(err)
	h := crc32.New(point.CRC)
	return &runWriter{f: f, b: bufio.NewWriterSize(io.MultiWriter(f, h), 256<<10), h: h}
}
func (w *runWriter) add(r row) {
	_, err := w.b.Write(r[:])
	check(err)
	w.count++
}

func (w *runWriter) finish() {
	check(w.b.Flush())
	check(w.f.Sync())
	check(w.f.Close())
}

type stream struct {
	f       *os.File
	reader  *bufio.Reader
	current row
	live    bool
	h       hash.Hash32
	run     runFile
}

func source(path string, r runFile) *stream {
	f, err := os.Open(path)
	check(err)
	h := crc32.New(point.CRC)
	s := &stream{f: f, reader: bufio.NewReaderSize(io.TeeReader(f, h), 256<<10), h: h, run: r}
	s.next()
	return s
}
func (s *stream) next() {
	_, err := io.ReadFull(s.reader, s.current[:])
	if err == io.EOF {
		s.live = false
		check(s.f.Close())
		if s.run.Count > 0 && s.h.Sum32() != s.run.CRC {
			panic("run checksum mismatch")
		}
		return
	}
	check(err)
	s.live = true
}

// the newer value wins when a relocation replaces a base reference.
// stop at the bucket boundary so the same run can feed all 256 files.
func mergeStream(w *runWriter, old, newer *stream, limit int) {
	for old.live || newer.live && int(newer.current[0]) < limit {
		if !old.live {
			w.add(newer.current)
			newer.next()
			continue
		}
		if !newer.live || bytes.Compare(old.current[:16], newer.current[:16]) < 0 {
			w.add(old.current)
			old.next()
			continue
		}
		if bytes.Equal(old.current[:16], newer.current[:16]) {
			old.next()
		}
		w.add(newer.current)
		newer.next()
	}
}

type writes struct{ Initial, Delta, Merges, Metadata, Filter int }

func (w writes) total() uint64 { return uint64(w.Initial + w.Delta + w.Merges + w.Metadata + w.Filter) }
func (w writes) report(m stamp, label string, n int) {
	m.report(label, n, w.total())
	fmt.Printf("account=%s staging_and_base_B=%d new_run_B=%d merge_B=%d manifest_B=%d bloom_B=%d write_amp=%.4f\n", label, w.Initial, w.Delta, w.Merges, w.Metadata, w.Filter, float64(w.total())/float64(n*rowBytes))
}

func insertRun(dir string, c *catalog, batch rows, cost *writes) {
	if len(batch) == 0 || len(batch) > deltaCap || c.Through >= 2*point.Waves {
		panic("delta capacity exceeded")
	}
	sort.Sort(batch)
	c.Through++
	r := runFile{First: c.Through, Last: c.Through}
	out := newWriter(r.path(dir))
	for _, entry := range batch {
		out.add(entry)
	}
	out.finish()
	r.Count, r.CRC = out.count, out.h.Sum32()
	cost.Delta += r.Count * rowBytes
	var retired []runFile
	for len(c.Runs) > 0 {
		prev := c.Runs[len(c.Runs)-1]
		if prev.Last-prev.First != r.Last-r.First {
			break
		}
		next := runFile{First: prev.First, Last: r.Last}
		merged := newWriter(next.path(dir))
		mergeStream(merged, source(prev.path(dir), prev), source(r.path(dir), r), bucketCount)
		merged.finish()
		next.Count, next.CRC = merged.count, merged.h.Sum32()
		cost.Merges += next.Count * rowBytes
		retired = append(retired, prev, r)
		c.Runs = c.Runs[:len(c.Runs)-1]
		r = next
	}
	c.Runs = append(c.Runs, r)
	syncDir(dir)
	cost.Metadata += publishCatalog(dir, *c)
	for _, obsolete := range retired {
		check(os.Remove(obsolete.path(dir)))
	}
}

func compactBase(dir string, c catalog, cost *writes) {
	if len(c.Runs) != 1 {
		panic("expected one merged range")
	}
	next := catalog{Position: c.Position, Base: c.Capacity}
	next.Generation++
	next.Through = 0
	check(os.Mkdir(next.base(dir), 0700))
	delta := source(c.Runs[0].path(dir), c.Runs[0])
	for p := range bucketCount {
		out := newWriter(name(next.base(dir), p))
		mergeStream(out, source(name(c.base(dir), p), runFile{}), delta, p+1)
		out.finish()
		cost.Merges += out.count * rowBytes
	}
	if delta.live || cost.Merges != next.Base*rowBytes {
		panic("incomplete compaction")
	}
	syncDir(next.base(dir))
	syncDir(dir)
	cost.Metadata += publishCatalog(dir, next)
}

type tiered struct {
	catalog
	files    []*os.File
	base     [bucketCount]bucket
	filter   point.Filter
	replayed int
}

func openTiers(dir string) *tiered {
	t := &tiered{catalog: readCatalog(dir)}
	count := 0
	for i := range t.base {
		f, err := os.Open(name(t.catalog.base(dir), i))
		check(err)
		st, err := f.Stat()
		check(err)
		if st.Size()%rowBytes != 0 {
			panic("partial base row")
		}
		t.base[i].f = f
		t.base[i].count = int(st.Size()) / rowBytes
		count += t.base[i].count
	}
	if count != t.Base {
		panic("base incomplete")
	}
	f, through := point.Load(filepath.Join(dir, "filter"), t.Position)
	scratch := make([]byte, 8192*rowBytes)
	for _, r := range t.Runs {
		file, err := os.Open(r.path(dir))
		check(err)
		st, err := file.Stat()
		check(err)
		if st.Size() != int64(r.Count*rowBytes) {
			panic("incomplete run")
		}
		t.files = append(t.files, file)
		if f == nil || r.Last <= through {
			continue
		}
		// a run can cover both sides of the saved position.  setting a bit twice is safe.
		h := crc32.New(point.CRC)
		for off := int64(0); off < st.Size(); {
			buf := scratch[:min(int64(len(scratch)), st.Size()-off)]
			_, err := file.ReadAt(buf, off)
			check(err)
			h.Write(buf)
			for j := 0; j < len(buf); j += rowBytes {
				f.Add(point.Key(buf[j:]))
			}
			off += int64(len(buf))
			t.replayed += len(buf)
		}
		if h.Sum32() != r.CRC {
			panic("replay checksum mismatch")
		}
	}
	t.filter = f
	fmt.Printf("generation=%d through=%d runs=%d trusted=%t saved_through=%d replay_B=%d\n", t.Generation, t.Through, len(t.Runs), t.filter != nil, through, t.replayed)
	return t
}

func (t *tiered) close() {
	for i := range t.base {
		check(t.base[i].f.Close())
	}
	for _, f := range t.files {
		check(f.Close())
	}
	t.filter = nil
}

func (t *tiered) rebuild() {
	f := point.NewFilter(t.Capacity)
	buf := make([]byte, 8192*rowBytes)
	add := func(k key, v uint64) { f.Add(k) }
	for i := range t.base {
		scan(t.base[i].f, buf, add)
	}
	for i, file := range t.files {
		s := source(file.Name(), t.Runs[i])
		for s.live {
			f.Add(point.Key(s.current[:]))
			s.next()
		}
	}
	t.filter = f
}

func (t *tiered) exact(k key, p *probe) uint64 {
	for j := len(t.files) - 1; j >= 0; j-- {
		p.passes++
		if v := lookupWindow(t.files[j], t.Runs[j].Count, k, p, 0); v != 0 {
			return v
		}
	}
	p.passes++
	b := &t.base[k[0]]
	return lookupWindow(b.f, b.count, k, p, 8)
}

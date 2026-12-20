package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

var (
	cachePolicy   string
	uncachedWrite = func(*os.File) {}
	uncachedRead  = func(*os.File) {}
)

// new files keep cached pages from the filter rebuild out of the lookup test.
// only the files in this temporary index get the cache hints.
func (s *store) recopy() {
	buf := make([]byte, 512<<10)
	for p := range bucketCount {
		b := &s.buckets[p]
		path := name(s.dir, p)
		out, err := os.OpenFile(path+".copy", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		check(err)
		uncachedWrite(out)
		for offset := int64(0); ; {
			n, err := b.f.ReadAt(buf, offset)
			if err != io.EOF {
				check(err)
			}
			_, e := out.Write(buf[:n])
			check(e)
			offset += int64(n)
			if err == io.EOF {
				break
			}
		}
		check(out.Sync())
		check(out.Close())
		check(b.f.Close())
		check(os.Rename(path+".copy", path))
		b.f, err = os.Open(path)
		check(err)
		uncachedRead(b.f)
	}
}

func (s *store) measureRelocation(label string, n, step, buckets int, tag uint64) int {
	// select the IDs first so the scan for matching buckets does not count as merge time.
	ids := make([]int, 0, n/step)
	for i := 0; i < n && len(ids) < cap(ids); i++ {
		if buckets == bucketCount {
			if i%step == 0 {
				ids = append(ids, i)
			}
		} else if int(item(i)[0]) < buckets {
			ids = append(ids, i)
		}
	}
	if len(ids) != n/step {
		panic("insufficient matching IDs")
	}
	begin := start()
	path := filepath.Join(s.dir, "delta")
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	check(err)
	w := bufio.NewWriterSize(f, 256<<10)
	for _, i := range ids {
		k, v := item(i), reference(i)|tag
		write(w, k, v)
		s.stage(k, v)
	}
	check(w.Flush())
	check(f.Sync())
	check(f.Close())
	check(os.Rename(path+".new", path))
	syncDir(s.dir)
	delta := uint64(len(ids) * rowBytes)
	begin.report(label+"_stage", len(ids), delta)
	m := start()
	var output uint64
	touched := 0
	for p := range bucketCount {
		if len(s.buckets[p].delta) > 0 {
			touched++
		}
		output += s.mergeBucket(p, true)
	}
	s.finish()
	m.report(label+"_merge", len(ids), output)
	begin.report(label+"_total", len(ids), output+delta)
	fmt.Printf("case=%s buckets_touched=%d update_wa=%.4f\n", label, touched, float64(output+delta)/float64(delta))
	return ids[len(ids)-1]
}

func TestSensitivity(t *testing.T) {
	if os.Getenv("HYBRID_SENSITIVITY") != "1" {
		t.Skip("set HYBRID_SENSITIVITY=1 to run the additional write and cache workloads")
	}
	n, err := strconv.Atoi(os.Getenv("ITEMS"))
	check(err)
	samples, err := strconv.Atoi(os.Getenv("SAMPLES"))
	check(err)
	if n < 100000 || n > 100_000_000 || samples <= 0 {
		t.Fatal("items range from 100k to 100M and samples must be positive")
	}
	dir := t.TempDir()
	export(filepath.Join(dir, "forced.bin"), n, samples)
	m := start()
	build(dir, n)
	m.report("build", n, uint64(n)*rowBytes*2)
	s := openStore(dir, n)
	if cachePolicy != "" {
		fmt.Printf("policy=%s\n", cachePolicy)
		w := workload(dir, n, samples, 24<<10)
		w.all(s, "buffered_24k", false)
		w.window = 32 << 10
		w.all(s, "buffered_32k", false)
		s.recopy()
		w.window = 24 << 10
		w.all(s, "nocache_24k", false)
		w.window = 32 << 10
		for p := range bucketCount {
			uncachedRead(s.buckets[p].f)
		}
		w.all(s, "nocache_32k", false)
	}
	s.close()
	runtime.GC()
	s = openStore(dir, n)
	for wave, config := range []struct {
		label         string
		step, buckets int
	}{
		{"uniform_0.1pct", 1000, 256},
		{"uniform_1pct", 100, 256},
		{"local_1pct", 100, 4},
	} {
		runtime.GC()
		tag := uint64(wave+1) << 61
		last := s.measureRelocation(config.label, n, config.step, config.buckets, tag)
		buf := make([]byte, 8192*rowBytes)
		count := 0
		for p := range bucketCount {
			scan(s.buckets[p].f, buf, func(k key, v uint64) {
				if v>>61 != tag>>61 {
					return
				}
				ref := v & ((uint64(1) << 61) - 1)
				i := (int(ref>>32)-1)*segmentItems + int(uint32(ref))/itemBytes
				if i < 0 || i > last || reference(i) != ref || item(i) != k || int(k[0]) >= config.buckets || (config.buckets == 256 && i%config.step != 0) {
					panic("bad relocated reference")
				}
				count++
			})
		}
		if count != n/config.step {
			t.Fatal("lost update")
		}
		fmt.Printf("case=%s verified_updates=%d\n", config.label, count)
	}
	s.close()
}

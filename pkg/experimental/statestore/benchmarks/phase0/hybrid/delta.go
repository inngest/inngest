package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// this workload only changes existing items.  the global filter already contains each ID.
func (s *store) stage(k key, v uint64) {
	b := &s.buckets[k[0]]
	if b.delta == nil {
		b.delta = make(map[key]uint64)
	}
	if _, ok := b.delta[k]; !ok {
		if s.deltaSize >= deltaCap {
			panic("delta full")
		}
		s.deltaSize++
	}
	b.delta[k] = v
}

// the file must survive a restart until every bucket contains the update.
// any bucket that was already replaced can safely receive the same reference again.
func (s *store) update(n int) {
	final := filepath.Join(s.dir, "delta")
	f, err := os.OpenFile(final+".new", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	check(err)
	w := bufio.NewWriterSize(f, 256<<10)
	for i := 0; i < n; i += 100 {
		k, v := item(i), updated(i)
		write(w, k, v)
		s.stage(k, v)
	}
	check(w.Flush())
	check(f.Sync())
	check(f.Close())
	check(os.Rename(final+".new", final))
	syncDir(s.dir)
}

func (s *store) mergeBucket(p int, publish bool) uint64 {
	b := &s.buckets[p]
	if len(b.delta) == 0 {
		return 0
	}
	keys := make([]key, 0, len(b.delta))
	for k := range b.delta {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return bytes.Compare(keys[i][:], keys[j][:]) < 0 })
	path := name(s.dir, p)
	tmp := path + ".new"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
	check(err)
	installed := false
	defer func() {
		if !installed {
			check(f.Close())
		}
	}()
	w := bufio.NewWriterSize(f, 256<<10)
	j := 0
	n := scan(b.f, make([]byte, 8192*rowBytes), func(k key, v uint64) {
		if j < len(keys) && keys[j] == k {
			v = b.delta[k]
			j++
		}
		write(w, k, v)
	})
	if j != len(keys) {
		panic("missing update target")
	}
	check(w.Flush())
	check(f.Sync())
	if !publish {
		return n
	}
	check(os.Rename(tmp, path))
	syncDir(s.dir)
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.f
	b.f = f
	installed = true
	b.delta = nil
	check(old.Close())
	return n
}

func (s *store) finish() {
	check(os.Remove(filepath.Join(s.dir, "delta")))
	syncDir(s.dir)
	s.deltaSize = 0
}

// verify checks the actual key for every reference.  strict order, membership and count exclude lost and duplicated rows.
func (s *store) verify(n int, overlay bool) {
	canceled := make(map[key]bool)
	for i := 0; i < n; i += 500 {
		canceled[item(i)] = true
	}
	count, tombs := 0, 0
	buf := make([]byte, 8192*rowBytes)
	for p := range bucketCount {
		b := &s.buckets[p]
		var last key
		first := true
		scan(b.f, buf, func(k key, v uint64) {
			if int(k[0]) != p || (!first && bytes.Compare(last[:], k[:]) >= 0) {
				panic("bucket order")
			}
			if !s.filter.probe(k, false) {
				panic("false negative")
			}
			if overlay {
				if r, ok := b.delta[k]; ok {
					v = r
				}
			}
			if v == 0 {
				if !canceled[k] {
					panic("unexpected deletion")
				}
				tombs++
			} else {
				id := int((v&^relocation)>>32) - 1
				i := id*segmentItems + int(uint32(v))/itemBytes
				if i < 0 || i >= n || k != item(i) || v != updated(i) {
					panic("wrong item or reference")
				}
			}
			first = false
			last = k
			count++
		})
	}
	if count != n || tombs != len(canceled) {
		panic("wrong row or tombstone count")
	}
	fmt.Printf("verified=%d tombstones=%d overlay=%v\n", count, tombs, overlay)
}

package main

import (
	"bufio"
	"os"
	"path/filepath"
	"testing"
)

func TestLookupExactFallback(t *testing.T) {
	dir := t.TempDir()
	f, err := os.Create(name(dir, 0))
	check(err)
	defer f.Close()
	w := bufio.NewWriter(f)
	s := store{filter: make(filter, 16)}
	for i := range s.filter {
		s.filter[i] = ^uint64(0)
	}
	for i := 1; i <= 64; i++ {
		var k key
		k[15] = byte(i * 2)
		write(w, k, uint64(i))
	}
	check(w.Flush())
	s.buckets[0].f = f
	s.buckets[0].count = 64
	p := probe{buffer: make([]byte, 2*rowBytes)}
	for i := 0; i <= 129; i++ {
		var k key
		k[15] = byte(i)
		want := uint64(0)
		if i%2 == 0 {
			want = uint64(i / 2)
		}
		if got := s.lookup(k, &p); got != want {
			t.Fatalf("probe %d got %d want %d", i, got, want)
		}
	}
	if p.fallback == 0 {
		t.Fatal("skewed keys did not trigger fallback")
	}
}

func TestInterruptedMergeAndConcurrentLookup(t *testing.T) {
	const n = 10000
	dir := t.TempDir()
	build(dir, n)
	s := openStore(dir, n)
	p := probe{buffer: make([]byte, 2*rowBytes)}
	for i := range n {
		if s.lookup(item(i), &p) != reference(i) || s.lookup(item(n+i), &p) != 0 {
			t.Fatalf("wrong initial probe %d", i)
		}
	}
	s.update(n)
	first := int(item(0)[0])
	second := int(item(100)[0])
	if first == second {
		t.Fatal("expected two distinct buckets")
	}
	s.mergeBucket(first, true)
	s.mergeBucket(second, false)
	s.close()
	if _, err := os.Stat(name(dir, second) + ".new"); err != nil {
		t.Fatal(err)
	}
	s = openStore(dir, n)
	s.verify(n, true)
	done := make(chan struct{})
	go func(s *store) {
		defer close(done)
		for i := 0; i < n; i += 100 {
			if got := s.lookup(item(i), &p); got != updated(i) {
				t.Errorf("stale delta for %d", i)
			}
		}
	}(s)
	for i := range bucketCount {
		s.mergeBucket(i, true)
	}
	<-done
	s.finish()
	s.close()
	if _, err := os.Stat(filepath.Join(dir, "delta")); !os.IsNotExist(err) {
		t.Fatal("delta was not retired")
	}
	s = openStore(dir, n)
	defer s.close()
	s.verify(n, false)
	for i := range n {
		if s.lookup(item(i), &p) != updated(i) {
			t.Fatalf("wrong final probe %d", i)
		}
	}
}

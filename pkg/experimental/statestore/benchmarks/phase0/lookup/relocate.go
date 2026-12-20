package main

import (
	"fmt"
	"sync/atomic"
	"time"
)

// relocate models a segment directory swap while probes hold references.
// immutable metadata stays readable through the last probe so an old mapping still resolves to the same item.
func relocate(idx *index, n, count int, ids []int) {
	pages := make([]atomic.Pointer[[]key], (n+segmentItems-1)/segmentItems)
	for p := range pages {
		segment := make([]key, min(segmentItems, n-p*segmentItems))
		for i := range segment {
			segment[i] = item(p*segmentItems + i)
		}
		pages[p].Store(&segment)
	}
	done := make(chan struct{})
	started := make(chan struct{})
	var copies atomic.Int64
	stop := make(chan struct{})
	go func() {
		defer close(done)
		for p := 0; ; p = (p + 1) % len(pages) {
			select {
			case <-stop:
				return
			default:
			}
			fresh := append([]key(nil), (*pages[p].Load())...)
			pages[p].Store(&fresh)
			if copies.Add(1) == 1 {
				close(started)
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()
	defer func() { close(stop); <-done; fmt.Printf("segment_directory_swaps=%d\n", copies.Load()) }()
	<-started
	benchmark("lookup_during_gc", count, func(i int) {
		k := item(ids[i])
		ref := idx.find(k)
		if ref != reference(ids[i]) {
			panic("wrong reference")
		}
		segment := pages[(ref>>32)-1].Load()
		if (*segment)[uint32(ref)/itemBytes] != k {
			panic("stale mapping")
		}
	})
}

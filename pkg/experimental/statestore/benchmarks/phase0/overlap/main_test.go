package main

import (
	"testing"
)

func TestReopen(t *testing.T) {
	const n = 2*segmentItems + 13
	for _, schedule := range []bool{false, true} {
		for _, segments := range []int{0, 1} {
			dir := t.TempDir()
			db := open(dir)
			build(dir, db, &tracker{}, n, segments, schedule)
			check(db.Close())
			db = open(dir)
			for i := range n {
				entries(row{item(i), reference(i)}, func(k, v []byte) {
					lookup(db, k, v, true)
				}, schedule)
			}
			if !schedule {
				relocation(db, n, &tracker{})
				check(db.Close())
				db = open(dir)
				for i := range n {
					value := reference(i)
					if i%100 == 0 {
						value ^= 1 << 63
					}
					entries(row{item(i), value}, func(k, v []byte) {
						lookup(db, k, v, i%500 != 0)
					}, false)
				}
			}
			for i := n; i < n+100; i++ {
				entries(row{item(i), reference(i)}, func(k, v []byte) {
					lookup(db, k, v, false)
				}, schedule)
			}
			check(db.Close())
		}
	}
}

func TestSegmentBoundaries(t *testing.T) {
	if segmentItems != 3412 || reference(0) != 1<<32 || reference(3412) != 2<<32 || reference(3411) != (1<<32)+3411*1229 {
		t.Fatal("invalid physical reference")
	}
}

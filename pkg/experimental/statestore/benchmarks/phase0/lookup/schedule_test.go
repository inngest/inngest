package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/cockroachdb/pebble/v2/vfs"
)

// a common deadline puts both key sequences in queue order.  merge them into one sorted file so a second sort is unnecessary.
func walkSchedule(b rows, visit func(k, v []byte)) {
	var order [32]byte
	var due [16]byte
	be.PutUint64(order[8:16], 1800000000000)
	copy(due[:8], order[8:16])
	i, j := 0, 0
	for i < b.Len() || j < b.Len() {
		if i < b.Len() {
			r := b.at(i)
			copy(order[:8], r[:8])
			copy(order[16:], r[:16])
		}
		if j < b.Len() {
			copy(due[8:], b.at(j)[:8])
		}
		if i == b.Len() || (j < b.Len() && bytes.Compare(due[:], order[:]) < 0) {
			visit(due[:], nil)
			j++
		} else {
			visit(order[:], b.at(i)[16:])
			i++
		}
	}
}

func TestSortedSchedule(t *testing.T) {
	n := 10000
	if os.Getenv("LOOKUP_STRESS") == "1" {
		n = 5_000_000
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "db")
	begin := time.Now()
	db, err := pebble.Open(path, opts())
	check(err)
	b := sorted(0, n)
	file := filepath.Join(dir, "schedule.sst")
	f, err := vfs.Default.Create(file, vfs.WriteCategoryUnspecified)
	check(err)
	w := sstable.NewWriter(objstorageprovider.NewFileWritable(f), opts().MakeWriterOptions(0, db.TableFormat()))
	walkSchedule(b, func(k, v []byte) { check(w.Set(k, v)) })
	check(w.Close())
	check(db.Ingest(t.Context(), []string{file}))
	check(db.Flush())
	written := pebbleWrites(db)
	check(db.Close())
	reportBuild(begin, n)
	start := time.Now()
	db, err = pebble.Open(path, opts())
	check(err)
	fmt.Printf("reopen=%v items=%d index_written_bytes=%d index_bytes_per_item=%.2f\n", time.Since(start), n, written, float64(written)/float64(n))
	defer func() { check(db.Close()) }()
	it, err := db.NewIter(nil)
	check(err)
	defer func() { check(it.Close()) }()
	ok := it.First()
	count := 0
	walkSchedule(b, func(k, v []byte) {
		if !ok || !bytes.Equal(k, it.Key()) || !bytes.Equal(v, it.Value()) {
			t.Fatalf("schedule mismatch at row %d", count)
		}
		count++
		ok = it.Next()
	})
	check(it.Error())
	if ok || count != 2*n {
		t.Fatalf("unexpected schedule size %d", count)
	}
}

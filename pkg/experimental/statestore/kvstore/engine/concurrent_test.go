package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// newBlockingTable returns a Table whose writes wait in Log.Finish until
// the commit goroutine moves the commit point.  that goroutine also calls
// Commit, so records move from the overlay to the engine while the test
// runs.  the returned function stops it after it applied every record.
func newBlockingTable(t *testing.T, o TableOptions) (*Table, *MemEngine, func()) {
	t.Helper()
	eng := NewMemEngine()
	log := newFakeLog()
	log.blocking = true
	o.Engine = eng
	o.Log = log
	o.Clock = newFakeClock(1_700_000_000_000)
	tbl, err := NewTable(o)
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			last := stop.Load()
			c := log.commitTo(log.last())
			if err := tbl.Commit(c); err != nil {
				t.Errorf("Commit(%d): %v", c, err)
				return
			}
			if last {
				return
			}
			runtime.Gosched()
		}
	}()
	return tbl, eng, func() {
		stop.Store(true)
		<-done
		if n := tbl.OverlayBytes(); n != 0 {
			t.Errorf("%d overlay bytes after the last Commit", n)
		}
	}
}

// TestConcurrentCompareAndSet runs counters that many goroutines raise
// with a compare and set, while Commit moves the records to the engine and
// another goroutine extends the keys.  a lost update or a version that is
// used twice makes a counter end too low.
func TestConcurrentCompareAndSet(t *testing.T) {
	tbl, eng, stop := newBlockingTable(t, TableOptions{ApplyBatchBytes: 64})
	const workers = 8
	const perWorker = 150
	keys := []kvstore.Key{valueKey(t, 1, "c0"), valueKey(t, 1, "c1"), valueKey(t, 2, "c0")}

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			var buf, next [8]byte
			for i := range perWorker {
				k := keys[(w+i)%len(keys)]
				for {
					meta, val, err := tbl.Get(bg, k, buf[:0])
					var n uint64
					switch {
					case errors.Is(err, kvstore.ErrNotFound):
					case err != nil:
						t.Errorf("Get: %v", err)
						return
					default:
						n = binary.LittleEndian.Uint64(val)
						if meta.Version < n {
							t.Errorf("counter %d at version %d", n, meta.Version)
							return
						}
					}
					binary.LittleEndian.PutUint64(next[:], n+1)
					got, err := tbl.Set(bg, kvstore.SetReq{
						Key:      k,
						Value:    next[:],
						Expected: &meta.Version,
						TTL:      time.Hour,
					})
					if errors.Is(err, kvstore.ErrConflict) {
						continue
					}
					if err != nil {
						t.Errorf("Set: %v", err)
						return
					}
					if meta.Version == 0 {
						if got.Version < 1 {
							t.Errorf("Set first write returned version %d", got.Version)
						}
					} else if got.Version != meta.Version+1 {
						t.Errorf("Set returned version %d after version %d", got.Version, meta.Version)
					}
					// a read after the write returned sees the write, from
					// the overlay or from the engine.
					after, _, err := tbl.Get(bg, k, buf[:0])
					if err != nil || after.Version < got.Version {
						t.Errorf("Get after Set of version %d returned version %d, %v", got.Version, after.Version, err)
					}
					break
				}
			}
		})
	}
	// Extend does not change the version, so it never makes a compare and
	// set fail for a caller that has the newest version.
	var extends atomic.Bool
	extDone := make(chan struct{})
	go func() {
		defer close(extDone)
		for i := 0; !extends.Load(); i++ {
			err := tbl.Extend(bg, keys[i%len(keys)], tbl.clock.NowMS()+(time.Duration(2+i)*time.Hour).Milliseconds())
			if err != nil && !errors.Is(err, kvstore.ErrNotFound) {
				t.Errorf("Extend: %v", err)
				return
			}
			runtime.Gosched()
		}
	}()
	wg.Wait()
	extends.Store(true)
	<-extDone
	stop()

	var total uint64
	for _, k := range keys {
		meta, pin, ok, err := eng.Get(k)
		if err != nil || !ok {
			t.Fatalf("counter is not in the engine: ok=%v err=%v", ok, err)
		}
		n := binary.LittleEndian.Uint64(pin.Bytes)
		if meta.Version < n {
			t.Fatalf("counter %d at version %d in the engine", n, meta.Version)
		}
		total += n
	}
	if total != workers*perWorker {
		t.Fatalf("the counters add up to %d, want %d", total, workers*perWorker)
	}
}

// pushAll starts one push for each item at the same time.
func pushAll(tbl *Table, k kvstore.Key, items []kvstore.Item, maxItems int, maxBytes int64) ([]bool, []error) {
	added := make([]bool, len(items))
	errs := make([]error, len(items))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range items {
		wg.Go(func() {
			<-start
			added[i], errs[i] = tbl.Push(bg, kvstore.PushReq{
				Key:      k,
				Item:     items[i],
				MaxItems: maxItems,
				MaxBytes: maxBytes,
			})
		})
	}
	close(start)
	wg.Wait()
	return added, errs
}

// requireFull checks that exactly want pushes added their item, that the
// others returned ErrFull, and that the list has each added item once.
func requireFull(t *testing.T, tbl *Table, k kvstore.Key, items []kvstore.Item, added []bool, errs []error, want int) {
	t.Helper()
	ok := map[string]bool{}
	full := 0
	for i, err := range errs {
		switch {
		case err == nil:
			if !added[i] {
				t.Fatalf("push %d returned false for a new id", i)
			}
			ok[items[i].ID] = true
		case errors.Is(err, kvstore.ErrFull):
			full++
		default:
			t.Fatalf("push %d: %v", i, err)
		}
	}
	if len(ok) != want || full != len(items)-want {
		t.Fatalf("%d pushes added an item and %d were full, want %d and %d", len(ok), full, want, len(items)-want)
	}
	got := mustPeek(t, tbl, k, 0, kvstore.NoMaxSeq)
	if len(got) != want {
		t.Fatalf("the list has %d items, want %d", len(got), want)
	}
	seen := map[string]bool{}
	var prevSeq uint64
	for i, it := range got {
		if !ok[it.ID] || seen[it.ID] {
			t.Fatalf("item %s is in the list twice, or its push failed", it.ID)
		}
		if it.Seq <= prevSeq {
			t.Fatalf("item %d has non-increasing arrival number %d after %d", i, it.Seq, prevSeq)
		}
		prevSeq = it.Seq
		seen[it.ID] = true
	}
}

func TestConcurrentListLimits(t *testing.T) {
	tbl, _, stop := newBlockingTable(t, TableOptions{})
	defer stop()

	t.Run("MaxItems", func(t *testing.T) {
		k := listKey(t, 1, "items")
		const limit = 50
		items := make([]kvstore.Item, 2*limit)
		for i := range items {
			items[i] = testItem(i)
		}
		added, errs := pushAll(tbl, k, items, limit, 0)
		requireFull(t, tbl, k, items, added, errs, limit)
	})

	t.Run("MaxBytes", func(t *testing.T) {
		k := listKey(t, 1, "bytes")
		const fit = 40
		const size = 2048
		items := make([]kvstore.Item, fit+20)
		for i := range items {
			items[i] = kvstore.Item{
				ID:    fmt.Sprintf("big-%d", i),
				Value: make([]byte, size),
			}
		}
		added, errs := pushAll(tbl, k, items, 0, fit*size)
		requireFull(t, tbl, k, items, added, errs, fit)
	})

	t.Run("Duplicate", func(t *testing.T) {
		k := listKey(t, 1, "dup")
		items := make([]kvstore.Item, 20)
		for i := range items {
			items[i] = testItem(1)
		}
		added, errs := pushAll(tbl, k, items, 0, 0)
		n := 0
		for i := range items {
			if errs[i] != nil {
				t.Fatalf("push %d: %v", i, errs[i])
			}
			if added[i] {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%d pushes added the same id", n)
		}
		st := mustStat(t, tbl, k)
		if st.LastSeq == 0 {
			t.Fatalf("expected non-zero LastSeq")
		}
		wantItems(t, mustPeek(t, tbl, k, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, st.LastSeq)})
	})
}

// TestConcurrentPushRemove runs pushes into a bounded list while one
// reader peeks, removes, and removes again.  every pushed item must reach
// the reader once, and an item that was removed must not come back.
func TestConcurrentPushRemove(t *testing.T) {
	tbl, _, stop := newBlockingTable(t, TableOptions{})
	defer stop()
	k := listKey(t, 1, "inbox")
	const writers = 4
	const perWriter = 100

	var wg sync.WaitGroup
	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				it := testItem(w*perWriter + i)
				for {
					added, err := tbl.Push(bg, kvstore.PushReq{
						Key:      k,
						Item:     it,
						MaxItems: 20,
					})
					if errors.Is(err, kvstore.ErrFull) {
						runtime.Gosched()
						continue
					}
					if err != nil || !added {
						t.Errorf("push %s: added=%v err=%v", it.ID, added, err)
						return
					}
					break
				}
			}
		})
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	read := map[string]bool{}
	for {
		finished := false
		select {
		case <-done:
			finished = true
		default:
		}
		// a bound of zero is no bound, so a missing list is not read.
		st := mustStat(t, tbl, k)
		var got []kvstore.Item
		if st.LastSeq > 0 {
			got = mustPeek(t, tbl, k, 7, st.LastSeq)
		}
		if len(got) == 0 && finished {
			break
		}
		batch := make([]string, 0, len(got))
		// the arrival numbers go up in one list.  they start again at 1
		// after the reader removed the last item, because the list is
		// then deleted.
		var lastSeq uint64
		for _, it := range got {
			if read[it.ID] {
				t.Errorf("item %s came back after it was removed", it.ID)
			}
			if it.Seq <= lastSeq || it.Seq > st.LastSeq {
				t.Errorf("item %s has arrival number %d after %d, with a bound of %d", it.ID, it.Seq, lastSeq, st.LastSeq)
			}
			lastSeq = it.Seq
			read[it.ID] = true
			batch = append(batch, it.ID)
		}
		mustRemove(t, tbl, kvstore.RemoveReq{Key: k, IDs: batch})
		mustRemove(t, tbl, kvstore.RemoveReq{Key: k, IDs: batch})
		if len(got) == 0 {
			runtime.Gosched()
		}
	}
	if len(read) != writers*perWriter {
		t.Fatalf("the reader got %d items, want %d", len(read), writers*perWriter)
	}
}

// TestConcurrentFollowerReads runs AddReplicated and Commit on one
// goroutine while other goroutines read.  a reader must never see a
// version go back, and the value must belong to the version.
func TestConcurrentFollowerReads(t *testing.T) {
	// a primary writes the records first.
	clk := newFakeClock(1_700_000_000_000)
	primary, _, plog := newTestTable(t, clk)
	keys := []kvstore.Key{valueKey(t, 1, "a"), valueKey(t, 1, "b"), valueKey(t, 2, "a"), valueKey(t, 2, "b")}
	const writes = 1500
	// Record the exact version assigned for each (key, writeSeq) on the primary.
	versByKeySeq := make([][]uint64, len(keys))
	for i := range keys {
		versByKeySeq[i] = make([]uint64, writes/len(keys)+2)
	}
	for i := range writes {
		ki := i % len(keys)
		k := keys[ki]
		seq := uint64(i/len(keys) + 1)
		var val [8]byte
		binary.LittleEndian.PutUint64(val[:], seq)
		meta := mustSet(t, primary, kvstore.SetReq{Key: k, Value: val[:], TTL: time.Hour})
		versByKeySeq[ki][seq] = meta.Version
		if i%7 == 0 {
			if err := primary.Extend(bg, k, clk.NowMS()+(time.Duration(2+i)*time.Hour).Milliseconds()); err != nil {
				t.Fatalf("Extend: %v", err)
			}
		}
	}
	last := plog.last()

	feng := NewMemEngine()
	flog := newFakeLog()
	flog.blocking = true
	follower, err := NewTable(TableOptions{
		Engine:          feng,
		Log:             flog,
		Clock:           clk,
		ApplyBatchBytes: 40,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	for r := range 4 {
		wg.Go(func() {
			seen := make([]uint64, len(keys))
			var buf [8]byte
			for i := r; !stop.Load(); i++ {
				ki := i % len(keys)
				meta, val, err := follower.Get(bg, keys[ki], buf[:0])
				if errors.Is(err, kvstore.ErrNotFound) {
					if seen[ki] != 0 {
						t.Errorf("key %d is missing after version %d", ki, seen[ki])
						return
					}
					continue
				}
				if err != nil {
					t.Errorf("Get: %v", err)
					return
				}
				seq := binary.LittleEndian.Uint64(val)
				if seq == 0 || int(seq) >= len(versByKeySeq[ki]) || versByKeySeq[ki][seq] != meta.Version || meta.Version < seen[ki] {
					t.Errorf("key %d has seq %d at version %d (want %d) after version %d", ki, seq, meta.Version, versByKeySeq[ki][seq], seen[ki])
					return
				}
				seen[ki] = meta.Version
			}
		})
	}

	for lsn := uint64(1); lsn <= last; lsn++ {
		p := plog.record(lsn).payload
		if err := follower.AddReplicated(lsn, p); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lsn, err)
		}
		// the follower's log has the same records, and its commit point
		// is what its readers wait for.
		if _, err := flog.Stage(p); err != nil {
			t.Fatalf("Stage: %v", err)
		}
		if lsn%3 == 0 || lsn == last {
			flog.commitTo(lsn)
			mustCommit(t, follower, lsn)
		}
	}
	stop.Store(true)
	wg.Wait()
	if follower.OverlayBytes() != 0 {
		t.Fatalf("%d overlay bytes after the last Commit", follower.OverlayBytes())
	}
	mustCommit(t, primary, last)
	requireSameRows(t, "follower engine", dumpEngine(t, primary.eng), dumpEngine(t, feng))
}

package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// fakeClock is a clock that moves only when a test moves it.  it counts
// its reads, so a test can check that an apply path never reads it.
type fakeClock struct {
	ms    atomic.Int64
	reads atomic.Int64
}

func newFakeClock(ms int64) *fakeClock {
	c := &fakeClock{}
	c.ms.Store(ms)
	return c
}

func (c *fakeClock) Now() time.Time {
	return time.UnixMilli(c.NowMS())
}

func (c *fakeClock) NowMS() int64 {
	c.reads.Add(1)
	return c.ms.Load()
}

func (c *fakeClock) MonoNow() time.Duration {
	return time.Duration(c.NowMS()) * time.Millisecond
}

func (c *fakeClock) AfterFunc(time.Duration, func()) sys.Timer {
	panic("fakeClock has no timers")
}

func (c *fakeClock) advance(d time.Duration) {
	c.ms.Add(d.Milliseconds())
}

var (
	errLogStalled   = errors.New("fake log: commit outcome is not known")
	errLogTruncated = errors.New("fake log: record was truncated")
)

// logRecord is one staged payload.
type logRecord struct {
	lsn     uint64
	payload []byte
}

// fakeLog is a Log that a test controls.  LSNs start at 1 and have no
// gaps, so the record of an LSN is recs[lsn-1].
//
// in the default mode Finish commits its record at once.  with stalled set,
// Finish returns errLogStalled and the record stays uncommitted until the
// test calls commitTo or truncateTo.  with blocking set, Finish and
// WaitCommitted block until another goroutine calls commitTo.
type fakeLog struct {
	mu        sync.Mutex
	cond      *sync.Cond
	recs      []logRecord
	committed uint64
	// cuts counts truncates.  Stage puts it in the Term of the staged
	// record, so Finish can tell its record from a later one with the same
	// LSN.
	cuts     uint64
	stalled  bool
	blocking bool
	// onWait is called, without the lock, by WaitCommitted for an LSN that
	// is not committed, when blocking is not set.
	onWait func(lsn uint64) error
	// stageErr makes Stage fail and append nothing.
	stageErr error
}

func newFakeLog() *fakeLog {
	l := &fakeLog{}
	l.cond = sync.NewCond(&l.mu)
	return l
}

func (l *fakeLog) Stage(payload []byte) (Staged, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stageErr != nil {
		return Staged{}, l.stageErr
	}
	lsn := uint64(len(l.recs)) + 1
	l.recs = append(l.recs, logRecord{
		lsn:     lsn,
		payload: bytes.Clone(payload),
	})
	s := Staged{LSN: lsn}
	s.Append.LSN = lsn
	s.Append.Term = l.cuts
	return s, nil
}

func (l *fakeLog) Finish(ctx context.Context, s Staged) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.blocking {
		for l.committed < s.LSN {
			if s.Append.Term != l.cuts {
				return errLogTruncated
			}
			l.cond.Wait()
		}
		return nil
	}
	if l.stalled {
		return errLogStalled
	}
	if s.LSN > l.committed {
		l.committed = s.LSN
	}
	return nil
}

func (l *fakeLog) WaitCommitted(ctx context.Context, lsn uint64) error {
	l.mu.Lock()
	if l.blocking {
		defer l.mu.Unlock()
		cuts := l.cuts
		for l.committed < lsn {
			if cuts != l.cuts {
				return errLogTruncated
			}
			l.cond.Wait()
		}
		return nil
	}
	done := l.committed >= lsn
	hook := l.onWait
	l.mu.Unlock()
	if done {
		return nil
	}
	if hook == nil {
		return fmt.Errorf("fake log: wait for uncommitted LSN %d with no hook", lsn)
	}
	return hook(lsn)
}

func (l *fakeLog) last() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return uint64(len(l.recs))
}

func (l *fakeLog) committedLSN() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.committed
}

// commitTo moves the commit point up to lsn, or to the last staged record
// when lsn is past it.  it returns the commit point.
func (l *fakeLog) commitTo(lsn uint64) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	lsn = min(lsn, uint64(len(l.recs)))
	if lsn > l.committed {
		l.committed = lsn
		l.cond.Broadcast()
	}
	return l.committed
}

// truncateTo drops every staged record above lsn.  lsn must not be below
// the commit point.
func (l *fakeLog) truncateTo(lsn uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if lsn < l.committed {
		panic("fake log: truncate below the commit point")
	}
	if lsn < uint64(len(l.recs)) {
		l.recs = l.recs[:lsn]
		l.cuts++
		l.cond.Broadcast()
	}
}

func (l *fakeLog) record(lsn uint64) logRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.recs[lsn-1]
}

func testTenant(n byte) [32]byte {
	var t [32]byte
	for i := range t {
		t[i] = n
	}
	return t
}

func valueKey(t testing.TB, tenant byte, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewKey(testTenant(tenant), kvstore.KindValue, "ns", name)
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	return k
}

func listKey(t testing.TB, tenant byte, name string) kvstore.Key {
	t.Helper()
	k, err := kvstore.NewKey(testTenant(tenant), kvstore.KindList, "ns", name)
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	return k
}

// newTestTable returns a Table on a new memory engine and a new fake log.
func newTestTable(t testing.TB, clk sys.Clock) (*Table, *MemEngine, *fakeLog) {
	t.Helper()
	eng := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	return tbl, eng, log
}

// engineRow is all records of one key as an engine returns them.
type engineRow struct {
	meta  kvstore.Meta
	val   []byte
	items []kvstore.Item
}

// dumpEngine reads every record of an engine through ScanMeta, Get, and
// ScanListItems.  it reads a few records for each ScanMeta call, so it also
// checks the cursor.
func dumpEngine(t testing.TB, e Engine) map[kvstore.Key]engineRow {
	t.Helper()
	out := make(map[kvstore.Key]engineRow)
	var keys []kvstore.Key
	var metas []kvstore.Meta
	var cursor []byte
	for {
		next, err := e.ScanMeta(cursor, 3, func(k kvstore.Key, m kvstore.Meta) bool {
			keys = append(keys, k)
			metas = append(metas, m)
			return true
		})
		if err != nil {
			t.Fatalf("ScanMeta: %v", err)
		}
		if next == nil {
			break
		}
		cursor = next
	}
	for i, k := range keys {
		if _, dup := out[k]; dup {
			t.Fatalf("ScanMeta returned key %q twice", k.PartName())
		}
		if k.Kind == kvstore.KindList {
			meta, ok, err := e.GetMeta(k)
			if err != nil || !ok {
				t.Fatalf("GetMeta of scanned list %q: ok=%v err=%v", k.PartName(), ok, err)
			}
			if meta != metas[i] {
				t.Fatalf("GetMeta of list %q = %+v, ScanMeta = %+v", k.PartName(), meta, metas[i])
			}
			var items []kvstore.Item
			if err := e.ScanListItems(k, 0, kvstore.NoMaxSeq, func(seq uint64, id string, val []byte) bool {
				items = append(items, kvstore.Item{
					ID:    id,
					Seq:   seq,
					Value: bytes.Clone(val),
				})
				return true
			}); err != nil {
				t.Fatalf("ScanListItems of %q: %v", k.PartName(), err)
			}
			for _, it := range items {
				if it.ID != "" {
					gotSeq, gotLen, ok, err := e.GetListItemSeq(k, it.ID)
					if err != nil || !ok || gotSeq != it.Seq || gotLen != uint32(len(it.Value)) {
						t.Fatalf("GetListItemSeq(%q, %q) = (%d, %d, %v, %v), want (%d, %d)", k.PartName(), it.ID, gotSeq, gotLen, ok, err, it.Seq, len(it.Value))
					}
				}
			}
			out[k] = engineRow{
				meta:  meta,
				items: items,
			}
			continue
		}
		meta, pin, ok, err := e.Get(k)
		if err != nil || !ok {
			t.Fatalf("Get of scanned key %q: ok=%v err=%v", k.PartName(), ok, err)
		}
		out[k] = engineRow{
			meta: meta,
			val:  bytes.Clone(pin.Bytes),
		}
		pin.Release()
	}
	return out
}

// requireSameRows fails when two engine dumps differ in a key, a meta
// field, a value byte, or a list item.
func requireSameRows(t testing.TB, what string, want, got map[kvstore.Key]engineRow) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("%s: %d keys, want %d", what, len(got), len(want))
	}
	for k, w := range want {
		g, ok := got[k]
		if !ok {
			t.Fatalf("%s: key %q/%d is missing", what, k.PartName(), k.Kind)
		}
		if g.meta != w.meta {
			t.Fatalf("%s: key %q/%d meta %+v, want %+v", what, k.PartName(), k.Kind, g.meta, w.meta)
		}
		if !bytes.Equal(g.val, w.val) {
			t.Fatalf("%s: key %q/%d value differs", what, k.PartName(), k.Kind)
		}
		if len(g.items) != len(w.items) {
			t.Fatalf("%s: key %q/%d has %d items, want %d", what, k.PartName(), k.Kind, len(g.items), len(w.items))
		}
		for i := range w.items {
			if g.items[i].ID != w.items[i].ID || g.items[i].Seq != w.items[i].Seq || !bytes.Equal(g.items[i].Value, w.items[i].Value) {
				t.Fatalf("%s: key %q/%d item %d differs: got %s/%d, want %s/%d",
					what, k.PartName(), k.Kind, i, g.items[i].ID, g.items[i].Seq, w.items[i].ID, w.items[i].Seq)
			}
		}
	}
}

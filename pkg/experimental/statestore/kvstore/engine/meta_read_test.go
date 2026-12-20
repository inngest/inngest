package engine

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

type metaHookEngine struct {
	*MemEngine
	afterMeta func()
	afterID   func(string)
}

func (e *metaHookEngine) GetMeta(k kvstore.Key) (kvstore.Meta, bool, error) {
	meta, ok, err := e.MemEngine.GetMeta(k)
	if f := e.afterMeta; f != nil {
		e.afterMeta = nil
		f()
	}
	return meta, ok, err
}

func (e *metaHookEngine) GetListItemSeq(k kvstore.Key, id string) (uint64, uint32, bool, error) {
	seq, n, ok, err := e.MemEngine.GetListItemSeq(k, id)
	if e.afterID != nil {
		e.afterID(id)
	}
	return seq, n, ok, err
}

func TestColdMetadataRevalidation(t *testing.T) {
	tbl, eng, log := newTestTable(t, newFakeClock(1_700_000_000_000))
	hooks := &metaHookEngine{MemEngine: eng}
	tbl.eng = hooks
	k := valueKey(t, 1, "key")
	st := tbl.stripeOf(&k)
	hooks.afterMeta = func() {
		if !st.mu.TryLock() {
			t.Fatal("stripe locked during GetMeta")
		}
		st.mu.Unlock()
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("winner")}); err != nil {
			t.Fatal(err)
		}
		if err := tbl.Commit(log.last()); err != nil {
			t.Fatal(err)
		}
	}
	var absent uint64
	if _, err := tbl.Set(bg, kvstore.SetReq{Key: k, Expected: &absent}); !errors.Is(err, kvstore.ErrConflict) {
		t.Fatalf("stale write returned %v", err)
	}
	if len(st.readers) != 0 {
		t.Fatal("reader leaked after retry")
	}

	hooks.afterMeta = func() { panic("GetMeta") }
	func() {
		defer func() {
			if recover() != "GetMeta" {
				t.Fatal("missing engine panic")
			}
		}()
		_, _ = tbl.Set(bg, kvstore.SetReq{Key: k})
	}()
	if !st.mu.TryLock() {
		t.Fatal("stripe remained locked after panic")
	}
	defer st.mu.Unlock()
	if len(st.readers) != 0 {
		t.Fatal("reader leaked after panic")
	}
}

func TestColdListIDRevalidation(t *testing.T) {
	for _, op := range []string{"push", "remove"} {
		t.Run(op, func(t *testing.T) {
			tbl, eng, log := newTestTable(t, newFakeClock(1_700_000_000_000))
			hooks := &metaHookEngine{MemEngine: eng}
			tbl.eng = hooks
			k := listKey(t, 1, "list")
			push := func(id string) {
				t.Helper()
				ok, err := tbl.Push(bg, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: id, Value: []byte(id)}})
				if err != nil || !ok {
					t.Fatalf("push %s returned %t, %v", id, ok, err)
				}
			}
			push("a")
			push("b")
			if err := tbl.Commit(log.last()); err != nil {
				t.Fatal(err)
			}
			push("c")
			hooks.afterID = func(id string) {
				if id != "b" {
					return
				}
				hooks.afterID = nil
				st := tbl.stripeOf(&k)
				if !st.mu.TryLock() {
					t.Fatal("stripe locked during GetListItemSeq")
				}
				st.mu.Unlock()
				if err := tbl.Clear(bg, k); err != nil {
					t.Fatal(err)
				}
				push("x")
				if err := tbl.Commit(log.last()); err != nil {
					t.Fatal(err)
				}
			}
			want := uint32(1)
			if op == "push" {
				push("b")
				want = 2
			} else if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"a", "b"}}); err != nil {
				t.Fatal(err)
			}
			stat, err := tbl.Stat(bg, k)
			if hooks.afterID != nil || err != nil || stat.Count != want {
				t.Fatalf("got %+v err=%v want count %d", stat, err, want)
			}
		})
	}
}

func TestColdListRemoveProgress(t *testing.T) {
	for _, op := range []string{"apply", "overwrite", "uncommitted"} {
		t.Run(op, func(t *testing.T) {
			tbl, eng, log := newTestTable(t, newFakeClock(1000))
			hooks := &metaHookEngine{MemEngine: eng}
			tbl.eng = hooks
			k := listKey(t, 1, "list")
			push := func(id string) {
				mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: id, Value: []byte(id)}, Overwrite: true})
			}
			ids := make([]string, kvstore.MaxRemoveIDs)
			for i := range ids {
				ids[i] = fmt.Sprintf("k%d", i)
				if op != "uncommitted" {
					push(ids[i])
					if i%64 == 63 {
						mustCommit(t, tbl, log.last())
					}
				}
			}
			push("other")
			cut := log.last()
			mustCommit(t, tbl, cut)
			if op == "apply" {
				for range 16 {
					push("other")
				}
				tbl.AdvanceCommit(log.last())
			}
			reads, attempts := 0, 0
			hooks.afterID = func(id string) {
				if id == "other" {
					return
				}
				reads++
				if id != ids[len(ids)-1] {
					return
				}
				attempts++
				if attempts > 1 {
					t.Fatalf("Remove restarted after %d reads", reads)
				}
				switch op {
				case "apply":
					if err := tbl.Apply(cut + 1); err != nil {
						t.Fatal(err)
					}
				case "overwrite":
					push("other")
					mustCommit(t, tbl, log.last())
				case "uncommitted":
					log.stalled = true
					_, err := tbl.Push(bg, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "other", Value: []byte("other")}, Overwrite: true})
					if !errors.Is(err, errLogStalled) {
						t.Fatalf("staged write returned %v", err)
					}
					log.onWait = func(lsn uint64) error {
						log.commitTo(lsn)
						return nil
					}
				}
			}
			if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: ids}); err != nil {
				t.Fatal(err)
			}
			if reads != len(ids) || attempts != 1 {
				t.Fatalf("got %d reads in %d passes", reads, attempts)
			}
			mustCommit(t, tbl, log.last())
			stat, err := tbl.Stat(bg, k)
			if err != nil || stat.Count != 1 || stat.Bytes != 5 {
				t.Fatalf("remaining list %+v, %v", stat, err)
			}
		})
	}
}

func TestColdListRemoveChanges(t *testing.T) {
	for _, op := range []string{"overwrite", "reinsert", "truncate", "clear"} {
		t.Run(op, func(t *testing.T) {
			tbl, eng, log := newTestTable(t, newFakeClock(1000))
			hooks := &metaHookEngine{MemEngine: eng}
			tbl.eng = hooks
			k := listKey(t, 1, "list")
			push := func(id, value string) {
				mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: id, Value: []byte(value)}, Overwrite: true})
			}
			push("a", "a")
			push("b", "b")
			push("keep", "keep")
			mustCommit(t, tbl, log.last())
			cut := log.last()
			if op == "truncate" {
				log.stalled = true
				err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"a"}})
				if !errors.Is(err, errLogStalled) {
					t.Fatal(err)
				}
			}
			hooks.afterID = func(id string) {
				if id != "b" {
					return
				}
				hooks.afterID = nil
				switch op {
				case "overwrite":
					push("a", "a much longer value")
				case "reinsert":
					if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"a"}}); err != nil {
						t.Fatal(err)
					}
					push("a", "new sequence")
				case "truncate":
					log.truncateTo(cut)
					tbl.Truncate(cut)
					log.stalled = false
					push("b", "replacement")
				case "clear":
					push("a", "superseded")
					if err := tbl.Clear(bg, k); err != nil {
						t.Fatal(err)
					}
					push("keep", "keep")
					push("b", "new sequence")
				}
				mustCommit(t, tbl, log.last())
			}
			if err := tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"a", "a", "b"}}); err != nil {
				t.Fatal(err)
			}
			mustCommit(t, tbl, log.last())
			stat, err := tbl.Stat(bg, k)
			if hooks.afterID != nil || err != nil || stat.Count != 1 || stat.Bytes != 4 {
				t.Fatalf("remaining list %+v, %v", stat, err)
			}
			items := mustPeek(t, tbl, k, 10, ^uint64(0))
			if len(items) != 1 || items[0].ID != "keep" {
				t.Fatalf("remaining items %+v", items)
			}
		})
	}
}

func TestColdListReadRelease(t *testing.T) {
	tbl, eng, log := newTestTable(t, newFakeClock(1000))
	hooks := &metaHookEngine{MemEngine: eng}
	tbl.eng = hooks
	k := listKey(t, 1, "list")
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "a"}})
	mustCommit(t, tbl, log.last())
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	hooks.afterID = func(string) { cancel() }
	req := kvstore.RemoveReq{Key: k, IDs: []string{"a", "b"}}
	if err := tbl.Remove(ctx, req); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	hooks.afterID = func(string) { panic("GetListItemSeq") }
	func() {
		defer func() {
			if recover() != "GetListItemSeq" {
				t.Fatal("missing engine panic")
			}
		}()
		_ = tbl.Remove(bg, req)
	}()
	st := tbl.stripeOf(&k)
	if !st.mu.TryLock() {
		t.Fatal("stripe locked after panic")
	}
	defer st.mu.Unlock()
	if len(st.readers) != 0 || log.last() != 1 {
		t.Fatalf("%d readers left, last LSN %d", len(st.readers), log.last())
	}
}

func TestColdMetadataProgress(t *testing.T) {
	tbl, eng, log := newTestTable(t, newFakeClock(1000))
	hooks := &metaHookEngine{MemEngine: eng}
	tbl.eng = hooks
	k := valueKey(t, 1, "key")
	hooks.afterMeta = func() {
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("new")}); err != nil {
			t.Fatal(err)
		}
		mustCommit(t, tbl, log.last())
		hooks.afterMeta = func() { t.Fatal("repeated GetMeta after concurrent write") }
	}
	var absent uint64
	if _, err := tbl.Set(bg, kvstore.SetReq{Key: k, Expected: &absent}); !errors.Is(err, kvstore.ErrConflict) {
		t.Fatalf("stale write returned %v", err)
	}
}

func TestColdSweepFinishesBeforePanic(t *testing.T) {
	tbl, eng, log := newTestTable(t, newFakeClock(1000))
	hooks := &metaHookEngine{MemEngine: eng}
	tbl.eng = hooks
	for _, name := range []string{"a", "b"} {
		mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, name), ExpiresAtMS: 999})
	}
	mustCommit(t, tbl, log.last())
	hooks.afterMeta = func() {
		hooks.afterMeta = func() { panic("second GetMeta") }
	}
	func() {
		defer func() {
			if recover() != "second GetMeta" {
				t.Fatal("missing sweep panic")
			}
		}()
		_, _, _ = tbl.Sweep(bg, nil, 10)
	}()
	if log.last() != 3 || log.committedLSN() != 3 {
		t.Fatalf("first delete staged at %d, committed through %d", log.last(), log.committedLSN())
	}
	mustCommit(t, tbl, log.last())
	if n := tbl.OverlayBytes(); n != 0 {
		t.Fatalf("%d bytes retained after sweep", n)
	}
	if _, deleted, err := tbl.Sweep(bg, nil, 10); err != nil || deleted != 1 {
		t.Fatalf("retry deleted %d, err %v", deleted, err)
	}
}

func TestColdWriteTruncatedBeforeStage(t *testing.T) {
	tbl, _, log := newTestTable(t, newFakeClock(1000))
	gen := tbl.truncateGen.Load()
	tbl.Truncate(0)
	k := valueKey(t, 1, "key")
	st := tbl.stripeOf(&k)
	st.mu.Lock()
	if err := tbl.stageSmall(bg, st, OpDelete, &k, &kvstore.Meta{}, true, gen); err != errWriteTruncated {
		t.Fatalf("value delete with stale generation returned %v", err)
	}
	k = listKey(t, 1, "list")
	st = tbl.stripeOf(&k)
	st.mu.Lock()
	muts := []Mutation{{Key: k, Op: OpDeleteListItems}, {Key: k, Op: OpDelete}}
	if err := tbl.stageBatchAndWait(bg, st, muts, true, gen); err != errWriteTruncated {
		t.Fatalf("list delete with stale generation returned %v", err)
	}
	if tbl.OverlayBytes() != 0 || log.last() != 0 {
		t.Fatalf("stale write retained %d bytes, last LSN %d", tbl.OverlayBytes(), log.last())
	}
}

type sweepPanicLog struct {
	*fakeLog
	calls int
}

func (l *sweepPanicLog) Stage(payload []byte) (Staged, error) {
	l.calls++
	if l.calls == 2 {
		panic("second Stage")
	}
	return l.fakeLog.Stage(payload)
}

func TestColdSweepStagePanic(t *testing.T) {
	for _, kind := range []string{"value", "list"} {
		t.Run(kind, func(t *testing.T) {
			tbl, _, log := newTestTable(t, newFakeClock(1000))
			var keys []kvstore.Key
			for _, name := range []string{"a", "b"} {
				k := valueKey(t, 1, name)
				if kind == "list" {
					k = listKey(t, 1, name)
					mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "id"}, ExpiresAtMS: 999})
				} else {
					mustSet(t, tbl, kvstore.SetReq{Key: k, ExpiresAtMS: 999})
				}
				keys = append(keys, k)
			}
			mustCommit(t, tbl, log.last())
			tbl.log = &sweepPanicLog{fakeLog: log}
			func() {
				defer func() {
					if recover() != "second Stage" {
						t.Fatal("missing stage panic")
					}
				}()
				_, _, _ = tbl.Sweep(bg, nil, 10)
			}()
			if !tbl.qmu.TryLock() {
				t.Fatal("queue locked after stage panic")
			}
			tbl.qmu.Unlock()
			for i := range keys {
				st := tbl.stripeOf(&keys[i])
				if !st.mu.TryLock() {
					t.Fatal("stripe locked after stage panic")
				}
				st.mu.Unlock()
			}
			if log.last() != 3 || log.committedLSN() != 3 {
				t.Fatalf("first delete staged at %d, committed through %d", log.last(), log.committedLSN())
			}
			mustCommit(t, tbl, log.last())
			if n := tbl.OverlayBytes(); n != 0 {
				t.Fatalf("%d bytes retained after stage panic", n)
			}
		})
	}
}

func TestStageBadLengthReleasesRecord(t *testing.T) {
	tbl, _, log := newTestTable(t, newFakeClock(1000))
	k := valueKey(t, 1, "key")
	st := tbl.stripeOf(&k)
	r, err := tbl.newRec(OpPut, &k, &kvstore.Meta{Version: 1, ValueLen: 17}, 17)
	if err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	_, err = tbl.stageLocked(st, r, false, tbl.truncateGen.Load())
	st.mu.Unlock()
	if err == nil || err.Error() != "statestore/kvstore: value of 0 bytes in a record made for 17" {
		t.Fatalf("unexpected length error %v", err)
	}
	if tbl.OverlayBytes() != 0 || log.last() != 0 {
		t.Fatalf("bad record retained %d bytes, last LSN %d", tbl.OverlayBytes(), log.last())
	}
}

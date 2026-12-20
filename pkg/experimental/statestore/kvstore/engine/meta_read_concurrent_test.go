package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/kvstore"
)

// pause after the engine returns so a writer can change the same ID
// before the reader takes the stripe again.
type pausedListEngine struct {
	*MemEngine
	pause func(string)
}

func (e *pausedListEngine) GetListItemSeq(k kvstore.Key, id string) (uint64, uint32, bool, error) {
	seq, n, ok, err := e.MemEngine.GetListItemSeq(k, id)
	e.pause(id)
	return seq, n, ok, err
}

func awaitListRead[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(15 * time.Second):
		t.Fatal("list operation stalled")
		var zero T
		return zero
	}
}

func TestSharedListReadClearAndRecreate(t *testing.T) {
	for _, pushFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("pushFirst=%t", pushFirst), func(t *testing.T) {
			tbl, eng, log := newTestTable(t, newFakeClock(1000))
			k := listKey(t, 1, "list")
			push := func(id, value string) {
				t.Helper()
				if !mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: id, Value: []byte(value)}}) {
					t.Fatalf("duplicate %s", id)
				}
			}
			push("a", "old")
			push("b", "b")
			mustCommit(t, tbl, log.last())

			type pause struct {
				entered, resume chan struct{}
			}
			waits := map[string]chan pause{
				"end":    make(chan pause, 1),
				"a":      make(chan pause, 1),
				"cancel": make(chan pause, 1),
				"panic":  make(chan pause, 1),
			}
			tbl.eng = &pausedListEngine{MemEngine: eng, pause: func(id string) {
				select {
				case p := <-waits[id]:
					close(p.entered)
					<-p.resume
					if id == "panic" {
						panic("ID lookup")
					}
				default:
				}
			}}
			start := func(id string, fn func() error) func() error {
				t.Helper()
				p := pause{entered: make(chan struct{}), resume: make(chan struct{})}
				release := sync.OnceFunc(func() { close(p.resume) })
				t.Cleanup(release)
				waits[id] <- p
				done := make(chan error, 1)
				go func() { done <- fn() }()
				awaitListRead(t, p.entered)
				return func() error {
					release()
					return awaitListRead(t, done)
				}
			}

			remove := start("end", func() error {
				return tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"a", "b", "a", "missing", "end"}})
			})
			overwrite := start("a", func() error {
				added, err := tbl.Push(bg, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "a", Value: []byte("edited")}, Overwrite: true})
				if err == nil && !added {
					return errors.New("overwrite skipped")
				}
				return err
			})
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			canceled := start("cancel", func() error {
				return tbl.Remove(ctx, kvstore.RemoveReq{Key: k, IDs: []string{"a", "keep", "cancel"}})
			})
			panicked := start("panic", func() (err error) {
				defer func() {
					if recover() != "ID lookup" {
						err = errors.New("missing ID lookup panic")
					}
				}()
				return tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: []string{"b", "keep", "panic"}})
			})

			if err := tbl.Clear(bg, k); err != nil {
				t.Fatal(err)
			}
			push("keep", "K")
			push("a", "replacement")
			push("b", "new")
			push("tail", "T")
			mustCommit(t, tbl, log.last())
			cut := log.last()
			cancel()
			if err := canceled(); !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled Remove returned %v", err)
			}
			if err := panicked(); err != nil {
				t.Fatal(err)
			}
			if log.last() != cut {
				t.Fatal("aborted reader staged a write")
			}

			check := func(want ...string) {
				t.Helper()
				mustCommit(t, tbl, log.last())
				items := mustPeek(t, tbl, k, 10, ^uint64(0))
				if len(items) != len(want) {
					t.Fatalf("got %+v, want %v", items, want)
				}
				var size uint64
				for i, item := range items {
					if item.ID+"="+string(item.Value) != want[i] {
						t.Fatalf("got %+v, want %v", items, want)
					}
					size += uint64(len(item.Value))
				}
				stat, err := tbl.Stat(bg, k)
				if err != nil || int(stat.Count) != len(want) || stat.Bytes != size {
					t.Fatalf("got stat %+v, err %v, want %d items and %d bytes", stat, err, len(want), size)
				}
			}
			if pushFirst {
				if err := overwrite(); err != nil {
					t.Fatal(err)
				}
				check("keep=K", "a=edited", "b=new", "tail=T")
				if err := remove(); err != nil {
					t.Fatal(err)
				}
				check("keep=K", "tail=T")
			} else {
				if err := remove(); err != nil {
					t.Fatal(err)
				}
				check("keep=K", "tail=T")
				if err := overwrite(); err != nil {
					t.Fatal(err)
				}
				check("keep=K", "tail=T", "a=edited")
			}
			if log.last() != cut+2 || tbl.OverlayBytes() != 0 {
				t.Fatalf("staged %d writes, retained %d bytes", log.last()-cut, tbl.OverlayBytes())
			}
		})
	}
}

func TestSharedListReadLargeRemove(t *testing.T) {
	tbl, eng, log := newTestTable(t, newFakeClock(1000))
	k := listKey(t, 1, "list")
	ids := make([]string, kvstore.MaxRemoveIDs)
	for i := range ids {
		ids[i] = fmt.Sprintf("k%d", i)
		mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: ids[i], Value: []byte("v")}})
		if i%128 == 127 {
			mustCommit(t, tbl, log.last())
		}
	}
	mustPush(t, tbl, kvstore.PushReq{Key: k, Item: kvstore.Item{ID: "keep", Value: []byte("only")}})
	mustCommit(t, tbl, log.last())
	cut := log.last()

	const readers = 64
	arrived := make(chan struct{}, readers)
	resume := make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release()
	tbl.eng = &pausedListEngine{MemEngine: eng, pause: func(id string) {
		if id == ids[len(ids)-1] {
			arrived <- struct{}{}
			<-resume
		}
	}}
	done := make(chan error, readers)
	for range readers {
		go func() {
			done <- tbl.Remove(bg, kvstore.RemoveReq{Key: k, IDs: ids})
		}()
	}
	for range readers {
		awaitListRead(t, arrived)
	}
	release()
	for range readers {
		if err := awaitListRead(t, done); err != nil {
			t.Fatal(err)
		}
	}
	if log.last() != cut+1 || len(arrived) != 0 {
		t.Fatalf("got %d writes and %d repeated scans", log.last()-cut, len(arrived))
	}
	mustCommit(t, tbl, log.last())
	items := mustPeek(t, tbl, k, 10, ^uint64(0))
	stat, err := tbl.Stat(bg, k)
	if err != nil || stat.Count != 1 || stat.Bytes != 4 || len(items) != 1 || items[0].ID != "keep" {
		t.Fatalf("got %+v, items %+v, err %v", stat, items, err)
	}
}

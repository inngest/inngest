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
)

// spyEngine records every Apply call and can fail the next one.
type spyEngine struct {
	*MemEngine
	applies []spyApply
	fail    error
}

type spyApply struct {
	lsn   uint64
	muts  int
	bytes int
}

func (e *spyEngine) Apply(muts []Mutation, lsn uint64) error {
	if err := e.fail; err != nil {
		e.fail = nil
		return err
	}
	a := spyApply{
		lsn:  lsn,
		muts: len(muts),
	}
	for i := range muts {
		a.bytes += len(muts[i].Value)
	}
	e.applies = append(e.applies, a)
	return e.MemEngine.Apply(muts, lsn)
}

func mustCommit(t *testing.T, tbl *Table, lsn uint64) {
	t.Helper()
	if err := tbl.Commit(lsn); err != nil {
		t.Fatalf("Commit(%d): %v", lsn, err)
	}
}

func TestNewTableOptions(t *testing.T) {
	clk := newFakeClock(1)
	eng := NewMemEngine()
	log := newFakeLog()
	for name, o := range map[string]TableOptions{
		"no engine":       {Log: log, Clock: clk},
		"no log":          {Engine: eng, Clock: clk},
		"no clock":        {Engine: eng, Log: log},
		"negative budget": {Engine: eng, Log: log, Clock: clk, OverlayBytes: -1},
		"negative batch":  {Engine: eng, Log: log, Clock: clk, ApplyBatchBytes: -1},
	} {
		if _, err := NewTable(o); err == nil {
			t.Errorf("%s: NewTable returned no error", name)
		}
	}
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	if tbl.OverlayBudget() != DefaultOverlayBytes || tbl.batchBytes != DefaultApplyBatchBytes {
		t.Fatalf("defaults are %d and %d", tbl.OverlayBudget(), tbl.batchBytes)
	}
}

func TestInvalidKeyBytesDoNotStage(t *testing.T) {
	tbl, _, log := newTestTable(t, newFakeClock(1000))

	badNamespace := valueKey(t, 1, "value")
	badNamespace.NS[0] = '.'
	_, err := tbl.Set(bg, kvstore.SetReq{Key: badNamespace, Value: []byte("value")})
	wantErr(t, err, kvstore.ErrInvalidKey)

	badName := listKey(t, 1, "list")
	badName.Name[0] = '.'
	_, err = tbl.Push(bg, kvstore.PushReq{Key: badName, Item: testItem(1)})
	wantErr(t, err, kvstore.ErrInvalidKey)

	badDirChar := valueKey(t, 1, "value")
	badDirChar.DirLen = 3
	copy(badDirChar.Dir[:], "a/b")
	_, err = tbl.Set(bg, kvstore.SetReq{Key: badDirChar, Value: []byte("value")})
	wantErr(t, err, kvstore.ErrInvalidKey)

	badDirLen := valueKey(t, 1, "value")
	badDirLen.DirLen = kvstore.MaxDirectoryLen + 1
	_, err = tbl.Set(bg, kvstore.SetReq{Key: badDirLen, Value: []byte("value")})
	wantErr(t, err, kvstore.ErrInvalidKey)

	if got := log.last(); got != 0 {
		t.Fatalf("invalid keys staged records through LSN %d", got)
	}
}

func TestOverlayBudget(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	// a value of 100 bytes uses the smallest buffer.
	const putCost = recCost + 1<<minBufShift
	tbl, err := NewTable(TableOptions{
		Engine:       eng,
		Log:          log,
		Clock:        clk,
		OverlayBytes: 4 * putCost,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	val := bytes.Repeat([]byte{1}, 100)
	keys := []kvstore.Key{valueKey(t, 1, "a"), valueKey(t, 1, "b"), valueKey(t, 1, "c"), valueKey(t, 1, "d")}
	for _, k := range keys {
		mustSet(t, tbl, kvstore.SetReq{Key: k, Value: val, TTL: time.Hour})
	}
	if got := tbl.OverlayBytes(); got != 4*putCost {
		t.Fatalf("overlay uses %d bytes after 4 writes, want %d", got, 4*putCost)
	}

	// a write that does not fit is refused before the log sees it.
	_, err = tbl.Set(bg, kvstore.SetReq{Key: valueKey(t, 1, "e"), Value: val})
	wantErr(t, err, kvstore.ErrOverlayFull)
	wantErr(t, tbl.Delete(bg, kvstore.DeleteReq{Key: keys[0]}), kvstore.ErrOverlayFull)
	wantErr(t, tbl.Extend(bg, keys[0], clk.NowMS()+(2*time.Hour).Milliseconds()), kvstore.ErrOverlayFull)
	_, err = tbl.Push(bg, kvstore.PushReq{Key: listKey(t, 1, "l"), Item: testItem(1)})
	wantErr(t, err, kvstore.ErrOverlayFull)
	if log.last() != 4 || tbl.OverlayBytes() != 4*putCost {
		t.Fatalf("a refused write staged a record or kept budget: last LSN %d, %d bytes", log.last(), tbl.OverlayBytes())
	}
	wantNotFound(t, tbl, valueKey(t, 1, "e"))

	// a write that changes nothing needs no budget, and reads work.
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: valueKey(t, 1, "none")}); err != nil {
		t.Fatalf("Delete of a missing key with a full overlay: %v", err)
	}
	if _, got := mustGet(t, tbl, keys[3]); !bytes.Equal(got, val) {
		t.Fatalf("Get with a full overlay returned other bytes")
	}

	// Commit gives the budget of the applied records back.
	mustCommit(t, tbl, 1)
	if got := tbl.OverlayBytes(); got != 3*putCost {
		t.Fatalf("overlay uses %d bytes after Commit(1), want %d", got, 3*putCost)
	}
	if err := tbl.Extend(bg, keys[0], clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend after Commit: %v", err)
	}
	if got := tbl.OverlayBytes(); got != 3*putCost+recCost {
		t.Fatalf("overlay uses %d bytes, want %d", got, 3*putCost+recCost)
	}
	_, err = tbl.Set(bg, kvstore.SetReq{Key: valueKey(t, 1, "e"), Value: val})
	wantErr(t, err, kvstore.ErrOverlayFull)

	mustCommit(t, tbl, log.last())
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("overlay uses %d bytes after every record was applied", got)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, "e"), Value: val})

	// a write that needs more than the whole budget never fits.
	mustCommit(t, tbl, log.last())
	_, err = tbl.Set(bg, kvstore.SetReq{Key: valueKey(t, 1, "big"), Value: make([]byte, 4*putCost)})
	wantErr(t, err, kvstore.ErrOverlayFull)
}

// stalledTable returns a Table whose log does not commit.  every write
// returns errLogStalled and leaves its record uncommitted in the overlay.
func stalledTable(t *testing.T) (*Table, *MemEngine, *fakeLog, *fakeClock) {
	clk := newFakeClock(1000)
	tbl, eng, log := newTestTable(t, clk)
	log.stalled = true
	return tbl, eng, log, clk
}

func TestReadWaitsForCommit(t *testing.T) {
	tbl, _, log, _ := stalledTable(t)
	k := valueKey(t, 1, "a")
	lk := listKey(t, 1, "l")
	_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v1")})
	wantErr(t, err, errLogStalled)
	_, err = tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(1)})
	wantErr(t, err, errLogStalled)

	// each read waits for the newest record of its key, and for no other.
	var waits []uint64
	log.onWait = func(lsn uint64) error {
		waits = append(waits, lsn)
		log.commitTo(lsn)
		return nil
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 2)})
	if st := mustStat(t, tbl, lk); st.Count != 1 {
		t.Fatalf("stat %+v", st)
	}
	if fmt.Sprint(waits) != "[2]" {
		t.Fatalf("list reads waited for LSNs %v, want [2]", waits)
	}

	// the log now has LSN 1 and 2 committed, and the Table does not know.
	// the read asks the log and gets its answer without the hook.
	waits = nil
	if _, val := mustGet(t, tbl, k); string(val) != "v1" {
		t.Fatalf("value %q", val)
	}
	if len(waits) != 0 {
		t.Fatalf("a read of a committed record waited for LSNs %v", waits)
	}

	// a read does not wait for a record of another key.
	_, err = tbl.Set(bg, kvstore.SetReq{Key: valueKey(t, 1, "other"), Value: []byte("x")})
	wantErr(t, err, errLogStalled)
	wantNotFound(t, tbl, valueKey(t, 2, "none"))
	mustGet(t, tbl, k)
	if len(waits) != 0 {
		t.Fatalf("a read waited for a record of another key, LSNs %v", waits)
	}

	// an error from the wait goes to the caller.
	boom := errors.New("fenced")
	log.onWait = func(uint64) error { return boom }
	_, _, err = tbl.Get(bg, valueKey(t, 1, "other"), nil)
	wantErr(t, err, boom)
}

// TestReadAfterWaitAnswersFromWaitedRecord checks that a read waits one
// time.  new writes to the key that arrive while it waits do not make it
// wait again, and it does not answer from them.
func TestReadAfterWaitAnswersFromWaitedRecord(t *testing.T) {
	tbl, _, log, _ := stalledTable(t)
	k := valueKey(t, 1, "a")
	_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v1")})
	wantErr(t, err, errLogStalled)

	waits := 0
	log.onWait = func(lsn uint64) error {
		waits++
		// two more writes arrive during the wait.  only the waited record
		// commits.
		for _, v := range []string{"v2", "v3"} {
			if _, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte(v)}); !errors.Is(err, errLogStalled) {
				t.Fatalf("Set during the wait: %v", err)
			}
		}
		log.commitTo(lsn)
		return nil
	}
	meta, val := mustGet(t, tbl, k)
	if waits != 1 || meta.Version != 1 || string(val) != "v1" {
		t.Fatalf("read waited %d times and returned version %d value %q, want 1 wait and version 1 value v1", waits, meta.Version, val)
	}
}

// TestReadAgainAfterTruncate checks a read whose record is gone after the
// wait.  it answers from the state without the record.
func TestReadAgainAfterTruncate(t *testing.T) {
	tbl, _, log, _ := stalledTable(t)
	k := valueKey(t, 1, "a")
	log.stalled = false
	mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v1")})
	log.stalled = true
	_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v2")})
	wantErr(t, err, errLogStalled)
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: k}); !errors.Is(err, errLogStalled) {
		t.Fatalf("Delete: %v", err)
	}

	log.onWait = func(lsn uint64) error {
		if lsn != 3 {
			t.Fatalf("read waited for LSN %d, want 3", lsn)
		}
		log.truncateTo(1)
		tbl.Truncate(1)
		return nil
	}
	meta, val := mustGet(t, tbl, k)
	if meta.Version != 1 || string(val) != "v1" {
		t.Fatalf("read after a truncate returned version %d value %q", meta.Version, val)
	}
}

// TestNoWriteAnswerWaitsForCommit checks the answers of writes that stage
// nothing.  such an answer is a read, so it waits for the record it was
// decided on.
func TestNoWriteAnswerWaitsForCommit(t *testing.T) {
	k := valueKey(t, 1, "a")
	lk := listKey(t, 1, "l")
	type env struct {
		tbl *Table
		log *fakeLog
	}
	// each case runs on a Table with one uncommitted Set of k at LSN 1 and
	// one uncommitted Push of item-1 to lk at LSN 2.
	cases := []struct {
		name string
		lsn  uint64
		// op returns the error of a write that stages nothing on that state.
		op func(e env) error
		// want is the answer when the record commits.
		want error
		// gone is the answer when the record is truncated.  the write
		// decides again on a state without the record.
		gone error
		// stages is true when the second decision stages a record.
		stages bool
	}{
		{
			name: "Set with a stale expected version",
			lsn:  1,
			op: func(e env) error {
				_, err := e.tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("x"), Expected: new(uint64(0))})
				return err
			},
			want:   kvstore.ErrConflict,
			stages: true,
		},
		{
			name: "Delete with a stale expected version",
			lsn:  1,
			op: func(e env) error {
				return e.tbl.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(0))})
			},
			want: kvstore.ErrConflict,
		},
		{
			name: "Extend of a key with no expiry",
			lsn:  1,
			op: func(e env) error {
				return e.tbl.Extend(bg, k, 1_000+time.Hour.Milliseconds())
			},
			gone: kvstore.ErrNotFound,
		},
		{
			name: "duplicate Push",
			lsn:  2,
			op: func(e env) error {
				added, err := e.tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(1)})
				if err == nil && added == e.log.stalled {
					// the push is a duplicate while the first one is in
					// the log, and it adds the item after a truncate.
					return fmt.Errorf("Push returned %v", added)
				}
				return err
			},
			stages: true,
		},
		{
			name: "Push to a full list",
			lsn:  2,
			op: func(e env) error {
				_, err := e.tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(2), MaxItems: 1})
				return err
			},
			want:   kvstore.ErrFull,
			stages: true,
		},
		{
			name: "Remove of an unknown id",
			lsn:  2,
			op: func(e env) error {
				return e.tbl.Remove(bg, kvstore.RemoveReq{Key: lk, IDs: []string{"unknown"}})
			},
		},
	}
	for _, c := range cases {
		for _, truncate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/truncate=%v", c.name, truncate), func(t *testing.T) {
				tbl, _, log, _ := stalledTable(t)
				_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v1")})
				wantErr(t, err, errLogStalled)
				_, err = tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(1)})
				wantErr(t, err, errLogStalled)

				waits := 0
				log.onWait = func(lsn uint64) error {
					waits++
					if lsn != c.lsn {
						t.Fatalf("write waited for LSN %d, want %d", lsn, c.lsn)
					}
					if truncate {
						log.truncateTo(0)
						tbl.Truncate(0)
						log.stalled = false
					} else {
						log.commitTo(lsn)
					}
					return nil
				}
				err = c.op(env{tbl: tbl, log: log})
				want, last := c.want, uint64(2)
				if truncate {
					want, last = c.gone, 0
					if c.stages {
						last = 1
					}
				}
				if !errors.Is(err, want) || (want == nil && err != nil) {
					t.Fatalf("answer %v, want %v", err, want)
				}
				if waits != 1 {
					t.Fatalf("the write waited %d times, want 1", waits)
				}
				if log.last() != last {
					t.Fatalf("last LSN %d, want %d", log.last(), last)
				}
			})
		}
	}
}

// TestWriteDecidesOnUncommittedRecord checks that a write that stages a
// record does not wait for the record before it.
func TestWriteDecidesOnUncommittedRecord(t *testing.T) {
	tbl, eng, log, clk := stalledTable(t)
	log.onWait = func(lsn uint64) error {
		t.Fatalf("a write that stages a record waited for LSN %d", lsn)
		return nil
	}
	k := valueKey(t, 1, "a")
	lk := listKey(t, 1, "l")
	steps := []func() error{
		func() error {
			_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v1"), TTL: time.Second})
			return err
		},
		func() error {
			_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v2"), Expected: new(uint64(1)), TTL: time.Second})
			return err
		},
		func() error { return tbl.Extend(bg, k, clk.NowMS()+time.Minute.Milliseconds()) },
		func() error {
			_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v3"), Expected: new(uint64(2))})
			return err
		},
		func() error { return tbl.Delete(bg, kvstore.DeleteReq{Key: k, Expected: new(uint64(3))}) },
		func() error {
			_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("n1"), Expected: new(uint64(0)), TTL: time.Second})
			return err
		},
		func() error { _, err := tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(1)}); return err },
		func() error {
			_, err := tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(2), MaxItems: 2})
			return err
		},
		func() error { return tbl.Remove(bg, kvstore.RemoveReq{Key: lk, IDs: []string{testItem(1).ID}}) },
		func() error {
			_, err := tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(3), MaxItems: 2})
			return err
		},
		func() error { return tbl.Clear(bg, lk) },
		func() error { _, err := tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(4)}); return err },
	}
	for i, step := range steps {
		if err := step(); !errors.Is(err, errLogStalled) {
			t.Fatalf("step %d: error %v, want the stalled log error", i, err)
		}
		if log.last() != uint64(i+1) {
			t.Fatalf("step %d: last LSN %d, want %d", i, log.last(), i+1)
		}
	}
	if eng.AppliedLSN() != 0 {
		t.Fatalf("the engine has LSN %d, and no record is committed", eng.AppliedLSN())
	}

	log.onWait = nil
	log.commitTo(log.last())
	mustCommit(t, tbl, log.last())
	meta, val := mustGet(t, tbl, k)
	wantMeta(t, meta, 6, clk.ms.Load()+1000, 2)
	if string(val) != "n1" {
		t.Fatalf("value %q", val)
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(4, 12)})
}

func TestTruncate(t *testing.T) {
	tbl, eng, log, _ := stalledTable(t)
	a, b := valueKey(t, 1, "a"), valueKey(t, 1, "b")
	lk := listKey(t, 1, "l")
	log.stalled = false
	mustSet(t, tbl, kvstore.SetReq{Key: a, Value: []byte("a1")})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(1)})
	log.stalled = true
	for _, step := range []func() error{
		func() error { _, err := tbl.Set(bg, kvstore.SetReq{Key: a, Value: []byte("a2")}); return err },
		func() error { _, err := tbl.Set(bg, kvstore.SetReq{Key: b, Value: []byte("b1")}); return err },
		func() error { _, err := tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(2)}); return err },
		func() error { return tbl.Delete(bg, kvstore.DeleteReq{Key: a}) },
		func() error { _, err := tbl.Set(bg, kvstore.SetReq{Key: a, Value: []byte("a3")}); return err },
	} {
		if err := step(); !errors.Is(err, errLogStalled) {
			t.Fatalf("error %v, want the stalled log error", err)
		}
	}

	// LSN 3 commits after all.  the records above it are dropped.
	log.commitTo(3)
	log.truncateTo(3)
	tbl.Truncate(3)
	log.stalled = false

	meta, val := mustGet(t, tbl, a)
	if meta.Version != 2 || string(val) != "a2" {
		t.Fatalf("key a is version %d value %q after the truncate, want version 2 value a2", meta.Version, val)
	}
	wantNotFound(t, tbl, b)
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 2)})

	// the next write gets the LSN after the truncate point and builds on
	// the state that is left.
	wantMeta(t, mustSet(t, tbl, kvstore.SetReq{Key: a, Value: []byte("a4"), Expected: new(uint64(2))}), 3, 0, 2)
	bMeta := mustSet(t, tbl, kvstore.SetReq{Key: b, Value: []byte("b2"), Expected: new(uint64(0))})
	if bMeta.Version <= 3 {
		t.Fatalf("new key b after truncate got version %d, want > 3", bMeta.Version)
	}
	wantMeta(t, bMeta, bMeta.Version, 0, 2)
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(3)})
	if log.last() != 6 {
		t.Fatalf("last LSN %d, want 6", log.last())
	}
	mustCommit(t, tbl, 6)
	if eng.AppliedLSN() != 6 || tbl.OverlayBytes() != 0 {
		t.Fatalf("applied LSN %d and %d overlay bytes", eng.AppliedLSN(), tbl.OverlayBytes())
	}
	requireRow(t, eng, a, 3, "a4")
	requireRow(t, eng, b, bMeta.Version, "b2")
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 2), seqItem(3, 6)})

	// a truncate of everything that is not applied leaves the engine.
	log.stalled = true
	_, err := tbl.Set(bg, kvstore.SetReq{Key: a, Value: []byte("a5")})
	wantErr(t, err, errLogStalled)
	log.truncateTo(6)
	tbl.Truncate(6)
	tbl.Truncate(6)
	if tbl.OverlayBytes() != 0 {
		t.Fatalf("%d overlay bytes after a truncate of every record", tbl.OverlayBytes())
	}
	requireRow(t, eng, a, 3, "a4")
}

func TestCommitBatches(t *testing.T) {
	clk := newFakeClock(1000)
	eng := &spyEngine{MemEngine: NewMemEngine()}
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine:          eng,
		Log:             log,
		Clock:           clk,
		ApplyBatchBytes: 2*(400+applyMutationOverhead) + 88, // fits two 400B puts + per-mutation overhead and three 0B ops
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := func(i int) kvstore.Key { return valueKey(t, 1, fmt.Sprintf("k%d", i)) }
	val := func(n int) []byte { return bytes.Repeat([]byte{byte(n)}, n) }

	// LSN 1 to 5 have 400 bytes each, LSN 6 has 5000, LSN 7 to 9 have none.
	for i := 1; i <= 5; i++ {
		mustSet(t, tbl, kvstore.SetReq{Key: k(i), Value: val(400), TTL: time.Hour})
	}
	mustSet(t, tbl, kvstore.SetReq{Key: k(6), Value: val(5000)})
	if err := tbl.Extend(bg, k(1), clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: k(2)}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := tbl.Extend(bg, k(3), clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}

	// a commit point in a batch applies up to that point only.
	mustCommit(t, tbl, 3)
	mustCommit(t, tbl, 3)
	mustCommit(t, tbl, 9)
	mustCommit(t, tbl, 9)
	want := []spyApply{
		{lsn: 2, muts: 2, bytes: 800},
		{lsn: 3, muts: 1, bytes: 400},
		{lsn: 5, muts: 2, bytes: 800},
		{lsn: 6, muts: 1, bytes: 5000},
		{lsn: 9, muts: 3, bytes: 0},
	}
	if fmt.Sprint(eng.applies) != fmt.Sprint(want) {
		t.Fatalf("Apply calls %+v, want %+v", eng.applies, want)
	}
	if eng.AppliedLSN() != 9 || tbl.OverlayBytes() != 0 {
		t.Fatalf("applied LSN %d and %d overlay bytes", eng.AppliedLSN(), tbl.OverlayBytes())
	}

	// the mutations of one WAL record reach the engine in one Apply, also
	// when they are larger than the bound.
	eng.applies = nil
	var payload []byte
	for i := 10; i < 14; i++ {
		payload = AppendMutation(payload, memPut(k(i), 1, string(val(600))))
	}
	if err := tbl.AddReplicated(10, payload); err != nil {
		t.Fatalf("AddReplicated: %v", err)
	}
	if err := tbl.AddReplicated(11, AppendMutation(nil, memPut(k(20), 1, "x"))); err != nil {
		t.Fatalf("AddReplicated: %v", err)
	}
	mustCommit(t, tbl, 11)
	want = []spyApply{
		{lsn: 10, muts: 4, bytes: 2400},
		{lsn: 11, muts: 1, bytes: 1},
	}
	if fmt.Sprint(eng.applies) != fmt.Sprint(want) {
		t.Fatalf("Apply calls %+v, want %+v", eng.applies, want)
	}
}

func TestCommitEngineError(t *testing.T) {
	clk := newFakeClock(1000)
	eng := &spyEngine{MemEngine: NewMemEngine()}
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := valueKey(t, 1, "a")
	mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v1")})
	mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v2")})
	used := tbl.OverlayBytes()

	boom := errors.New("disk full")
	eng.fail = boom
	wantErr(t, tbl.Commit(2), boom)

	// the records stay in the overlay, so reads and writes still see them.
	if tbl.OverlayBytes() != used || eng.AppliedLSN() != 0 {
		t.Fatalf("a failed Apply changed the overlay to %d bytes or the applied LSN to %d", tbl.OverlayBytes(), eng.AppliedLSN())
	}
	meta, val := mustGet(t, tbl, k)
	if meta.Version != 2 || string(val) != "v2" {
		t.Fatalf("version %d value %q after a failed Apply", meta.Version, val)
	}
	wantMeta(t, mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v3"), Expected: new(uint64(2))}), 3, 0, 2)

	mustCommit(t, tbl, 3)
	if tbl.OverlayBytes() != 0 || eng.AppliedLSN() != 3 {
		t.Fatalf("%d overlay bytes and applied LSN %d after the second Commit", tbl.OverlayBytes(), eng.AppliedLSN())
	}
	requireRow(t, eng, k, 3, "v3")
}

// TestStageErrorWritesNothing checks a write that the log refuses.  the
// overlay does not keep its record or its budget.
func TestStageErrorWritesNothing(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, eng, log := newTestTable(t, clk)
	k := valueKey(t, 1, "a")
	lk := listKey(t, 1, "l")
	mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v1"), TTL: time.Minute})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(1)})
	used := tbl.OverlayBytes()

	fenced := errors.New("fenced")
	log.stageErr = fenced
	_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v2")})
	wantErr(t, err, fenced)
	wantErr(t, tbl.Extend(bg, k, clk.NowMS()+time.Hour.Milliseconds()), fenced)
	wantErr(t, tbl.Delete(bg, kvstore.DeleteReq{Key: k}), fenced)
	_, err = tbl.Push(bg, kvstore.PushReq{Key: lk, Item: testItem(2)})
	wantErr(t, err, fenced)
	wantErr(t, tbl.Remove(bg, kvstore.RemoveReq{Key: lk, IDs: []string{testItem(1).ID}}), fenced)
	wantErr(t, tbl.Clear(bg, lk), fenced)
	if tbl.OverlayBytes() != used || log.last() != 2 {
		t.Fatalf("refused writes left %d overlay bytes, want %d, and last LSN %d", tbl.OverlayBytes(), used, log.last())
	}

	log.stageErr = nil
	meta, val := mustGet(t, tbl, k)
	wantMeta(t, meta, 1, clk.ms.Load()+60_000, 2)
	if string(val) != "v1" {
		t.Fatalf("value %q", val)
	}
	wantMeta(t, mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v2"), Expected: new(uint64(1))}), 2, 0, 2)
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 2)})
	mustCommit(t, tbl, log.last())
	if eng.AppliedLSN() != 3 || tbl.OverlayBytes() != 0 {
		t.Fatalf("applied LSN %d and %d overlay bytes", eng.AppliedLSN(), tbl.OverlayBytes())
	}
}

// TestFinishErrorKeepsRecord checks a write whose commit wait failed.  the
// record stays, and a later Commit applies it.
func TestFinishErrorKeepsRecord(t *testing.T) {
	tbl, eng, log, _ := stalledTable(t)
	k := valueKey(t, 1, "a")
	_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v1")})
	wantErr(t, err, errLogStalled)
	if tbl.OverlayBytes() == 0 || eng.AppliedLSN() != 0 {
		t.Fatalf("the record of a failed commit wait is not in the overlay")
	}
	log.commitTo(1)
	mustCommit(t, tbl, 1)
	requireRow(t, eng, k, 1, "v1")
}

// TestAddReplicated runs a follower Table on the payloads of a primary.
func TestAddReplicated(t *testing.T) {
	clk := newFakeClock(1000)
	primary, peng, log := newTestTable(t, clk)
	a, b := valueKey(t, 1, "a"), valueKey(t, 1, "b")
	lk := listKey(t, 1, "l")
	mustSet(t, primary, kvstore.SetReq{Key: a, Value: []byte("a1"), TTL: time.Minute})
	mustSet(t, primary, kvstore.SetReq{Key: b, Value: []byte("b1")})
	mustPush(t, primary, kvstore.PushReq{Key: lk, Item: testItem(1), TTL: time.Hour})
	if err := primary.Extend(bg, a, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	mustSet(t, primary, kvstore.SetReq{Key: a, Value: []byte{}, Expected: new(uint64(1))})
	if err := primary.Delete(bg, kvstore.DeleteReq{Key: b}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustPush(t, primary, kvstore.PushReq{Key: lk, Item: testItem(2), TTL: time.Hour})
	mustRemove(t, primary, kvstore.RemoveReq{Key: lk, IDs: []string{testItem(1).ID}})
	last := log.last()
	mustCommit(t, primary, last)

	// the follower has a clock with another time.  it must not read it.
	fclk := newFakeClock(999_999_999)
	follower, feng, flog := newTestTable(t, fclk)
	flog.onWait = func(lsn uint64) error {
		// the follower's own log has no records.  a read asks it, and the
		// test says that the commit point of the primary covers the LSN.
		return nil
	}
	reads := fclk.reads.Load()
	for lsn := uint64(1); lsn <= last; lsn++ {
		// the caller uses its buffer again after the call.
		buf := bytes.Clone(log.record(lsn).payload)
		if err := follower.AddReplicated(lsn, buf); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lsn, err)
		}
		clear(buf)
		if lsn == 4 {
			mustCommit(t, follower, 2)
		}
	}
	if feng.AppliedLSN() != 2 {
		t.Fatalf("the follower engine has LSN %d before the commit point moved past 2", feng.AppliedLSN())
	}

	// an LSN that the Table has is refused, and so is a bad payload.
	if err := follower.AddReplicated(last, log.record(last).payload); err == nil {
		t.Fatalf("AddReplicated of the last LSN again returned no error")
	}
	if err := follower.AddReplicated(2, log.record(2).payload); err == nil {
		t.Fatalf("AddReplicated of an applied LSN returned no error")
	}
	wantErr(t, follower.AddReplicated(last+1, []byte{1, 2, 3}), ErrBadPayload)
	wantErr(t, follower.AddReplicated(last+1, nil), ErrBadPayload)

	mustCommit(t, follower, last)
	if got := fclk.reads.Load(); got != reads {
		t.Fatalf("AddReplicated and Commit read the clock %d times", got-reads)
	}
	if follower.OverlayBytes() != 0 {
		t.Fatalf("%d overlay bytes on the follower after the last Commit", follower.OverlayBytes())
	}
	requireSameRows(t, "follower engine", dumpEngine(t, peng), dumpEngine(t, feng))

	// a new Table on an engine starts after the applied LSN of the engine.
	again, err := NewTable(TableOptions{Engine: feng, Log: newFakeLog(), Clock: fclk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	if err := again.AddReplicated(last, log.record(last).payload); err == nil {
		t.Fatalf("AddReplicated of an LSN that the engine has returned no error")
	}
	if err := again.AddReplicated(last+5, AppendMutation(nil, memPut(b, 1, "b2"))); err != nil {
		t.Fatalf("AddReplicated after a gap in the LSNs: %v", err)
	}
	mustCommit(t, again, last+5)
	requireRow(t, feng, b, 1, "b2")
}

// TestFollowerOverlayThenPrimary checks a Table that was a follower and
// then serves requests with records in its overlay.
func TestFollowerOverlayThenPrimary(t *testing.T) {
	clk := newFakeClock(1000)
	src, _, slog := newTestTable(t, clk)
	a := valueKey(t, 1, "a")
	lk := listKey(t, 1, "l")
	mustSet(t, src, kvstore.SetReq{Key: a, Value: []byte("a1"), TTL: time.Minute})
	if err := src.Extend(bg, a, clk.NowMS()+time.Hour.Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	mustPush(t, src, kvstore.PushReq{Key: lk, Item: testItem(1)})

	tbl, eng, log := newTestTable(t, clk)
	for lsn := uint64(1); lsn <= 3; lsn++ {
		p := slog.record(lsn).payload
		if err := tbl.AddReplicated(lsn, p); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lsn, err)
		}
		// the Table's own log gets the same records, as a follower's WAL.
		if _, err := log.Stage(p); err != nil {
			t.Fatalf("Stage: %v", err)
		}
	}
	log.commitTo(3)
	mustCommit(t, tbl, 1)

	// the meta record at LSN 2 is in the overlay and has no value length.
	// the value is in the engine.
	meta, val := mustGet(t, tbl, a)
	wantMeta(t, meta, 1, clk.ms.Load()+3_600_000, 2)
	if string(val) != "a1" {
		t.Fatalf("value %q", val)
	}
	wantMeta(t, mustSet(t, tbl, kvstore.SetReq{Key: a, Value: []byte("a22"), Expected: new(uint64(1))}), 2, 0, 3)
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(2)})
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(1, 3), seqItem(2, 5)})
	mustCommit(t, tbl, log.last())
	requireRow(t, eng, a, 2, "a22")
}

// TestGetThroughMetaRecords checks the value of a key whose newest overlay
// records are meta records.
func TestGetThroughMetaRecords(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, _, log := newTestTable(t, clk)
	a, b := valueKey(t, 1, "a"), valueKey(t, 1, "b")
	now := clk.ms.Load()

	// the value of a is in the engine and the value of b is in the overlay.
	aMeta := mustSet(t, tbl, kvstore.SetReq{Key: a, Value: []byte("in engine"), TTL: time.Second})
	mustCommit(t, tbl, log.last())
	bMeta := mustSet(t, tbl, kvstore.SetReq{Key: b, Value: []byte("in overlay"), TTL: time.Second})
	wantVers := []uint64{aMeta.Version, bMeta.Version}
	for i, k := range []kvstore.Key{a, b} {
		want := []string{"in engine", "in overlay"}[i]
		for j := 1; j <= 3; j++ {
			if err := tbl.Extend(bg, k, now+int64(j)*time.Minute.Milliseconds()); err != nil {
				t.Fatalf("Extend: %v", err)
			}
			meta, val := mustGet(t, tbl, k)
			wantMeta(t, meta, wantVers[i], now+int64(j)*60_000, len(want))
			if string(val) != want {
				t.Fatalf("value %q, want %q", val, want)
			}
		}
	}

	// the same after the engine has every record.
	mustCommit(t, tbl, log.last())
	meta, val := mustGet(t, tbl, b)
	wantMeta(t, meta, bMeta.Version, now+180_000, 10)
	if string(val) != "in overlay" {
		t.Fatalf("value %q", val)
	}
}

func TestSweep(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, eng, log := newTestTable(t, clk)
	name := func(i int) string { return fmt.Sprintf("k%02d", i) }

	// 10 values and 5 lists expire after 1 second, 10 values after 1 hour,
	// and 10 values never.
	for i := range 10 {
		mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, name(i)), Value: []byte("soon"), TTL: time.Second})
		mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 2, name(i)), Value: []byte("later"), TTL: time.Hour})
		mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 3, name(i)), Value: []byte("never")})
	}
	for i := range 5 {
		mustPush(t, tbl, kvstore.PushReq{Key: listKey(t, 1, name(i)), Item: testItem(i), TTL: time.Second})
	}
	mustCommit(t, tbl, log.last())

	sweepAll := func(limit int) int {
		t.Helper()
		total := 0
		var cursor []byte
		for {
			next, n, err := tbl.Sweep(bg, cursor, limit)
			if err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			total += n
			if next == nil {
				return total
			}
			cursor = next
		}
	}

	// nothing is expired yet.
	staged := log.last()
	if n := sweepAll(7); n != 0 || log.last() != staged {
		t.Fatalf("a sweep with no expired key deleted %d and staged %d records", n, log.last()-staged)
	}

	clk.advance(time.Second)
	// two expired keys get a new value that the engine does not have yet.
	// one has no expiry and one has a later expiry.  the sweep must see
	// the overlay and keep both.
	mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, name(0)), Value: []byte("new")})
	mustPush(t, tbl, kvstore.PushReq{Key: listKey(t, 1, name(0)), Item: testItem(9), TTL: time.Hour})
	// one expired key is deleted in the overlay.  the sweep must not write
	// a second delete.
	mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, name(1)), Value: []byte("new")})
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: valueKey(t, 1, name(1))}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	staged = log.last()

	if n := sweepAll(4); n != 12 {
		t.Fatalf("the sweep deleted %d entries, want 12", n)
	}
	if got := log.last() - staged; got != 12 {
		t.Fatalf("the sweep staged %d records, want 12", got)
	}
	// every record of the sweep is a value delete or a list items+header delete.
	for lsn := staged + 1; lsn <= log.last(); lsn++ {
		muts, err := DecodeMutations(nil, log.record(lsn).payload)
		if err != nil {
			t.Fatalf("sweep record at LSN %d: err %v", lsn, err)
		}
		switch {
		case len(muts) == 1 && muts[0].Key.Kind == kvstore.KindValue && muts[0].Op == OpDelete:
		case len(muts) == 2 && muts[0].Key.Kind == kvstore.KindList && muts[0].Op == OpDeleteListItems && muts[1].Op == OpDelete:
		default:
			t.Fatalf("sweep record at LSN %d: unexpected mutations %+v", lsn, muts)
		}
	}

	// a second sweep before the engine has the deletes writes nothing.
	if n := sweepAll(100); n != 0 || log.last() != staged+12 {
		t.Fatalf("a second sweep deleted %d entries", n)
	}

	mustCommit(t, tbl, log.last())
	rows := dumpEngine(t, eng)
	if len(rows) != 22 {
		t.Fatalf("the engine has %d keys after the sweep, want 22", len(rows))
	}
	for k, row := range rows {
		if expired(row.meta.ExpiresAtMS, clk.ms.Load()) {
			t.Fatalf("expired key %q of tenant %d is in the engine after the sweep", k.PartName(), k.Tenant[0])
		}
	}
	if _, val := mustGet(t, tbl, valueKey(t, 1, name(0))); string(val) != "new" {
		t.Fatalf("the sweep deleted a key with a new value")
	}
	lk0 := listKey(t, 1, name(0))
	lk0Stat := mustStat(t, tbl, lk0)
	if lk0Stat.Count != 1 || lk0Stat.LastSeq <= 1 {
		t.Fatalf("list stat after push to expired list: %+v", lk0Stat)
	}
	wantItems(t, mustPeek(t, tbl, lk0, 0, kvstore.NoMaxSeq), []kvstore.Item{seqItem(9, lk0Stat.LastSeq)})

	// a bad limit is an error, and the cursor comes back.
	cur := []byte("cursor")
	if next, _, err := tbl.Sweep(bg, cur, 0); err == nil || !bytes.Equal(next, cur) {
		t.Fatalf("Sweep with limit 0 returned cursor %q and error %v", next, err)
	}
}

// TestSweepErrors checks a sweep that cannot finish.  it returns the cursor
// it was given.
func TestSweepErrors(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine:       eng,
		Log:          log,
		Clock:        clk,
		OverlayBytes: 16 * (recCost + 1<<minBufShift),
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	for i := range 8 {
		mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, fmt.Sprintf("k%d", i)), Value: []byte("v"), TTL: time.Second})
	}
	mustCommit(t, tbl, log.last())
	clk.advance(time.Minute)

	// the log does not commit.  the deletes are staged and their outcome
	// is not known.
	log.stalled = true
	next, n, err := tbl.Sweep(bg, nil, 3)
	if !errors.Is(err, errLogStalled) || n != 0 || next != nil {
		t.Fatalf("Sweep on a stalled log returned cursor %v, %d, %v", next, n, err)
	}
	if log.last() != 8+3 {
		t.Fatalf("last LSN %d, want 11", log.last())
	}
	log.truncateTo(8)
	tbl.Truncate(8)
	log.stalled = false

	// the overlay has room for 2 of the 8 deletes.
	fill := tbl.OverlayBudget() - tbl.OverlayBytes() - 2*recCost
	tbl.used.Add(fill)
	_, n, err = tbl.Sweep(bg, nil, 100)
	if !errors.Is(err, kvstore.ErrOverlayFull) || n != 2 {
		t.Fatalf("Sweep with a full overlay returned %d, %v", n, err)
	}
	tbl.used.Add(-fill)
	mustCommit(t, tbl, log.last())

	next, n, err = tbl.Sweep(bg, nil, 100)
	if err != nil || n != 6 || next != nil {
		t.Fatalf("the last Sweep returned cursor %v, %d, %v", next, n, err)
	}
	mustCommit(t, tbl, log.last())
	if rows := dumpEngine(t, eng); len(rows) != 0 || tbl.OverlayBytes() != 0 {
		t.Fatalf("%d keys and %d overlay bytes after the sweep", len(rows), tbl.OverlayBytes())
	}
}

// aliasLog is a Log that keeps the payload slice of Stage in the staged
// record and reads it in Finish, as a lifecycle that gives the record to a
// replicator does.
type aliasLog struct {
	next   uint64
	copies map[uint64][]byte
	// inFinish runs in Finish before the log reads the payload.
	inFinish func(lsn uint64)
	bad      []uint64
}

func (l *aliasLog) Stage(payload []byte) (Staged, error) {
	l.next++
	s := Staged{LSN: l.next}
	s.Record.LSN = l.next
	s.Record.Payload = payload
	l.copies[l.next] = bytes.Clone(payload)
	return s, nil
}

func (l *aliasLog) Finish(_ context.Context, s Staged) error {
	if l.inFinish != nil {
		l.inFinish(s.LSN)
	}
	if !bytes.Equal(s.Record.Payload, l.copies[s.LSN]) {
		l.bad = append(l.bad, s.LSN)
	}
	return nil
}

func (l *aliasLog) WaitCommitted(context.Context, uint64) error {
	return nil
}

// TestStagedPayloadStableUntilFinish checks that the bytes given to
// Log.Stage do not change before Log.Finish returns.  the record is applied
// and dropped from the overlay, and other writes run, while Finish has not
// read the payload yet.
func TestStagedPayloadStableUntilFinish(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := &aliasLog{copies: make(map[uint64][]byte)}
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	a := valueKey(t, 1, "a")
	lk := listKey(t, 1, "l")
	val := bytes.Repeat([]byte("A"), 100)
	other := bytes.Repeat([]byte("B"), 100)
	mustSet(t, tbl, kvstore.SetReq{Key: a, Value: val, TTL: time.Hour})

	depth := 0
	log.inFinish = func(lsn uint64) {
		if depth > 0 {
			return
		}
		depth++
		defer func() { depth-- }()
		// the record leaves the overlay, and writes of the same sizes on
		// other keys take buffers from the pools.
		mustCommit(t, tbl, lsn)
		for i := range 4 {
			mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 2, fmt.Sprintf("o%d", i)), Value: other, TTL: time.Hour})
			if err := tbl.Extend(bg, valueKey(t, 2, fmt.Sprintf("o%d", i)), clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
				t.Fatalf("Extend: %v", err)
			}
			if err := tbl.Delete(bg, kvstore.DeleteReq{Key: valueKey(t, 2, fmt.Sprintf("o%d", i))}); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
	}
	mustSet(t, tbl, kvstore.SetReq{Key: a, Value: val, TTL: time.Hour})
	if err := tbl.Extend(bg, a, clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "x", Value: val}})
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: a}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if len(log.bad) != 0 {
		t.Fatalf("the payloads of LSNs %v changed between Stage and Finish", log.bad)
	}
	mustCommit(t, tbl, log.next)
	if tbl.OverlayBytes() != 0 {
		t.Fatalf("%d overlay bytes after every Finish and Commit", tbl.OverlayBytes())
	}
}

// hookEngine calls onGet/onScan one time before a Get/ScanListItems, and sends
// on applied after each Apply. It intentionally embeds Engine (not *MemEngine)
// so it exercises the non-ListSnapshotter fallback scan path.
type hookEngine struct {
	Engine
	onGet   func()
	onScan  func()
	applied chan struct{}
}

func (e *hookEngine) Get(k kvstore.Key) (kvstore.Meta, Pinned, bool, error) {
	if f := e.onGet; f != nil {
		e.onGet = nil
		f()
	}
	return e.Engine.Get(k)
}

func (e *hookEngine) ScanListItems(k kvstore.Key, minSeq, maxSeq uint64, fn func(seq uint64, itemID string, val []byte) bool) error {
	if f := e.onScan; f != nil {
		e.onScan = nil
		f()
	}
	return e.Engine.ScanListItems(k, minSeq, maxSeq, fn)
}

func (e *hookEngine) Apply(muts []Mutation, lsn uint64) error {
	err := e.Engine.Apply(muts, lsn)
	if e.applied != nil {
		e.applied <- struct{}{}
	}
	return err
}

// TestReadDuringCommit checks a read that takes the meta from an overlay
// record and the value from the engine, while Commit applies a newer value
// of the key between the two.  the read must not return the old meta with
// the new value.
func TestReadDuringCommit(t *testing.T) {
	clk := newFakeClock(1000)
	eng := &hookEngine{Engine: NewMemEngine()}
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := valueKey(t, 1, "a")

	// the engine has the value at LSN 1.  the overlay gets a meta record
	// at LSN 2 that is not committed.
	mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v1"), TTL: time.Second})
	mustCommit(t, tbl, 1)
	log.stalled = true
	if err := tbl.Extend(bg, k, clk.NowMS()+time.Hour.Milliseconds()); !errors.Is(err, errLogStalled) {
		t.Fatalf("Extend: %v", err)
	}

	// the read waits for LSN 2.  a new value arrives at LSN 3 during the
	// wait, and the log commits both.
	log.onWait = func(lsn uint64) error {
		if lsn != 2 {
			t.Errorf("read waited for LSN %d, want 2", lsn)
		}
		if _, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: []byte("v2")}); !errors.Is(err, errLogStalled) {
			t.Errorf("Set during the wait: %v", err)
		}
		log.commitTo(3)
		return nil
	}
	// the read then answers from LSN 2 and asks the engine for the value.
	// before the engine answers, Commit applies LSN 2 and 3.  Commit then
	// waits for the lock of the key, which the read has.
	eng.applied = make(chan struct{}, 1)
	done := make(chan error, 1)
	eng.onGet = func() {
		go func() {
			done <- tbl.Commit(3)
		}()
		<-eng.applied
	}

	meta, val := mustGet(t, tbl, k)
	if err := <-done; err != nil {
		t.Fatalf("Commit: %v", err)
	}
	got := fmt.Sprintf("version %d value %s", meta.Version, val)
	if got != "version 1 value v1" && got != "version 2 value v2" {
		t.Fatalf("the read returned %s, which is the meta of one record with the value of another", got)
	}
	if eng.onGet != nil {
		t.Fatalf("the read did not ask the engine for the value")
	}
}

func TestExtendPreservesValueLenAcrossReplayAndRestart(t *testing.T) {
	clk := newFakeClock(1_000_000)
	primary, peng, plog := newTestTable(t, clk)
	k := valueKey(t, 1, "big")
	val := bytes.Repeat([]byte("z"), 137)

	m1 := mustSet(t, primary, kvstore.SetReq{Key: k, Value: val, TTL: time.Minute})
	wantMeta(t, m1, m1.Version, clk.ms.Load()+60_000, len(val))
	mustCommit(t, primary, plog.last())

	clk.advance(10 * time.Second)
	wantExp := clk.ms.Load() + 120_000
	if err := primary.Extend(bg, k, wantExp); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	// Overlay Get sees preserved ValueLen.
	gotMeta, gotVal := mustGet(t, primary, k)
	wantMeta(t, gotMeta, m1.Version, wantExp, len(val))
	if !bytes.Equal(gotVal, val) {
		t.Fatalf("value mismatch")
	}
	// After Commit, engine GetMeta directly preserves ValueLen.
	mustCommit(t, primary, plog.last())
	engMeta, ok, err := peng.GetMeta(k)
	if err != nil || !ok {
		t.Fatalf("GetMeta: ok=%v err=%v", ok, err)
	}
	wantMeta(t, engMeta, m1.Version, wantExp, len(val))

	// Follower WAL replay preserves ValueLen.
	follower, feng, _ := newTestTable(t, newFakeClock(42))
	for lsn := uint64(1); lsn <= plog.last(); lsn++ {
		if err := follower.AddReplicated(lsn, plog.record(lsn).payload); err != nil {
			t.Fatalf("AddReplicated(%d): %v", lsn, err)
		}
	}
	mustCommit(t, follower, plog.last())
	fMeta, ok, err := feng.GetMeta(k)
	if err != nil || !ok {
		t.Fatalf("follower GetMeta: ok=%v err=%v", ok, err)
	}
	wantMeta(t, fMeta, m1.Version, wantExp, len(val))

	// Crash + replay from WAL preserves ValueLen.
	peng.Crash()
	restarted, err := NewTable(TableOptions{Engine: peng, Log: newFakeLog(), Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	for lsn := peng.AppliedLSN() + 1; lsn <= plog.last(); lsn++ {
		if err := restarted.AddReplicated(lsn, plog.record(lsn).payload); err != nil {
			t.Fatalf("replay AddReplicated(%d): %v", lsn, err)
		}
	}
	mustCommit(t, restarted, plog.last())
	rMeta, ok, err := peng.GetMeta(k)
	if err != nil || !ok {
		t.Fatalf("restarted GetMeta: ok=%v err=%v", ok, err)
	}
	wantMeta(t, rMeta, m1.Version, wantExp, len(val))
}

func TestVersionMonotonicAcrossDeleteAndRestart(t *testing.T) {
	clk := newFakeClock(1_000_000)
	tbl, eng, log := newTestTable(t, clk)
	k := valueKey(t, 1, "reuse")

	m1 := mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v1")})
	m2 := mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v2")})
	if m2.Version != m1.Version+1 {
		t.Fatalf("overwrite version %d, want %d", m2.Version, m1.Version+1)
	}
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: k}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustCommit(t, tbl, log.last())
	if _, err := eng.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Simulate restart with a fresh Table seeded via SetLastLSN
	// (including trailing non-KV WAL records past eng.AppliedLSN).
	walTip := log.last() + 5
	restarted, err := NewTable(TableOptions{
		Engine: eng,
		Log:    newFakeLog(),
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	restarted.SetLastLSN(walTip)
	m3 := mustSet(t, restarted, kvstore.SetReq{Key: k, Value: []byte("v3")})
	if m3.Version <= m2.Version || m3.Version != walTip+1 {
		t.Fatalf("recreated version after restart = %d, want %d (> %d)", m3.Version, walTip+1, m2.Version)
	}

	// SetLastLSN monotonically advances the version floor.
	restarted.SetLastLSN(walTip + 20)
	k2 := valueKey(t, 1, "fresh")
	mk2 := mustSet(t, restarted, kvstore.SetReq{Key: k2, Value: []byte("x")})
	if mk2.Version != walTip+21 {
		t.Fatalf("k2 version = %d, want %d", mk2.Version, walTip+21)
	}
}

func TestAdvanceCommitAndApplySplit(t *testing.T) {
	t.Run("advance_unblocks_reads_and_apply_clamps_to_committed", func(t *testing.T) {
		tbl, eng, log, _ := stalledTable(t)
		k1 := valueKey(t, 1, "k1")
		k2 := valueKey(t, 1, "k2")

		_, err := tbl.Set(bg, kvstore.SetReq{Key: k1, Value: []byte("v1")})
		wantErr(t, err, errLogStalled)
		_, err = tbl.Set(bg, kvstore.SetReq{Key: k2, Value: []byte("v2")})
		wantErr(t, err, errLogStalled)

		// Apply before AdvanceCommit must not apply anything to the engine.
		if err := tbl.Apply(2); err != nil {
			t.Fatalf("Apply(2) before AdvanceCommit: %v", err)
		}
		if eng.AppliedLSN() != 0 {
			t.Fatalf("AppliedLSN = %d before AdvanceCommit, want 0", eng.AppliedLSN())
		}

		// AdvanceCommit(1) unblocks reads of k1 immediately with zero WaitCommitted
		// and zero Engine.Apply calls.
		var waitCalls atomic.Int32
		log.onWait = func(lsn uint64) error {
			waitCalls.Add(1)
			return errLogStalled
		}
		tbl.AdvanceCommit(1)
		if eng.AppliedLSN() != 0 {
			t.Fatalf("AdvanceCommit unexpectedly applied to engine: %d", eng.AppliedLSN())
		}
		_, val := mustGet(t, tbl, k1)
		if string(val) != "v1" {
			t.Fatalf("k1 value %q, want v1", val)
		}
		if waitCalls.Load() != 0 {
			t.Fatalf("Get of AdvanceCommit'd key called WaitCommitted %d times, want 0", waitCalls.Load())
		}

		// k2 at LSN 2 is still uncommitted, so Apply(2) must clamp to committed (1).
		if err := tbl.Apply(2); err != nil {
			t.Fatalf("Apply(2): %v", err)
		}
		if eng.AppliedLSN() != 1 {
			t.Fatalf("AppliedLSN = %d, want 1 (clamped to committed)", eng.AppliedLSN())
		}

		// AdvanceCommit(2) + Apply(2) drains k2 into engine.
		tbl.AdvanceCommit(2)
		if err := tbl.Apply(2); err != nil {
			t.Fatalf("Apply(2) after AdvanceCommit(2): %v", err)
		}
		if eng.AppliedLSN() != 2 || tbl.OverlayBytes() != 0 {
			t.Fatalf("AppliedLSN=%d OverlayBytes=%d, want 2 and 0", eng.AppliedLSN(), tbl.OverlayBytes())
		}
	})

	t.Run("empty_suffix_advances_engine_marker", func(t *testing.T) {
		clk := newFakeClock(1000)
		eng := &spyEngine{MemEngine: NewMemEngine()}
		log := newFakeLog()
		tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		k := valueKey(t, 1, "k")
		mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("v1")})
		mustCommit(t, tbl, 1)
		if eng.AppliedLSN() != 1 {
			t.Fatalf("AppliedLSN = %d, want 1", eng.AppliedLSN())
		}

		// Advance commit past LSN 1 with no KV records for LSNs 2..5 (e.g. non-KV WAL records).
		tbl.AdvanceCommit(5)
		if err := tbl.Apply(5); err != nil {
			t.Fatalf("Apply(5): %v", err)
		}
		if eng.AppliedLSN() != 5 {
			t.Fatalf("AppliedLSN = %d after empty-suffix Apply(5), want 5", eng.AppliedLSN())
		}
		// Repeating Apply(5) does not call eng.Apply again.
		appliesBefore := len(eng.applies)
		if err := tbl.Apply(5); err != nil {
			t.Fatalf("Apply(5) repeat: %v", err)
		}
		if len(eng.applies) != appliesBefore {
			t.Fatalf("redundant Apply(5) invoked Engine.Apply")
		}
	})

	t.Run("concurrent_advance_apply_get_truncate", func(t *testing.T) {
		clk := newFakeClock(1_000_000)
		eng := NewMemEngine()
		log := newFakeLog()
		log.stalled = true
		tbl, err := NewTable(TableOptions{
			Engine:          eng,
			Log:             log,
			Clock:           clk,
			ApplyBatchBytes: 64,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}
		keys := []kvstore.Key{valueKey(t, 1, "a"), valueKey(t, 1, "b"), valueKey(t, 1, "c")}
		log.onWait = func(uint64) error { return errLogStalled }

		var stop atomic.Bool
		var wg sync.WaitGroup
		for r := range 4 {
			wg.Add(1)
			go func(r int) {
				defer wg.Done()
				var buf []byte
				for i := r; !stop.Load(); i++ {
					var err error
					_, buf, err = tbl.Get(bg, keys[i%len(keys)], buf[:0])
					if err != nil && !errors.Is(err, kvstore.ErrNotFound) && !errors.Is(err, errLogStalled) {
						t.Errorf("Get: %v", err)
						return
					}
				}
			}(r)
		}

		// Drive AdvanceCommit, Apply, Set, and Truncate concurrently with readers.
		var committed uint64
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				c := tbl.committed.Load()
				if err := tbl.Apply(c); err != nil {
					t.Errorf("Apply(%d): %v", c, err)
					return
				}
			}
		}()

		for i := range 200 {
			k := keys[i%len(keys)]
			_, err := tbl.Set(bg, kvstore.SetReq{Key: k, Value: fmt.Appendf(nil, "val-%d", i)})
			if !errors.Is(err, errLogStalled) {
				t.Fatalf("Set %d: %v", i, err)
			}
			if i%5 == 0 {
				// Truncate uncommitted tail above committed.
				log.truncateTo(committed)
				tbl.Truncate(committed)
			} else {
				committed = log.commitTo(log.last())
				tbl.AdvanceCommit(committed)
			}
		}
		stop.Store(true)
		wg.Wait()

		if err := tbl.Apply(committed); err != nil {
			t.Fatalf("final Apply: %v", err)
		}
		if eng.AppliedLSN() != committed || tbl.OverlayBytes() != 0 {
			t.Fatalf("AppliedLSN=%d OverlayBytes=%d, want %d and 0", eng.AppliedLSN(), tbl.OverlayBytes(), committed)
		}
	})
}

// TestListPushToExpiredDoesNotResurrect verifies that pushing onto an expired
// list whose old items are committed in the engine emits OpDeleteListItems and
// never resurrects stale items in the overlay or after Commit.
func TestListPushToExpiredDoesNotResurrect(t *testing.T) {
	clk := newFakeClock(10_000)
	tbl, eng, log := newTestTable(t, clk)
	lk := listKey(t, 1, "inbox")

	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "old1", Value: []byte("stale1")}, TTL: time.Second})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "old2", Value: []byte("stale2")}, TTL: time.Second})
	mustCommit(t, tbl, log.last())
	oldLastSeq := mustStat(t, tbl, lk).LastSeq

	// Expire the list on disk without sweeping it.
	clk.advance(time.Second)
	if items := mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq); len(items) != 0 {
		t.Fatalf("expired list returned %d items", len(items))
	}

	// Push one new item; check WAL record has OpDeleteListItems first.
	beforeLSN := log.last()
	if !mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "new1", Value: []byte("fresh")}, TTL: time.Hour}) {
		t.Fatalf("Push to expired list returned false")
	}
	muts, err := DecodeMutations(nil, log.record(beforeLSN+1).payload)
	if err != nil {
		t.Fatalf("DecodeMutations: %v", err)
	}
	if len(muts) != 3 || muts[0].Op != OpDeleteListItems || muts[1].Op != OpPutListItem || muts[2].Op != OpSetMeta {
		t.Fatalf("unexpected mutations for push to expired list: %+v", muts)
	}

	// Before Commit (overlay merge): only new1 is visible, old1/old2 are NOT resurrected.
	st := mustStat(t, tbl, lk)
	if st.Count != 1 || st.Bytes != 5 || st.LastSeq <= oldLastSeq {
		t.Fatalf("unexpected stat before Commit: %+v (oldLastSeq=%d)", st, oldLastSeq)
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{{ID: "new1", Seq: st.LastSeq, Value: []byte("fresh")}})
	// Pushing old1 now adds it as a brand-new item (not a duplicate).
	if !mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "old1", Value: []byte("reborn")}, TTL: time.Hour}) {
		t.Fatalf("Push of old1 after expiry returned false")
	}
	st2 := mustStat(t, tbl, lk)
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{
		{ID: "new1", Seq: st.LastSeq, Value: []byte("fresh")},
		{ID: "old1", Seq: st2.LastSeq, Value: []byte("reborn")},
	})

	// After Commit: engine contains ONLY new1 and reborn old1 (no stale old2).
	mustCommit(t, tbl, log.last())
	if _, _, ok, err := eng.GetListItemSeq(lk, "old2"); err != nil || ok {
		t.Fatalf("stale item old2 survived in engine: ok=%v err=%v", ok, err)
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{
		{ID: "new1", Seq: st.LastSeq, Value: []byte("fresh")},
		{ID: "old1", Seq: st2.LastSeq, Value: []byte("reborn")},
	})
}

// TestListLastSeqNeverRepeatsAcrossLifecycle verifies that LastSeq strictly
// increases across Remove-to-empty, Clear, expiry, and table restart.
func TestListLastSeqNeverRepeatsAcrossLifecycle(t *testing.T) {
	clk := newFakeClock(10_000)
	tbl, eng, log := newTestTable(t, clk)
	lk := listKey(t, 1, "seq")

	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(1)})
	s1 := mustStat(t, tbl, lk).LastSeq

	// Remove last item -> empty -> recreate.
	mustRemove(t, tbl, kvstore.RemoveReq{Key: lk, IDs: []string{testItem(1).ID}})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(2)})
	s2 := mustStat(t, tbl, lk).LastSeq
	if s2 <= s1 {
		t.Fatalf("LastSeq after remove-to-empty %d <= %d", s2, s1)
	}

	// Clear -> recreate.
	if err := tbl.Clear(bg, lk); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(3), TTL: time.Second})
	s3 := mustStat(t, tbl, lk).LastSeq
	if s3 <= s2 {
		t.Fatalf("LastSeq after Clear %d <= %d", s3, s2)
	}

	// Commit, expire, recreate.
	mustCommit(t, tbl, log.last())
	clk.advance(time.Second)
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: testItem(4)})
	s4 := mustStat(t, tbl, lk).LastSeq
	if s4 <= s3 {
		t.Fatalf("LastSeq after expiry %d <= %d", s4, s3)
	}

	// Clear, commit, flush, restart a brand-new Table on the same engine.
	if err := tbl.Clear(bg, lk); err != nil {
		t.Fatalf("Clear: %v", err)
	}
	mustCommit(t, tbl, log.last())
	if _, err := eng.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	tbl2, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable after restart: %v", err)
	}
	mustPush(t, tbl2, kvstore.PushReq{Key: lk, Item: testItem(5)})
	s5 := mustStat(t, tbl2, lk).LastSeq
	if s5 <= s4 {
		t.Fatalf("LastSeq after restart %d <= %d", s5, s4)
	}
}

// TestListOverlayMergePeekAndRemove exercises multi-op overlay merging on top
// of committed engine items: engine items, overlay push, overlay overwrite of
// engine item, overlay remove of engine item, and Peek with maxSeq and limit.
func TestListOverlayMergePeekAndRemove(t *testing.T) {
	clk := newFakeClock(10_000)
	tbl, _, log := newTestTable(t, clk)
	lk := listKey(t, 1, "merge")

	// Commit items a(1), b(2), c(3) into engine.
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "a", Value: []byte("a1")}})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "b", Value: []byte("b1")}})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "c", Value: []byte("c1")}})
	mustCommit(t, tbl, log.last())

	// Overlay mutations (NOT committed to engine yet):
	// - overwrite b -> "b2" (keeps seq 2)
	// - remove a (seq 1)
	// - push d (seq 6)
	// - push e (seq 7), then overwrite e -> "e2"
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "b", Value: []byte("b2")}, Overwrite: true})
	mustRemove(t, tbl, kvstore.RemoveReq{Key: lk, IDs: []string{"a"}})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "d", Value: []byte("d1")}})
	seqD := mustStat(t, tbl, lk).LastSeq
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "e", Value: []byte("e1")}})
	seqE := mustStat(t, tbl, lk).LastSeq
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "e", Value: []byte("e2")}, Overwrite: true})

	wantAll := []kvstore.Item{
		{ID: "b", Seq: 2, Value: []byte("b2")},
		{ID: "c", Seq: 3, Value: []byte("c1")},
		{ID: "d", Seq: seqD, Value: []byte("d1")},
		{ID: "e", Seq: seqE, Value: []byte("e2")},
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), wantAll)
	wantItems(t, mustPeek(t, tbl, lk, 2, kvstore.NoMaxSeq), wantAll[:2])
	wantItems(t, mustPeek(t, tbl, lk, 0, 3), wantAll[:2])
	wantItems(t, mustPeek(t, tbl, lk, 2, seqD), wantAll[:2])
	if items := mustPeek(t, tbl, lk, 0, 0); len(items) != 0 {
		t.Fatalf("Peek(0, 0) returned %d items, want 0", len(items))
	}

	// Remove mixed engine (c) and overlay (d) items in one call.
	mustRemove(t, tbl, kvstore.RemoveReq{Key: lk, IDs: []string{"c", "d", "c"}})
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{wantAll[0], wantAll[3]})

	// Commit and verify identical result from engine.
	mustCommit(t, tbl, log.last())
	wantItems(t, mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq), []kvstore.Item{wantAll[0], wantAll[3]})
}

// TestPeekReleasesStripeLockAndRetriesOnCommit checks that Peek releases the
// stripe lock before calling Engine.ScanListItems and retries if a concurrent
// Commit advances the engine past the snapshotted overlay record.
func TestPeekReleasesStripeLockAndRetriesOnCommit(t *testing.T) {
	clk := newFakeClock(10_000)
	eng := &hookEngine{Engine: NewMemEngine()}
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	lk := listKey(t, 1, "lockfree")

	// Commit a(1) and b(2) into the engine.
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "a", Value: []byte("a1")}})
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "b", Value: []byte("b1")}})
	mustCommit(t, tbl, log.last())

	// Stage c(3) in the overlay and commit it in memory without applying to engine.
	mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "c", Value: []byte("c1")}})
	lsnC := log.last()
	tbl.AdvanceCommit(lsnC)

	// While Peek is inside ScanListItems, perform another write on the same
	// stripe (proving the stripe lock is NOT held) and Commit it to the engine
	// (removing b and overwriting c -> c2).  Peek must not deadlock and must
	// retry instead of returning a torn mix of the old overlay and new engine.
	var scans int
	eng.onScan = func() {
		scans++
		mustRemove(t, tbl, kvstore.RemoveReq{Key: lk, IDs: []string{"b"}})
		mustPush(t, tbl, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "c", Value: []byte("c2")}, Overwrite: true})
		mustCommit(t, tbl, log.last())
	}

	got := mustPeek(t, tbl, lk, 0, kvstore.NoMaxSeq)
	if scans != 1 {
		t.Fatalf("onScan ran %d times, want 1", scans)
	}
	want := []kvstore.Item{
		{ID: "a", Seq: 1, Value: []byte("a1")},
		{ID: "c", Seq: lsnC, Value: []byte("c2")},
	}
	wantItems(t, got, want)
}

func TestTruncateLowersCommitPoint(t *testing.T) {
	for _, tc := range []struct {
		name         string
		truncateTo   uint64
		applyBefore  uint64
		wantStagedAt uint64
	}{
		{name: "truncate_to_2", truncateTo: 2, applyBefore: 2, wantStagedAt: 3},
		{name: "truncate_to_0", truncateTo: 0, applyBefore: 0, wantStagedAt: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tbl, _, log, _ := stalledTable(t)
			log.stalled = false

			keys := make([]kvstore.Key, 5)
			for i := range keys {
				keys[i] = valueKey(t, 1, fmt.Sprintf("k-%d", i+1))
				mustSet(t, tbl, kvstore.SetReq{Key: keys[i], Value: []byte(fmt.Sprintf("v-%d", i+1))})
			}
			if tc.applyBefore > 0 {
				mustCommit(t, tbl, tc.applyBefore)
			}
			tbl.AdvanceCommit(5)
			if got := tbl.committed.Load(); got != 5 {
				t.Fatalf("committed before truncate = %d, want 5", got)
			}

			// Reset log and truncate table down to tc.truncateTo.
			log.mu.Lock()
			log.recs = log.recs[:tc.truncateTo]
			log.committed = tc.truncateTo
			log.cuts++
			log.mu.Unlock()

			tbl.Truncate(tc.truncateTo)
			if got := tbl.committed.Load(); got != tc.truncateTo {
				t.Fatalf("committed after Truncate(%d) = %d, want %d", tc.truncateTo, got, tc.truncateTo)
			}
			if got := tbl.lastLSN.Load(); got != tc.truncateTo {
				t.Fatalf("lastLSN after Truncate(%d) = %d, want %d", tc.truncateTo, got, tc.truncateTo)
			}

			// Stage a new write at wantStagedAt while log is stalled (uncommitted).
			log.stalled = true
			targetKey := valueKey(t, 1, "post-truncate")
			_, err := tbl.Set(bg, kvstore.SetReq{Key: targetKey, Value: []byte("uncommitted")})
			wantErr(t, err, errLogStalled)
			if got := log.last(); got != tc.wantStagedAt {
				t.Fatalf("staged LSN = %d, want %d", got, tc.wantStagedAt)
			}

			// A read MUST treat wantStagedAt as uncommitted and block in WaitCommitted
			// until the commit point advances again.
			waitEntered := make(chan uint64, 1)
			releaseWait := make(chan struct{})
			log.onWait = func(lsn uint64) error {
				waitEntered <- lsn
				<-releaseWait
				return nil
			}

			type getResult struct {
				val []byte
				err error
			}
			resCh := make(chan getResult, 1)
			go func() {
				_, val, gErr := tbl.Get(bg, targetKey, nil)
				resCh <- getResult{val: val, err: gErr}
			}()

			select {
			case waitedLSN := <-waitEntered:
				if waitedLSN != tc.wantStagedAt {
					t.Fatalf("WaitCommitted called with LSN %d, want %d", waitedLSN, tc.wantStagedAt)
				}
			case res := <-resCh:
				t.Fatalf("Get returned prematurely without waiting for uncommitted LSN %d: val=%q err=%v", tc.wantStagedAt, res.val, res.err)
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for Get to call WaitCommitted(%d)", tc.wantStagedAt)
			}

			// Advance commit and release WaitCommitted; Get should now return the value.
			log.commitTo(tc.wantStagedAt)
			tbl.AdvanceCommit(tc.wantStagedAt)
			close(releaseWait)

			select {
			case res := <-resCh:
				if res.err != nil {
					t.Fatalf("Get after AdvanceCommit(%d): %v", tc.wantStagedAt, res.err)
				}
				if string(res.val) != "uncommitted" {
					t.Fatalf("Get value = %q, want %q", res.val, "uncommitted")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for Get to finish after commit")
			}
		})
	}
}

func TestLargeOverlayBuffersExactSizing(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	const budget = 4 * kvstore.MaxValueBytes
	tbl, err := NewTable(TableOptions{
		Engine:       eng,
		Log:          log,
		Clock:        clk,
		OverlayBytes: budget,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	if tbl.OverlayBudget() != budget {
		t.Fatalf("OverlayBudget = %d, want %d", tbl.OverlayBudget(), budget)
	}

	val := bytes.Repeat([]byte("A"), kvstore.MaxValueBytes)
	// a value above 1 MiB costs its exact size and not the next power of
	// two, so three values of MaxValueBytes fit a budget of four.
	for i := range 3 {
		k := valueKey(t, 1, fmt.Sprintf("big-%d", i))
		mustSet(t, tbl, kvstore.SetReq{Key: k, Value: val})
		wantMax := int64(i+1) * int64(kvstore.MaxValueBytes+maxMutationHead+recCost)
		if got := tbl.OverlayBytes(); got > wantMax {
			t.Fatalf("after %d writes of MaxValueBytes, OverlayBytes = %d, want <= %d", i+1, got, wantMax)
		}
	}
	// the fourth does not fit, because each record also costs its head and
	// recCost.
	_, err = tbl.Set(bg, kvstore.SetReq{Key: valueKey(t, 1, "big-3"), Value: val})
	wantErr(t, err, kvstore.ErrOverlayFull)

	mustCommit(t, tbl, log.last())
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("OverlayBytes after Commit = %d, want 0", got)
	}

	// a replicated record of MaxValueBytes also costs its exact size.
	payload := AppendMutation(nil, Mutation{
		Op:    OpPut,
		Key:   valueKey(t, 2, "rep-big"),
		Meta:  kvstore.Meta{Version: 1, ValueLen: uint32(len(val))},
		Value: val,
	})
	if !tbl.CanAdmitOverlay(int64(len(payload))) {
		t.Fatalf("CanAdmitOverlay(MaxValueBytes) = false on an empty overlay")
	}
	for i := range 3 {
		lsn := log.last() + uint64(i+1)
		if err := tbl.AddReplicatedBounded(lsn, payload); err != nil {
			t.Fatalf("AddReplicatedBounded #%d: %v", i, err)
		}
	}
	if got := tbl.OverlayBytes(); got != 3*int64(kvstore.MaxValueBytes+recCost) {
		t.Fatalf("replicated OverlayBytes = %d, want %d", got, 3*int64(kvstore.MaxValueBytes+recCost))
	}
	mustCommit(t, tbl, log.last()+3)
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("OverlayBytes after replicated Commit = %d, want 0", got)
	}
}

func TestOverlayBudgetReplicatedAdmission(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := newFakeLog()
	const oneCost = recCost + 1<<minBufShift
	tbl, err := NewTable(TableOptions{
		Engine:       eng,
		Log:          log,
		Clock:        clk,
		OverlayBytes: 2 * oneCost,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	if tbl.OverlayBudget() != 2*oneCost {
		t.Fatalf("OverlayBudget = %d, want %d", tbl.OverlayBudget(), 2*oneCost)
	}

	makePayload := func(name string, n int) []byte {
		return AppendMutation(nil, Mutation{
			Op:    OpPut,
			Key:   valueKey(t, 1, name),
			Meta:  kvstore.Meta{Version: 1, ValueLen: uint32(n)},
			Value: bytes.Repeat([]byte("x"), n),
		})
	}

	p1 := makePayload("k1", 100)
	p2 := makePayload("k2", 100)
	p3 := makePayload("k3", 100)

	if !tbl.CanAdmitOverlay(int64(len(p1))) {
		t.Fatalf("CanAdmitOverlay should admit first small record")
	}
	if err := tbl.AddReplicatedBounded(1, p1); err != nil {
		t.Fatalf("AddReplicatedBounded(1): %v", err)
	}
	if !tbl.CanAdmitOverlay(int64(len(p2))) {
		t.Fatalf("CanAdmitOverlay should admit second small record")
	}
	if err := tbl.AddReplicatedBounded(2, p2); err != nil {
		t.Fatalf("AddReplicatedBounded(2): %v", err)
	}
	if tbl.CanAdmitOverlay(int64(len(p3))) {
		t.Fatalf("CanAdmitOverlay should reject when overlay is full")
	}
	if err := tbl.AddReplicatedBounded(3, p3); !errors.Is(err, kvstore.ErrOverlayFull) {
		t.Fatalf("AddReplicatedBounded(3) = %v, want ErrOverlayFull", err)
	}
	// Rejected write must not mutate overlay state or lastLSN.
	if tbl.OverlayBytes() != 2*oneCost {
		t.Fatalf("OverlayBytes = %d after rejection, want %d", tbl.OverlayBytes(), 2*oneCost)
	}
	if got := tbl.lastLSN.Load(); got != 2 {
		t.Fatalf("lastLSN = %d after rejection, want 2", got)
	}

	// Draining via Commit restores admission headroom.
	mustCommit(t, tbl, 2)
	if !tbl.CanAdmitOverlay(int64(len(p3))) {
		t.Fatalf("CanAdmitOverlay should admit after Commit")
	}
	if err := tbl.AddReplicatedBounded(3, p3); err != nil {
		t.Fatalf("AddReplicatedBounded(3) after Commit: %v", err)
	}
	mustCommit(t, tbl, 3)

	// A single record exceeding the whole budget is rejected even on an empty overlay.
	oversized := makePayload("huge", 4*oneCost)
	if tbl.CanAdmitOverlay(int64(len(oversized))) {
		t.Fatalf("CanAdmitOverlay should reject oversized record on empty overlay")
	}
	if err := tbl.AddReplicatedBounded(4, oversized); !errors.Is(err, kvstore.ErrOverlayFull) {
		t.Fatalf("AddReplicatedBounded(oversized) = %v, want ErrOverlayFull", err)
	}
	if tbl.OverlayBytes() != 0 || tbl.lastLSN.Load() != 3 {
		t.Fatalf("oversized rejection mutated overlay: bytes=%d lastLSN=%d", tbl.OverlayBytes(), tbl.lastLSN.Load())
	}

	// Unbounded AddReplicated continues to accept records for startup replay.
	if err := tbl.AddReplicated(4, oversized); err != nil {
		t.Fatalf("AddReplicated(oversized): %v", err)
	}
	mustCommit(t, tbl, 4)
	if tbl.OverlayBytes() != 0 {
		t.Fatalf("OverlayBytes = %d after replay Commit, want 0", tbl.OverlayBytes())
	}
}

func TestApplyBatchCoalescing(t *testing.T) {
	clk := newFakeClock(1000)
	spy := &spyEngine{MemEngine: NewMemEngine()}
	ref := NewMemEngine()
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{
		Engine:          spy,
		Log:             log,
		Clock:           clk,
		ApplyBatchBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	kPutPut := valueKey(t, 1, "put-put")
	kPutMeta := valueKey(t, 1, "put-meta")
	kMetaMeta := valueKey(t, 1, "meta-meta")
	kPutDel := valueKey(t, 1, "put-del")
	kMetaDel := valueKey(t, 1, "meta-del")
	kDelPut := valueKey(t, 1, "del-put")
	kList := listKey(t, 1, "list-preserved")

	// Seed pre-existing keys for SetMeta+SetMeta, SetMeta+Delete, and Delete+Put.
	mustSet(t, tbl, kvstore.SetReq{Key: kMetaMeta, Value: []byte("base-mm"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: kMetaDel, Value: []byte("base-md"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: kDelPut, Value: []byte("base-dp"), TTL: time.Hour})
	seedLSN := log.last()
	// Mirror seeded records into the uncoalesced reference engine.
	for lsn := uint64(1); lsn <= seedLSN; lsn++ {
		muts, derr := DecodeMutations(nil, log.record(lsn).payload)
		if derr != nil {
			t.Fatalf("DecodeMutations(%d): %v", lsn, derr)
		}
		if err := ref.Apply(muts, lsn); err != nil {
			t.Fatalf("ref.Apply(%d): %v", lsn, err)
		}
	}
	mustCommit(t, tbl, seedLSN)
	spy.applies = nil

	// Queue redundant KindValue mutations interleaved with KindList mutations
	// before committing them in a single Apply batch.
	// 1. Put -> Put -> Put (3 -> 1)
	mustSet(t, tbl, kvstore.SetReq{Key: kPutPut, Value: []byte("v1"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: kPutPut, Value: []byte("v2"), TTL: time.Hour})
	mustSet(t, tbl, kvstore.SetReq{Key: kPutPut, Value: []byte("v3"), TTL: time.Hour})

	// 2. Put -> SetMeta -> SetMeta (3 -> 1 OpPut with final meta)
	mustSet(t, tbl, kvstore.SetReq{Key: kPutMeta, Value: []byte("pm-val"), TTL: time.Hour})
	if err := tbl.Extend(bg, kPutMeta, clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kPutMeta 1: %v", err)
	}
	if err := tbl.Extend(bg, kPutMeta, clk.NowMS()+(3*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kPutMeta 2: %v", err)
	}

	// 3. KindList mutations must NOT be coalesced or reordered.
	mustPush(t, tbl, kvstore.PushReq{Key: kList, Item: kvstore.Item{ID: "a", Value: []byte("1")}, TTL: time.Hour})
	mustPush(t, tbl, kvstore.PushReq{Key: kList, Item: kvstore.Item{ID: "b", Value: []byte("2")}, TTL: time.Hour})
	if err := tbl.Remove(bg, kvstore.RemoveReq{Key: kList, IDs: []string{"a"}}); err != nil {
		t.Fatalf("Remove list item: %v", err)
	}

	// 4. SetMeta -> SetMeta on pre-existing key (2 -> 1)
	if err := tbl.Extend(bg, kMetaMeta, clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kMetaMeta 1: %v", err)
	}
	if err := tbl.Extend(bg, kMetaMeta, clk.NowMS()+(4*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kMetaMeta 2: %v", err)
	}

	// 5. Put -> SetMeta -> Delete (3 -> 1 OpDelete)
	mustSet(t, tbl, kvstore.SetReq{Key: kPutDel, Value: []byte("gone"), TTL: time.Hour})
	if err := tbl.Extend(bg, kPutDel, clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kPutDel: %v", err)
	}
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: kPutDel}); err != nil {
		t.Fatalf("Delete kPutDel: %v", err)
	}

	// 6. SetMeta -> Delete on pre-existing key (2 -> 1 OpDelete)
	if err := tbl.Extend(bg, kMetaDel, clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kMetaDel: %v", err)
	}
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: kMetaDel}); err != nil {
		t.Fatalf("Delete kMetaDel: %v", err)
	}

	// 7. Delete -> Put -> SetMeta on pre-existing key (3 -> 1 OpPut)
	if err := tbl.Delete(bg, kvstore.DeleteReq{Key: kDelPut}); err != nil {
		t.Fatalf("Delete kDelPut: %v", err)
	}
	mustSet(t, tbl, kvstore.SetReq{Key: kDelPut, Value: []byte("reborn"), TTL: time.Hour})
	if err := tbl.Extend(bg, kDelPut, clk.NowMS()+(5*time.Hour).Milliseconds()); err != nil {
		t.Fatalf("Extend kDelPut: %v", err)
	}

	finalLSN := log.last()
	// Apply the exact raw uncoalesced mutations to ref.
	rawMutCount := 0
	for lsn := seedLSN + 1; lsn <= finalLSN; lsn++ {
		muts, derr := DecodeMutations(nil, log.record(lsn).payload)
		if derr != nil {
			t.Fatalf("DecodeMutations(%d): %v", lsn, derr)
		}
		rawMutCount += len(muts)
		if err := ref.Apply(muts, lsn); err != nil {
			t.Fatalf("ref.Apply(%d): %v", lsn, err)
		}
	}

	mustCommit(t, tbl, finalLSN)

	if len(spy.applies) != 1 {
		t.Fatalf("expected 1 Apply batch, got %d (%+v)", len(spy.applies), spy.applies)
	}
	if spy.applies[0].lsn != finalLSN || spy.AppliedLSN() != finalLSN {
		t.Fatalf("AppliedLSN = %d (batch lsn %d), want %d", spy.AppliedLSN(), spy.applies[0].lsn, finalLSN)
	}
	// 16 raw KindValue mutations collapse into 6, plus 6 preserved KindList mutations = 12 vs 22 raw.
	if spy.applies[0].muts >= rawMutCount {
		t.Fatalf("coalescing did not reduce mutation count: got %d, raw %d", spy.applies[0].muts, rawMutCount)
	}
	const wantCoalescedMuts = 6 + 6
	if spy.applies[0].muts != wantCoalescedMuts {
		t.Fatalf("coalesced mutation count = %d, want %d (raw %d)", spy.applies[0].muts, wantCoalescedMuts, rawMutCount)
	}

	gotRows := dumpEngine(t, spy.MemEngine)
	wantRows := dumpEngine(t, ref)
	if len(gotRows) != len(wantRows) {
		t.Fatalf("engine key count = %d, want %d", len(gotRows), len(wantRows))
	}
	for k, wantRow := range wantRows {
		gotRow, ok := gotRows[k]
		if !ok {
			t.Fatalf("missing key %q in coalesced engine", k.PartName())
		}
		if gotRow.meta != wantRow.meta || !bytes.Equal(gotRow.val, wantRow.val) {
			t.Fatalf("key %q mismatch: got (%+v, %q), want (%+v, %q)", k.PartName(), gotRow.meta, gotRow.val, wantRow.meta, wantRow.val)
		}
		if len(gotRow.items) != len(wantRow.items) {
			t.Fatalf("list %q items = %+v, want %+v", k.PartName(), gotRow.items, wantRow.items)
		}
		for i := range wantRow.items {
			if gotRow.items[i].ID != wantRow.items[i].ID ||
				gotRow.items[i].Seq != wantRow.items[i].Seq ||
				!bytes.Equal(gotRow.items[i].Value, wantRow.items[i].Value) {
				t.Fatalf("list %q item[%d] = %+v, want %+v", k.PartName(), i, gotRow.items[i], wantRow.items[i])
			}
		}
	}
}

func TestSweepBoundsStagedDeletes(t *testing.T) {
	clk := newFakeClock(1000)
	tbl, _, log := newTestTable(t, clk)
	const count = 75
	for i := range count {
		mustSet(t, tbl, kvstore.SetReq{Key: valueKey(t, 1, fmt.Sprintf("exp-%02d", i)), Value: []byte("v"), TTL: time.Second})
	}
	mustCommit(t, tbl, log.last())
	clk.advance(time.Minute)
	log.stalled = true
	cursor := SweepStartCursor(0)
	next, deleted, err := tbl.Sweep(bg, cursor, count)
	if !errors.Is(err, errLogStalled) || deleted != 0 || !bytes.Equal(next, cursor) || log.last() != count+32 {
		t.Fatalf("stalled sweep returned %x, %d, %v at LSN %d", next, deleted, err, log.last())
	}
	log.truncateTo(count)
	tbl.Truncate(count)
	log.stalled = false
	next, deleted, err = tbl.Sweep(bg, cursor, count)
	if err != nil || deleted != count || next != nil {
		t.Fatalf("retried sweep returned %x, %d, %v", next, deleted, err)
	}
	mustCommit(t, tbl, log.last())
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("sweep retained %d bytes", got)
	}
}

type delayedFinishLog struct {
	mu          sync.Mutex
	next        uint64
	delay       time.Duration
	failAt      uint64
	failErr     error
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (l *delayedFinishLog) Stage([]byte) (Staged, error) {
	l.mu.Lock()
	l.next++
	lsn := l.next
	l.mu.Unlock()
	return Staged{LSN: lsn}, nil
}

func (l *delayedFinishLog) Finish(ctx context.Context, s Staged) error {
	cur := l.inFlight.Add(1)
	for {
		prev := l.maxInFlight.Load()
		if cur <= prev || l.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer l.inFlight.Add(-1)

	if l.failAt != 0 && s.LSN == l.failAt {
		return l.failErr
	}
	timer := time.NewTimer(l.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *delayedFinishLog) WaitCommitted(context.Context, uint64) error {
	return nil
}

func TestSweepPipelinedFinish(t *testing.T) {
	clk := newFakeClock(1000)
	eng := NewMemEngine()
	log := &delayedFinishLog{delay: 5 * time.Millisecond}
	tbl, err := NewTable(TableOptions{
		Engine: eng,
		Log:    log,
		Clock:  clk,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}

	const keyCount = 32
	var muts []Mutation
	for i := range keyCount {
		k := valueKey(t, 1, fmt.Sprintf("exp-%02d", i))
		muts = append(muts, Mutation{
			Op:    OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: uint64(i + 1), ExpiresAtMS: 1500, ValueLen: 1},
			Value: []byte("v"),
		})
	}
	if err := eng.Apply(muts, 1); err != nil {
		t.Fatalf("eng.Apply: %v", err)
	}
	tbl.SetLastLSN(1)
	log.next = 1
	clk.advance(time.Second)

	start := time.Now()
	next, deleted, err := tbl.Sweep(bg, nil, 100)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if deleted != keyCount || next != nil {
		t.Fatalf("Sweep returned next=%v deleted=%d, want nil, %d", next, deleted, keyCount)
	}
	// Serial 32 x 5ms = 160ms; pipelined across 32 workers should finish well under 100ms
	// and observe high concurrency inside Finish.
	if log.maxInFlight.Load() < 8 {
		t.Fatalf("Sweep did not pipeline Finish calls: maxInFlight=%d", log.maxInFlight.Load())
	}
	if elapsed >= 120*time.Millisecond {
		t.Fatalf("Sweep took %v for %d keys with 5ms Finish delay (expected pipelined completion)", elapsed, keyCount)
	}
	mustCommit(t, tbl, log.next)
	if tbl.OverlayBytes() != 0 {
		t.Fatalf("OverlayBytes = %d after Commit, want 0", tbl.OverlayBytes())
	}

	// Verify error propagation cancels sibling Finish calls and releases all overlay recs.
	var muts2 []Mutation
	for i := range 16 {
		k := valueKey(t, 2, fmt.Sprintf("fail-%02d", i))
		muts2 = append(muts2, Mutation{
			Op:    OpPut,
			Key:   k,
			Meta:  kvstore.Meta{Version: uint64(i + 1), ExpiresAtMS: 2500, ValueLen: 1},
			Value: []byte("v"),
		})
	}
	baseLSN := log.next + 1
	if err := eng.Apply(muts2, baseLSN); err != nil {
		t.Fatalf("eng.Apply 2: %v", err)
	}
	tbl.SetLastLSN(baseLSN)
	log.next = baseLSN
	log.delay = 200 * time.Millisecond
	log.failAt = baseLSN + 1
	log.failErr = errLogStalled
	clk.advance(time.Second)

	failStart := time.Now()
	_, _, serr := tbl.Sweep(bg, nil, 100)
	failElapsed := time.Since(failStart)
	if !errors.Is(serr, errLogStalled) {
		t.Fatalf("Sweep error = %v, want %v", serr, errLogStalled)
	}
	if failElapsed >= 150*time.Millisecond {
		t.Fatalf("Sweep did not cancel sibling Finish calls promptly on error: took %v", failElapsed)
	}
	tbl.Truncate(baseLSN)
	if tbl.OverlayBytes() != 0 {
		t.Fatalf("OverlayBytes = %d after Truncate, want 0 (leaked rec reference)", tbl.OverlayBytes())
	}
}

func TestSweepStartCursorAndWrapAround(t *testing.T) {
	c1 := SweepStartCursor(1)
	c2 := SweepStartCursor(2048)
	if bytes.Equal(c1, c2) {
		t.Fatalf("SweepStartCursor produced identical cursors for different seeds")
	}

	clk := newFakeClock(1000)
	tbl, eng, log := newTestTable(t, clk)

	const totalKeys = 40
	for i := range totalKeys {
		k := valueKey(t, byte(i%7+1), fmt.Sprintf("wrap-%02d", i))
		mustSet(t, tbl, kvstore.SetReq{Key: k, Value: []byte("exp"), TTL: time.Second})
	}
	mustCommit(t, tbl, log.last())
	clk.advance(time.Second)

	// Start in the middle of the slot space; first pass sweeps from cursor to end,
	// then wrapping to nil sweeps the remaining prefix.
	cursor := SweepStartCursor(kvstore.SlotCount / 2)
	firstPassDeleted := 0
	for {
		next, n, err := tbl.Sweep(bg, cursor, 5)
		if err != nil {
			t.Fatalf("Sweep pass 1: %v", err)
		}
		firstPassDeleted += n
		if next == nil {
			break
		}
		cursor = next
	}
	if firstPassDeleted == 0 || firstPassDeleted == totalKeys {
		t.Fatalf("mid-keyspace start cursor deleted %d/%d keys in first pass; expected partial range", firstPassDeleted, totalKeys)
	}

	// Wrap around from nil to sweep the remaining prefix.
	cursor = nil
	wrapPassDeleted := 0
	for {
		next, n, err := tbl.Sweep(bg, cursor, 5)
		if err != nil {
			t.Fatalf("Sweep wrap pass: %v", err)
		}
		wrapPassDeleted += n
		if next == nil {
			break
		}
		cursor = next
	}
	if firstPassDeleted+wrapPassDeleted != totalKeys {
		t.Fatalf("total swept = %d + %d = %d, want %d", firstPassDeleted, wrapPassDeleted, firstPassDeleted+wrapPassDeleted, totalKeys)
	}
	mustCommit(t, tbl, log.last())
	if rows := dumpEngine(t, eng); len(rows) != 0 {
		t.Fatalf("engine still has %d keys after wrapped sweep", len(rows))
	}
}

func TestReplicatedBatchOverlayCostAndAdmission(t *testing.T) {
	// Produce authentic WAL records from a primary Table for every mutation shape
	// (single OpPut, OpSetMeta, OpDelete, multi-mutation Push / Remove / Clear,
	// and >1 MiB values).
	producePayloads := func(t *testing.T, fn func(primary *Table, clk *fakeClock)) [][]byte {
		t.Helper()
		clk := newFakeClock(10_000)
		primary, _, log := newTestTable(t, clk)
		fn(primary, clk)
		last := log.last()
		out := make([][]byte, 0, last)
		for lsn := uint64(1); lsn <= last; lsn++ {
			out = append(out, bytes.Clone(log.record(lsn).payload))
		}
		return out
	}

	makePutPayload := func(t *testing.T, name string, valLen int) []byte {
		t.Helper()
		return AppendMutation(nil, Mutation{
			Op:    OpPut,
			Key:   valueKey(t, 1, name),
			Meta:  kvstore.Meta{Version: 1, ValueLen: uint32(valLen)},
			Value: bytes.Repeat([]byte("v"), valLen),
		})
	}

	// Capture individual primary-generated payloads for list and metadata ops.
	metaPayloads := producePayloads(t, func(p *Table, clk *fakeClock) {
		k := valueKey(t, 1, "meta-k")
		mustSet(t, p, kvstore.SetReq{Key: k, Value: []byte("init"), TTL: time.Minute})
		if err := p.Extend(bg, k, clk.NowMS()+(2*time.Hour).Milliseconds()); err != nil {
			t.Fatalf("Extend: %v", err)
		}
	})
	setMetaPayload := metaPayloads[1]

	delPayloads := producePayloads(t, func(p *Table, _ *fakeClock) {
		k := valueKey(t, 1, "del-k")
		mustSet(t, p, kvstore.SetReq{Key: k, Value: []byte("bye")})
		if err := p.Delete(bg, kvstore.DeleteReq{Key: k}); err != nil {
			t.Fatalf("Delete: %v", err)
		}
	})
	deletePayload := delPayloads[1]

	listPayloads := producePayloads(t, func(p *Table, clk *fakeClock) {
		lk := listKey(t, 1, "list-k")
		// Push fresh (OpPutListItem + OpSetMeta)
		mustPush(t, p, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i1", Value: bytes.Repeat([]byte("a"), 32)}, TTL: time.Second})
		// Push second item
		mustPush(t, p, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i2", Value: bytes.Repeat([]byte("b"), 300)}, TTL: time.Second})
		// Push empty-value item
		mustPush(t, p, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i3", Value: nil}, TTL: time.Second})
		// Remove two items in one record (2x OpDeleteListItem + OpSetMeta)
		mustRemove(t, p, kvstore.RemoveReq{Key: lk, IDs: []string{"i1", "i2"}})
		// Clear remaining item (OpDeleteListItems + OpDelete)
		if err := p.Clear(bg, lk); err != nil {
			t.Fatalf("Clear: %v", err)
		}
		// Push after expiry to exercise 3-mutation Push (OpDeleteListItems + OpPutListItem + OpSetMeta)
		mustPush(t, p, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i4", Value: []byte("exp")}, TTL: time.Second})
		clk.advance(2 * time.Second)
		mustPush(t, p, kvstore.PushReq{Key: lk, Item: kvstore.Item{ID: "i5", Value: bytes.Repeat([]byte("c"), 64)}, TTL: time.Hour})
	})
	pushPayload := listPayloads[0]
	pushEmptyItemPayload := listPayloads[2]
	removePayload := listPayloads[3]
	clearPayload := listPayloads[4]
	pushExpiredPayload := listPayloads[6]

	// Multi-record batch of 15 mixed records.
	mixed15 := make([][]byte, 0, 15)
	for i := range 5 {
		mixed15 = append(mixed15, makePutPayload(t, fmt.Sprintf("m-put-%d", i), 64))
	}
	mixed15 = append(mixed15,
		setMetaPayload,
		deletePayload,
		pushPayload,
		pushEmptyItemPayload,
		removePayload,
		clearPayload,
		pushExpiredPayload,
		makePutPayload(t, "m-put-512", 512),
		makePutPayload(t, "m-put-1b", 1),
		makePutPayload(t, "m-put-0b", 0),
	)

	// Multi-record batch of 50 small OpPut records (the classic 2x-10x underestimate case).
	small50 := make([][]byte, 50)
	for i := range small50 {
		small50[i] = makePutPayload(t, fmt.Sprintf("small-%02d", i), 16)
	}

	// Multi-record batch of 30 multi-mutation list operations.
	listBatch30 := make([][]byte, 0, 30)
	for i := range 10 {
		_ = i
		listBatch30 = append(listBatch30, pushPayload, removePayload, clearPayload)
	}

	largeVal1 := (1 << maxPoolBufShift) + 1
	largeVal2 := (1 << maxPoolBufShift) + 123_456
	largePayload1 := makePutPayload(t, "large-1", largeVal1)
	largePayload2 := makePutPayload(t, "large-2", largeVal2)
	maxValPayload := makePutPayload(t, "large-max", kvstore.MaxValueBytes)

	cases := []struct {
		name     string
		payloads [][]byte
	}{
		{name: "single_put_0B", payloads: [][]byte{makePutPayload(t, "p0", 0)}},
		{name: "single_put_1B", payloads: [][]byte{makePutPayload(t, "p1", 1)}},
		{name: "single_put_64B", payloads: [][]byte{makePutPayload(t, "p64", 64)}},
		{name: "single_put_512B", payloads: [][]byte{makePutPayload(t, "p512", 512)}},
		{name: "single_set_meta", payloads: [][]byte{setMetaPayload}},
		{name: "single_delete", payloads: [][]byte{deletePayload}},
		{name: "multi_mut_push", payloads: [][]byte{pushPayload}},
		{name: "multi_mut_push_empty_val", payloads: [][]byte{pushEmptyItemPayload}},
		{name: "multi_mut_push_after_expiry", payloads: [][]byte{pushExpiredPayload}},
		{name: "multi_mut_remove", payloads: [][]byte{removePayload}},
		{name: "multi_mut_clear", payloads: [][]byte{clearPayload}},
		{name: "batch_15_mixed", payloads: mixed15},
		{name: "batch_50_small_puts", payloads: small50},
		{name: "batch_30_list_ops", payloads: listBatch30},
		{name: "single_large_gt_1MiB", payloads: [][]byte{largePayload1}},
		{name: "single_max_value", payloads: [][]byte{maxValPayload}},
		{name: "batch_large_gt_1MiB", payloads: [][]byte{largePayload1, largePayload2, pushPayload}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 1. Exact byte-for-byte equality between ReplicatedBatchOverlayCost
			//    and the OverlayBytes delta after applying every payload.
			measureTbl, err := NewTable(TableOptions{
				Engine:       NewMemEngine(),
				Log:          newFakeLog(),
				Clock:        newFakeClock(1000),
				OverlayBytes: 64 << 20,
			})
			if err != nil {
				t.Fatalf("NewTable: %v", err)
			}

			exactCost, err := measureTbl.ReplicatedBatchOverlayCost(tc.payloads)
			if err != nil {
				t.Fatalf("ReplicatedBatchOverlayCost: %v", err)
			}
			if exactCost <= 0 {
				t.Fatalf("ReplicatedBatchOverlayCost = %d, want > 0", exactCost)
			}
			// Cost calculation must not mutate overlay accounting or lastLSN.
			if measureTbl.OverlayBytes() != 0 || measureTbl.lastLSN.Load() != 0 {
				t.Fatalf("ReplicatedBatchOverlayCost mutated table: bytes=%d lastLSN=%d",
					measureTbl.OverlayBytes(), measureTbl.lastLSN.Load())
			}

			before := measureTbl.OverlayBytes()
			for i, p := range tc.payloads {
				if err := measureTbl.AddReplicatedBounded(uint64(i+1), p); err != nil {
					t.Fatalf("AddReplicatedBounded(%d): %v", i+1, err)
				}
			}
			delta := measureTbl.OverlayBytes() - before
			if exactCost != delta {
				t.Fatalf("ReplicatedBatchOverlayCost = %d, actual OverlayBytes delta = %d", exactCost, delta)
			}

			// 2. Boundary precision with both empty overlay (preUsed == 0) and
			//    partially filled overlay (preUsed > 0).
			seedPayload := makePutPayload(t, "seed", 64)
			const seedCost = recCost + 1<<minBufShift

			for _, preFill := range []bool{false, true} {
				var preUsed int64
				if preFill {
					preUsed = seedCost
				}

				// 2a. remaining == exactCost: CanAdmitReplicatedBatch returns (true, nil)
				//     and every AddReplicatedBounded call in the batch succeeds.
				exactTbl, err := NewTable(TableOptions{
					Engine:       NewMemEngine(),
					Log:          newFakeLog(),
					Clock:        newFakeClock(1000),
					OverlayBytes: preUsed + exactCost,
				})
				if err != nil {
					t.Fatalf("NewTable(exact): %v", err)
				}
				var nextLSN uint64 = 1
				if preFill {
					if err := exactTbl.AddReplicatedBounded(nextLSN, seedPayload); err != nil {
						t.Fatalf("seed AddReplicatedBounded: %v", err)
					}
					nextLSN++
				}
				admit, err := exactTbl.CanAdmitReplicatedBatch(tc.payloads)
				if err != nil || !admit {
					t.Fatalf("preFill=%v remaining==exactCost: CanAdmitReplicatedBatch = (%v, %v), want (true, nil)",
						preFill, admit, err)
				}
				for _, p := range tc.payloads {
					if err := exactTbl.AddReplicatedBounded(nextLSN, p); err != nil {
						t.Fatalf("preFill=%v remaining==exactCost: AddReplicatedBounded(%d) failed: %v",
							preFill, nextLSN, err)
					}
					nextLSN++
				}
				if got := exactTbl.OverlayBytes(); got != exactTbl.OverlayBudget() {
					t.Fatalf("preFill=%v remaining==exactCost: OverlayBytes = %d, want budget %d",
						preFill, got, exactTbl.OverlayBudget())
				}

				// 2b. remaining == exactCost - 1: CanAdmitReplicatedBatch returns (false, nil),
				//     and actually applying the batch would hit ErrOverlayFull.
				shortTbl, err := NewTable(TableOptions{
					Engine:       NewMemEngine(),
					Log:          newFakeLog(),
					Clock:        newFakeClock(1000),
					OverlayBytes: preUsed + exactCost - 1,
				})
				if err != nil {
					t.Fatalf("NewTable(short): %v", err)
				}
				nextLSN = 1
				if preFill {
					if err := shortTbl.AddReplicatedBounded(nextLSN, seedPayload); err != nil {
						t.Fatalf("seed AddReplicatedBounded(short): %v", err)
					}
					nextLSN++
				}
				admit, err = shortTbl.CanAdmitReplicatedBatch(tc.payloads)
				if err != nil || admit {
					t.Fatalf("preFill=%v remaining==exactCost-1: CanAdmitReplicatedBatch = (%v, %v), want (false, nil)",
						preFill, admit, err)
				}
				if got := shortTbl.OverlayBytes(); got != preUsed {
					t.Fatalf("CanAdmitReplicatedBatch mutated OverlayBytes to %d, want %d", got, preUsed)
				}
				var hitFull bool
				for _, p := range tc.payloads {
					if err := shortTbl.AddReplicatedBounded(nextLSN, p); errors.Is(err, kvstore.ErrOverlayFull) {
						hitFull = true
						break
					} else if err != nil {
						t.Fatalf("unexpected error during short apply: %v", err)
					}
					nextLSN++
				}
				if !hitFull {
					t.Fatalf("preFill=%v remaining==exactCost-1: expected AddReplicatedBounded to return ErrOverlayFull", preFill)
				}
			}
		})
	}

	// Verify edge cases: empty batch, malformed payloads, and over-budget state after replay.
	t.Run("edge_cases", func(t *testing.T) {
		tbl, err := NewTable(TableOptions{
			Engine:       NewMemEngine(),
			Log:          newFakeLog(),
			Clock:        newFakeClock(1000),
			OverlayBytes: 4096,
		})
		if err != nil {
			t.Fatalf("NewTable: %v", err)
		}

		// Empty batch (nil and zero-length).
		for _, empty := range [][][]byte{nil, {}} {
			cost, err := tbl.ReplicatedBatchOverlayCost(empty)
			if err != nil || cost != 0 {
				t.Fatalf("ReplicatedBatchOverlayCost(empty) = (%d, %v), want (0, nil)", cost, err)
			}
			admit, err := tbl.CanAdmitReplicatedBatch(empty)
			if err != nil || !admit {
				t.Fatalf("CanAdmitReplicatedBatch(empty) = (%v, %v), want (true, nil)", admit, err)
			}
		}

		// Corrupt payload in first, middle, or last position must fail with ErrBadPayload.
		good := makePutPayload(t, "good", 32)
		badCases := [][][]byte{
			{nil},
			{{}},
			{{1, 2, 3}},
			{good, {1, 2, 3}},
			{good, {}, good},
		}
		for i, batch := range badCases {
			cost, err := tbl.ReplicatedBatchOverlayCost(batch)
			if !errors.Is(err, ErrBadPayload) || cost != 0 {
				t.Fatalf("bad case %d: ReplicatedBatchOverlayCost = (%d, %v), want (0, ErrBadPayload)", i, cost, err)
			}
			admit, err := tbl.CanAdmitReplicatedBatch(batch)
			if !errors.Is(err, ErrBadPayload) || admit {
				t.Fatalf("bad case %d: CanAdmitReplicatedBatch = (%v, %v), want (false, ErrBadPayload)", i, admit, err)
			}
		}

		// After unbounded AddReplicated exceeds budget, CanAdmitReplicatedBatch
		// rejects any non-empty batch but still admits an empty batch.
		oversized := makePutPayload(t, "over", 8192)
		if err := tbl.AddReplicated(1, oversized); err != nil {
			t.Fatalf("AddReplicated(oversized): %v", err)
		}
		admit, err := tbl.CanAdmitReplicatedBatch([][]byte{good})
		if err != nil || admit {
			t.Fatalf("over-budget CanAdmitReplicatedBatch(non-empty) = (%v, %v), want (false, nil)", admit, err)
		}
		admit, err = tbl.CanAdmitReplicatedBatch(nil)
		if err != nil || !admit {
			t.Fatalf("over-budget CanAdmitReplicatedBatch(nil) = (%v, %v), want (true, nil)", admit, err)
		}
	})
}

func TestSubMillisecondTTLClampsToOneMS(t *testing.T) {
	clk := newFakeClock(1_000_000)
	tbl, _, _ := newTestTable(t, clk)

	for _, tc := range []struct {
		name string
		ttl  time.Duration
	}{
		{name: "1ns", ttl: time.Nanosecond},
		{name: "500us", ttl: 500 * time.Microsecond},
		{name: "999us", ttl: 999 * time.Microsecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := valueKey(t, 1, "subms_"+tc.name)
			nowMS := clk.NowMS()
			meta := mustSet(t, tbl, kvstore.SetReq{
				Key:   k,
				Value: []byte("ephemeral"),
				TTL:   tc.ttl,
			})
			if meta.ExpiresAtMS != nowMS+1 {
				t.Fatalf("Set(TTL=%v) ExpiresAtMS = %d, want %d (must never be permanent 0)", tc.ttl, meta.ExpiresAtMS, nowMS+1)
			}

			// Key is readable before 1ms has elapsed.
			gotMeta, gotVal := mustGet(t, tbl, k)
			if gotMeta.ExpiresAtMS != nowMS+1 || string(gotVal) != "ephemeral" {
				t.Fatalf("Get before expiry = (%+v, %q), want exp=%d val=%q", gotMeta, gotVal, nowMS+1, "ephemeral")
			}

			// Advancing by 1ms expires the key; it must never persist permanently.
			clk.advance(time.Millisecond)
			wantNotFound(t, tbl, k)
		})
	}

	// Non-positive TTLs remain permanent (ExpiresAtMS == 0).
	for _, ttl := range []time.Duration{0, -500 * time.Microsecond} {
		k := valueKey(t, 2, fmt.Sprintf("perm_%d", ttl))
		meta := mustSet(t, tbl, kvstore.SetReq{
			Key:   k,
			Value: []byte("permanent"),
			TTL:   ttl,
		})
		if meta.ExpiresAtMS != 0 {
			t.Fatalf("Set(TTL=%v) ExpiresAtMS = %d, want 0", ttl, meta.ExpiresAtMS)
		}
	}

	// List Push and Remove also clamp sub-millisecond TTLs to 1ms.
	lk := listKey(t, 3, "subms_list")
	nowMS := clk.NowMS()
	if !mustPush(t, tbl, kvstore.PushReq{
		Key:  lk,
		Item: kvstore.Item{ID: "i1", Value: []byte("a")},
		TTL:  500 * time.Microsecond,
	}) {
		t.Fatalf("Push(i1) returned false")
	}
	st, err := tbl.Stat(bg, lk)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if st.ExpiresAtMS != nowMS+1 {
		t.Fatalf("Push(TTL=500us) ExpiresAtMS = %d, want %d", st.ExpiresAtMS, nowMS+1)
	}
	if !mustPush(t, tbl, kvstore.PushReq{
		Key:  lk,
		Item: kvstore.Item{ID: "i2", Value: []byte("b")},
		TTL:  time.Second,
	}) {
		t.Fatalf("Push(i2) returned false")
	}
	nowMS = clk.NowMS()
	mustRemove(t, tbl, kvstore.RemoveReq{
		Key: lk,
		IDs: []string{"i1"},
		TTL: 500 * time.Microsecond,
	})
	st, err = tbl.Stat(bg, lk)
	if err != nil {
		t.Fatalf("Stat after Remove: %v", err)
	}
	if st.ExpiresAtMS != nowMS+1 {
		t.Fatalf("Remove(TTL=500us) ExpiresAtMS = %d, want %d", st.ExpiresAtMS, nowMS+1)
	}
	clk.advance(time.Millisecond)
	st, err = tbl.Stat(bg, lk)
	if err != nil {
		t.Fatalf("Stat after expiry: %v", err)
	}
	if st.Count != 0 {
		t.Fatalf("list still live after 1ms expiry: %+v", st)
	}
}

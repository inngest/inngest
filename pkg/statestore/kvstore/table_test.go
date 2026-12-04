package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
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
	if tbl.budget != DefaultOverlayBytes || tbl.batchBytes != DefaultApplyBatchBytes {
		t.Fatalf("defaults are %d and %d", tbl.budget, tbl.batchBytes)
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
	keys := []Key{valueKey(t, 1, "a"), valueKey(t, 1, "b"), valueKey(t, 1, "c"), valueKey(t, 1, "d")}
	for _, k := range keys {
		mustSet(t, tbl, SetReq{Key: k, Value: val, TTL: time.Hour})
	}
	if got := tbl.OverlayBytes(); got != 4*putCost {
		t.Fatalf("overlay uses %d bytes after 4 writes, want %d", got, 4*putCost)
	}

	// a write that does not fit is refused before the log sees it.
	_, err = tbl.Set(bg, SetReq{Key: valueKey(t, 1, "e"), Value: val})
	wantErr(t, err, ErrOverlayFull)
	wantErr(t, tbl.Delete(bg, DeleteReq{Key: keys[0]}), ErrOverlayFull)
	wantErr(t, tbl.Extend(bg, keys[0], 2*time.Hour), ErrOverlayFull)
	_, err = tbl.Push(bg, PushReq{Key: listKey(t, 1, "l"), Item: testItem(1)})
	wantErr(t, err, ErrOverlayFull)
	if log.last() != 4 || tbl.OverlayBytes() != 4*putCost {
		t.Fatalf("a refused write staged a record or kept budget: last LSN %d, %d bytes", log.last(), tbl.OverlayBytes())
	}
	wantNotFound(t, tbl, valueKey(t, 1, "e"))

	// a write that changes nothing needs no budget, and reads work.
	if err := tbl.Delete(bg, DeleteReq{Key: valueKey(t, 1, "none")}); err != nil {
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
	if err := tbl.Extend(bg, keys[0], 2*time.Hour); err != nil {
		t.Fatalf("Extend after Commit: %v", err)
	}
	if got := tbl.OverlayBytes(); got != 3*putCost+recCost {
		t.Fatalf("overlay uses %d bytes, want %d", got, 3*putCost+recCost)
	}
	_, err = tbl.Set(bg, SetReq{Key: valueKey(t, 1, "e"), Value: val})
	wantErr(t, err, ErrOverlayFull)

	mustCommit(t, tbl, log.last())
	if got := tbl.OverlayBytes(); got != 0 {
		t.Fatalf("overlay uses %d bytes after every record was applied", got)
	}
	mustSet(t, tbl, SetReq{Key: valueKey(t, 1, "e"), Value: val})

	// a write that needs more than the whole budget never fits.
	mustCommit(t, tbl, log.last())
	_, err = tbl.Set(bg, SetReq{Key: valueKey(t, 1, "big"), Value: make([]byte, 4*putCost)})
	wantErr(t, err, ErrOverlayFull)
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
	_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v1")})
	wantErr(t, err, errLogStalled)
	_, err = tbl.Push(bg, PushReq{Key: lk, Item: testItem(1)})
	wantErr(t, err, errLogStalled)

	// each read waits for the newest record of its key, and for no other.
	var waits []uint64
	log.onWait = func(lsn uint64) error {
		waits = append(waits, lsn)
		log.commitTo(lsn)
		return nil
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, 0), []Item{seqItem(1, 1)})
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
	_, err = tbl.Set(bg, SetReq{Key: valueKey(t, 1, "other"), Value: []byte("x")})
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
	_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v1")})
	wantErr(t, err, errLogStalled)

	waits := 0
	log.onWait = func(lsn uint64) error {
		waits++
		// two more writes arrive during the wait.  only the waited record
		// commits.
		for _, v := range []string{"v2", "v3"} {
			if _, err := tbl.Set(bg, SetReq{Key: k, Value: []byte(v)}); !errors.Is(err, errLogStalled) {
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
	mustSet(t, tbl, SetReq{Key: k, Value: []byte("v1")})
	log.stalled = true
	_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v2")})
	wantErr(t, err, errLogStalled)
	if err := tbl.Delete(bg, DeleteReq{Key: k}); !errors.Is(err, errLogStalled) {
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
				_, err := e.tbl.Set(bg, SetReq{Key: k, Value: []byte("x"), Expected: new(uint64(0))})
				return err
			},
			want:   ErrConflict,
			stages: true,
		},
		{
			name: "Delete with a stale expected version",
			lsn:  1,
			op: func(e env) error {
				return e.tbl.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(0))})
			},
			want: ErrConflict,
		},
		{
			name: "Extend of a key with no expiry",
			lsn:  1,
			op: func(e env) error {
				return e.tbl.Extend(bg, k, time.Hour)
			},
			gone: ErrNotFound,
		},
		{
			name: "duplicate Push",
			lsn:  2,
			op: func(e env) error {
				added, err := e.tbl.Push(bg, PushReq{Key: lk, Item: testItem(1)})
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
				_, err := e.tbl.Push(bg, PushReq{Key: lk, Item: testItem(2), MaxItems: 1})
				return err
			},
			want:   ErrFull,
			stages: true,
		},
		{
			name: "Remove of an unknown id",
			lsn:  2,
			op: func(e env) error {
				return e.tbl.Remove(bg, RemoveReq{Key: lk, IDs: []string{"unknown"}})
			},
		},
	}
	for _, c := range cases {
		for _, truncate := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/truncate=%v", c.name, truncate), func(t *testing.T) {
				tbl, _, log, _ := stalledTable(t)
				_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v1")})
				wantErr(t, err, errLogStalled)
				_, err = tbl.Push(bg, PushReq{Key: lk, Item: testItem(1)})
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
		func() error { _, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v1"), TTL: time.Second}); return err },
		func() error {
			_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v2"), Expected: new(uint64(1)), TTL: time.Second})
			return err
		},
		func() error { return tbl.Extend(bg, k, time.Minute) },
		func() error {
			_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v3"), Expected: new(uint64(2))})
			return err
		},
		func() error { return tbl.Delete(bg, DeleteReq{Key: k, Expected: new(uint64(3))}) },
		func() error {
			_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("n1"), Expected: new(uint64(0)), TTL: time.Second})
			return err
		},
		func() error { _, err := tbl.Push(bg, PushReq{Key: lk, Item: testItem(1)}); return err },
		func() error { _, err := tbl.Push(bg, PushReq{Key: lk, Item: testItem(2), MaxItems: 2}); return err },
		func() error { return tbl.Remove(bg, RemoveReq{Key: lk, IDs: []string{testItem(1).ID}}) },
		func() error { _, err := tbl.Push(bg, PushReq{Key: lk, Item: testItem(3), MaxItems: 2}); return err },
		func() error { return tbl.Clear(bg, lk) },
		func() error { _, err := tbl.Push(bg, PushReq{Key: lk, Item: testItem(4)}); return err },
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
	wantMeta(t, meta, 1, clk.ms.Load()+1000, 2)
	if string(val) != "n1" {
		t.Fatalf("value %q", val)
	}
	wantItems(t, mustPeek(t, tbl, lk, 0, 0), []Item{seqItem(4, 1)})
}

func TestTruncate(t *testing.T) {
	tbl, eng, log, _ := stalledTable(t)
	a, b := valueKey(t, 1, "a"), valueKey(t, 1, "b")
	lk := listKey(t, 1, "l")
	log.stalled = false
	mustSet(t, tbl, SetReq{Key: a, Value: []byte("a1")})
	mustPush(t, tbl, PushReq{Key: lk, Item: testItem(1)})
	log.stalled = true
	for _, step := range []func() error{
		func() error { _, err := tbl.Set(bg, SetReq{Key: a, Value: []byte("a2")}); return err },
		func() error { _, err := tbl.Set(bg, SetReq{Key: b, Value: []byte("b1")}); return err },
		func() error { _, err := tbl.Push(bg, PushReq{Key: lk, Item: testItem(2)}); return err },
		func() error { return tbl.Delete(bg, DeleteReq{Key: a}) },
		func() error { _, err := tbl.Set(bg, SetReq{Key: a, Value: []byte("a3")}); return err },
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
	wantItems(t, mustPeek(t, tbl, lk, 0, 0), []Item{seqItem(1, 1)})

	// the next write gets the LSN after the truncate point and builds on
	// the state that is left.
	wantMeta(t, mustSet(t, tbl, SetReq{Key: a, Value: []byte("a4"), Expected: new(uint64(2))}), 3, 0, 2)
	wantMeta(t, mustSet(t, tbl, SetReq{Key: b, Value: []byte("b2"), Expected: new(uint64(0))}), 1, 0, 2)
	mustPush(t, tbl, PushReq{Key: lk, Item: testItem(3)})
	if log.last() != 6 {
		t.Fatalf("last LSN %d, want 6", log.last())
	}
	mustCommit(t, tbl, 6)
	if eng.AppliedLSN() != 6 || tbl.OverlayBytes() != 0 {
		t.Fatalf("applied LSN %d and %d overlay bytes", eng.AppliedLSN(), tbl.OverlayBytes())
	}
	requireRow(t, eng, a, 3, "a4")
	requireRow(t, eng, b, 1, "b2")
	wantItems(t, mustPeek(t, tbl, lk, 0, 0), []Item{seqItem(1, 1), seqItem(3, 2)})

	// a truncate of everything that is not applied leaves the engine.
	log.stalled = true
	_, err := tbl.Set(bg, SetReq{Key: a, Value: []byte("a5")})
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
		ApplyBatchBytes: 1000,
	})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := func(i int) Key { return valueKey(t, 1, fmt.Sprintf("k%d", i)) }
	val := func(n int) []byte { return bytes.Repeat([]byte{byte(n)}, n) }

	// LSN 1 to 5 have 400 bytes each, LSN 6 has 5000, LSN 7 to 9 have none.
	for i := 1; i <= 5; i++ {
		mustSet(t, tbl, SetReq{Key: k(i), Value: val(400), TTL: time.Hour})
	}
	mustSet(t, tbl, SetReq{Key: k(6), Value: val(5000)})
	if err := tbl.Extend(bg, k(1), 2*time.Hour); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	if err := tbl.Delete(bg, DeleteReq{Key: k(2)}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := tbl.Extend(bg, k(3), 2*time.Hour); err != nil {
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
	mustSet(t, tbl, SetReq{Key: k, Value: []byte("v1")})
	mustSet(t, tbl, SetReq{Key: k, Value: []byte("v2")})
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
	wantMeta(t, mustSet(t, tbl, SetReq{Key: k, Value: []byte("v3"), Expected: new(uint64(2))}), 3, 0, 2)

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
	mustSet(t, tbl, SetReq{Key: k, Value: []byte("v1"), TTL: time.Minute})
	mustPush(t, tbl, PushReq{Key: lk, Item: testItem(1)})
	used := tbl.OverlayBytes()

	fenced := errors.New("fenced")
	log.stageErr = fenced
	_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v2")})
	wantErr(t, err, fenced)
	wantErr(t, tbl.Extend(bg, k, time.Hour), fenced)
	wantErr(t, tbl.Delete(bg, DeleteReq{Key: k}), fenced)
	_, err = tbl.Push(bg, PushReq{Key: lk, Item: testItem(2)})
	wantErr(t, err, fenced)
	wantErr(t, tbl.Remove(bg, RemoveReq{Key: lk, IDs: []string{testItem(1).ID}}), fenced)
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
	wantMeta(t, mustSet(t, tbl, SetReq{Key: k, Value: []byte("v2"), Expected: new(uint64(1))}), 2, 0, 2)
	wantItems(t, mustPeek(t, tbl, lk, 0, 0), []Item{seqItem(1, 1)})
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
	_, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v1")})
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
	mustSet(t, primary, SetReq{Key: a, Value: []byte("a1"), TTL: time.Minute})
	mustSet(t, primary, SetReq{Key: b, Value: []byte("b1")})
	mustPush(t, primary, PushReq{Key: lk, Item: testItem(1), TTL: time.Hour})
	if err := primary.Extend(bg, a, time.Hour); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	mustSet(t, primary, SetReq{Key: a, Value: []byte{}, Expected: new(uint64(1))})
	if err := primary.Delete(bg, DeleteReq{Key: b}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	mustPush(t, primary, PushReq{Key: lk, Item: testItem(2), TTL: time.Hour})
	mustRemove(t, primary, RemoveReq{Key: lk, IDs: []string{testItem(1).ID}})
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
	mustSet(t, src, SetReq{Key: a, Value: []byte("a1"), TTL: time.Minute})
	if err := src.Extend(bg, a, time.Hour); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	mustPush(t, src, PushReq{Key: lk, Item: testItem(1)})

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
	wantMeta(t, mustSet(t, tbl, SetReq{Key: a, Value: []byte("a22"), Expected: new(uint64(1))}), 2, 0, 3)
	mustPush(t, tbl, PushReq{Key: lk, Item: testItem(2)})
	wantItems(t, mustPeek(t, tbl, lk, 0, 0), []Item{seqItem(1, 1), seqItem(2, 2)})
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
	mustSet(t, tbl, SetReq{Key: a, Value: []byte("in engine"), TTL: time.Second})
	mustCommit(t, tbl, log.last())
	mustSet(t, tbl, SetReq{Key: b, Value: []byte("in overlay"), TTL: time.Second})
	for i, k := range []Key{a, b} {
		want := []string{"in engine", "in overlay"}[i]
		for j := 1; j <= 3; j++ {
			if err := tbl.Extend(bg, k, time.Duration(j)*time.Minute); err != nil {
				t.Fatalf("Extend: %v", err)
			}
			meta, val := mustGet(t, tbl, k)
			wantMeta(t, meta, 1, now+int64(j)*60_000, len(want))
			if string(val) != want {
				t.Fatalf("value %q, want %q", val, want)
			}
		}
	}

	// the same after the engine has every record.
	mustCommit(t, tbl, log.last())
	meta, val := mustGet(t, tbl, b)
	wantMeta(t, meta, 1, now+180_000, 10)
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
		mustSet(t, tbl, SetReq{Key: valueKey(t, 1, name(i)), Value: []byte("soon"), TTL: time.Second})
		mustSet(t, tbl, SetReq{Key: valueKey(t, 2, name(i)), Value: []byte("later"), TTL: time.Hour})
		mustSet(t, tbl, SetReq{Key: valueKey(t, 3, name(i)), Value: []byte("never")})
	}
	for i := range 5 {
		mustPush(t, tbl, PushReq{Key: listKey(t, 1, name(i)), Item: testItem(i), TTL: time.Second})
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
	mustSet(t, tbl, SetReq{Key: valueKey(t, 1, name(0)), Value: []byte("new")})
	mustPush(t, tbl, PushReq{Key: listKey(t, 1, name(0)), Item: testItem(9), TTL: time.Hour})
	// one expired key is deleted in the overlay.  the sweep must not write
	// a second delete.
	mustSet(t, tbl, SetReq{Key: valueKey(t, 1, name(1)), Value: []byte("new")})
	if err := tbl.Delete(bg, DeleteReq{Key: valueKey(t, 1, name(1))}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	staged = log.last()

	if n := sweepAll(4); n != 12 {
		t.Fatalf("the sweep deleted %d entries, want 12", n)
	}
	if got := log.last() - staged; got != 12 {
		t.Fatalf("the sweep staged %d records, want 12", got)
	}
	// every record of the sweep is a delete.
	for lsn := staged + 1; lsn <= log.last(); lsn++ {
		muts, err := DecodeMutations(nil, log.record(lsn).payload)
		if err != nil || len(muts) != 1 || muts[0].Op != OpDelete {
			t.Fatalf("sweep record at LSN %d: %d mutations, err %v", lsn, len(muts), err)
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
	wantItems(t, mustPeek(t, tbl, listKey(t, 1, name(0)), 0, 0), []Item{seqItem(9, 1)})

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
		mustSet(t, tbl, SetReq{Key: valueKey(t, 1, fmt.Sprintf("k%d", i)), Value: []byte("v"), TTL: time.Second})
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
	fill := tbl.budget - tbl.OverlayBytes() - 2*recCost
	tbl.used.Add(fill)
	_, n, err = tbl.Sweep(bg, nil, 100)
	if !errors.Is(err, ErrOverlayFull) || n != 2 {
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
	mustSet(t, tbl, SetReq{Key: a, Value: val, TTL: time.Hour})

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
			mustSet(t, tbl, SetReq{Key: valueKey(t, 2, fmt.Sprintf("o%d", i)), Value: other, TTL: time.Hour})
			if err := tbl.Extend(bg, valueKey(t, 2, fmt.Sprintf("o%d", i)), 2*time.Hour); err != nil {
				t.Fatalf("Extend: %v", err)
			}
			if err := tbl.Delete(bg, DeleteReq{Key: valueKey(t, 2, fmt.Sprintf("o%d", i))}); err != nil {
				t.Fatalf("Delete: %v", err)
			}
		}
	}
	mustSet(t, tbl, SetReq{Key: a, Value: val, TTL: time.Hour})
	if err := tbl.Extend(bg, a, 2*time.Hour); err != nil {
		t.Fatalf("Extend: %v", err)
	}
	mustPush(t, tbl, PushReq{Key: lk, Item: Item{ID: "x", Value: val}})
	if err := tbl.Delete(bg, DeleteReq{Key: a}); err != nil {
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

// hookEngine calls onGet one time before a Get, and sends on applied after
// each Apply.
type hookEngine struct {
	*MemEngine
	onGet   func()
	applied chan struct{}
}

func (e *hookEngine) Get(k Key) (Meta, Pinned, bool, error) {
	if f := e.onGet; f != nil {
		e.onGet = nil
		f()
	}
	return e.MemEngine.Get(k)
}

func (e *hookEngine) Apply(muts []Mutation, lsn uint64) error {
	err := e.MemEngine.Apply(muts, lsn)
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
	eng := &hookEngine{MemEngine: NewMemEngine()}
	log := newFakeLog()
	tbl, err := NewTable(TableOptions{Engine: eng, Log: log, Clock: clk})
	if err != nil {
		t.Fatalf("NewTable: %v", err)
	}
	k := valueKey(t, 1, "a")

	// the engine has the value at LSN 1.  the overlay gets a meta record
	// at LSN 2 that is not committed.
	mustSet(t, tbl, SetReq{Key: k, Value: []byte("v1"), TTL: time.Second})
	mustCommit(t, tbl, 1)
	log.stalled = true
	if err := tbl.Extend(bg, k, time.Hour); !errors.Is(err, errLogStalled) {
		t.Fatalf("Extend: %v", err)
	}

	// the read waits for LSN 2.  a new value arrives at LSN 3 during the
	// wait, and the log commits both.
	log.onWait = func(lsn uint64) error {
		if lsn != 2 {
			t.Errorf("read waited for LSN %d, want 2", lsn)
		}
		if _, err := tbl.Set(bg, SetReq{Key: k, Value: []byte("v2")}); !errors.Is(err, errLogStalled) {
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

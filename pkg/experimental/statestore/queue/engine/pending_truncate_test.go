package engine

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// a truncate to LSN 10 removes the pending entries staged above 10.  it keeps
// the entries at or below 10, and the entries of stages that have no LSN yet,
// in pendingEnqueues, pendingClaims and pendingSeqClaim.
func TestClearPendingAboveLSN_KeepsUnassignedEntries(t *testing.T) {
	tbl, _, _, _, _ := newTestTable(t)
	const truncLSN = 10
	cases := []struct {
		name string
		lsn  uint64
		keep bool
	}{
		{
			name: "unassigned",
			lsn:  unassignedPendingLSN,
			keep: true,
		},
		{
			name: "above",
			lsn:  truncLSN + 1,
			keep: false,
		},
		{
			name: "at",
			lsn:  truncLSN,
			keep: true,
		},
		{
			name: "below",
			lsn:  truncLSN - 1,
			keep: true,
		},
	}
	st := &tbl.stripes[3]
	keys := make([]queue.ItemKey, len(cases))
	ptrs := make([]queue.PointerKey, len(cases))
	st.mu.Lock()
	for i, c := range cases {
		keys[i] = queue.HashItemID([]byte("pending-" + c.name))
		ptrs[i] = makePtr(byte(30+i), uint64(i+1), uint64(3000+i))
		pe := newPendingEnqueueRef([16]byte{byte(i + 1)})
		if c.lsn != unassignedPendingLSN {
			pe.finishStage(c.lsn)
		}
		st.pendingEnqueues[keys[i]] = pe
		claim := &pendingClaimRef{}
		claim.lsn.Store(c.lsn)
		st.pendingClaims[keys[i]] = claim
		seq := &pendingClaimRef{}
		seq.lsn.Store(c.lsn)
		st.pendingSeqClaim[ptrs[i]] = seq
	}
	st.mu.Unlock()

	tbl.cmu.Lock()
	tbl.clearPendingAboveLSN(truncLSN)
	tbl.cmu.Unlock()

	st.mu.Lock()
	defer st.mu.Unlock()
	for i, c := range cases {
		_, enq := st.pendingEnqueues[keys[i]]
		_, claim := st.pendingClaims[keys[i]]
		_, seq := st.pendingSeqClaim[ptrs[i]]
		if enq != c.keep || claim != c.keep || seq != c.keep {
			t.Errorf("%s entry at lsn %d: pendingEnqueues=%v pendingClaims=%v pendingSeqClaim=%v, want %v in each",
				c.name, c.lsn, enq, claim, seq, c.keep)
		}
	}
}

// an enqueue adds its pending entry and then waits before it stages.  a
// truncate in that window keeps the entry, so the entry stays until the
// enqueue applies.  a duplicate enqueue in the window waits for the commit and
// gets ErrDuplicateItem, and does not stage a second record.
func TestTruncate_KeepsPendingEnqueueBeforeStage(t *testing.T) {
	ctx := context.Background()
	tbl, log, clk, _, _ := newTestTable(t)
	log.AutoCommit = false
	log.AutoPersist = false
	ptr := makePtr(22, 1, 2200)
	gidA := makeGroupIDWithTS(clk.NowMS(), 1)
	gidB := makeGroupIDWithTS(clk.NowMS(), 2)
	itemID := []byte("truncate-pending")
	key := queue.HashItemID(itemID)
	st := tbl.stripeOf(ptr)

	// the truncate drops this record, which is not committed.
	if _, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("truncate-dropped"),
		GroupID: gidA,
		AtMS:    clk.NowMS(),
		Payload: []byte("dropped"),
	}); err != nil {
		t.Fatalf("stage dropped record: %v", err)
	}
	committed := tbl.committed.Load()

	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	sim.SetPointHook(func(point string) {
		if point == "queue.enqueue.before_stage" {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
	})
	defer sim.SetPointHook(nil)
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)

	aCh := make(chan enqueueResult, 1)
	go func() {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: gidA,
			AtMS:    clk.NowMS(),
			Payload: []byte("from-a"),
		})
		aCh <- enqueueResult{
			resp: resp,
			err:  err,
		}
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue A did not reach the stage")
	}
	pendingLSN := func() (uint64, bool) {
		st.mu.Lock()
		defer st.mu.Unlock()
		pe, ok := st.pendingEnqueues[key]
		if !ok {
			return 0, false
		}
		return pe.lsn.Load(), true
	}
	if lsn, ok := pendingLSN(); !ok || lsn != unassignedPendingLSN {
		t.Fatalf("before the truncate: entry=%v lsn=%d, want an entry with no LSN", ok, lsn)
	}

	log.TruncateTo(committed)
	if lsn, ok := pendingLSN(); !ok || lsn != unassignedPendingLSN {
		t.Fatalf("after the truncate: entry=%v lsn=%d, want the entry of enqueue A with no LSN", ok, lsn)
	}

	releaseOnce()
	var a enqueueResult
	select {
	case a = <-aCh:
	case <-time.After(5 * time.Second):
		t.Fatal("enqueue A did not return")
	}
	if a.err != nil || a.resp.LSN <= committed {
		t.Fatalf("enqueue A: lsn=%d err=%v, want a new LSN above %d", a.resp.LSN, a.err, committed)
	}
	if lsn, ok := pendingLSN(); !ok || lsn != a.resp.LSN {
		t.Fatalf("after enqueue A staged: entry=%v lsn=%d, want the entry at lsn %d", ok, lsn, a.resp.LSN)
	}

	bCh := make(chan enqueueResult, 1)
	go func() {
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  itemID,
			GroupID: gidB,
			AtMS:    clk.NowMS(),
			Payload: []byte("from-b"),
		})
		bCh <- enqueueResult{
			resp: resp,
			err:  err,
		}
	}()
	select {
	case r := <-bCh:
		t.Fatalf("duplicate enqueue B returned (%+v, %v) while enqueue A is not committed", r.resp, r.err)
	case <-time.After(50 * time.Millisecond):
	}

	log.CommitUpTo(a.resp.LSN, true)
	r := recvB(t, bCh)
	if !errors.Is(r.err, queue.ErrDuplicateItem) || r.resp.ExistingGroupID != gidA {
		t.Fatalf("duplicate enqueue B: existing=%x err=%v, want ErrDuplicateItem from the run of A", r.resp.ExistingGroupID, r.err)
	}
	if _, ok := pendingLSN(); ok {
		t.Fatal("the entry of enqueue A is still pending after its apply")
	}
	item, err := tbl.GetItem(ctx, key)
	if err != nil || string(item.Payload) != "from-a" || item.GroupID != gidA {
		t.Fatalf("GetItem: payload=%q group=%x err=%v, want the job of A", item.Payload, item.GroupID, err)
	}
}

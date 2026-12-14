package engine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
)

// pendingDupFixture stages enqueue A on a LocalLog that does not commit, so A
// stays in pendingEnqueues until the test commits or truncates its LSN.
type pendingDupFixture struct {
	tbl  *Table
	log  *LocalLog
	ptr  queue.PointerKey
	now  int64
	gidA [16]byte
	gidB [16]byte
	lsnA uint64
}

func newPendingDupFixture(t *testing.T) *pendingDupFixture {
	t.Helper()
	tbl, log, clk, _, _ := newTestTable(t)
	log.AutoCommit = false
	log.AutoPersist = false
	f := &pendingDupFixture{
		tbl:  tbl,
		log:  log,
		ptr:  makePtr(21, 1, 2100),
		now:  clk.NowMS(),
		gidA: makeGroupIDWithTS(clk.NowMS(), 1),
		gidB: makeGroupIDWithTS(clk.NowMS(), 2),
	}
	respA, err := tbl.Enqueue(context.Background(), queue.EnqueueReq{
		Pointer: f.ptr,
		ItemID:  []byte("dup-item"),
		GroupID: f.gidA,
		AtMS:    f.now,
		Payload: []byte("from-a"),
	})
	if err != nil {
		t.Fatalf("stage enqueue A: %v", err)
	}
	f.lsnA = respA.LSN
	st := tbl.stripeOf(f.ptr)
	st.mu.Lock()
	_, pending := st.pendingEnqueues[queue.HashItemID([]byte("dup-item"))]
	st.mu.Unlock()
	if !pending {
		t.Fatalf("enqueue A at LSN %d is not in pendingEnqueues", f.lsnA)
	}
	return f
}

type enqueueResult struct {
	resp queue.EnqueueResp
	err  error
	at   time.Time
}

// startB sends duplicate enqueue B in a goroutine.  the test cleanup cancels
// ctx, so a blocked B always ends before the table closes.
func (f *pendingDupFixture) startB(t *testing.T, ctx context.Context) <-chan enqueueResult {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	ch := make(chan enqueueResult, 1)
	go func() {
		resp, err := f.tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  []byte("dup-item"),
			GroupID: f.gidB,
			AtMS:    f.now,
			Payload: []byte("from-b"),
		})
		ch <- enqueueResult{
			resp: resp,
			err:  err,
			at:   time.Now(),
		}
	}()
	return ch
}

// requireWaiting fails when B returns while A is still staged.  it also
// enqueues another item on the same pointer, which needs the same stripe
// mutex, and fails when that enqueue does not complete while B waits.
func (f *pendingDupFixture) requireWaiting(t *testing.T, bCh <-chan enqueueResult) {
	t.Helper()
	select {
	case r := <-bCh:
		t.Fatalf("duplicate enqueue B returned (%+v, %v) while enqueue A is not committed", r.resp, r.err)
	case <-time.After(50 * time.Millisecond):
	}
	otherCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	otherCh := make(chan error, 1)
	go func() {
		_, err := f.tbl.Enqueue(otherCtx, queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  []byte("other-item"),
			GroupID: f.gidA,
			AtMS:    f.now,
			Payload: []byte("other"),
		})
		otherCh <- err
	}()
	select {
	case err := <-otherCh:
		if err != nil {
			t.Fatalf("enqueue of another item on the same stripe while B waits: %v", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("enqueue of another item on the same stripe did not complete while B waits")
	}
	select {
	case r := <-bCh:
		t.Fatalf("duplicate enqueue B returned (%+v, %v) while enqueue A is not committed", r.resp, r.err)
	default:
	}
}

func recvB(t *testing.T, bCh <-chan enqueueResult) enqueueResult {
	t.Helper()
	select {
	case r := <-bCh:
		return r
	case <-time.After(5 * time.Second):
		t.Fatalf("duplicate enqueue B did not return")
		return enqueueResult{}
	}
}

func TestEnqueueDuplicateOfPendingWaitsForCommit(t *testing.T) {
	f := newPendingDupFixture(t)
	bCh := f.startB(t, context.Background())
	f.requireWaiting(t, bCh)

	committedAt := time.Now()
	f.log.CommitUpTo(f.log.LastLSN(), true)
	r := recvB(t, bCh)
	t.Logf("duplicate returned %v after the commit", r.at.Sub(committedAt))
	if !errors.Is(r.err, queue.ErrDuplicateItem) {
		t.Fatalf("duplicate enqueue B: got %v, want ErrDuplicateItem", r.err)
	}
	if r.resp.ExistingGroupID != f.gidA {
		t.Fatalf("duplicate enqueue B: ExistingGroupID %x, want group of A %x", r.resp.ExistingGroupID, f.gidA)
	}
	item, err := f.tbl.GetItem(context.Background(), queue.HashItemID([]byte("dup-item")))
	if err != nil {
		t.Fatalf("read after duplicate answer: %v", err)
	}
	if string(item.Payload) != "from-a" || item.GroupID != f.gidA {
		t.Fatalf("read after duplicate answer: payload %q group %x, want payload of A", item.Payload, item.GroupID)
	}
}

func TestEnqueueDuplicateOfPendingRunsAfterTruncate(t *testing.T) {
	f := newPendingDupFixture(t)
	bCh := f.startB(t, context.Background())
	f.requireWaiting(t, bCh)

	// requireWaiting staged another item after A, so drop both.
	f.log.TruncateTo(f.lsnA - 1)
	r := recvB(t, bCh)
	if r.err != nil {
		t.Fatalf("enqueue B after A was truncated: %v", r.err)
	}
	if r.resp.LSN == 0 {
		t.Fatalf("enqueue B after A was truncated returned no LSN")
	}
	f.log.CommitUpTo(r.resp.LSN, true)
	item, err := f.tbl.GetItem(context.Background(), queue.HashItemID([]byte("dup-item")))
	if err != nil {
		t.Fatalf("read after enqueue B: %v", err)
	}
	if string(item.Payload) != "from-b" || item.GroupID != f.gidB {
		t.Fatalf("read after enqueue B: payload %q group %x, want payload of B", item.Payload, item.GroupID)
	}
}

func TestEnqueueDuplicateOfPendingReturnsCtxErr(t *testing.T) {
	f := newPendingDupFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	bCh := f.startB(t, ctx)
	f.requireWaiting(t, bCh)

	r := recvB(t, bCh)
	if !errors.Is(r.err, context.DeadlineExceeded) {
		t.Fatalf("duplicate enqueue B after its deadline: got %v, want context.DeadlineExceeded", r.err)
	}
	if _, err := f.tbl.GetItem(context.Background(), queue.HashItemID([]byte("dup-item"))); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("read while A is staged: got %v, want ErrNotFound", err)
	}
}

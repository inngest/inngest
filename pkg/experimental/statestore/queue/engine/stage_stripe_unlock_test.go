package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

func sameStripePointers(baseSeed uint64) (queue.PointerKey, queue.PointerKey) {
	p1 := makePtr(byte(baseSeed), baseSeed, 100)
	wantStripe := p1.StripeIndex()
	for i := uint64(1); ; i++ {
		p2 := makePtr(byte(baseSeed), baseSeed+i, 100+i)
		if p2 != p1 && p2.StripeIndex() == wantStripe {
			return p1, p2
		}
	}
}

func waitPendingEnqueueHasWaiter(t *testing.T, tbl *Table, ptr queue.PointerKey, itemHash queue.ItemKey) {
	t.Helper()
	st := tbl.stripeOf(ptr)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		pe := st.pendingEnqueues[itemHash]
		st.mu.Unlock()
		if pe != nil {
			pe.mu.Lock()
			hasWaiter := pe.readyCh != nil
			pe.mu.Unlock()
			if hasWaiter {
				return
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for duplicate waiter on item %x", itemHash)
}

// TestClaimBatchReleasesStripeBeforeStage verifies that ClaimBatch drops st.mu
// before WAL encoding/staging so concurrent Enqueue on another pointer in the
// same QueueStripe proceeds immediately, while concurrent ClaimBatch on the
// same item or sequential pointer still observes the in-flight pending ref.
func TestClaimBatchReleasesStripeBeforeStage(t *testing.T) {
	for _, seqMode := range []bool{false, true} {
		name := "concurrent_non_seq"
		if seqMode {
			name = "concurrent_seq"
		}
		t.Run(name, func(t *testing.T) {
			tbl, _, clk, _, _ := newTestTable(t)
			ctx := context.Background()
			ptr1, ptr2 := sameStripePointers(700)
			if tbl.stripeOf(ptr1) != tbl.stripeOf(ptr2) {
				t.Fatalf("expected ptr1 and ptr2 on same stripe")
			}

			now := clk.NowMS()
			gid := makeGroupIDWithTS(now, 1)
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptr1,
				ItemID:     []byte("claim-item-1"),
				GroupID:    gid,
				AtMS:       now - 1,
				Payload:    []byte("p1"),
				Sequential: seqMode,
			})
			if err != nil {
				t.Fatalf("enqueue 1: %v", err)
			}
			_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer:    ptr1,
				ItemID:     []byte("claim-item-2"),
				GroupID:    gid,
				AtMS:       now,
				Payload:    []byte("p2"),
				Sequential: seqMode,
			})
			if err != nil {
				t.Fatalf("enqueue 2: %v", err)
			}

			paused := make(chan struct{})
			release := make(chan struct{})
			var hooked atomic.Bool
			sim.SetPointHook(func(point string) {
				if point == "queue.claim.before_stage" && hooked.CompareAndSwap(false, true) {
					close(paused)
					<-release
				}
			})
			defer sim.SetPointHook(nil)

			type claimRes struct {
				resp queue.ClaimBatchResp
				err  error
			}
			claim1Ch := make(chan claimRes, 1)
			go func() {
				resp, cErr := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
					Pointer:    ptr1,
					MaxItems:   1,
					LeaseTTLMS: 5_000,
					ClientID:   "c1",
					Sequential: seqMode,
				})
				claim1Ch <- claimRes{resp: resp, err: cErr}
			}()

			select {
			case <-paused:
			case <-time.After(2 * time.Second):
				close(release)
				t.Fatalf("ClaimBatch did not reach queue.claim.before_stage")
			}

			// 1. Enqueue on ptr2 (same QueueStripe!) must complete immediately while
			//    ClaimBatch on ptr1 is paused before staging.
			enqDone := make(chan error, 1)
			go func() {
				_, eErr := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr2,
					ItemID:  []byte("same-stripe-other-ptr"),
					GroupID: gid,
					AtMS:    now,
					Payload: []byte("fast"),
				})
				enqDone <- eErr
			}()
			select {
			case eErr := <-enqDone:
				if eErr != nil {
					close(release)
					t.Fatalf("concurrent Enqueue on same stripe failed: %v", eErr)
				}
			case <-time.After(500 * time.Millisecond):
				close(release)
				t.Fatalf("concurrent Enqueue on same stripe blocked on paused ClaimBatch")
			}

			// 2. Concurrent ClaimBatch on ptr1 must respect in-flight pendingClaims /
			//    pendingSeqClaim even though ClaimBatch 1 has lsn == math.MaxUint64.
			claim2Resp, c2Err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer:    ptr1,
				MaxItems:   1,
				LeaseTTLMS: 5_000,
				ClientID:   "c2",
				Sequential: seqMode,
			})
			if c2Err != nil {
				close(release)
				t.Fatalf("concurrent ClaimBatch 2 failed: %v", c2Err)
			}
			if seqMode {
				if len(claim2Resp.Items) != 0 {
					close(release)
					t.Fatalf("sequential ClaimBatch 2 claimed %d items while ClaimBatch 1 in flight, want 0", len(claim2Resp.Items))
				}
			} else {
				if len(claim2Resp.Items) != 1 || string(claim2Resp.Items[0].ItemID) != "claim-item-2" {
					close(release)
					t.Fatalf("non-seq ClaimBatch 2 got %+v, want claim-item-2 (skipping pending claim-item-1)", claim2Resp.Items)
				}
			}

			close(release)
			r1 := <-claim1Ch
			if r1.err != nil {
				t.Fatalf("ClaimBatch 1 failed: %v", r1.err)
			}
			if len(r1.resp.Items) != 1 || string(r1.resp.Items[0].ItemID) != "claim-item-1" {
				t.Fatalf("ClaimBatch 1 got %+v, want claim-item-1", r1.resp.Items)
			}
		})
	}
}

// TestClaimBatchStageAndFinishErrorCleansPending verifies that WAL Stage or
// Finish errors in ClaimBatch clean up pendingClaims and pendingSeqClaim so
// subsequent ClaimBatch calls can claim the item cleanly.
func TestClaimBatchStageAndFinishErrorCleansPending(t *testing.T) {
	tbl, log, clk, _, _ := newTestTable(t)
	ctx := context.Background()
	ptr := makePtr(71, 710, 100)
	now := clk.NowMS()
	gid := makeGroupIDWithTS(now, 1)

	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer:    ptr,
		ItemID:     []byte("err-claim-item"),
		GroupID:    gid,
		AtMS:       now,
		Payload:    []byte("p"),
		Sequential: true,
	})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// Stage error path.
	wantStageErr := errors.New("injected stage error")
	log.StageErr = wantStageErr
	if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1", Sequential: true,
	}); !errors.Is(err, wantStageErr) {
		t.Fatalf("ClaimBatch StageErr: got %v, want %v", err, wantStageErr)
	}
	log.StageErr = nil

	st := tbl.stripeOf(ptr)
	st.mu.Lock()
	if len(st.pendingClaims) != 0 || len(st.pendingSeqClaim) != 0 {
		st.mu.Unlock()
		t.Fatalf("pending claim maps not cleared on StageErr: claims=%d seq=%d", len(st.pendingClaims), len(st.pendingSeqClaim))
	}
	st.mu.Unlock()

	// Finish error path.
	wantFinErr := errors.New("injected finish error")
	log.FinishErr = wantFinErr
	if _, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1", Sequential: true,
	}); !errors.Is(err, wantFinErr) {
		t.Fatalf("ClaimBatch FinishErr: got %v, want %v", err, wantFinErr)
	}
	log.FinishErr = nil

	st.mu.Lock()
	if len(st.pendingClaims) != 0 || len(st.pendingSeqClaim) != 0 {
		st.mu.Unlock()
		t.Fatalf("pending claim maps not cleared on FinishErr: claims=%d seq=%d", len(st.pendingClaims), len(st.pendingSeqClaim))
	}
	st.mu.Unlock()

	// Drop the uncommitted staged record from the local log before retrying.
	log.TruncateTo(1)

	// Subsequent ClaimBatch must succeed.
	resp, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
		Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1", Sequential: true,
	})
	if err != nil {
		t.Fatalf("ClaimBatch after error recovery: %v", err)
	}
	if len(resp.Items) != 1 || string(resp.Items[0].ItemID) != "err-claim-item" {
		t.Fatalf("ClaimBatch after error recovery got %+v", resp.Items)
	}
}

// TestEnqueueDuplicateWhilePreStagePaused verifies duplicate Enqueue waiting on
// pendingEnqueueRef before WAL staging assigns an LSN, covering:
//   - commit outcome (ErrDuplicateItem + ExistingGroupID) while unrelated stripe ops proceed,
//   - staging error + retry (duplicate succeeds after primary fails to stage),
//   - ctx.Done() cancellation while primary is still paused pre-stage.
func TestEnqueueDuplicateWhilePreStagePaused(t *testing.T) {
	t.Run("commit", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ctx := context.Background()
		ptr1, ptr2 := sameStripePointers(720)
		now := clk.NowMS()
		gidA := makeGroupIDWithTS(now, 1)
		gidB := makeGroupIDWithTS(now, 2)

		paused := make(chan struct{})
		release := make(chan struct{})
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.enqueue.before_stage" && hooked.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		})
		defer sim.SetPointHook(nil)

		resA := make(chan enqueueResult, 1)
		go func() {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  []byte("dup-prestage-item"),
				GroupID: gidA,
				AtMS:    now,
				Payload: []byte("from-a"),
			})
			resA <- enqueueResult{resp: resp, err: err}
		}()

		<-paused

		// Unrelated pointer in the same stripe must enqueue immediately.
		enqOther := make(chan error, 1)
		go func() {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr2,
				ItemID:  []byte("other-stripe-item"),
				GroupID: gidA,
				AtMS:    now,
				Payload: []byte("other"),
			})
			enqOther <- err
		}()
		select {
		case err := <-enqOther:
			if err != nil {
				close(release)
				t.Fatalf("unrelated same-stripe enqueue failed: %v", err)
			}
		case <-time.After(500 * time.Millisecond):
			close(release)
			t.Fatalf("unrelated same-stripe enqueue blocked while caller A paused pre-stage")
		}

		// Duplicate caller B must wait on pe.waitStaged until caller A finishes.
		resB := make(chan enqueueResult, 1)
		go func() {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr1,
				ItemID:  []byte("dup-prestage-item"),
				GroupID: gidB,
				AtMS:    now,
				Payload: []byte("from-b"),
			})
			resB <- enqueueResult{resp: resp, err: err}
		}()

		select {
		case r := <-resB:
			close(release)
			t.Fatalf("duplicate B returned early (%+v, %v) while A paused pre-stage", r.resp, r.err)
		case <-time.After(50 * time.Millisecond):
		}

		close(release)
		a := <-resA
		if a.err != nil {
			t.Fatalf("caller A failed: %v", a.err)
		}
		b := <-resB
		if !errors.Is(b.err, queue.ErrDuplicateItem) {
			t.Fatalf("caller B got %v, want ErrDuplicateItem", b.err)
		}
		if b.resp.ExistingGroupID != gidA {
			t.Fatalf("caller B ExistingGroupID=%x, want %x", b.resp.ExistingGroupID, gidA)
		}
	})

	t.Run("stage_error_retry", func(t *testing.T) {
		// Use a custom race-free Log wrapper that fails only the first Stage call.
		baseLog := NewLocalLog()
		wantErr := errors.New("transient stage err")
		var failFirst atomic.Bool
		failFirst.Store(true)
		wrapLog := &onceFailStageLog{LocalLog: baseLog, failNext: &failFirst, err: wantErr}

		tbl, _, clk, _, _ := newTestTable(t, func(o *TableOptions) {
			o.Log = wrapLog
		})
		baseLog.BindTable(tbl)
		ctx := context.Background()
		ptr := makePtr(73, 730, 100)
		now := clk.NowMS()
		gidA := makeGroupIDWithTS(now, 1)
		gidB := makeGroupIDWithTS(now, 2)

		paused := make(chan struct{})
		release := make(chan struct{})
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.enqueue.before_stage" && hooked.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		})
		defer sim.SetPointHook(nil)

		resA := make(chan enqueueResult, 1)
		go func() {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("dup-err-retry"),
				GroupID: gidA,
				AtMS:    now,
				Payload: []byte("from-a"),
			})
			resA <- enqueueResult{resp: resp, err: err}
		}()

		<-paused

		// Start caller B while A is paused pre-stage (creates readyCh waiter).
		resB := make(chan enqueueResult, 1)
		go func() {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("dup-err-retry"),
				GroupID: gidB,
				AtMS:    now,
				Payload: []byte("from-b"),
			})
			resB <- enqueueResult{resp: resp, err: err}
		}()

		waitPendingEnqueueHasWaiter(t, tbl, ptr, queue.HashItemID([]byte("dup-err-retry")))
		close(release)

		a := <-resA
		if !errors.Is(a.err, wantErr) {
			t.Fatalf("caller A got %v, want %v", a.err, wantErr)
		}

		b := <-resB
		if b.err != nil {
			t.Fatalf("caller B failed after retry: %v", b.err)
		}
		item, gErr := tbl.GetItem(ctx, queue.HashItemID([]byte("dup-err-retry")))
		if gErr != nil || string(item.Payload) != "from-b" || item.GroupID != gidB {
			t.Fatalf("expected item from B, got (%+v, %v)", item, gErr)
		}
	})

	t.Run("ctx_canceled", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ctx := context.Background()
		ptr := makePtr(74, 740, 100)
		now := clk.NowMS()
		gidA := makeGroupIDWithTS(now, 1)
		gidB := makeGroupIDWithTS(now, 2)

		paused := make(chan struct{})
		release := make(chan struct{})
		var hooked atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.enqueue.before_stage" && hooked.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		})
		defer sim.SetPointHook(nil)

		resA := make(chan enqueueResult, 1)
		go func() {
			resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("dup-ctx-cancel"),
				GroupID: gidA,
				AtMS:    now,
				Payload: []byte("from-a"),
			})
			resA <- enqueueResult{resp: resp, err: err}
		}()

		<-paused

		bCtx, cancelB := context.WithCancel(ctx)
		resB := make(chan enqueueResult, 1)
		go func() {
			resp, err := tbl.Enqueue(bCtx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("dup-ctx-cancel"),
				GroupID: gidB,
				AtMS:    now,
				Payload: []byte("from-b"),
			})
			resB <- enqueueResult{resp: resp, err: err}
		}()

		waitPendingEnqueueHasWaiter(t, tbl, ptr, queue.HashItemID([]byte("dup-ctx-cancel")))
		cancelB()

		select {
		case b := <-resB:
			if !errors.Is(b.err, context.Canceled) {
				close(release)
				t.Fatalf("caller B got %v, want context.Canceled", b.err)
			}
		case <-time.After(500 * time.Millisecond):
			close(release)
			t.Fatalf("caller B did not exit promptly on ctx cancel")
		}

		close(release)
		a := <-resA
		if a.err != nil {
			t.Fatalf("caller A failed: %v", a.err)
		}
	})
}

// TestStageEnqueuesCancelEpochRace verifies that a tombstone inserted right
// between Enqueue/CommitLease's tombstone pre-check and stageEnqueues under qmu
// bumps cancelEpoch and forces stageEnqueues to re-check blocksEnqueue.
func TestStageEnqueuesCancelEpochRace(t *testing.T) {
	t.Run("enqueue_item_and_group_and_pointer", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ctx := context.Background()
		now := clk.NowMS()

		for tcIdx, kind := range []string{"item", "group", "pointer"} {
			ptr := makePtr(byte(75+tcIdx), 750+uint64(tcIdx), 100)
			gid := makeGroupIDWithTS(now, uint64(10+tcIdx))
			itemID := []byte("cancel-epoch-" + kind)
			itemHash := queue.HashItemID(itemID)

			var fired atomic.Bool
			sim.SetPointHook(func(point string) {
				if point == "queue.enqueue.before_stage" && fired.CompareAndSwap(false, true) {
					// Write directly to tombstoneStore (without WAL pendingCancels)
					// so ONLY cancelEpoch mismatch can trigger re-check under qmu.
					switch kind {
					case "item":
						if err := tbl.tombstones.AddItem(itemHash, 100+uint64(tcIdx)); err != nil {
							t.Errorf("AddItem: %v", err)
						}
					case "group":
						if err := tbl.tombstones.AddGroup(gid, 100+uint64(tcIdx)); err != nil {
							t.Errorf("AddGroup: %v", err)
						}
					case "pointer":
						if err := tbl.tombstones.AddPointer(ptr.PointerHash(), 100+uint64(tcIdx)); err != nil {
							t.Errorf("AddPointer: %v", err)
						}
					}
				}
			})

			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  itemID,
				GroupID: gid,
				AtMS:    now,
				Payload: []byte("p"),
			})
			sim.SetPointHook(nil)

			if !fired.Load() {
				t.Fatalf("%s: expected queue.enqueue.before_stage hook to fire", kind)
			}
			if !errors.Is(err, queue.ErrCanceled) {
				t.Fatalf("%s: got %v, want ErrCanceled", kind, err)
			}
			// Verify pendingEnqueues entry was cleaned up after ErrCanceled.
			st := tbl.stripeOf(ptr)
			st.mu.Lock()
			_, stillPending := st.pendingEnqueues[itemHash]
			st.mu.Unlock()
			if stillPending {
				t.Fatalf("%s: pendingEnqueues still contains %x after ErrCanceled", kind, itemHash)
			}
		}
	})

	t.Run("commit_lease_with_and_without_successors", func(t *testing.T) {
		tbl, _, clk, _, _ := newTestTable(t)
		ctx := context.Background()
		now := clk.NowMS()
		ptr := makePtr(76, 760, 100)
		gid := makeGroupIDWithTS(now, 1)

		// Enqueue & claim item 1, then CommitLease with 0 successors (pure-ack fast path).
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("ack-only-1"), GroupID: gid, AtMS: now, Payload: []byte("p1"),
		})
		if err != nil {
			t.Fatalf("enqueue 1: %v", err)
		}
		cr1, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1",
		})
		if err != nil || len(cr1.Items) != 1 {
			t.Fatalf("claim 1: resp=%+v err=%v", cr1, err)
		}

		var hookHit atomic.Bool
		sim.SetPointHook(func(point string) {
			if point == "queue.enqueue.before_stage" {
				hookHit.Store(true)
			}
		})
		resps, err := tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: cr1.Items[0].ItemIDHash,
				LeaseToken: cr1.Items[0].LeaseToken,
				ClientID:   "c1",
			},
			Next: nil,
		})
		sim.SetPointHook(nil)
		if err != nil || len(resps) != 0 {
			t.Fatalf("pure-ack CommitLease: resps=%+v err=%v", resps, err)
		}
		if hookHit.Load() {
			t.Fatalf("pure-ack CommitLease with 0 successors unexpectedly entered stageEnqueues")
		}

		// Enqueue & claim item 2, then CommitLease with 1 successor racing against a cancel.
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr, ItemID: []byte("ack-with-next"), GroupID: gid, AtMS: now, Payload: []byte("p2"),
		})
		if err != nil {
			t.Fatalf("enqueue 2: %v", err)
		}
		cr2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{
			Pointer: ptr, MaxItems: 1, LeaseTTLMS: 5_000, ClientID: "c1",
		})
		if err != nil || len(cr2.Items) != 1 {
			t.Fatalf("claim 2: resp=%+v err=%v", cr2, err)
		}

		var fired atomic.Bool
		nextGID := makeGroupIDWithTS(now, 2)
		sim.SetPointHook(func(point string) {
			if point == "queue.enqueue.before_stage" && fired.CompareAndSwap(false, true) {
				if err := tbl.tombstones.AddGroup(nextGID, 999); err != nil {
					t.Errorf("AddGroup: %v", err)
				}
			}
		})
		_, err = tbl.CommitLease(ctx, queue.CommitLeaseReq{
			Ack: queue.AckLeaseReq{
				ItemIDHash: cr2.Items[0].ItemIDHash,
				LeaseToken: cr2.Items[0].LeaseToken,
				ClientID:   "c1",
			},
			Next: []queue.EnqueueReq{{
				Pointer: ptr,
				ItemID:  []byte("succ-canceled-midflight"),
				GroupID: nextGID,
				AtMS:    now,
				Payload: []byte("next"),
			}},
		})
		sim.SetPointHook(nil)
		if !fired.Load() {
			t.Fatalf("expected queue.enqueue.before_stage to fire on CommitLease with successor")
		}
		if !errors.Is(err, queue.ErrCanceled) {
			t.Fatalf("CommitLease racing with cancel got %v, want ErrCanceled", err)
		}
		// Item 2 lease must remain unacked since CommitLease aborted before staging.
		if _, ok := tbl.inProg.Validate(cr2.Items[0].ItemIDHash, cr2.Items[0].LeaseToken); !ok {
			t.Fatalf("expected item 2 lease to remain valid after canceled CommitLease")
		}
	})
}

// TestEnqueueDuplicateRetryWithRealStageFailureDeterministic verifies without a
// timing race that when caller A fails staging, caller B waiting in waitStaged
// wakes up cleanly, clears/replaces the failed ref, and commits on retry.
func TestEnqueueDuplicateRetryWithRealStageFailureDeterministic(t *testing.T) {
	tbl, _, clk, _, _ := newTestTable(t)
	ctx := context.Background()
	ptr := makePtr(77, 770, 100)
	now := clk.NowMS()
	gidA := makeGroupIDWithTS(now, 1)
	gidB := makeGroupIDWithTS(now, 2)

	paused := make(chan struct{})
	release := make(chan struct{})
	var hooked atomic.Bool
	sim.SetPointHook(func(point string) {
		if point == "queue.enqueue.before_stage" && hooked.CompareAndSwap(false, true) {
			close(paused)
			<-release
		}
	})
	defer sim.SetPointHook(nil)

	var wg sync.WaitGroup
	wg.Add(2)
	var aRes, bRes enqueueResult
	go func() {
		defer wg.Done()
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("deterministic-dup-retry"),
			GroupID: gidA,
			AtMS:    now,
			Payload: []byte("from-a"),
		})
		aRes = enqueueResult{resp: resp, err: err}
	}()

	<-paused

	go func() {
		defer wg.Done()
		resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte("deterministic-dup-retry"),
			GroupID: gidB,
			AtMS:    now,
			Payload: []byte("from-b"),
		})
		bRes = enqueueResult{resp: resp, err: err}
	}()

	itemHash := queue.HashItemID([]byte("deterministic-dup-retry"))
	waitPendingEnqueueHasWaiter(t, tbl, ptr, itemHash)

	// Cancel gidA (NOT gidB!) so A fails with ErrCanceled in stageEnqueues,
	// wakes B via finishStage(unassignedPendingLSN), and B succeeds with gidB!
	if err := tbl.tombstones.AddGroup(gidA, 50); err != nil {
		close(release)
		t.Fatalf("AddGroup: %v", err)
	}
	close(release)
	wg.Wait()

	if !errors.Is(aRes.err, queue.ErrCanceled) {
		t.Fatalf("caller A got %v, want ErrCanceled", aRes.err)
	}
	if bRes.err != nil {
		t.Fatalf("caller B got %v, want nil", bRes.err)
	}
	item, err := tbl.GetItem(ctx, itemHash)
	if err != nil {
		t.Fatalf("GetItem after B commit: %v", err)
	}
	if string(item.Payload) != "from-b" || item.GroupID != gidB {
		t.Fatalf("unexpected item: payload=%q group=%x, want from-b / %x", item.Payload, item.GroupID, gidB)
	}
}

type onceFailStageLog struct {
	*LocalLog
	failNext *atomic.Bool
	err      error
}

func (l *onceFailStageLog) Stage(payload []byte) (Staged, error) {
	if l.failNext.CompareAndSwap(true, false) {
		return Staged{}, l.err
	}
	return l.LocalLog.Stage(payload)
}

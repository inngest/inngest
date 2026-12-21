package queuev2

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/partition"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue/coldstore"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestColdConfirmAckAndVolatileClaimNoDoubleLeaseOrResurrection stresses
// concurrent volatile ClaimBatch alongside ConfirmLease, AckLease, CommitLease,
// and coldstore MaintenanceGC to verify:
//   - Zero double-leases during the prov -> inProg transition (applyClaimLocked).
//   - Zero ack-resurrections during the inProg removal -> cold delete transition
//     (applyAckLeaseLocked / applyCommitLeaseLocked).
//   - Zero transient ErrSegmentNotFound errors on ClaimBatch / GetItem / PeekPointer
//     when GC recycles zero-live sealed segments concurrently.
func TestColdConfirmAckAndVolatileClaimNoDoubleLeaseOrResurrection(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9101, clk, 1, 1, RolePrimary, nil)
	defer r.close()

	ptr := makePtr(1, 1, 1)
	nowMS := clk.NowMS()
	const nItems = 120

	enqReqs := make([]queue.EnqueueReq, nItems)
	for i := range nItems {
		enqReqs[i] = queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "cold-race-%03d", i),
			GroupID: makeGroupID(nowMS, uint64(i+1)),
			AtMS:    nowMS + DefaultDirectColdLeadMS + 5_000 + int64(i),
			Payload: bytes.Repeat([]byte{byte('a' + (i % 26))}, 2048),
		}
	}
	resps, err := r.part.EnqueueBatch(ctx, enqReqs)
	if err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}
	if len(resps) != nItems {
		t.Fatalf("len(resps)=%d want %d", len(resps), nItems)
	}
	if err := r.cstore.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}
	if _, err := r.clog.SealIdleOlderThan(0); err != nil {
		t.Fatalf("SealIdleOlderThan: %v", err)
	}

	// Advance clock so all cold items become due.
	clk.Advance(time.Duration(DefaultDirectColdLeadMS+20_000) * time.Millisecond)

	var (
		mu             sync.Mutex
		confirmedCount = make(map[queue.ItemKey]int, nItems)
		ackedCount     = make(map[queue.ItemKey]int, nItems)
		doubleLease    atomic.Int64
		resurrection   atomic.Int64
		readErrs       atomic.Int64
		stopGC         atomic.Bool
	)

	// Background GC & read hammer (GetItem + PeekPointer + RunMaintenanceGC).
	var auxWG sync.WaitGroup
	auxWG.Add(2)
	go func() {
		defer auxWG.Done()
		for !stopGC.Load() {
			_, _ = r.cstore.RunMaintenanceGC(ctx, coldstore.MaintenanceGCConfig{})
			time.Sleep(time.Millisecond)
		}
	}()
	go func() {
		defer auxWG.Done()
		for i := 0; !stopGC.Load(); i++ {
			if _, perr := r.part.PeekPointer(ctx, queue.PeekPointerReq{Pointer: ptr, MaxItems: 16}); perr != nil {
				readErrs.Add(1)
			}
			key := resps[i%len(resps)].ItemKey
			if _, gerr := r.part.GetItem(ctx, key); gerr != nil && gerr != queue.ErrNotFound {
				readErrs.Add(1)
			}
		}
	}()

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(workerID int) {
			defer wg.Done()
			cid := fmt.Sprintf("w-%d", workerID)
			for {
				mu.Lock()
				done := len(ackedCount) >= nItems
				mu.Unlock()
				if done {
					return
				}
				cb, cerr := r.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    4,
					LeaseTTLMS:  30_000,
					Provisional: true,
					ClientID:    cid,
				})
				if cerr != nil {
					readErrs.Add(1)
					return
				}
				if len(cb.Items) == 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				for _, it := range cb.Items {
					mu.Lock()
					if ackedCount[it.ItemKey] > 0 {
						resurrection.Add(1)
					}
					mu.Unlock()

					cResp, err := r.part.ConfirmLease(ctx, ConfirmLeaseReq{
						ItemKey:    it.ItemKey,
						Token:      it.Token,
						LeaseTTLMS: 30_000,
						ClientID:   cid,
					})
					if err != nil {
						t.Errorf("ConfirmLease(%x): %v", it.ItemKey[:4], err)
						return
					}

					mu.Lock()
					confirmedCount[it.ItemKey]++
					if confirmedCount[it.ItemKey] > 1 {
						doubleLease.Add(1)
					}
					mu.Unlock()

					// Alternate AckLease and CommitLease (with 0 successors) to exercise both paths.
					if int(it.ItemKey[0])%2 == 0 {
						if err := r.part.AckLease(ctx, AckLeaseReq{
							ItemKey:  it.ItemKey,
							Token:    cResp.Token,
							ClientID: cid,
						}); err != nil {
							t.Errorf("AckLease(%x): %v", it.ItemKey[:4], err)
							return
						}
					} else {
						if _, err := r.part.CommitLease(ctx, CommitLeaseReq{
							Ack: AckLeaseReq{
								ItemKey:  it.ItemKey,
								Token:    cResp.Token,
								ClientID: cid,
							},
						}); err != nil {
							t.Errorf("CommitLease(%x): %v", it.ItemKey[:4], err)
							return
						}
					}

					mu.Lock()
					ackedCount[it.ItemKey]++
					mu.Unlock()
				}
			}
		}(w)
	}
	wg.Wait()
	stopGC.Store(true)
	auxWG.Wait()

	if doubleLease.Load() != 0 {
		t.Fatalf("detected %d cold double-leases", doubleLease.Load())
	}
	if resurrection.Load() != 0 {
		t.Fatalf("detected %d cold ack resurrections", resurrection.Load())
	}
	if readErrs.Load() != 0 {
		t.Fatalf("detected %d unexpected read/claim errors under concurrent GC", readErrs.Load())
	}
	if len(ackedCount) != nItems {
		t.Fatalf("acked=%d want %d", len(ackedCount), nItems)
	}
}

// TestSeenRingCheckpointDeterminismOffCommitMu verifies that moving
// seenRing.Snapshot sorting into encodeCheckpointSnapshot produces identical,
// deterministic checkpoint bytes and restores exact idempotency entries.
func TestSeenRingCheckpointDeterminismOffCommitMu(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	r1 := newTestReplica(t, 9201, clk, 1, 1, RolePrimary, nil)
	defer r1.close()
	r2 := newTestReplica(t, 9202, clk, 1, 1, RolePrimary, nil)
	defer r2.close()

	ptr := makePtr(7, 7, 1)
	nowMS := clk.NowMS()
	for i := range 32 {
		itemID := fmt.Appendf(nil, "seen-det-%02d", i)
		for _, rep := range []*testReplica{r1, r2} {
			if _, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  itemID,
				AtMS:    nowMS,
				Payload: []byte("p"),
			}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			cb, err := rep.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    ptr,
				MaxItems:   1,
				LeaseTTLMS: 10_000,
			})
			if err != nil || len(cb.Items) != 1 {
				t.Fatalf("ClaimBatch: len=%d err=%v", len(cb.Items), err)
			}
			if err := rep.part.AckLease(ctx, AckLeaseReq{
				ItemKey:          cb.Items[0].ItemKey,
				Token:            cb.Items[0].Token,
				IdempotencyTTLMS: 60_000,
			}); err != nil {
				t.Fatalf("AckLease: %v", err)
			}
		}
	}

	c1, err := r1.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("r1 Checkpoint: %v", err)
	}
	c2, err := r2.part.Checkpoint(ctx)
	if err != nil {
		t.Fatalf("r2 Checkpoint: %v", err)
	}
	if !bytes.Equal(c1.Data, c2.Data) {
		t.Fatalf("checkpoint bytes diverged between identical replicas (len1=%d len2=%d)", len(c1.Data), len(c2.Data))
	}

	// Restore into a fresh replica and verify every seen entry rejects duplicates.
	r3 := newTestReplica(t, 9203, clk, 1, 1, RolePrimary, nil)
	defer r3.close()
	if err := r3.part.RestoreFromCheckpoint(ctx, c1.Data); err != nil {
		t.Fatalf("RestoreFromCheckpoint: %v", err)
	}
	for i := range 32 {
		_, err := r3.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "seen-det-%02d", i),
			AtMS:    nowMS,
			Payload: []byte("p"),
		})
		if err != queue.ErrIdempotentDuplicate {
			t.Fatalf("item %d after restore: err=%v want ErrIdempotentDuplicate", i, err)
		}
	}
}

// TestSubmitPrimaryOpsTwoPhasePipelining verifies that Config.OnStageEnvelope
// releases StageLocker before running Phase 2 finish(ctx) so concurrent writes
// overlap Phase 2 replication waits while preserving strict FirstSeq ordering.
func TestSubmitPrimaryOpsTwoPhasePipelining(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	var (
		stageMu      sync.Mutex
		inPhase2     atomic.Int32
		maxInPhase2  atomic.Int32
		stagedFirsts []partition.PartitionSeq
		orderMu      sync.Mutex
	)

	r := newTestReplica(t, 9301, clk, 1, 1, RolePrimary, func(cfg *Config) {
		cfg.StageLocker = &stageMu
		cfg.OnStageEnvelope = func(_ context.Context, env partition.MutationEnvelope) (func(context.Context) error, bool, error) {
			orderMu.Lock()
			stagedFirsts = append(stagedFirsts, env.FirstSeq)
			orderMu.Unlock()

			finish := func(fctx context.Context) error {
				cur := inPhase2.Add(1)
				for {
					prev := maxInPhase2.Load()
					if cur <= prev || maxInPhase2.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inPhase2.Add(-1)
				select {
				case <-time.After(15 * time.Millisecond):
					return nil
				case <-fctx.Done():
					return fctx.Err()
				}
			}
			return finish, false, nil
		}
	})
	defer r.close()

	ptr := makePtr(9, 9, 1)
	nowMS := clk.NowMS()
	const conc = 16
	var wg sync.WaitGroup
	errs := make([]error, conc)
	start := time.Now()
	wg.Add(conc)
	for i := range conc {
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = r.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "pipe-%02d", idx),
				AtMS:    nowMS + int64(idx),
				Payload: []byte("hello"),
			})
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)

	for i, err := range errs {
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	if maxInPhase2.Load() < 4 {
		t.Fatalf("expected pipelined Phase 2 overlap >= 4, got %d (elapsed=%v)", maxInPhase2.Load(), elapsed)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("pipelined 16x15ms writes took %v, expected << 240ms", elapsed)
	}
	if len(stagedFirsts) != conc {
		t.Fatalf("staged count=%d want %d", len(stagedFirsts), conc)
	}
	for i := 1; i < len(stagedFirsts); i++ {
		if stagedFirsts[i] != stagedFirsts[i-1]+1 {
			t.Fatalf("non-contiguous FirstSeq at %d: %v", i, stagedFirsts)
		}
	}
}

// TestMutateItemByIDNonPipelinedBarrierColdIntegrity verifies that
// OpMutateItemByID acts as a non-pipelined barrier when racing concurrent
// MutateItemByID, ConfirmLease, Requeue, and volatile ClaimBatch on cold items
// sharing a pointer with untouched siblings, preserving exact ColdCount with
// zero duplicate or orphaned cold entries.
func TestMutateItemByIDNonPipelinedBarrierColdIntegrity(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))

	var stageMu sync.Mutex
	r := newTestReplica(t, 9401, clk, 1, 1, RolePrimary, func(cfg *Config) {
		cfg.StageLocker = &stageMu
		cfg.OnStageEnvelope = func(_ context.Context, _ partition.MutationEnvelope) (func(context.Context) error, bool, error) {
			finish := func(fctx context.Context) error {
				select {
				case <-time.After(3 * time.Millisecond):
					return nil
				case <-fctx.Done():
					return fctx.Err()
				}
			}
			return finish, false, nil
		}
	})
	defer r.close()

	ptr := makePtr(11, 11, 1)
	nowMS := clk.NowMS()
	const numTargets = 8
	const numSiblings = 8
	total := numTargets + numSiblings

	reqs := make([]queue.EnqueueReq, total)
	for i := range total {
		reqs[i] = queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  fmt.Appendf(nil, "mut-cold-%02d", i),
			GroupID: makeGroupID(nowMS, uint64(i+1)),
			AtMS:    nowMS + DefaultDirectColdLeadMS + 10_000 + int64(i*100),
			Payload: bytes.Repeat([]byte{byte('m' + (i % 10))}, 1536),
		}
	}
	resps, err := r.part.EnqueueBatch(ctx, reqs)
	if err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}
	if err := r.cstore.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	// Race concurrent MutateItemByID reschedules (keeping items cold),
	// MutateItemByID deletes on half the targets, plus ClaimBatch/ConfirmLease/Requeue
	// on due items.
	clk.Advance(time.Duration(DefaultDirectColdLeadMS+15_000) * time.Millisecond)
	curMS := clk.NowMS()

	var wg sync.WaitGroup
	// 1. Concurrent MutateItemByID reschedules on targets 0..3.
	for i := range 4 {
		key := resps[i].ItemKey
		for step := range 3 {
			wg.Add(1)
			go func(k queue.ItemKey, s int) {
				defer wg.Done()
				newAt := curMS + DefaultDirectColdLeadMS + 30_000 + int64(s*5_000)
				if merr := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: k,
					Pointer:    &ptr,
					HasAtMS:    true,
					NewAtMS:    newAt,
				}); merr != nil && !errors.Is(merr, queue.ErrNotFound) {
					t.Errorf("MutateItemByID reschedule: %v", merr)
				}
			}(key, step)
		}
	}
	// 2. Concurrent MutateItemByID reschedule + delete on targets 4..7.
	deletedKeys := make(map[queue.ItemKey]bool, 4)
	for i := 4; i < numTargets; i++ {
		key := resps[i].ItemKey
		deletedKeys[key] = true
		wg.Add(2)
		go func(k queue.ItemKey) {
			defer wg.Done()
			newAt := curMS + DefaultDirectColdLeadMS + 40_000
			if merr := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: k,
				Pointer:    &ptr,
				HasAtMS:    true,
				NewAtMS:    newAt,
			}); merr != nil && !errors.Is(merr, queue.ErrNotFound) {
				t.Errorf("MutateItemByID reschedule before delete: %v", merr)
			}
		}(key)
		go func(k queue.ItemKey) {
			defer wg.Done()
			if merr := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: k,
				Pointer:    &ptr,
				Delete:     true,
			}); merr != nil && !errors.Is(merr, queue.ErrNotFound) {
				t.Errorf("MutateItemByID delete: %v", merr)
			}
		}(key)
	}
	// 3. Concurrent volatile ClaimBatch + ConfirmLease + Requeue on the same pointer.
	wg.Add(2)
	for w := range 2 {
		go func(wid int) {
			defer wg.Done()
			cid := fmt.Sprintf("mut-w-%d", wid)
			for range 6 {
				cb, cerr := r.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    2,
					LeaseTTLMS:  30_000,
					Provisional: true,
					ClientID:    cid,
				})
				if cerr != nil {
					t.Errorf("ClaimBatch: %v", cerr)
					return
				}
				for _, it := range cb.Items {
					cr, ferr := r.part.ConfirmLease(ctx, ConfirmLeaseReq{
						ItemKey:    it.ItemKey,
						Token:      it.Token,
						LeaseTTLMS: 30_000,
						ClientID:   cid,
					})
					if ferr != nil {
						if errors.Is(ferr, queue.ErrInvalidLease) {
							continue
						}
						t.Errorf("ConfirmLease: %v", ferr)
						return
					}
					rerr := r.part.Requeue(ctx, RequeueReq{
						ItemKey:  it.ItemKey,
						Token:    cr.Token,
						NewAtMS:  curMS + DefaultDirectColdLeadMS + 25_000,
						ClientID: cid,
					})
					if rerr != nil && !errors.Is(rerr, queue.ErrInvalidLease) {
						t.Errorf("Requeue: %v", rerr)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()

	// Ensure targets 4..7 are deleted (in case a reschedule ran while delete raced).
	for k := range deletedKeys {
		if merr := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
			ItemIDHash: k,
			Pointer:    &ptr,
			Delete:     true,
		}); merr != nil && !errors.Is(merr, queue.ErrNotFound) {
			t.Fatalf("final MutateItemByID delete: %v", merr)
		}
	}

	// Verify ColdCount matches live coldstore scan count (zero duplicates or orphans).
	st := &r.part.stripes[ptr.StripeIndex()]
	st.mu.Lock()
	_, d, found := st.store.LookupByPointer(ptr)
	var qid uint64
	var coldCnt uint32
	if found {
		qid = d.QueueID()
		coldCnt = d.ColdCount()
	}
	st.mu.Unlock()
	if !found {
		t.Fatalf("expected pointer with surviving siblings to exist")
	}

	rawCold, err := r.cstore.ScanDueOrder(ctx, qid, math.MaxInt64, 100)
	if err != nil {
		t.Fatalf("ScanDueOrder: %v", err)
	}
	seenCold := make(map[queue.ItemKey]int, len(rawCold))
	for _, ci := range rawCold {
		seenCold[ci.ItemKey]++
		if seenCold[ci.ItemKey] > 1 {
			t.Fatalf("duplicate coldstore entry detected for item %x", ci.ItemKey[:4])
		}
		if deletedKeys[ci.ItemKey] {
			t.Fatalf("deleted item %x still present in coldstore", ci.ItemKey[:4])
		}
	}
	if int(coldCnt) != len(rawCold) {
		t.Fatalf("ColdCount drift: descriptor ColdCount=%d vs coldstore live=%d", coldCnt, len(rawCold))
	}

	// Advance clock far into the future and drain every remaining item exactly once.
	clk.Advance(time.Duration(DefaultDirectColdLeadMS+100_000) * time.Millisecond)
	drained := make(map[queue.ItemKey]int)
	for {
		cb, err := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    ptr,
			MaxItems:   16,
			LeaseTTLMS: 30_000,
			ClientID:   "drainer",
		})
		if err != nil {
			t.Fatalf("drain ClaimBatch: %v", err)
		}
		if len(cb.Items) == 0 {
			break
		}
		for _, it := range cb.Items {
			drained[it.ItemKey]++
			if drained[it.ItemKey] > 1 {
				t.Fatalf("item %x drained twice", it.ItemKey[:4])
			}
			if deletedKeys[it.ItemKey] {
				t.Fatalf("deleted item %x resurfaced during drain", it.ItemKey[:4])
			}
			if err := r.part.AckLease(ctx, AckLeaseReq{
				ItemKey:  it.ItemKey,
				Token:    it.Token,
				ClientID: "drainer",
			}); err != nil {
				t.Fatalf("drain AckLease: %v", err)
			}
		}
	}
	wantSurvivors := total - len(deletedKeys)
	if len(drained) != wantSurvivors {
		t.Fatalf("drained=%d want %d", len(drained), wantSurvivors)
	}
	stats := r.part.Stats()
	if stats.ColdItems != 0 || stats.HotItems != 0 || stats.InProgItems != 0 {
		t.Fatalf("non-zero post-drain stats: %+v", stats)
	}
}

// TestVolatileClaimVsColdRequeueUnclaimAndMutateNoStaleCopyOrResurrection races
// continuous volatile ClaimBatch against cold Requeue(NewPointer), canceled
// cross-scope Requeue, UnclaimAndPark(RequeueAtMS), MutateItemByID(Delete=true),
// and MutateItemByID(NewAtMS=farFuture) with sibling cold items keeping
// ColdCount > 0 on the source pointer.
func TestVolatileClaimVsColdRequeueUnclaimAndMutateNoStaleCopyOrResurrection(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	r := newTestReplica(t, 9501, clk, 1, 1, RolePrimary, nil)
	defer r.close()

	srcPtr := makePtr(21, 21, 1)
	dstPtr := makePtr(21, 21, 2)
	canceledPtr := makePtr(21, 99, 3)
	nowMS := clk.NowMS()

	const nItems = 50 // 10 move, 10 unclaim-rewrite, 10 delete-leased, 10 delete-queued, 10 reschedule-far-future
	const nSiblings = 10
	total := nItems + nSiblings
	reqs := make([]queue.EnqueueReq, total)
	for i := range total {
		reqs[i] = queue.EnqueueReq{
			Pointer: srcPtr,
			ItemID:  fmt.Appendf(nil, "p1-cold-%03d", i),
			GroupID: makeGroupID(nowMS, uint64(i+1)),
			AtMS:    nowMS + DefaultDirectColdLeadMS + 5_000 + int64(i),
			Payload: bytes.Repeat([]byte{byte('A' + (i % 26))}, 1536),
		}
	}
	resps, err := r.part.EnqueueBatch(ctx, reqs)
	if err != nil {
		t.Fatalf("EnqueueBatch: %v", err)
	}
	// Bulk-cancel canceledPtr's L4 scope AFTER EnqueueBatch (so CancelSeq >
	// item.EnqueueSeq) so cross-scope Requeue into canceledPtr triggers the
	// cancel-drop path.
	if err := r.part.BulkCancel(ctx, queue.BulkCancelReq{
		GroupScope: canceledPtr.Scope.L4,
		StartMS:    0,
		EndMS:      nowMS + DefaultDirectColdLeadMS + 1_000_000,
	}); err != nil {
		t.Fatalf("BulkCancel: %v", err)
	}
	if err := r.cstore.FlushSpillBuffers(ctx); err != nil {
		t.Fatalf("FlushSpillBuffers: %v", err)
	}
	if _, err := r.cstore.FlushPendingSST(ctx); err != nil {
		t.Fatalf("FlushPendingSST: %v", err)
	}

	clk.Advance(time.Duration(DefaultDirectColdLeadMS+20_000) * time.Millisecond)
	curMS := clk.NowMS()
	farFutureMS := curMS + DefaultDirectColdLeadMS + 600_000

	// Classify targets:
	//   [0..9]:   confirmed -> Requeue(NewPointer: dstPtr, farFutureMS)
	//   [10..19]: confirmed -> UnclaimAndPark(RequeueAtMS: farFutureMS)
	//   [20..24]: confirmed -> Requeue(NewPointer: canceledPtr) [cancel-dropped]
	//   [25..29]: confirmed -> MutateItemByID(Delete=true) [leased delete]
	//   [30..39]: queued    -> MutateItemByID(Delete=true)
	//   [40..49]: queued    -> MutateItemByID(NewAtMS: farFutureMS)
	//   [50..59]: untouched siblings keeping ColdCount > 0 on srcPtr
	//
	// Track exact happens-before ordering via a monotonic step clock:
	//   - [0..29] are already leased before the hammer starts, so they have
	//     forbiddenSince = 1 (never legally claimable on srcPtr at any time).
	//   - [30..49] start queued and become forbidden at the step after their
	//     MutateItemByID completes: any ClaimBatch or ConfirmLease that STARTS
	//     at or after forbiddenSince must never claim or confirm them.
	var stepClock atomic.Int64
	stepClock.Store(1)
	forbiddenSince := make(map[queue.ItemKey]int64, 50)
	var forbiddenMu sync.Mutex
	markForbidden := func(k queue.ItemKey, step int64) {
		forbiddenMu.Lock()
		forbiddenSince[k] = step
		forbiddenMu.Unlock()
	}
	for i := 0; i < 30; i++ {
		forbiddenSince[resps[i].ItemKey] = 1
	}

	// Claim & confirm [0..29] deterministically first so they are active leases.
	confirmedTokens := make(map[queue.ItemKey]queue.LogicalLeaseToken)
	for len(confirmedTokens) < 30 {
		cb, cerr := r.part.ClaimBatch(ctx, ClaimBatchReq{
			Pointer:    srcPtr,
			MaxItems:   30 - len(confirmedTokens),
			LeaseTTLMS: 60_000,
			ClientID:   "setup-claimer",
		})
		if cerr != nil {
			t.Fatalf("setup ClaimBatch: %v", cerr)
		}
		if len(cb.Items) == 0 {
			break
		}
		for _, it := range cb.Items {
			confirmedTokens[it.ItemKey] = it.Token
		}
	}
	if len(confirmedTokens) != 30 {
		t.Fatalf("setup claimed %d want 30", len(confirmedTokens))
	}

	// Start 4 concurrent volatile ClaimBatch workers hammering srcPtr and trying
	// to ConfirmLease anything they reserve. Any claim or confirm starting after
	// an item was deleted, moved, or rescheduled to far future is a bug.
	var (
		stopHammer   atomic.Bool
		staleOrResur atomic.Int64
		hammerWG     sync.WaitGroup
	)
	hammerWG.Add(4)
	for w := range 4 {
		go func(wid int) {
			defer hammerWG.Done()
			cid := fmt.Sprintf("hammer-%d", wid)
			for !stopHammer.Load() {
				claimStartStep := stepClock.Load()
				cb, cerr := r.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     srcPtr,
					MaxItems:    4,
					LeaseTTLMS:  30_000,
					Provisional: true,
					ClientID:    cid,
				})
				if cerr != nil {
					t.Errorf("hammer ClaimBatch: %v", cerr)
					return
				}
				for _, it := range cb.Items {
					forbiddenMu.Lock()
					fStep := forbiddenSince[it.ItemKey]
					forbiddenMu.Unlock()
					if fStep > 0 && claimStartStep >= fStep {
						t.Errorf("stale/resurrected volatile ClaimBatch of %x (claimStart=%d >= forbiddenSince=%d)", it.ItemKey[:4], claimStartStep, fStep)
						staleOrResur.Add(1)
					}
					confirmStartStep := stepClock.Load()
					cr, cerr := r.part.ConfirmLease(ctx, ConfirmLeaseReq{
						ItemKey:    it.ItemKey,
						Token:      it.Token,
						LeaseTTLMS: 30_000,
						ClientID:   cid,
					})
					if cerr != nil {
						continue
					}
					forbiddenMu.Lock()
					fStepAfter := forbiddenSince[it.ItemKey]
					forbiddenMu.Unlock()
					if fStepAfter > 0 && confirmStartStep >= fStepAfter {
						t.Errorf("stale/resurrected ConfirmLease of %x (confirmStart=%d >= forbiddenSince=%d)", it.ItemKey[:4], confirmStartStep, fStepAfter)
						staleOrResur.Add(1)
					}
					// Return sibling back to srcPtr in-place so srcPtr stays non-empty.
					_ = r.part.Requeue(ctx, RequeueReq{
						ItemKey:  it.ItemKey,
						Token:    cr.Token,
						NewAtMS:  it.AtMS,
						ClientID: cid,
					})
				}
			}
		}(w)
	}

	// Execute all cold delete / rewrite / move / reschedule operations concurrently
	// with the volatile ClaimBatch hammer.
	var opWG sync.WaitGroup
	// [0..9]: Requeue to dstPtr at farFutureMS
	for i := 0; i < 10; i++ {
		key := resps[i].ItemKey
		tok := confirmedTokens[key]
		opWG.Add(1)
		go func(k queue.ItemKey, tkn queue.LogicalLeaseToken) {
			defer opWG.Done()
			if err := r.part.Requeue(ctx, RequeueReq{
				ItemKey:    k,
				Token:      tkn,
				NewAtMS:    farFutureMS,
				NewPointer: &dstPtr,
				ClientID:   "setup-claimer",
			}); err != nil {
				t.Errorf("Requeue(dstPtr): %v", err)
			}
		}(key, tok)
	}
	// [10..19]: UnclaimAndPark with RequeueAtMS = farFutureMS
	for i := 10; i < 20; i++ {
		key := resps[i].ItemKey
		tok := confirmedTokens[key]
		opWG.Add(1)
		go func(k queue.ItemKey, tkn queue.LogicalLeaseToken) {
			defer opWG.Done()
			if err := r.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
				Pointer: srcPtr,
				Items: []queue.AckLeaseReq{{
					ItemIDHash: k,
					LeaseToken: tkn.Token,
					ClientID:   "setup-claimer",
				}},
				RequeueAtMS: farFutureMS,
				ClientID:    "setup-claimer",
			}); err != nil {
				t.Errorf("UnclaimAndPark(RequeueAtMS): %v", err)
			}
		}(key, tok)
	}
	// [20..24]: Cross-scope Requeue into canceledPtr (dropped)
	for i := 20; i < 25; i++ {
		key := resps[i].ItemKey
		tok := confirmedTokens[key]
		opWG.Add(1)
		go func(k queue.ItemKey, tkn queue.LogicalLeaseToken) {
			defer opWG.Done()
			if err := r.part.Requeue(ctx, RequeueReq{
				ItemKey:    k,
				Token:      tkn,
				NewAtMS:    curMS,
				NewPointer: &canceledPtr,
				ClientID:   "setup-claimer",
			}); err != nil {
				t.Errorf("Requeue(canceledPtr): %v", err)
			}
		}(key, tok)
	}
	// [25..29]: MutateItemByID(Delete=true) on active leased cold items
	for i := 25; i < 30; i++ {
		key := resps[i].ItemKey
		opWG.Add(1)
		go func(k queue.ItemKey) {
			defer opWG.Done()
			if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: k,
				Pointer:    &srcPtr,
				Delete:     true,
			}); err != nil {
				t.Errorf("MutateItemByID(Delete leased): %v", err)
			}
		}(key)
	}
	// [30..39]: MutateItemByID(Delete=true) on queued cold items
	for i := 30; i < 40; i++ {
		key := resps[i].ItemKey
		opWG.Add(1)
		go func(k queue.ItemKey) {
			defer opWG.Done()
			if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: k,
				Pointer:    &srcPtr,
				Delete:     true,
			}); err != nil {
				t.Errorf("MutateItemByID(Delete queued): %v", err)
				return
			}
			markForbidden(k, stepClock.Add(1))
		}(key)
	}
	// [40..49]: MutateItemByID(NewAtMS=farFutureMS) on queued cold items
	for i := 40; i < 50; i++ {
		key := resps[i].ItemKey
		opWG.Add(1)
		go func(k queue.ItemKey) {
			defer opWG.Done()
			if err := r.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: k,
				Pointer:    &srcPtr,
				HasAtMS:    true,
				NewAtMS:    farFutureMS,
			}); err != nil {
				t.Errorf("MutateItemByID(Reschedule queued): %v", err)
				return
			}
			markForbidden(k, stepClock.Add(1))
		}(key)
	}

	opWG.Wait()
	// Let volatile hammer run a bit longer after all mutations completed.
	time.Sleep(10 * time.Millisecond)
	stopHammer.Store(true)
	hammerWG.Wait()

	if staleOrResur.Load() != 0 {
		t.Fatalf("detected %d stale-copy claims or cold resurrections on srcPtr", staleOrResur.Load())
	}

	// Advance clock past farFutureMS and drain both srcPtr and dstPtr completely.
	// Expect 40 survivors: 10 moved (dstPtr) + 10 unclaimed + 10 rescheduled + 10 siblings (srcPtr).
	clk.Advance(time.Duration(DefaultDirectColdLeadMS+700_000) * time.Millisecond)
	drained := make(map[queue.ItemKey]int)
	for _, pKey := range []queue.PointerKey{srcPtr, dstPtr} {
		for {
			cb, cerr := r.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:    pKey,
				MaxItems:   32,
				LeaseTTLMS: 30_000,
				ClientID:   "final-drainer",
			})
			if cerr != nil {
				t.Fatalf("final drain ClaimBatch: %v", cerr)
			}
			if len(cb.Items) == 0 {
				break
			}
			for _, it := range cb.Items {
				drained[it.ItemKey]++
				if drained[it.ItemKey] > 1 {
					t.Fatalf("item %x drained twice", it.ItemKey[:4])
				}
				if err := r.part.AckLease(ctx, AckLeaseReq{
					ItemKey:  it.ItemKey,
					Token:    it.Token,
					ClientID: "final-drainer",
				}); err != nil {
					t.Fatalf("final drain AckLease: %v", err)
				}
			}
		}
	}
	if len(drained) != 40 {
		t.Fatalf("final drained=%d want 40", len(drained))
	}
	stats := r.part.Stats()
	if stats.ColdItems != 0 || stats.HotItems != 0 || stats.InProgItems != 0 {
		t.Fatalf("non-zero post-drain stats: %+v", stats)
	}
}

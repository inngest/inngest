package queuev2

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// TestColdClaimNotDiscardedBySameQueueAcks verifies that concurrent cold
// AckLease operations on the SAME queue do NOT discard unaffected live cold
// jobs during provisional ClaimBatch (neither via multi-chunk cursor restart
// nor via Step 3a provisional reservation verification), while still dropping
// any specific job that was itself acked mid-claim.
func TestColdClaimNotDiscardedBySameQueueAcks(t *testing.T) {
	t.Run("DeterministicSameQueueAckOfOtherJobKeepsBatch", func(t *testing.T) {
		ctx := context.Background()
		f := newStaleClaimFixture(t, 5, 0, false)

		// Lease job A (confirmed) so A is inProg while B, C, D, E remain queued in cold.
		jobA := f.claim(t, ctx, 1, false).Items[0]
		require.True(t, jobA.IsCold)

		mutBefore := f.rep.part.coldMutateGenFor(f.ptr)
		rewriteBefore := f.rep.part.coldRewriteGenFor(f.ptr)

		// Claim [B, C] provisionally; ack job A on the SAME queue mid-claim
		// (after cold scan, before Step 3a reservation).
		resp := f.interruptedClaim(t, 2, true, func() {
			f.ack(t, jobA)
		})

		require.Greater(t, f.rep.part.coldMutateGenFor(f.ptr), mutBefore, "AckLease must bump coldMutateGen")
		require.Equal(t, rewriteBefore, f.rep.part.coldRewriteGenFor(f.ptr), "AckLease must NOT bump coldRewriteGen")

		require.Len(t, resp.Items, 2, "same-queue AckLease of A must NOT discard unaffected live jobs [B, C]")
		require.False(t, resp.RetrySelection, "RetrySelection must be false when unaffected items succeed")
		for _, it := range resp.Items {
			require.True(t, it.IsCold)
			require.True(t, it.Provisional)
			require.NotEqual(t, jobA.ItemKey, it.ItemKey, "acked job A must never be returned")
		}

		// Drain remaining 4 items (resp.Items + D, E) and assert exact clean drain.
		done := f.drain(t, resp.Items)
		require.Len(t, done, 4)
		require.False(t, done[jobA.ItemKey])

		st := f.rep.part.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
	})

	t.Run("DeterministicSameQueueAckOfSelectedHeadDropsOnlyAckedJob", func(t *testing.T) {
		ctx := context.Background()
		// 4 cold + 1 hot disables parallelCold so a second worker can claim &
		// ack the first cold job B after the provisional claim scanned [B, C, D].
		f := newStaleClaimFixture(t, 4, 1, false)

		var ackedB queue.ItemKey
		resp := f.interruptedClaim(t, 3, true, func() {
			got := f.claim(t, ctx, 1, false)
			require.Len(t, got.Items, 1)
			require.True(t, got.Items[0].IsCold)
			ackedB = got.Items[0].ItemKey
			f.ack(t, got.Items[0])
		})

		require.NotEqual(t, queue.ItemKey{}, ackedB)
		// B must be dropped by per-item verification, while unaffected [C, D] survive!
		require.Len(t, resp.Items, 2, "only the acked job B must be dropped; unaffected [C, D] must be returned")
		require.False(t, resp.RetrySelection)
		for _, it := range resp.Items {
			require.NotEqual(t, ackedB, it.ItemKey, "acked job B must never be leased")
		}

		done := f.drain(t, resp.Items)
		require.Len(t, done, 4)
		require.False(t, done[ackedB])

		st := f.rep.part.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
	})

	t.Run("DeterministicMutateDeleteOfSelectedColdItemDropsOnlyDeletedJob", func(t *testing.T) {
		ctx := context.Background()
		f := newStaleClaimFixture(t, 4, 0, false)
		deletedKey := queue.HashItemID([]byte("stale-000"))

		mutBefore := f.rep.part.coldMutateGenFor(f.ptr)
		rewriteBefore := f.rep.part.coldRewriteGenFor(f.ptr)

		// Delete cold job stale-000 via MutateItemByID(Delete: true) after the
		// cold scan reads [stale-000, stale-001, stale-002] and before Step 3a
		// provisional reservation. Step 3a must drop stale-000 cleanly without
		// discarding [stale-001, stale-002] or leaking ProvisionalCount.
		resp := f.interruptedClaim(t, 3, true, func() {
			err := f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
				ItemIDHash: deletedKey,
				Pointer:    &f.ptr,
				Delete:     true,
			})
			require.NoError(t, err)
		})

		require.Greater(t, f.rep.part.coldMutateGenFor(f.ptr), mutBefore, "cold MutateItemByID(Delete) must bump coldMutateGen")
		require.Equal(t, rewriteBefore, f.rep.part.coldRewriteGenFor(f.ptr), "cold MutateItemByID(Delete) must NOT bump coldRewriteGen")
		require.Len(t, resp.Items, 2, "only the deleted cold item must be dropped; unaffected siblings must survive")
		require.False(t, resp.RetrySelection)
		for _, it := range resp.Items {
			require.NotEqual(t, deletedKey, it.ItemKey, "deleted cold job must never be leased")
		}

		done := f.drain(t, resp.Items)
		require.Len(t, done, 3)
		require.False(t, done[deletedKey])

		st := f.rep.part.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
	})

	t.Run("MultiChunkColdScanDoesNotRestartOnSameQueueAck", func(t *testing.T) {
		ctx := context.Background()
		// Enqueue 80 cold jobs and lease 70 of them so chunk 1 (scanLimit <= 64)
		// advances hasColdCursor=true into chunk 2.
		f := newStaleClaimFixture(t, 80, 0, false)
		leased := make([]ClaimedItem, 0, 70)
		for len(leased) < 70 {
			cb := f.claim(t, ctx, min(32, 70-len(leased)), false)
			require.NotEmpty(t, cb.Items)
			leased = append(leased, cb.Items...)
		}

		mutBefore := f.rep.part.coldMutateGenFor(f.ptr)
		rewriteBefore := f.rep.part.coldRewriteGenFor(f.ptr)

		// Intercept at loop top of chunk 2 (call 3: call 1=chunk1 top,
		// call 2=chunk1 ScanDueOrderAfterInto, call 3=chunk2 top) and ack
		// leased[0] on the SAME queue!
		var fired bool
		errCtx := &interruptNthErrCtx{
			Context: ctx,
			onErr: func(call int) {
				if call != 3 || fired {
					return
				}
				fired = true
				f.ack(t, leased[0])
			},
		}
		resp, err := f.rep.part.ClaimBatch(errCtx, ClaimBatchReq{
			Pointer:     f.ptr,
			MaxItems:    4,
			Provisional: true,
			ClientID:    "multi-chunk",
		})
		require.NoError(t, err)
		require.True(t, fired, "expected multi-chunk scan to enter chunk 2")
		require.Greater(t, f.rep.part.coldMutateGenFor(f.ptr), mutBefore)
		require.Equal(t, rewriteBefore, f.rep.part.coldRewriteGenFor(f.ptr))
		require.Len(t, resp.Items, 4)
		require.False(t, resp.RetrySelection)
		for _, it := range resp.Items {
			require.NotEqual(t, leased[0].ItemKey, it.ItemKey)
		}

		// Ack the remaining 69 leased jobs, then drain the rest.
		for _, it := range leased[1:] {
			f.ack(t, it)
		}
		done := f.drain(t, resp.Items)
		require.Len(t, done, 10)
		st := f.rep.part.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
	})

	t.Run("VerifyErrorReleasesTentativeProvisionalsCleanly", func(t *testing.T) {
		ctx := context.Background()
		f := newStaleClaimFixture(t, 4, 0, false)
		jobA := f.claim(t, ctx, 1, false).Items[0]

		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		// Interrupt during cold payload read: ack jobA (so needColdVerify=true)
		// and cancel cancelCtx so LookupExactItem fails during Step 3a verify.
		// All tentative provisional reservations must be released cleanly.
		claimCtx := &interruptReadCtx{
			Context: cancelCtx,
			before: func() {
				f.ack(t, jobA)
				cancel()
			},
		}
		_, err := f.rep.part.ClaimBatch(claimCtx, ClaimBatchReq{
			Pointer:     f.ptr,
			MaxItems:    3,
			Provisional: true,
			ClientID:    "err-release",
		})
		require.ErrorIs(t, err, context.Canceled)

		// Zero leaked provisional reservations!
		st := f.rep.part.Stats()
		require.Zero(t, st.ProvisionalItems, "failed verification must release all tentative provisional reservations")
		_, _, _, pv, _, ok := f.rep.part.PointerCounts(f.ptr)
		require.True(t, ok)
		require.Zero(t, pv, "descriptor ProvisionalCount must return to 0 after verify error")

		// Remaining 3 jobs must still be claimable and drainable cleanly.
		done := f.drain(t, nil)
		require.Len(t, done, 3)
		st = f.rep.part.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
	})

	t.Run("ConcurrentSingleQueueColdClaimAndAckStress", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
		rep := newTestReplica(t, 92, clk, 1, 1, RolePrimary, func(cfg *Config) {
			cfg.DirectColdLeadMS = 10_000
			cfg.DefaultLeaseTTLMS = 600_000
			cfg.DefaultProvisionalTTLMS = 600_000
		})

		ptr := makePtr(92, 92, 1)
		const totalJobs = 240
		allKeys := make(map[queue.ItemKey]struct{}, totalJobs)
		for i := range totalJobs {
			resp, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  fmt.Appendf(nil, "single-q-cold-%04d", i),
				GroupID: makeGroupID(clk.NowMS(), uint64(i+1)),
				AtMS:    clk.NowMS() + 20_000 + int64(i),
				Payload: fmt.Appendf(nil, "payload-single-q-%04d", i),
			})
			require.NoError(t, err)
			require.True(t, resp.DirectCold)
			allKeys[resp.ItemKey] = struct{}{}
		}
		require.NoError(t, rep.cstore.FlushSpillBuffers(ctx))
		_, err := rep.cstore.FlushPendingSST(ctx)
		require.NoError(t, err)
		clk.Advance(60 * time.Second)

		var (
			mu            sync.Mutex
			active        = make(map[queue.ItemKey]struct{})
			finished      = make(map[queue.ItemKey]struct{}, totalJobs)
			dupCount      atomic.Int64
			totalClaims   atomic.Int64
			retryEmpty    atomic.Int64
			nonEmptyClaim atomic.Int64
		)

		const workers = 6
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func(wid int) {
				defer wg.Done()
				clientID := fmt.Sprintf("w-%d", wid)
				for {
					totalClaims.Add(1)
					resp, cerr := rep.part.ClaimBatch(ctx, ClaimBatchReq{
						Pointer:     ptr,
						MaxItems:    4,
						Provisional: true,
						ClientID:    clientID,
					})
					if cerr != nil {
						t.Errorf("worker %d ClaimBatch: %v", wid, cerr)
						return
					}
					if len(resp.Items) == 0 {
						if resp.RetrySelection {
							retryEmpty.Add(1)
							continue
						}
						hl, cl, ip, pv, _, ok := rep.part.PointerCounts(ptr)
						if !ok || (hl == 0 && cl == 0 && ip == 0 && pv == 0) {
							return
						}
						time.Sleep(time.Millisecond)
						continue
					}
					nonEmptyClaim.Add(1)
					var ackBatch []queue.AckLeaseReq
					for _, it := range resp.Items {
						cresp, cErr := rep.part.ConfirmLease(ctx, ConfirmLeaseReq{
							ItemKey:    it.ItemKey,
							Token:      it.Token,
							LeaseTTLMS: 600_000,
							ClientID:   clientID,
						})
						if cErr != nil {
							t.Errorf("worker %d ConfirmLease: %v", wid, cErr)
							return
						}
						mu.Lock()
						if _, dup := active[it.ItemKey]; dup {
							dupCount.Add(1)
						}
						if _, done := finished[it.ItemKey]; done {
							dupCount.Add(1)
						}
						active[it.ItemKey] = struct{}{}
						mu.Unlock()

						if wid%2 == 0 {
							ackBatch = append(ackBatch, queue.AckLeaseReq{
								ItemIDHash: it.ItemKey,
								LeaseToken: cresp.Token.Token,
							})
						} else {
							if aerr := rep.part.AckLease(ctx, AckLeaseReq{
								ItemKey: it.ItemKey,
								Token:   cresp.Token,
							}); aerr != nil {
								t.Errorf("worker %d AckLease: %v", wid, aerr)
								return
							}
							mu.Lock()
							delete(active, it.ItemKey)
							finished[it.ItemKey] = struct{}{}
							mu.Unlock()
						}
					}
					if len(ackBatch) > 0 {
						aresp, aerr := rep.part.AckLeaseBatch(ctx, queue.AckLeaseBatchReq{Items: ackBatch})
						if aerr != nil {
							t.Errorf("worker %d AckLeaseBatch: %v", wid, aerr)
							return
						}
						mu.Lock()
						for i, r := range aresp.Results {
							if r.Err != nil {
								t.Errorf("worker %d AckLeaseBatch[%d]: %v", wid, i, r.Err)
							}
							delete(active, ackBatch[i].ItemIDHash)
							finished[ackBatch[i].ItemIDHash] = struct{}{}
						}
						mu.Unlock()
					}
				}
			}(w)
		}
		wg.Wait()

		require.Zero(t, dupCount.Load(), "must never observe duplicate active lease or redelivery")
		require.Len(t, finished, totalJobs, "every single cold job must be processed exactly once")
		require.Empty(t, active)

		// Under concurrent single-queue acks, empty RetrySelection discards from
		// Step 3a coldMutateGen mismatches should be near-zero (only genuine
		// parallel reading contention at the very tail of the queue).
		t.Logf("single-queue concurrent cold stress: totalClaims=%d nonEmpty=%d retryEmpty=%d",
			totalClaims.Load(), nonEmptyClaim.Load(), retryEmpty.Load())
		require.LessOrEqual(t, retryEmpty.Load(), nonEmptyClaim.Load()/2+workers,
			"concurrent same-queue acks must not trigger excessive RetrySelection discards")

		st := rep.part.Stats()
		require.Zero(t, st.HotItems)
		require.Zero(t, st.ColdItems)
		require.Zero(t, st.InProgItems)
		require.Zero(t, st.ProvisionalItems)
		require.Zero(t, st.LivePointers)
	})
}

package queuev2

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
)

// pointerInStripe returns a distinct PointerKey either in the same stripe as
// ptr (same == true) or in a different stripe (same == false).
func pointerInStripe(ptr queue.PointerKey, same bool) queue.PointerKey {
	other := ptr
	for {
		other.KeyHash++
		if other != ptr && (other.StripeIndex() == ptr.StripeIndex()) == same {
			return other
		}
	}
}

// interruptedClaim runs change after a claim selects its cold jobs and before
// it leases (or reserves) them.
func (f *staleClaimFixture) interruptedClaim(t *testing.T, items int, provisional bool, change func()) ClaimBatchResp {
	t.Helper()
	if !provisional {
		f.lock.before = change
		resp := f.claim(t, context.Background(), items, false)
		require.Nil(t, f.lock.before)
		return resp
	}
	claimCtx := &interruptReadCtx{
		Context: context.Background(),
		before:  change,
	}
	resp := f.claim(t, claimCtx, items, true)
	require.Nil(t, claimCtx.before)
	return resp
}

// enqueueCold adds n due jobs to cold storage on f.ptr.
func (f *staleClaimFixture) enqueueCold(t *testing.T, prefix string, n int) {
	t.Helper()
	ctx := context.Background()
	for i := range n {
		_, err := f.rep.part.Enqueue(ctx, queue.EnqueueReq{
			Pointer: f.ptr,
			ItemID:  fmt.Appendf(nil, "%s-%03d", prefix, i),
			GroupID: makeGroupID(f.clk.NowMS(), uint64(1000+i)),
			AtMS:    f.clk.NowMS() + DefaultDirectColdLeadMS + 10_000 + int64(i),
			Payload: []byte("payload"),
		})
		require.NoError(t, err)
	}
	require.NoError(t, f.rep.cstore.FlushSpillBuffers(ctx))
	_, err := f.rep.cstore.FlushPendingSST(ctx)
	require.NoError(t, err)
	f.clk.Advance(time.Duration(DefaultDirectColdLeadMS+15_000) * time.Millisecond)
}

// TestColdRewriteInOtherQueueDuringClaim proves that cold requeues, acks, and
// deletes on another queue (whether on a different stripe OR sharing the same
// stripe) do NOT discard unaffected live cold jobs in a concurrent ClaimBatch
// (neither confirmed nor provisional).
func TestColdRewriteInOtherQueueDuringClaim(t *testing.T) {
	ctx := context.Background()

	ops := map[string]func(t *testing.T, f *staleClaimFixture, job ClaimedItem){
		"requeue": func(t *testing.T, f *staleClaimFixture, job ClaimedItem) {
			require.NoError(t, f.rep.part.Requeue(ctx, RequeueReq{
				ItemKey: job.ItemKey,
				Token:   job.Token,
				NewAtMS: f.clk.NowMS() + DefaultDirectColdLeadMS + 60_000,
			}))
		},
		"ack": func(t *testing.T, f *staleClaimFixture, job ClaimedItem) {
			require.NoError(t, f.rep.part.AckLease(ctx, AckLeaseReq{
				ItemKey: job.ItemKey,
				Token:   job.Token,
			}))
		},
		"delete": func(t *testing.T, f *staleClaimFixture, job ClaimedItem) {
			require.NoError(t, f.rep.part.CancelItem(ctx, queue.CancelItemReq{
				Pointer:    job.Pointer,
				ItemIDHash: job.ItemKey,
			}))
		},
	}

	for opName, mutateBusy := range ops {
		for _, same := range []bool{false, true} {
			for _, provisional := range []bool{false, true} {
				name := fmt.Sprintf("%s/sameStripe=%v/provisional=%v", opName, same, provisional)
				t.Run(name, func(t *testing.T) {
					f := newStaleClaimFixture(t, 3, 0, false)
					quiet, busy := f.ptr, pointerInStripe(f.ptr, same)
					require.NotEqual(t, quiet, busy)
					require.Equal(t, same, quiet.StripeIndex() == busy.StripeIndex())

					f.ptr = busy
					f.enqueueCold(t, "busy", 2)
					job := f.claim(t, ctx, 1, false).Items[0]
					require.True(t, job.IsCold)

					quietGenBefore := f.rep.part.coldMutateGenFor(quiet)
					busyGenBefore := f.rep.part.coldMutateGenFor(busy)
					busyRewriteBefore := f.rep.part.coldRewriteGenFor(busy)

					f.ptr = quiet
					resp := f.interruptedClaim(t, 2, provisional, func() {
						mutateBusy(t, f, job)
					})

					busyGenAfter := f.rep.part.coldMutateGenFor(busy)
					quietGenAfter := f.rep.part.coldMutateGenFor(quiet)
					busyRewriteAfter := f.rep.part.coldRewriteGenFor(busy)
					require.Greater(t, busyGenAfter, busyGenBefore, "busy stripe coldMutateGen must advance on %s", opName)
					if opName == "requeue" {
						require.Greater(t, busyRewriteAfter, busyRewriteBefore, "busy stripe coldRewriteGen must advance on requeue")
					} else {
						require.Equal(t, busyRewriteBefore, busyRewriteAfter, "pure delete %s must NOT advance coldRewriteGen", opName)
					}
					if same {
						require.Greater(t, quietGenAfter, quietGenBefore, "same stripe shares coldMutateGen")
					} else {
						require.Equal(t, quietGenBefore, quietGenAfter, "different stripe coldMutateGen must stay unchanged")
					}

					// Per-item cold verification keeps all unaffected live jobs on
					// quiet even when busy shares the same stripe.
					require.Len(t, resp.Items, 2, "unrelated cold mutation on busy must NOT discard quiet's live jobs")
					require.False(t, resp.RetrySelection)

					require.Len(t, f.drain(t, resp.Items), 3)
					f.ptr = busy
					wantBusy := 2
					if opName == "ack" || opName == "delete" {
						wantBusy = 1
					}
					require.Len(t, f.drain(t, nil), wantBusy)
				})
			}
		}
	}
}

// TestClaimDropsColdJobRewrittenDuringClaim verifies that when a cold job is
// rewritten/unclaimed/mutated/acked/canceled while a ClaimBatch on the same
// pointer is between cold scan and lease/reservation, the claim NEVER leases
// the job from its stale row.
func TestClaimDropsColdJobRewrittenDuringClaim(t *testing.T) {
	ctx := context.Background()
	rewrites := map[string]struct {
		fn        func(f *staleClaimFixture, it ClaimedItem, atMS int64) error
		expectJob bool
	}{
		"requeue": {
			fn: func(f *staleClaimFixture, it ClaimedItem, atMS int64) error {
				return f.rep.part.Requeue(ctx, RequeueReq{
					ItemKey: it.ItemKey,
					Token:   it.Token,
					NewAtMS: atMS,
				})
			},
			expectJob: true,
		},
		"unclaim": {
			fn: func(f *staleClaimFixture, it ClaimedItem, atMS int64) error {
				return f.rep.part.UnclaimAndPark(ctx, queue.UnclaimAndParkReq{
					Pointer: it.Pointer,
					Items: []queue.AckLeaseReq{{
						ItemIDHash: it.ItemKey,
						LeaseToken: it.Token.Token,
					}},
					RequeueAtMS: atMS,
				})
			},
			expectJob: true,
		},
		"mutate_leased": {
			fn: func(f *staleClaimFixture, it ClaimedItem, atMS int64) error {
				return f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: it.ItemKey,
					Pointer:    &it.Pointer,
					HasAtMS:    true,
					NewAtMS:    atMS,
				})
			},
			expectJob: true,
		},
		"mutate_queued": {
			fn: func(f *staleClaimFixture, it ClaimedItem, atMS int64) error {
				f.rep.part.ReleaseVolatileTokens([]queue.ClaimedItem{{
					ItemIDHash: it.ItemKey,
					LeaseToken: it.Token.Token,
				}})
				return f.rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
					ItemIDHash: it.ItemKey,
					Pointer:    &it.Pointer,
					HasAtMS:    true,
					NewAtMS:    atMS,
				})
			},
			expectJob: true,
		},
		"ack": {
			fn: func(f *staleClaimFixture, it ClaimedItem, _ int64) error {
				return f.rep.part.AckLease(ctx, AckLeaseReq{
					ItemKey: it.ItemKey,
					Token:   it.Token,
				})
			},
			expectJob: false,
		},
	}

	for name, tc := range rewrites {
		for _, provisional := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/provisional=%v", name, provisional), func(t *testing.T) {
				// 3 cold + 1 hot forces ClaimBatch into the non-parallel scan path so
				// both claims target the same first cold job.
				f := newStaleClaimFixture(t, 3, 1, false)
				var job ClaimedItem
				resp := f.interruptedClaim(t, 2, provisional, func() {
					got := f.claim(t, ctx, 1, name == "mutate_queued")
					require.Len(t, got.Items, 1)
					job = got.Items[0]
					require.True(t, job.IsCold)
					require.NoError(t, tc.fn(f, job, f.clk.NowMS()+DefaultDirectColdLeadMS+60_000))
				})
				for _, it := range resp.Items {
					require.NotEqual(t, job.ItemKey, it.ItemKey, "claim leased a job from its stale cold row")
				}
				done := f.drain(t, resp.Items)
				if tc.expectJob {
					require.Len(t, done, 4)
					require.True(t, done[job.ItemKey])
				} else {
					require.Len(t, done, 3)
					require.False(t, done[job.ItemKey])
				}
			})
		}
	}
}

// TestColdMutateGenStripeConcurrentStress hammers striped coldMutateGen across
// multiple distinct pointers (both stripe-colliding and stripe-disjoint) under
// -race with concurrent claims (provisional + confirmed), requeues, acks,
// cancels, mutates, and checkpoints, asserting zero duplicate deliveries, zero
// lost items, and full drain to zero.
func TestColdMutateGenStripeConcurrentStress(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC))
	rep := newTestReplica(t, 91, clk, 1, 1, RolePrimary, func(cfg *Config) {
		cfg.DirectColdLeadMS = 10_000
		cfg.DefaultLeaseTTLMS = 600_000
		cfg.DefaultProvisionalTTLMS = 600_000
	})

	// Build 8 strictly distinct pointers: 4 sharing stripe A and 4 on distinct stripes.
	basePtr := makePtr(91, 91, 1)
	ptrs := make([]queue.PointerKey, 0, 8)
	seenPtrs := make(map[queue.PointerKey]struct{}, 8)
	addUniquePtr := func(p queue.PointerKey) {
		require.NotContains(t, seenPtrs, p, "pointer must be strictly distinct")
		seenPtrs[p] = struct{}{}
		ptrs = append(ptrs, p)
	}
	addUniquePtr(basePtr)
	curSame := basePtr
	for range 3 {
		curSame = pointerInStripe(curSame, true)
		addUniquePtr(curSame)
	}
	usedStripes := map[uint8]struct{}{basePtr.StripeIndex(): {}}
	cand := basePtr
	for len(ptrs) < 8 {
		cand.KeyHash++
		if _, dup := usedStripes[cand.StripeIndex()]; dup {
			continue
		}
		usedStripes[cand.StripeIndex()] = struct{}{}
		addUniquePtr(cand)
	}
	require.Len(t, ptrs, 8)
	require.Len(t, seenPtrs, 8)

	// Enqueue 12 direct-cold items per pointer (96 total).
	const itemsPerPtr = 12
	allKeys := make(map[queue.ItemKey]queue.PointerKey, len(ptrs)*itemsPerPtr)
	for pi, ptr := range ptrs {
		for i := range itemsPerPtr {
			id := fmt.Appendf(nil, "stress-p%d-i%02d", pi, i)
			resp, err := rep.part.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  id,
				GroupID: makeGroupID(clk.NowMS(), uint64(pi*100+i+1)),
				AtMS:    clk.NowMS() + 20_000 + int64(i),
				Payload: fmt.Appendf(nil, "payload-%d-%d", pi, i),
			})
			require.NoError(t, err)
			require.True(t, resp.DirectCold)
			allKeys[resp.ItemKey] = ptr
		}
	}
	require.NoError(t, rep.cstore.FlushSpillBuffers(ctx))
	_, err := rep.cstore.FlushPendingSST(ctx)
	require.NoError(t, err)
	clk.Advance(60 * time.Second)

	var (
		mu         sync.Mutex
		finished   = make(map[queue.ItemKey]struct{}, len(allKeys))
		activeLeas = make(map[queue.ItemKey]struct{})
		dupCount   atomic.Int64
		stopCkpt   atomic.Bool
	)

	// Background checkpoint goroutine exercising incrementColdMutateGens().
	var ckptWG sync.WaitGroup
	ckptWG.Add(1)
	go func() {
		defer ckptWG.Done()
		for !stopCkpt.Load() {
			_, _ = rep.part.Checkpoint(ctx)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Launch one worker per pointer with deterministic per-worker PRNG.
	var wg sync.WaitGroup
	for wi, ptr := range ptrs {
		wg.Add(1)
		go func(workerIdx int, ptr queue.PointerKey) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(1026+workerIdx), uint64(0xC100+workerIdx)))
			requeues := 0
			for step := 0; step < 80; step++ {
				provisional := rng.IntN(2) == 0
				resp, cerr := rep.part.ClaimBatch(ctx, ClaimBatchReq{
					Pointer:     ptr,
					MaxItems:    2,
					Provisional: provisional,
					ClientID:    fmt.Sprintf("w-%d", workerIdx),
				})
				if cerr != nil {
					t.Errorf("worker %d ClaimBatch err: %v", workerIdx, cerr)
					return
				}
				if len(resp.Items) == 0 {
					if resp.RetrySelection {
						continue
					}
					// Check if this pointer is fully drained.
					hl, cl, ip, pv, _, ok := rep.part.PointerCounts(ptr)
					if !ok || (hl == 0 && cl == 0 && ip == 0 && pv == 0) {
						return
					}
					time.Sleep(time.Millisecond)
					continue
				}
				for _, it := range resp.Items {
					tok := it.Token
					if provisional {
						cresp, cErr := rep.part.ConfirmLease(ctx, ConfirmLeaseReq{
							ItemKey:    it.ItemKey,
							Token:      it.Token,
							LeaseTTLMS: 600_000,
							ClientID:   fmt.Sprintf("w-%d", workerIdx),
						})
						if cErr != nil {
							continue
						}
						tok = cresp.Token
					}

					mu.Lock()
					if _, dup := activeLeas[it.ItemKey]; dup {
						dupCount.Add(1)
					}
					if _, alreadyDone := finished[it.ItemKey]; alreadyDone {
						dupCount.Add(1)
					}
					activeLeas[it.ItemKey] = struct{}{}
					mu.Unlock()

					action := rng.IntN(5)
					switch {
					case action == 0 && requeues < 4:
						requeues++
						_ = rep.part.Requeue(ctx, RequeueReq{
							ItemKey: it.ItemKey,
							Token:   tok,
							NewAtMS: clk.NowMS() - 1,
						})
						mu.Lock()
						delete(activeLeas, it.ItemKey)
						mu.Unlock()
					case action == 1 && requeues < 4:
						requeues++
						_ = rep.part.MutateItemByID(ctx, queue.MutateItemByIDReq{
							ItemIDHash: it.ItemKey,
							Pointer:    &ptr,
							HasAtMS:    true,
							NewAtMS:    clk.NowMS() - 1,
						})
						mu.Lock()
						delete(activeLeas, it.ItemKey)
						mu.Unlock()
					case action == 2:
						if err := rep.part.CancelItem(ctx, queue.CancelItemReq{
							Pointer:    ptr,
							ItemIDHash: it.ItemKey,
						}); err == nil {
							mu.Lock()
							delete(activeLeas, it.ItemKey)
							finished[it.ItemKey] = struct{}{}
							mu.Unlock()
						}
					default:
						if err := rep.part.AckLease(ctx, AckLeaseReq{
							ItemKey: it.ItemKey,
							Token:   tok,
						}); err == nil {
							mu.Lock()
							delete(activeLeas, it.ItemKey)
							finished[it.ItemKey] = struct{}{}
							mu.Unlock()
						}
					}
				}
			}
		}(wi, ptr)
	}
	wg.Wait()
	stopCkpt.Store(true)
	ckptWG.Wait()

	require.Zero(t, dupCount.Load(), "must never observe duplicate active lease or redelivery after completion")

	// Drain any remaining items cleanly.
	clk.Advance(time.Minute)
	for _, ptr := range ptrs {
		for {
			resp, cerr := rep.part.ClaimBatch(ctx, ClaimBatchReq{
				Pointer:  ptr,
				MaxItems: 16,
				ClientID: "drain",
			})
			require.NoError(t, cerr)
			if len(resp.Items) == 0 {
				break
			}
			for _, it := range resp.Items {
				require.NotContains(t, finished, it.ItemKey, "already-finished item resurrected")
				require.NoError(t, rep.part.AckLease(ctx, AckLeaseReq{
					ItemKey: it.ItemKey,
					Token:   it.Token,
				}))
				finished[it.ItemKey] = struct{}{}
			}
		}
	}

	require.Len(t, finished, len(allKeys), "every enqueued cold item must be accounted for exactly once")
	st := rep.part.Stats()
	require.Zero(t, st.HotItems)
	require.Zero(t, st.ColdItems)
	require.Zero(t, st.InProgItems)
	require.Zero(t, st.ProvisionalItems)
}

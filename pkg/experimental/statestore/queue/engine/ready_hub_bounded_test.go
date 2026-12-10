package engine

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	coldqueue "github.com/inngest/inngest/pkg/experimental/statestore/queue/engine/cold"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

type countingScanColdIndex struct {
	ColdIndex
	scanCalls       atomic.Int64
	totalCandidates atomic.Int64
	failDraining    atomic.Bool
}

func (c *countingScanColdIndex) ScanReadyCandidates(opts ColdReadyScanOptions, maxValid uint64, aborted []EpochRange) (ColdReadyScanResult, error) {
	c.scanCalls.Add(1)
	if c.failDraining.Load() {
		return ColdReadyScanResult{}, ErrColdIndexDraining
	}
	res, err := c.ColdIndex.ScanReadyCandidates(opts, maxValid, aborted)
	if err == nil {
		c.totalCandidates.Add(int64(len(res.Candidates)))
	}
	return res, err
}

func makeScopedPointer(l4ID uint32, bucketID uint64, keyHash uint64) queue.PointerKey {
	var l4 [16]byte
	l4[12] = byte(l4ID >> 24)
	l4[13] = byte(l4ID >> 16)
	l4[14] = byte(l4ID >> 8)
	l4[15] = byte(l4ID)
	return queue.PointerKey{
		Scope: queue.ScopePath{
			L1: [16]byte{1},
			L2: [16]byte{2},
			L3: [16]byte{3},
			L4: l4,
		},
		BucketID: bucketID,
		KeyHash:  keyHash,
	}
}

func TestBoundedReadyHub_GlobalAndPerScopeCapsVerifyInvariants(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                    clk,
		TopN:                     8,
		ScopeCap:                 2,
		MaxEntries:               6,
		MaxEntriesPerScope:       2,
		OverflowProbeInterval:    4,
		RotationDispatchInterval: 2,
	})
	defer hub.Close()

	baseMS := clk.NowMS()
	require.Equal(t, 6, hub.MaxEntries())
	require.Equal(t, 2, hub.MaxEntriesPerScope())
	require.NoError(t, hub.VerifyInvariants())

	// Push 5 pointers into scope 1: per-scope cap 2 retains the 2 earliest due.
	for i := 1; i <= 5; i++ {
		ptr := makeScopedPointer(1, 1, uint64(i))
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: ptr,
			MinAtMS: baseMS + int64(50-i*10),
			Count:   1,
		})
		require.NoError(t, hub.VerifyInvariants())
		require.LessOrEqual(t, hub.Len(), 2)
	}
	require.True(t, hub.IsOverflowed())
	require.True(t, hub.IsDRAMOverflowed())

	// Push deferred entries into scope 1 and scope 2; deferred + selectable share caps.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 makeScopedPointer(1, 1, 99),
		MinAtMS:                 baseMS - 500,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: baseMS + 5000,
	})
	// Incoming deferred must never evict claimable entries in scope 1.
	require.NoError(t, hub.VerifyInvariants())
	require.False(t, hub.IsAwaitingConfirm(makeScopedPointer(1, 1, 99)))

	// Add deferred entries to scope 2 (within cap).
	p2a := makeScopedPointer(2, 1, 1)
	p2b := makeScopedPointer(2, 1, 2)
	p2c := makeScopedPointer(2, 1, 3)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 p2a,
		MinAtMS:                 baseMS - 100,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: baseMS + 3000,
	})
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 p2b,
		MinAtMS:                 baseMS - 90,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: baseMS + 6000,
	})
	require.NoError(t, hub.VerifyInvariants())
	require.Equal(t, 4, hub.Len())

	// Incoming claimable entry in scope 2 evicts the later-deadline deferred entry p2b.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: p2c,
		MinAtMS: baseMS + 100,
		Count:   1,
	})
	require.NoError(t, hub.VerifyInvariants())
	require.True(t, hub.IsAwaitingConfirm(p2a))
	require.False(t, hub.IsAwaitingConfirm(p2b))

	// Fill remaining global slots across scopes 3..5 and verify global cap 6 holds.
	for s := uint32(3); s <= 6; s++ {
		for k := uint64(1); k <= 2; k++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:    queue.ReadyEventReady,
				Pointer: makeScopedPointer(s, 1, k),
				MinAtMS: baseMS - int64(s),
				Count:   1,
			})
			require.NoError(t, hub.VerifyInvariants())
			require.LessOrEqual(t, hub.Len(), 6)
		}
	}

	// Seed a rotating candidate and verify rotation dispatch turn fires.
	rotPtr := makeScopedPointer(99, 1, 1)
	seeded := hub.SeedOverflowReady([]queue.ReadyEvent{{
		Kind:    queue.ReadyEventReady,
		Pointer: rotPtr,
		MinAtMS: baseMS,
		Count:   1,
	}}, true, baseMS)
	require.Equal(t, 1, seeded)
	require.NoError(t, hub.VerifyInvariants())

	dispatchedRot := false
	for i := 0; i < 4; i++ {
		gotPtr, _, _, _, ok := hub.SelectNext(baseMS, 0)
		require.True(t, ok)
		require.NoError(t, hub.VerifyInvariants())
		if gotPtr == rotPtr {
			dispatchedRot = true
			break
		}
	}
	require.True(t, dispatchedRot, "queued rotation candidate must receive a SelectNext dispatch turn")

	// Dynamically shrink limits via SetLimits and verify invariants.
	hub.SetLimits(3, 1)
	require.NoError(t, hub.VerifyInvariants())
	require.LessOrEqual(t, hub.Len(), 3)
}

func TestBoundedReadyHub_MaxEntriesOneDeferredEvictionConfirmAndExpiry(t *testing.T) {
	for _, mode := range []string{"ConfirmLease", "ScavengeExpiry"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			var hub *ReadyHub
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8101, true, func(o *TableOptions) {
				hub = NewReadyHubWithOptions(ReadyHubOptions{
					Clock:              o.Clock,
					MaxEntries:         1,
					MaxEntriesPerScope: 1,
				})
				t.Cleanup(hub.Close)
				o.Observer = hub
				o.DefaultProvisionalTTLMS = 5000
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)
			ptrA := makeScopedPointer(10, 1, 1)
			ptrB := makeScopedPointer(20, 1, 1)

			// Enqueue 2 items on ptrA with very old AtMS so provisional claim on item 1
			// leaves ptrA deferred (AwaitingConfirm=true, ConfirmDeadlineMS=baseMS+5000).
			enqueueReadyJob(t, tbl, ptrA, "a-prov-1", gid, baseMS-1000, []byte("a1"))
			enqueueReadyJob(t, tbl, ptrA, "a-rem-2", gid, baseMS-900, []byte("a2"))

			deps := ClaimWorkDeps{
				Hub:   hub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
			}

			provResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems:    1,
				Provisional: true,
				LeaseTTLMS:  5000,
				OwnerID:     [16]byte{1},
			})
			require.NoError(t, err)
			require.Len(t, provResp.Items, 1)
			require.Equal(t, ptrA, provResp.Pointer)
			require.True(t, hub.IsAwaitingConfirm(ptrA))
			require.Equal(t, 1, hub.Len())
			require.NoError(t, hub.VerifyInvariants())

			// Enqueue claimable ptrB (later MinAtMS than ptrA's old -900ms!):
			// MaxEntries=1 MUST evict deferred ptrA and admit claimable ptrB!
			enqueueReadyJob(t, tbl, ptrB, "b-claim-1", gid, baseMS-10, []byte("b1"))
			require.Equal(t, 1, hub.Len())
			require.False(t, hub.IsAwaitingConfirm(ptrA), "deferred ptrA must be evicted by arriving claimable ptrB at MaxEntries=1")
			require.NoError(t, hub.VerifyInvariants())

			// Claim and ack ptrB so ReadyHub becomes empty while ptrA stays deferred in Table.
			bResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				OwnerID:  [16]byte{2},
			})
			require.NoError(t, err)
			require.Len(t, bResp.Items, 1)
			require.Equal(t, ptrB, bResp.Pointer)
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: bResp.Items[0].ItemIDHash,
				LeaseToken: bResp.Items[0].LeaseToken,
			}))
			require.Equal(t, 0, hub.Len())

			// Rediscovering ptrA via ProbeOverflowIntoHub MUST restore AwaitingConfirm
			// and ProvisionalLeaseUntilMS from Table (never claimable while unconfirmed!).
			probeRes, err := tbl.ProbeOverflowIntoHub(hub, baseMS, 500, false)
			require.NoError(t, err)
			require.Equal(t, 0, probeRes.FoundDue)
			require.True(t, probeRes.HasNextConfirmWake)
			require.Equal(t, baseMS+5000, probeRes.NextConfirmWakeAtMS)
			require.True(t, hub.IsAwaitingConfirm(ptrA))
			require.NoError(t, hub.VerifyInvariants())

			// Immediate non-blocking ClaimWork must return empty (ptrA still awaiting confirm).
			emptyResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems:    1,
				LookaheadMS: 500,
				MaxWait:     0,
				OwnerID:     [16]byte{3},
			})
			require.NoError(t, err)
			require.Empty(t, emptyResp.Items)

			if mode == "ConfirmLease" {
				// Evict ptrA from hub again (simulate another claimable arrival + drain)
				// so ConfirmLease wakes a parked worker even when ptrA was evicted from hub.
				hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
				type claimOut struct {
					resp queue.ClaimWorkResp
					err  error
				}
				resCh := make(chan claimOut, 1)
				go func() {
					r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
						MaxItems:    1,
						LookaheadMS: 500,
						MaxWait:     10 * time.Second,
						OwnerID:     [16]byte{4},
					})
					resCh <- claimOut{resp: r, err: cErr}
				}()

				deadline := time.Now().Add(2 * time.Second)
				for hub.WaiterCount() == 0 {
					require.True(t, time.Now().Before(deadline), "worker did not park")
					time.Sleep(1 * time.Millisecond)
				}

				require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: provResp.Items[0].ItemIDHash,
					LeaseToken: provResp.Items[0].LeaseToken,
					LeaseTTLMS: 30000,
				}))

				select {
				case out := <-resCh:
					require.NoError(t, out.err)
					require.Len(t, out.resp.Items, 1)
					require.Equal(t, "a-rem-2", string(out.resp.Items[0].ItemID))
				case <-time.After(2 * time.Second):
					t.Fatal("ClaimWork did not wake after ConfirmLease on evicted deferred pointer")
				}
			} else {
				// ScavengeExpiry: evict ptrA from hub again and verify parked ClaimWork with
				// LookaheadMS=500 does NOT wake early at +4500ms, and wakes at +5000ms + Scavenge.
				hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
				type claimOut struct {
					resp queue.ClaimWorkResp
					err  error
				}
				resCh := make(chan claimOut, 1)
				go func() {
					r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
						MaxItems:    1,
						LookaheadMS: 500,
						MaxWait:     10 * time.Second,
						OwnerID:     [16]byte{5},
					})
					resCh <- claimOut{resp: r, err: cErr}
				}()

				deadline := time.Now().Add(2 * time.Second)
				for hub.WaiterCount() == 0 {
					require.True(t, time.Now().Before(deadline), "worker did not park")
					time.Sleep(1 * time.Millisecond)
				}

				// Advance +4600ms (past ConfirmDeadline - Lookahead = 4500ms, before 5000ms):
				// confirmation deadline must NOT subtract LookaheadMS!
				clk.Advance(4600 * time.Millisecond)
				select {
				case out := <-resCh:
					t.Fatalf("ClaimWork woke prematurely on confirmation deadline: %+v err=%v", out.resp, out.err)
				case <-time.After(20 * time.Millisecond):
				}

				// Advance remaining +400ms (to exact ConfirmDeadlineMS = +5000ms) and scavenge.
				clk.Advance(400 * time.Millisecond)
				scavResp, sErr := tbl.Scavenge(ctx, queue.ScavengeReq{MaxItems: 16})
				require.NoError(t, sErr)
				require.Equal(t, 1, scavResp.Requeued)

				select {
				case out := <-resCh:
					require.NoError(t, out.err)
					require.Len(t, out.resp.Items, 1)
					require.Equal(t, ptrA, out.resp.Pointer)
				case <-time.After(2 * time.Second):
					t.Fatal("ClaimWork did not wake after provisional lease expiry on evicted pointer")
				}
			}
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

func TestBoundedReadyHub_LookaheadAppliedOnlyToItemDueNotConfirmDeadline(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:      clk,
		MaxEntries: 4,
	})
	defer hub.Close()

	nowMS := clk.NowMS()
	const lookaheadMS int64 = 500

	// 1. Future selectable item due at now+2000ms -> nextWakeMS = now+1500ms (lookahead subtracted).
	pItem := makeScopedPointer(1, 1, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: pItem,
		MinAtMS: nowMS + 2000,
		Count:   1,
	})
	_, _, wakeMS, _, ok := hub.SelectNext(nowMS, lookaheadMS)
	require.False(t, ok)
	require.Equal(t, nowMS+1500, wakeMS)

	// 2. Deferred pointer with ConfirmDeadlineMS = now+1800ms:
	//    1800ms > 1500ms, so nextWakeMS stays now+1500ms (lookahead NOT subtracted from 1800ms!).
	pDef := makeScopedPointer(2, 1, 1)
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 pDef,
		MinAtMS:                 nowMS - 100,
		Count:                   1,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: nowMS + 1800,
	})
	_, _, wakeMS, _, ok = hub.SelectNext(nowMS, lookaheadMS)
	require.False(t, ok)
	require.Equal(t, nowMS+1500, wakeMS, "ConfirmDeadlineMS must not have lookahead subtracted")

	// 3. Remove future item: sole deferred pointer must return exact ConfirmDeadlineMS = now+1800ms.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventEmpty, Pointer: pItem})
	_, _, wakeMS, _, ok = hub.SelectNext(nowMS, lookaheadMS)
	require.False(t, ok)
	require.Equal(t, nowMS+1800, wakeMS)
	require.NoError(t, hub.VerifyInvariants())
}

func TestBoundedReadyHub_CapRejectionWakesParkedWaiter(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         1,
		MaxEntriesPerScope: 1,
	})
	defer hub.Close()

	nowMS := clk.NowMS()
	p1 := makeScopedPointer(1, 1, 1)
	p2 := makeScopedPointer(2, 1, 1)

	// Fill cap with future p1 at now+1000ms.
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: p1,
		MinAtMS: nowMS + 1000,
		Count:   1,
	})

	extBefore := hub.ExternalGen()
	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- hub.WaitForReadyWithAbortAtGen(
			context.Background(), nil, nowMS, 0, nowMS+5000, 5*time.Second, extBefore,
		)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for hub.WaiterCount() == 0 {
		require.True(t, time.Now().Before(deadline), "waiter did not park")
		time.Sleep(1 * time.Millisecond)
	}

	// Arriving p2 at now+2000ms is dropped by MaxEntries=1 (later than p1 at +1000ms):
	// cap-rejection MUST bump externalGen and wake the parked waiter!
	hub.OnReadyEvent(queue.ReadyEvent{
		Kind:    queue.ReadyEventReady,
		Pointer: p2,
		MinAtMS: nowMS + 2000,
		Count:   1,
	})
	require.Greater(t, hub.ExternalGen(), extBefore)
	select {
	case err := <-waitErrCh:
		require.NoError(t, err, "cap-rejection must wake parked waiter cleanly")
	case <-time.After(2 * time.Second):
		t.Fatal("parked waiter was not woken on cap-rejection")
	}
	require.NoError(t, hub.VerifyInvariants())
}

func TestReadyHubBounded_EightyScopesSustainedDispatchWithWhale(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usePebble bool
	}{
		{name: "MemColdIndex", usePebble: false},
		{name: "PebbleColdIndex", usePebble: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var hub *ReadyHub
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8201, tc.usePebble, func(o *TableOptions) {
				hub = NewReadyHubWithOptions(ReadyHubOptions{
					Clock:                    o.Clock,
					TopN:                     64,
					ScopeCap:                 4,
					MaxEntries:               32,
					MaxEntriesPerScope:       4,
					OverflowProbeInterval:    DefaultReadyHubOverflowProbeInterval,
					RotationDispatchInterval: DefaultReadyHubRotationDispatchInterval,
				})
				t.Cleanup(hub.Close)
				o.Observer = hub
				o.MaxKHot = 2
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)

			// 1. Enqueue scopes #65..#80 (16 distinct L4 scopes) and evict them to ColdIndex.
			coldScopeClaimed := make(map[uint32]bool, 16)
			coldPtrToScope := make(map[queue.PointerKey]uint32, 16)
			for s := uint32(65); s <= 80; s++ {
				ptr := makeScopedPointer(s, 1, 1)
				coldPtrToScope[ptr] = s
				enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("cold-s%d", s), gid, baseMS-100+int64(s), []byte("cold"))
			}
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.Equal(t, int64(16), tbl.evictedReadyPtrCount.Load(), "scopes #65..#80 must be evicted to disk")

			// 2. Disable further eviction so scopes #1..#64 and the 200-pointer whale stay resident in DRAM.
			tbl.coldPtrEvictionEnabled = false

			// 200-pointer whale scope (scope #1).
			whaleScope := uint32(1)
			for k := uint64(1); k <= 200; k++ {
				ptr := makeScopedPointer(whaleScope, 1, k)
				enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("whale-%d", k), gid, baseMS-1000+int64(k), []byte("whale"))
			}

			// Continuously-due scopes #1..#64 (scope #1 already has 200 pointers; add scopes #2..#64).
			hotPtrToScope := make(map[queue.PointerKey]uint32, 264)
			for k := uint64(1); k <= 200; k++ {
				hotPtrToScope[makeScopedPointer(whaleScope, 1, k)] = whaleScope
			}
			for s := uint32(2); s <= 64; s++ {
				ptr := makeScopedPointer(s, 1, 1)
				hotPtrToScope[ptr] = s
				enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("hot-s%d-0", s), gid, baseMS-500+int64(s), []byte("hot"))
			}

			require.LessOrEqual(t, hub.Len(), 32)
			require.NoError(t, hub.VerifyInvariants())

			deps := ClaimWorkDeps{
				Hub:   hub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
			}

			replenishSeq := 0
			const maxClaims = 1500
			for step := 0; step < maxClaims && len(coldScopeClaimed) < 16; step++ {
				require.LessOrEqual(t, hub.Len(), 32, "hub.Len() must stay <= MaxEntries (32) at step %d", step)
				if step%32 == 0 {
					require.NoError(t, hub.VerifyInvariants())
				}

				resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{byte(step%200 + 1)},
				})
				require.NoError(t, err)
				require.Len(t, resp.Items, 1, "expected continuous due work at step %d", step)
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: resp.Items[0].ItemIDHash,
					LeaseToken: resp.Items[0].LeaseToken,
				}))

				if sc, isCold := coldPtrToScope[resp.Pointer]; isCold {
					coldScopeClaimed[sc] = true
					continue
				}
				if sc, isHot := hotPtrToScope[resp.Pointer]; isHot {
					// Immediately replenish hot scopes #1..#64 with an earlier-due item so
					// scopes #1..#64 remain continuously due throughout the entire run!
					replenishSeq++
					enqueueReadyJob(t, tbl, resp.Pointer, fmt.Sprintf("hot-s%d-r%d", sc, replenishSeq), gid, baseMS-600+int64(sc), []byte("hot"))
				}
			}

			require.LessOrEqual(t, hub.Len(), 32)
			require.NoError(t, hub.VerifyInvariants())
			for s := uint32(65); s <= 80; s++ {
				require.True(t, coldScopeClaimed[s], "evicted scope #%d (beyond TopN=64) was never claimed under sustained load", s)
			}
		})
	}
}

func TestReadyHubBounded_ParkedCanceledAheadOfEligibleInScopeRotation(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8301, true, func(o *TableOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    o.Clock,
			MaxEntries:               4,
			MaxEntriesPerScope:       4,
			OverflowProbeInterval:    4,
			RotationDispatchInterval: 2,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	const sharedL4 uint32 = 77

	// Enqueue 7 pointers in the SAME L4 scope; pointers 1..6 have earlier AtMS than pointer #7.
	ptrs := make([]queue.PointerKey, 7)
	for i := 0; i < 7; i++ {
		ptrs[i] = makeScopedPointer(sharedL4, 1, uint64(i+1))
		enqueueReadyJob(t, tbl, ptrs[i], fmt.Sprintf("same-l4-%d", i+1), gid, baseMS-200+int64(i*10), []byte("v"))
	}
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(7), tbl.evictedReadyPtrCount.Load())

	// Park pointers 1..5 and cancel pointer 6 while all remain ahead of pointer #7 in 's'.
	for i := 0; i < 5; i++ {
		require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
			Pointer:  ptrs[i],
			WakeAtMS: baseMS + 60_000,
		}))
	}
	require.NoError(t, tbl.CancelPointer(ctx, ptrs[5]))

	// Clear hub so pointer #7 must be discovered purely through rotating cold scan.
	hub.SyncReadyBounded(nil, false, dramProbeCursor{}, true, coldProbeCursor{}, 0, 0)

	probeRes, err := tbl.ProbeOverflowIntoHub(hub, baseMS, 0, true)
	require.NoError(t, err)
	require.GreaterOrEqual(t, probeRes.FoundDue, 1, "6 parked/canceled pointers must never hide pointer #7 in the same L4")
	require.GreaterOrEqual(t, probeRes.Seeded, 1)
	require.Equal(t, 1, hub.Len(), "only eligible pointer #7 should be seeded into ReadyHub")

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}
	resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  0,
		OwnerID:  [16]byte{9},
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	require.Equal(t, ptrs[6], resp.Pointer)
	require.Equal(t, "same-l4-7", string(resp.Items[0].ItemID))
	require.NoError(t, hub.VerifyInvariants())
}

func TestReadyHubBounded_LargeSingleStripeResumableReadyList(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               16,
		MaxEntriesPerScope:       4,
		OverflowProbeInterval:    8,
		RotationDispatchInterval: 4,
	})
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      log,
		Clock:    clk,
		Observer: hub,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	// Engineer 300 distinct pointers that all hash to the EXACT same stripe!
	const totalPtrs = 300
	targetStripe := &tbl.stripes[0]
	ptrs := make([]queue.PointerKey, 0, totalPtrs)
	for candidate := uint64(1); len(ptrs) < totalPtrs; candidate++ {
		ptr := makeScopedPointer(uint32(candidate%60+1), 1, candidate)
		if tbl.stripeOf(ptr) == targetStripe {
			ptrs = append(ptrs, ptr)
		}
	}

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	for i, ptr := range ptrs {
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("stripe0-%d", i), gid, baseMS-500+int64(i), []byte("s0"))
	}

	targetStripe.mu.Lock()
	readyListLen := len(targetStripe.readyList)
	targetStripe.mu.Unlock()
	require.Equal(t, totalPtrs, readyListLen)
	require.LessOrEqual(t, hub.Len(), 16)
	require.True(t, hub.IsDRAMOverflowed())

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	claimed := make(map[string]bool, totalPtrs)
	for len(claimed) < totalPtrs {
		require.LessOrEqual(t, hub.Len(), 16)
		resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{11},
		})
		require.NoError(t, cErr)
		require.Len(t, resp.Items, 1, "stopped early after claiming %d/%d pointers from single stripe", len(claimed), totalPtrs)
		claimed[string(resp.Items[0].ItemID)] = true
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}))
	}
	require.Len(t, claimed, totalPtrs)
	require.NoError(t, hub.VerifyInvariants())
}

func TestReadyHubBounded_PersistentColdCursorMVCCRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usePebble bool
	}{
		{name: "MemColdIndex", usePebble: false},
		{name: "PebbleColdIndex", usePebble: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var hub *ReadyHub
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8401, tc.usePebble, func(o *TableOptions) {
				hub = NewReadyHubWithOptions(ReadyHubOptions{
					Clock:                    o.Clock,
					MaxEntries:               4,
					MaxEntriesPerScope:       2,
					OverflowProbeInterval:    4,
					RotationDispatchInterval: 2,
				})
				t.Cleanup(hub.Close)
				o.Observer = hub
				o.MaxKHot = 2
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)

			// Create 6 scopes evicted to cold so we can capture a mid-scan cursor.
			ptrs := make([]queue.PointerKey, 6)
			for i := 0; i < 6; i++ {
				ptrs[i] = makeScopedPointer(uint32(100+i), 1, 1)
				enqueueReadyJob(t, tbl, ptrs[i], fmt.Sprintf("mvcc-%d", i), gid, baseMS-300+int64(i*10), []byte("m"))
			}
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.Equal(t, int64(6), tbl.evictedReadyPtrCount.Load())

			// Capture a mid-scan PtrHash cursor at epoch E1 (using tiny key budget).
			maxValid1, aborted1 := tbl.coldIdxReadState()
			midCur := coldProbeCursor{
				hasCursor:        true,
				afterMinAtMS:     baseMS - 300 + 20,
				afterScopeL4:     ptrs[2].Scope.L4,
				hasPtrCursor:     true,
				afterPtrMinAtMS:  baseMS - 300 + 20,
				afterPointerHash: ptrs[2].PointerHash(),
				resumeStage:      ColdReadyScanStagePtrHash,
				beforeEpoch:      maxValid1 + 1,
				resumeColdCount:  999, // stale value from prior epoch that must NEVER be emitted!
				resumeSpillEpoch: maxValid1,
				snapshotMaxValid: maxValid1,
				snapshotAborted:  aborted1,
			}

			// Mutate & advance MVCC epoch: hydrate/claim/ack ptrs[2] (retiring its 's'/'r'!)
			// and spill a fresh pointer ptrs[6] so spillEpoch advances.
			cl2, err := tbl.ClaimBatch(ctx, queue.ClaimBatchReq{Pointer: ptrs[2], MaxItems: 1})
			require.NoError(t, err)
			require.Len(t, cl2.Items, 1)
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: cl2.Items[0].ItemIDHash,
				LeaseToken: cl2.Items[0].LeaseToken,
			}))
			pExtra := makeScopedPointer(106, 1, 1)
			enqueueReadyJob(t, tbl, pExtra, "mvcc-6", gid, baseMS-200, []byte("extra"))
			require.NoError(t, tbl.spillForArenaHeadroom())

			maxValid2, _ := tbl.coldIdxReadState()
			require.Greater(t, maxValid2, maxValid1, "spillEpoch must have advanced")

			// Install the stale-epoch mid-PtrHash cursor into hub and probe!
			hub.SyncReadyBounded(nil, false, dramProbeCursor{}, true, midCur, 0, 0)
			probeRes, err := tbl.ProbeOverflowIntoHub(hub, baseMS, 0, true)
			require.NoError(t, err)
			require.Greater(t, probeRes.FoundDue, 0)

			// Verify retired ptrs[2] was NOT emitted with stale ResumeColdCount=999,
			// and later scopes (ptrs[3..5], pExtra) WERE discovered via preserved rotation!
			hub.mu.Lock()
			_, hasRetired := hub.ready[ptrs[2]]
			hub.mu.Unlock()
			require.False(t, hasRetired, "retired pointer from prior epoch must not be emitted from stale PtrHash cursor")

			// Drain remaining 6 live pointers cleanly via ClaimWork.
			deps := ClaimWorkDeps{
				Hub:   hub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
			}
			gotIDs := make(map[string]bool)
			for i := 0; i < 6; i++ {
				resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{12},
				})
				require.NoError(t, cErr)
				require.Len(t, resp.Items, 1)
				gotIDs[string(resp.Items[0].ItemID)] = true
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: resp.Items[0].ItemIDHash,
					LeaseToken: resp.Items[0].LeaseToken,
				}))
			}
			require.Len(t, gotIDs, 6)
			require.False(t, gotIDs["mvcc-2"])
			require.True(t, gotIDs["mvcc-6"])
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

func TestReadyHubBounded_BudgetHitAndTransientDrainingRetryWithoutGenChange(t *testing.T) {
	t.Run("PhysicalKeyBudgetHitRetry", func(t *testing.T) {
		ctx := context.Background()
		var hub *ReadyHub
		tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8501, true, func(o *TableOptions) {
			hub = NewReadyHubWithOptions(ReadyHubOptions{
				Clock:              o.Clock,
				MaxEntries:         4,
				MaxEntriesPerScope: 4,
			})
			t.Cleanup(hub.Close)
			o.Observer = hub
			o.MaxKHot = 2
			o.MinKHot = 0
			o.AllowZeroMinKHot = true
		})
		lockIdx.armed.Store(true)

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 1)

		// Put 4 parked pointers ahead of 1 live due pointer in ColdIndex.
		for i := 0; i < 4; i++ {
			p := makeScopedPointer(uint32(10+i), 1, 1)
			enqueueReadyJob(t, tbl, p, fmt.Sprintf("parked-%d", i), gid, baseMS-500+int64(i*10), []byte("p"))
		}
		pLive := makeScopedPointer(20, 1, 1)
		enqueueReadyJob(t, tbl, pLive, "live-after-budget", gid, baseMS-100, []byte("live"))
		require.NoError(t, tbl.spillForArenaHeadroom())
		for i := 0; i < 4; i++ {
			require.NoError(t, tbl.ParkBucket(ctx, queue.ParkBucketReq{
				Pointer:  makeScopedPointer(uint32(10+i), 1, 1),
				WakeAtMS: baseMS + 60_000,
			}))
		}

		// Force tiny physical key budget so initial pre-park probe hits budget with 0 due items.
		tbl.coldProbePhysicalKeyBudget.Store(2)
		hub.SyncReadyBounded(nil, false, dramProbeCursor{}, true, coldProbeCursor{}, 0, 0)

		readyGenBefore := tbl.ReadyGen()
		extGenBefore := hub.ExternalGen()

		deps := ClaimWorkDeps{
			Hub:   hub,
			Clock: clk,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}

		type claimOut struct {
			resp queue.ClaimWorkResp
			err  error
		}
		resCh := make(chan claimOut, 1)
		go func() {
			r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  2 * time.Second,
				OwnerID:  [16]byte{15},
			})
			resCh <- claimOut{resp: r, err: cErr}
		}()

		// Advance SimClock in 10ms increments (the retry timer cadence) with ZERO gen changes!
		claimed := false
		for step := 0; step < 30 && !claimed; step++ {
			deadline := time.Now().Add(500 * time.Millisecond)
			for hub.WaiterCount() == 0 {
				select {
				case out := <-resCh:
					require.NoError(t, out.err)
					require.Len(t, out.resp.Items, 1)
					require.Equal(t, "live-after-budget", string(out.resp.Items[0].ItemID))
					claimed = true
				default:
				}
				if claimed || time.Now().After(deadline) {
					break
				}
				time.Sleep(1 * time.Millisecond)
			}
			if !claimed {
				clk.Advance(10 * time.Millisecond)
				time.Sleep(2 * time.Millisecond)
			}
		}
		if !claimed {
			select {
			case out := <-resCh:
				require.NoError(t, out.err)
				require.Len(t, out.resp.Items, 1)
				require.Equal(t, "live-after-budget", string(out.resp.Items[0].ItemID))
				claimed = true
			case <-time.After(2 * time.Second):
				t.Fatal("ClaimWork did not resume and claim after physical key budget hit")
			}
		}
		require.Equal(t, extGenBefore, hub.ExternalGen(), "retry must succeed without externalGen bump")
		require.GreaterOrEqual(t, tbl.ReadyGen(), readyGenBefore)
	})

	t.Run("TransientColdIndexDrainingRetry", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		coldFS := sim.NewSimFS(sim.NewRand(8502))
		coldFS.SetRequireAlignedIO(coldqueue.PageSize)
		cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
		require.NoError(t, err)
		defer func() { _ = cq.Close() }()

		rawIdx, err := OpenPebbleColdIndex(PebbleColdIndexOptions{
			Dir:           "/draining-retry-idx",
			FS:            vfs.NewMem(),
			Cache:         pebble.NewCache(4 << 20),
			MemTableBytes: 2 << 20,
		})
		require.NoError(t, err)
		defer func() { _ = rawIdx.Close() }()

		cntIdx := &countingScanColdIndex{ColdIndex: rawIdx}
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:      clk,
			MaxEntries: 4,
		})
		defer hub.Close()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:           1,
			Log:              log,
			Clock:            clk,
			Cold:             cq,
			ColdIndex:        cntIdx,
			Observer:         hub,
			MaxKHot:          2,
			MinKHot:          0,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		defer func() { _ = tbl.Close() }()

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 1)
		p := makeScopedPointer(30, 1, 1)
		enqueueReadyJob(t, tbl, p, "after-drain", gid, baseMS-50, []byte("d"))
		require.NoError(t, tbl.spillForArenaHeadroom())

		hub.SyncReadyBounded(nil, false, dramProbeCursor{}, true, coldProbeCursor{}, 0, 0)
		cntIdx.failDraining.Store(true)

		deps := ClaimWorkDeps{
			Hub:   hub,
			Clock: clk,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}

		type claimOut struct {
			resp queue.ClaimWorkResp
			err  error
		}
		resCh := make(chan claimOut, 1)
		go func() {
			r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  2 * time.Second,
				OwnerID:  [16]byte{16},
			})
			resCh <- claimOut{resp: r, err: cErr}
		}()

		deadline := time.Now().Add(2 * time.Second)
		for hub.WaiterCount() == 0 {
			require.True(t, time.Now().Before(deadline), "worker did not park on transient ErrColdIndexDraining")
			time.Sleep(1 * time.Millisecond)
		}

		// Clear draining flag WITHOUT bumping readyGen/externalGen, then advance retry timer 10ms.
		readyGenBefore := tbl.ReadyGen()
		extGenBefore := hub.ExternalGen()
		cntIdx.failDraining.Store(false)
		clk.Advance(10 * time.Millisecond)

		select {
		case out := <-resCh:
			require.NoError(t, out.err)
			require.Len(t, out.resp.Items, 1)
			require.Equal(t, "after-drain", string(out.resp.Items[0].ItemID))
		case <-time.After(2 * time.Second):
			t.Fatal("ClaimWork did not retry and claim after transient ErrColdIndexDraining cleared")
		}
		require.Equal(t, extGenBefore, hub.ExternalGen())
		require.GreaterOrEqual(t, tbl.ReadyGen(), readyGenBefore)
	})
}

func TestReadyHubBounded_AllColdFailoverAndBoundedSyncVsCompleteReadyPointers(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usePebble bool
	}{
		{name: "MemColdIndex", usePebble: false},
		{name: "PebbleColdIndex", usePebble: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
			coldFS := sim.NewSimFS(sim.NewRand(8601))
			coldFS.SetRequireAlignedIO(coldqueue.PageSize)
			cq, err := coldqueue.Open(coldqueue.Options{FS: coldFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = cq.Close() }()

			var rawIdx ColdIndex
			if tc.usePebble {
				pIdx, pErr := OpenPebbleColdIndex(PebbleColdIndexOptions{
					Dir:           "/all-cold-failover-idx",
					FS:            vfs.NewMem(),
					Cache:         pebble.NewCache(4 << 20),
					MemTableBytes: 2 << 20,
				})
				require.NoError(t, pErr)
				defer func() { _ = pIdx.Close() }()
				rawIdx = pIdx
			} else {
				mIdx := NewMemColdIndex()
				defer func() { _ = mIdx.Close() }()
				rawIdx = mIdx
			}
			cntIdx := &countingScanColdIndex{ColdIndex: rawIdx}

			log1 := NewLocalLog()
			tbl1, err := NewTable(TableOptions{
				VShard:           1,
				Log:              log1,
				Clock:            clk,
				Cold:             cq,
				ColdIndex:        cntIdx,
				MaxKHot:          2,
				MinKHot:          0,
				AllowZeroMinKHot: true,
			})
			require.NoError(t, err)
			log1.BindTable(tbl1)
			defer func() { _ = tbl1.Close() }()

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)

			// Mix of ShallowFIFO (small payload) and ODirect (36 KiB > DefaultShallowColdMaxBytes) across 80 scopes.
			largePayload := make([]byte, 36<<10)
			for i := range largePayload {
				largePayload[i] = byte(i%251 + 1)
			}
			const totalPtrs = 80
			ptrs := make([]queue.PointerKey, totalPtrs)
			for i := 0; i < totalPtrs; i++ {
				ptrs[i] = makeScopedPointer(uint32(i+1), 1, 1)
				payload := []byte("shallow")
				if i%10 == 0 {
					payload = largePayload
				}
				enqueueReadyJob(t, tbl1, ptrs[i], fmt.Sprintf("failover-%d", i), gid, baseMS-1000+int64(i*5), payload)
			}
			require.NoError(t, tbl1.spillForArenaHeadroom())
			require.Equal(t, int64(totalPtrs), tbl1.EvictedReadyPointerCount())
			require.Greater(t, tbl1.EvictedShallowPointerCount(), int64(0), "expected ShallowFIFO evicted pointers")
			require.Less(t, tbl1.EvictedShallowPointerCount(), tbl1.EvictedReadyPointerCount(), "expected ODirect evicted pointers alongside ShallowFIFO")

			// Park the 2 earliest evicted pointers (ptrs[0], ptrs[1]) so they become parked
			// unhydrated deltas absent from st.readyList!
			require.NoError(t, tbl1.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrs[0], WakeAtMS: baseMS + 60_000}))
			require.NoError(t, tbl1.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrs[1], WakeAtMS: baseMS + 60_000}))

			// Write durable 0x13 v5 checkpoint and restore into a fresh Table (simulating failover).
			ckptData, wroteCkpt, err := tbl1.SpillAndCheckpoint(ctx, tbl1.Stats().PersistedCommitLSN)
			require.NoError(t, err)
			require.True(t, wroteCkpt)

			boundedHub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:                    clk,
				MaxEntries:               32,
				MaxEntriesPerScope:       4,
				OverflowProbeInterval:    8,
				RotationDispatchInterval: 4,
			})
			defer boundedHub.Close()

			log2 := NewLocalLog()
			tbl2, err := NewTable(TableOptions{
				VShard:           1,
				Log:              log2,
				Clock:            clk,
				Cold:             cq,
				ColdIndex:        cntIdx,
				Observer:         boundedHub,
				MaxKHot:          2,
				MinKHot:          0,
				AllowZeroMinKHot: true,
			})
			require.NoError(t, err)
			log2.BindTable(tbl2)
			defer func() { _ = tbl2.Close() }()

			require.NoError(t, tbl2.RestoreFromCheckpoint(ckptData))
			require.Equal(t, int64(totalPtrs-2), tbl2.EvictedReadyPointerCount())
			require.Greater(t, tbl2.EvictedShallowPointerCount(), int64(0), "restored table must preserve ShallowFIFO evicted pointers")
			require.Less(t, tbl2.EvictedShallowPointerCount(), tbl2.EvictedReadyPointerCount(), "restored table must preserve ODirect evicted pointers alongside ShallowFIFO")

			// Also park ptrs[2] after restore so it remains in ColdIndex 's'/'r' while
			// becoming a parked unhydrated delta in DRAM (absent from st.readyList).
			require.NoError(t, tbl2.ParkBucket(ctx, queue.ParkBucketReq{Pointer: ptrs[2], WakeAtMS: baseMS + 60_000}))

			// Measure SyncReadyHubErr cold candidate work: MUST stay bounded by MaxEntries (32)!
			cntIdx.totalCandidates.Store(0)
			require.NoError(t, tbl2.SyncReadyHubErr(boundedHub))
			require.LessOrEqual(t, cntIdx.totalCandidates.Load(), int64(32), "bounded SyncReadyHubErr must cap cold candidates at MaxEntries")
			require.LessOrEqual(t, boundedHub.Len(), 32)
			require.True(t, boundedHub.IsOverflowed())
			require.NoError(t, boundedHub.VerifyInvariants())

			// Parked deltas ptrs[0], ptrs[1], and post-restore parked delta ptrs[2]
			// MUST be suppressed via direct lookup!
			boundedHub.mu.Lock()
			_, hasParked0 := boundedHub.ready[ptrs[0]]
			_, hasParked1 := boundedHub.ready[ptrs[1]]
			_, hasParked2 := boundedHub.ready[ptrs[2]]
			boundedHub.mu.Unlock()
			require.False(t, hasParked0, "parked pointer ptrs[0] must be suppressed during bounded SyncReadyHubErr")
			require.False(t, hasParked1, "parked pointer ptrs[1] must be suppressed during bounded SyncReadyHubErr")
			require.False(t, hasParked2, "parked unhydrated delta ptrs[2] must be suppressed by direct lookup during bounded SyncReadyHubErr")

			// Public ReadyPointersErr MUST remain 100% complete (77 unparked pointers)!
			allReady, err := tbl2.ReadyPointersErr()
			require.NoError(t, err)
			require.Len(t, allReady, totalPtrs-3, "public ReadyPointersErr must remain 100%% complete")

			// Drain all 77 unparked pointers via ClaimWork while hub.Len() <= 32 throughout!
			deps := ClaimWorkDeps{
				Hub:   boundedHub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl2)
				},
			}
			claimed := make(map[string]bool, totalPtrs-3)
			for len(claimed) < totalPtrs-3 {
				require.LessOrEqual(t, boundedHub.Len(), 32)
				resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{17},
				})
				require.NoError(t, cErr)
				require.Len(t, resp.Items, 1, "draining stalled at %d/%d pointers", len(claimed), totalPtrs-3)
				claimed[string(resp.Items[0].ItemID)] = true
				require.NoError(t, tbl2.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: resp.Items[0].ItemIDHash,
					LeaseToken: resp.Items[0].LeaseToken,
				}))
			}
			require.Len(t, claimed, totalPtrs-3)
			require.False(t, claimed["failover-0"])
			require.False(t, claimed["failover-1"])
			require.False(t, claimed["failover-2"])
			require.NoError(t, boundedHub.VerifyInvariants())
		})
	}
}

func TestReadyHubBounded_ZeroMinKHotTightArenaDrain(t *testing.T) {
	for _, tc := range []struct {
		name      string
		usePebble bool
	}{
		{name: "MemColdIndex", usePebble: false},
		{name: "PebbleColdIndex", usePebble: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var hub *ReadyHub
			tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8701, tc.usePebble, func(o *TableOptions) {
				hub = NewReadyHubWithOptions(ReadyHubOptions{
					Clock:                    o.Clock,
					MaxEntries:               16,
					MaxEntriesPerScope:       4,
					OverflowProbeInterval:    8,
					RotationDispatchInterval: 4,
				})
				t.Cleanup(hub.Close)
				o.Observer = hub
				// Tight Arena budget forcing continuous spill/eviction under MinKHot = 0.
				o.ArenaMaxBytes = 128 << 10
				o.MaxHotDRAMBytes = 32 << 10
				o.MaxKHot = 4
				o.MinKHot = 0
				o.AllowZeroMinKHot = true
			})
			lockIdx.armed.Store(true)

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)
			payload := make([]byte, 1024)
			for i := range payload {
				payload[i] = byte(i%251 + 1)
			}

			const totalPtrs = 100
			for i := 0; i < totalPtrs; i++ {
				ptr := makeScopedPointer(uint32(i%25+1), 1, uint64(i+1))
				resp, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					GroupID: gid,
					ItemID:  []byte(fmt.Sprintf("tight-k0-%d", i)),
					AtMS:    baseMS - 500 + int64(i),
					Payload: payload,
				})
				require.NoError(t, err, "enqueue %d must not wedge with ErrArenaFull", i)
				tbl.SetPersistedCommitLSN(resp.LSN)
				require.LessOrEqual(t, hub.Len(), 16)
				if i%10 == 9 {
					require.NoError(t, tbl.spillForArenaHeadroom())
				}
			}
			require.NoError(t, tbl.spillForArenaHeadroom())
			require.NoError(t, hub.VerifyInvariants())

			deps := ClaimWorkDeps{
				Hub:   hub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
			}

			claimed := make(map[string]bool, totalPtrs)
			for len(claimed) < totalPtrs {
				require.LessOrEqual(t, hub.Len(), 16)
				resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{18},
				})
				require.NoError(t, err)
				require.Len(t, resp.Items, 1, "tight Arena drain stalled at %d/%d", len(claimed), totalPtrs)
				claimed[string(resp.Items[0].ItemID)] = true
				require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
					ItemIDHash: resp.Items[0].ItemIDHash,
					LeaseToken: resp.Items[0].LeaseToken,
				}))
			}
			require.Len(t, claimed, totalPtrs)
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

func TestReadyHubBounded_DRAMOverflowNotClearedPrematurely(t *testing.T) {
	t.Run("FutureDRAMPointersNotStranded", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         4,
			MaxEntriesPerScope: 4,
		})
		defer hub.Close()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      log,
			Clock:    clk,
			Observer: hub,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		defer func() { _ = tbl.Close() }()

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 1)
		const totalPtrs = 12
		for i := 0; i < totalPtrs; i++ {
			ptr := makeScopedPointer(uint32(i+1), 1, 1)
			enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("future-%d", i), gid, baseMS+2000+int64(i*10), []byte("f"))
		}
		require.Equal(t, 4, hub.Len())
		require.True(t, hub.IsDRAMOverflowed())

		// Probing at baseMS (before future pointers are due) skips future DRAM pointers
		// and MUST NOT prematurely clear dramOverflowed; it must report NextItemWakeAtMS.
		probeRes, err := tbl.ProbeOverflowIntoHub(hub, baseMS, 0, false)
		require.NoError(t, err)
		require.Equal(t, 0, probeRes.FoundDue)
		require.True(t, probeRes.HasNextItemWake)
		require.Equal(t, baseMS+2000, probeRes.NextItemWakeAtMS)
		require.True(t, hub.IsDRAMOverflowed(), "dramOverflowed must remain true while future DRAM pointers sit outside ReadyHub")

		// Advance clock past all future due times and verify 100% drain via ClaimWork.
		clk.Advance(3 * time.Second)
		deps := ClaimWorkDeps{
			Hub:   hub,
			Clock: clk,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}
		claimed := make(map[string]bool, totalPtrs)
		for len(claimed) < totalPtrs {
			require.LessOrEqual(t, hub.Len(), 4)
			resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				OwnerID:  [16]byte{21},
			})
			require.NoError(t, cErr)
			require.Len(t, resp.Items, 1, "future DRAM drain stalled at %d/%d", len(claimed), totalPtrs)
			claimed[string(resp.Items[0].ItemID)] = true
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: resp.Items[0].ItemIDHash,
				LeaseToken: resp.Items[0].LeaseToken,
			}))
		}
		require.Len(t, claimed, totalPtrs)
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("ActiveClaimPerScopeQuotaSkipNotStranded", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               4,
			MaxEntriesPerScope:       4,
			OverflowProbeInterval:    2,
			RotationDispatchInterval: 2,
		})
		defer hub.Close()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      log,
			Clock:    clk,
			Observer: hub,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		defer func() { _ = tbl.Close() }()

		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 1)
		const totalPtrs = 10
		for i := 0; i < totalPtrs; i++ {
			ptr := makeScopedPointer(1, 1, uint64(i+1))
			enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("same-scope-%d", i), gid, baseMS-500+int64(i*5), []byte("s"))
		}
		require.Equal(t, 4, hub.Len())
		require.True(t, hub.IsDRAMOverflowed())

		// Active-claim rotating probe skips entries past perScopeQuota (4) in scope 1:
		// dramOverflowed MUST stay true!
		_, err = tbl.ProbeOverflowIntoHub(hub, baseMS, 0, true)
		require.NoError(t, err)
		require.True(t, hub.IsDRAMOverflowed(), "dramOverflowed must remain true when active-claim probe skips entries due to perScopeQuota")

		deps := ClaimWorkDeps{
			Hub:   hub,
			Clock: clk,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}
		claimed := make(map[string]bool, totalPtrs)
		for len(claimed) < totalPtrs {
			resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				OwnerID:  [16]byte{22},
			})
			require.NoError(t, cErr)
			require.Len(t, resp.Items, 1, "per-scope DRAM drain stalled at %d/%d", len(claimed), totalPtrs)
			claimed[string(resp.Items[0].ItemID)] = true
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: resp.Items[0].ItemIDHash,
				LeaseToken: resp.Items[0].LeaseToken,
			}))
		}
		require.Len(t, claimed, totalPtrs)
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("ConcurrentSwapRemoveDuringMultiSliceScan", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    clk,
			MaxEntries:               8,
			MaxEntriesPerScope:       4,
			OverflowProbeInterval:    4,
			RotationDispatchInterval: 2,
		})
		defer hub.Close()

		log := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      log,
			Clock:    clk,
			Observer: hub,
		})
		require.NoError(t, err)
		log.BindTable(tbl)
		defer func() { _ = tbl.Close() }()

		// Put 140 pointers (>64 per-stripe slice) into stripe 0 so DRAM probing spans multiple slices.
		const totalPtrs = 140
		targetStripe := &tbl.stripes[0]
		ptrs := make([]queue.PointerKey, 0, totalPtrs)
		for cand := uint64(1); len(ptrs) < totalPtrs; cand++ {
			ptr := makeScopedPointer(uint32(cand%32+1), 1, cand)
			if tbl.stripeOf(ptr) == targetStripe {
				ptrs = append(ptrs, ptr)
			}
		}
		baseMS := clk.NowMS()
		gid := makeULIDGroupID(baseMS, 1)
		for i, ptr := range ptrs {
			enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("swap-%d", i), gid, baseMS-500+int64(i), []byte("x"))
		}
		require.True(t, hub.IsDRAMOverflowed())

		deps := ClaimWorkDeps{
			Hub:   hub,
			Clock: clk,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
		}

		// Run concurrent workers + concurrent ProbeOverflowIntoHub so st.removeReadyLocked
		// SwapRemoves race multi-slice DRAM scans under -race.
		var mu sync.Mutex
		claimed := make(map[string]bool, totalPtrs)
		stopProber := make(chan struct{})
		var proberWG sync.WaitGroup
		proberWG.Add(1)
		go func() {
			defer proberWG.Done()
			for i := 0; ; i++ {
				select {
				case <-stopProber:
					return
				default:
				}
				_, _ = tbl.ProbeOverflowIntoHub(hub, baseMS, 0, i%2 == 0)
			}
		}()

		var workersWG sync.WaitGroup
		var workerErr atomic.Value
		for w := 0; w < 4; w++ {
			workerID := byte(w + 1)
			workersWG.Add(1)
			go func() {
				defer workersWG.Done()
				for {
					mu.Lock()
					done := len(claimed) >= totalPtrs
					mu.Unlock()
					if done {
						return
					}
					resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
						MaxItems: 1,
						MaxWait:  0,
						OwnerID:  [16]byte{workerID},
					})
					if cErr != nil {
						workerErr.Store(cErr)
						return
					}
					if len(resp.Items) == 0 {
						continue
					}
					if aErr := tbl.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: resp.Items[0].ItemIDHash,
						LeaseToken: resp.Items[0].LeaseToken,
					}); aErr != nil {
						workerErr.Store(aErr)
						return
					}
					mu.Lock()
					claimed[string(resp.Items[0].ItemID)] = true
					mu.Unlock()
				}
			}()
		}

		workersWG.Wait()
		close(stopProber)
		proberWG.Wait()

		require.Nil(t, workerErr.Load())
		require.Len(t, claimed, totalPtrs)
		require.NoError(t, hub.VerifyInvariants())
	})
}

func TestReadyHubBounded_ConcurrentOnReadyEventAtCapDoesNotEvictRotationQueue(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8801, true, func(o *TableOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    o.Clock,
			TopN:                     64,
			ScopeCap:                 4,
			MaxEntries:               64,
			MaxEntriesPerScope:       4,
			OverflowProbeInterval:    4,
			RotationDispatchInterval: 2,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)

	// Evict 3 cold scopes #65..#67 at later AtMS.
	coldClaimed := make(map[uint32]bool, 3)
	coldPtrToScope := make(map[queue.PointerKey]uint32, 3)
	for s := uint32(65); s <= 67; s++ {
		ptr := makeScopedPointer(s, 1, 1)
		coldPtrToScope[ptr] = s
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("cold-%d", s), gid, baseMS-100+int64(s), []byte("cold"))
	}
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(3), tbl.EvictedReadyPointerCount())

	// Keep 64 hot scopes resident in DRAM, each holding >= 2 items so claiming 1 leaves hub full at cap!
	tbl.coldPtrEvictionEnabled = false
	for s := uint32(1); s <= 64; s++ {
		ptr := makeScopedPointer(s, 1, 1)
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("hot-s%d-a", s), gid, baseMS-5000+int64(s), []byte("hot"))
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("hot-s%d-b", s), gid, baseMS-4000+int64(s), []byte("hot"))
	}
	require.Equal(t, 64, hub.Len())

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	seq := 0
	for step := 0; step < 300 && len(coldClaimed) < 3; step++ {
		require.LessOrEqual(t, hub.Len(), 64)
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{31},
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}))
		if sc, isCold := coldPtrToScope[resp.Pointer]; isCold {
			coldClaimed[sc] = true
			continue
		}
		// Hammer ReadyHub at cap with continuous earlier OnReadyEvent arrivals to scopes #1..#64
		// right after every claim (including right after active-claim rotation probes!).
		seq++
		enqueueReadyJob(t, tbl, resp.Pointer, fmt.Sprintf("hot-repl-%d", seq), gid, baseMS-6000, []byte("hot"))
		extraPtr := makeScopedPointer(uint32(step%64+1), 1, uint64(step%3+2))
		enqueueReadyJob(t, tbl, extraPtr, fmt.Sprintf("hot-earlier-%d", seq), gid, baseMS-7000, []byte("hot"))
	}

	require.NoError(t, hub.VerifyInvariants())
	for s := uint32(65); s <= 67; s++ {
		require.True(t, coldClaimed[s], "rotated cold scope #%d was starved by concurrent OnReadyEvent arrivals at cap", s)
	}
}

func TestReadyHubBounded_MaxEntriesOneEarlierEnqueuesDoNotStarveRotatedScope(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               1,
		MaxEntriesPerScope:       1,
		OverflowProbeInterval:    2,
		RotationDispatchInterval: 1,
	})
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      log,
		Clock:    clk,
		Observer: hub,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	pHot := makeScopedPointer(1, 1, 1)
	pLater := makeScopedPointer(2, 1, 1)

	enqueueReadyJob(t, tbl, pHot, "hot-init-1", gid, baseMS-1000, []byte("h"))
	enqueueReadyJob(t, tbl, pHot, "hot-init-2", gid, baseMS-900, []byte("h"))
	enqueueReadyJob(t, tbl, pLater, "later-target", gid, baseMS-10, []byte("l"))
	require.Equal(t, 1, hub.Len())
	require.True(t, hub.IsDRAMOverflowed())

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	claimedLater := false
	for step := 0; step < 64 && !claimedLater; step++ {
		require.LessOrEqual(t, hub.Len(), 1)
		resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{32},
		})
		require.NoError(t, cErr)
		require.Len(t, resp.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}))
		if resp.Pointer == pLater {
			claimedLater = true
			break
		}
		// Immediately inject an earlier-due enqueue into a resident hot scope
		// right after ClaimWork (and any active-claim probe) to try to evict pLater.
		pHotNext := makeScopedPointer(uint32(10+step%3), 1, 1)
		enqueueReadyJob(t, tbl, pHotNext, fmt.Sprintf("hot-flood-%d", step), gid, baseMS-2000-int64(step), []byte("h"))
	}

	require.True(t, claimedLater, "rotated later due scope was starved at MaxEntries=1 by continuous earlier enqueues")
	require.NoError(t, hub.VerifyInvariants())
}

func TestReadyHubBounded_HotDRAMRotationDoesNotStarveColdScope(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8802, true, func(o *TableOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    o.Clock,
			MaxEntries:               16,
			MaxEntriesPerScope:       4,
			OverflowProbeInterval:    4,
			RotationDispatchInterval: 2,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 2
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)

	// Evict cold scope #65 at later AtMS.
	pCold := makeScopedPointer(65, 1, 1)
	enqueueReadyJob(t, tbl, pCold, "cold-65", gid, baseMS-5, []byte("c"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.EvictedReadyPointerCount())

	// Populate 20 hot DRAM scopes (exceeding MaxEntries=16 -> dramOverflowed=true),
	// each holding >= 2 due items.
	tbl.coldPtrEvictionEnabled = false
	for s := uint32(1); s <= 20; s++ {
		ptr := makeScopedPointer(s, 1, 1)
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("dram-s%d-a", s), gid, baseMS-1000+int64(s), []byte("d"))
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("dram-s%d-b", s), gid, baseMS-900+int64(s), []byte("d"))
	}
	require.Equal(t, 16, hub.Len())
	require.True(t, hub.IsDRAMOverflowed())

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	claimedCold := false
	for step := 0; step < 120 && !claimedCold; step++ {
		require.LessOrEqual(t, hub.Len(), 16)
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{33},
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}))
		if resp.Pointer == pCold {
			claimedCold = true
			break
		}
		// Keep all 20 hot DRAM scopes continuously overflowed.
		enqueueReadyJob(t, tbl, resp.Pointer, fmt.Sprintf("dram-repl-%d", step), gid, baseMS-1000, []byte("d"))
	}

	require.True(t, claimedCold, "evicted cold scope #65 was starved by hot DRAM rotation saturation")
	require.NoError(t, hub.VerifyInvariants())
}

func TestReadyHubBounded_BoundedSyncResidentFairPerStripeSampling(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               32,
		MaxEntriesPerScope:       4,
		OverflowProbeInterval:    8,
		RotationDispatchInterval: 4,
	})
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      log,
		Clock:    clk,
		Observer: hub,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	// Engineer 1,100 resident pointers (>1,024 resident budget) all in stripe 0,
	// plus 1 earlier-due pointer in stripe 255!
	const skewedCount = 1100
	stripe0 := &tbl.stripes[0]
	stripe255 := &tbl.stripes[len(tbl.stripes)-1]
	stripe0Ptrs := make([]queue.PointerKey, 0, skewedCount)
	var stripe255Ptr queue.PointerKey
	var found255 bool
	for cand := uint64(1); len(stripe0Ptrs) < skewedCount || !found255; cand++ {
		ptr := makeScopedPointer(uint32(cand%400+1), 1, cand)
		st := tbl.stripeOf(ptr)
		if st == stripe0 && len(stripe0Ptrs) < skewedCount {
			stripe0Ptrs = append(stripe0Ptrs, ptr)
		} else if st == stripe255 && !found255 {
			stripe255Ptr = ptr
			found255 = true
		}
	}

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	for i, ptr := range stripe0Ptrs {
		enqueueReadyJob(t, tbl, ptr, fmt.Sprintf("s0-%d", i), gid, baseMS-500+int64(i%200), []byte("0"))
	}
	// Make stripe 255's pointer strictly earliest so fair per-stripe sampling admits it into hub immediately.
	enqueueReadyJob(t, tbl, stripe255Ptr, "s255-earliest", gid, baseMS-5000, []byte("255"))

	// Resync fresh bounded hub: stripe 0 must not exhaust the 1,024 budget before stripe 255 is sampled.
	freshHub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               32,
		MaxEntriesPerScope:       4,
		OverflowProbeInterval:    8,
		RotationDispatchInterval: 4,
	})
	defer freshHub.Close()
	tbl.observer = freshHub

	require.NoError(t, tbl.SyncReadyHubErr(freshHub))
	require.LessOrEqual(t, freshHub.Len(), 32)
	require.True(t, freshHub.IsDRAMOverflowed(), "bounded SyncReadyHubErr must mark dramOverflowed when stripe 0 exceeds per-stripe cap")
	require.NoError(t, freshHub.VerifyInvariants())

	freshHub.mu.Lock()
	_, has255 := freshHub.ready[stripe255Ptr]
	freshHub.mu.Unlock()
	require.True(t, has255, "stripe 255 must be sampled immediately despite >1,024 skewed pointers in stripe 0")

	// Drain 100% of all 1,101 resident pointers via ClaimWork.
	deps := ClaimWorkDeps{
		Hub:   freshHub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}
	totalWant := skewedCount + 1
	claimed := make(map[string]bool, totalWant)
	for len(claimed) < totalWant {
		require.LessOrEqual(t, freshHub.Len(), 32)
		resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{34},
		})
		require.NoError(t, cErr)
		require.Len(t, resp.Items, 1, "bounded sync drain stalled at %d/%d", len(claimed), totalWant)
		claimed[string(resp.Items[0].ItemID)] = true
		require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
			ItemIDHash: resp.Items[0].ItemIDHash,
			LeaseToken: resp.Items[0].LeaseToken,
		}))
	}
	require.Len(t, claimed, totalWant)
	require.True(t, claimed["s255-earliest"])
	require.NoError(t, freshHub.VerifyInvariants())
}

func TestReadyHubBounded_EvictedColdProvisionalDeltaAtMaxEntriesOne(t *testing.T) {
	for _, mode := range []string{"ConfirmLease", "ScavengeExpiry"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))

			// Leader + follower pair so follower replays OpClaim(Provisional=true) directly
			// onto an evicted cold pointer, creating an unhydrated provisional delta!
			leaderColdFS := sim.NewSimFS(sim.NewRand(8901))
			leaderColdFS.SetRequireAlignedIO(coldqueue.PageSize)
			leaderCQ, err := coldqueue.Open(coldqueue.Options{FS: leaderColdFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = leaderCQ.Close() }()
			leaderIdx := NewMemColdIndex()
			defer func() { _ = leaderIdx.Close() }()
			leaderLog := NewLocalLog()
			leader, err := NewTable(TableOptions{
				VShard:                  1,
				Log:                     leaderLog,
				Clock:                   clk,
				Cold:                    leaderCQ,
				ColdIndex:               leaderIdx,
				MaxKHot:                 2,
				MinKHot:                 0,
				AllowZeroMinKHot:        true,
				DefaultProvisionalTTLMS: 5000,
			})
			require.NoError(t, err)
			leaderLog.BindTable(leader)
			defer func() { _ = leader.Close() }()

			followerColdFS := sim.NewSimFS(sim.NewRand(8902))
			followerColdFS.SetRequireAlignedIO(coldqueue.PageSize)
			followerCQ, err := coldqueue.Open(coldqueue.Options{FS: followerColdFS, Clock: clk, SyncIO: true})
			require.NoError(t, err)
			defer func() { _ = followerCQ.Close() }()
			followerIdx := NewMemColdIndex()
			defer func() { _ = followerIdx.Close() }()
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:              clk,
				MaxEntries:         1,
				MaxEntriesPerScope: 1,
			})
			defer hub.Close()
			followerLog := NewLocalLog()
			follower, err := NewTable(TableOptions{
				VShard:                  1,
				Log:                     followerLog,
				Clock:                   clk,
				Cold:                    followerCQ,
				ColdIndex:               followerIdx,
				Observer:                hub,
				MaxKHot:                 2,
				MinKHot:                 0,
				AllowZeroMinKHot:        true,
				DefaultProvisionalTTLMS: 5000,
			})
			require.NoError(t, err)
			followerLog.BindTable(follower)
			defer func() { _ = follower.Close() }()

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)
			ptrA := makeScopedPointer(10, 1, 1)
			ptrB := makeScopedPointer(20, 1, 1)

			// Replicate 2 enqueues onto ptrA on both leader and follower, then evict both to cold.
			enq1, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrA, GroupID: gid, ItemID: []byte("cold-delta-1"), AtMS: baseMS - 1000, Payload: []byte("1"),
			})
			require.NoError(t, err)
			leader.SetPersistedCommitLSN(enq1.LSN)
			enq2, err := leader.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptrA, GroupID: gid, ItemID: []byte("cold-delta-2"), AtMS: baseMS - 900, Payload: []byte("2"),
			})
			require.NoError(t, err)
			leader.SetPersistedCommitLSN(enq2.LSN)

			for _, rec := range []struct {
				lsn     uint64
				id      string
				hash    queue.ItemKey
				atMS    int64
				payload []byte
			}{
				{enq1.LSN, "cold-delta-1", enq1.ItemIDHash, baseMS - 1000, []byte("1")},
				{enq2.LSN, "cold-delta-2", enq2.ItemIDHash, baseMS - 900, []byte("2")},
			} {
				raw := AppendMutations(nil, []Mutation{{
					Op: OpEnqueue, Pointer: ptrA, GroupID: gid, ItemIDHash: rec.hash,
					ItemID: []byte(rec.id), Payload: rec.payload, AtMS: rec.atMS, NowMS: baseMS,
				}})
				require.NoError(t, follower.AddReplicated(rec.lsn, raw))
				follower.AdvanceCommit(rec.lsn)
				require.NoError(t, follower.LastApplyError())
				follower.SetPersistedCommitLSN(rec.lsn)
			}

			require.NoError(t, leader.spillForArenaHeadroom())
			require.NoError(t, follower.spillForArenaHeadroom())
			require.Equal(t, int64(1), follower.EvictedReadyPointerCount())

			// Leader claims item 1 provisionally; follower replays OpClaim(Provisional=true)
			// onto evicted ptrA, creating an unhydrated provisional delta!
			provResp, err := leader.ClaimBatch(ctx, queue.ClaimBatchReq{
				Pointer: ptrA, MaxItems: 1, Provisional: true, LeaseTTLMS: 5000, OwnerID: [16]byte{1},
			})
			require.NoError(t, err)
			require.Len(t, provResp.Items, 1)
			ci := provResp.Items[0]
			claimLSN := leader.AppliedLSN()

			claimRaw := AppendMutations(nil, []Mutation{{
				Op: OpClaim, Pointer: ptrA, GroupID: ci.GroupID, ItemIDHash: ci.ItemIDHash,
				ItemID: ci.ItemID, Payload: ci.Payload, AtMS: ci.AtMS, EnqueueLSN: ci.EnqueueLSN,
				ExpectedMutLSN: ci.EnqueueLSN, LeaseToken: ci.LeaseToken, LeaseExpiresAt: ci.LeaseExpiresAtMS,
				Provisional: true, OwnerID: [16]byte{1}, NowMS: baseMS,
			}})
			require.NoError(t, follower.AddReplicated(claimLSN, claimRaw))
			follower.AdvanceCommit(claimLSN)
			require.NoError(t, follower.LastApplyError())
			follower.SetPersistedCommitLSN(claimLSN)
			followerLog.SetBaseLSN(claimLSN)
			require.Equal(t, int64(1), follower.unhydratedDeltaCount.Load(), "ptrA must remain an unhydrated provisional delta")
			require.Equal(t, int64(1), follower.EvictedReadyPointerCount())

			// Promote follower (SyncReadyHubErr seeds ptrA as AwaitingConfirm=true).
			require.NoError(t, follower.SyncReadyHubErr(hub))
			require.True(t, hub.IsAwaitingConfirm(ptrA))
			require.Equal(t, 1, hub.Len())

			// Enqueue claimable ptrB -> evicts deferred ptrA from ReadyHub at MaxEntries=1!
			enqueueReadyJob(t, follower, ptrB, "claimable-b", gid, baseMS-50, []byte("b"))
			require.Equal(t, 1, hub.Len())
			require.False(t, hub.IsAwaitingConfirm(ptrA))

			deps := ClaimWorkDeps{
				Hub:   hub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(follower)
				},
			}
			// Claim and ack ptrB so ReadyHub becomes empty while ptrA stays an evicted unhydrated provisional delta.
			bResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{MaxItems: 1, OwnerID: [16]byte{2}})
			require.NoError(t, err)
			require.Equal(t, ptrB, bResp.Pointer)
			require.NoError(t, follower.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: bResp.Items[0].ItemIDHash, LeaseToken: bResp.Items[0].LeaseToken,
			}))
			require.Equal(t, 0, hub.Len())

			// Rediscover ptrA via ProbeOverflowIntoHub: MUST preserve AwaitingConfirm=true!
			probeRes, err := follower.ProbeOverflowIntoHub(hub, baseMS, 0, false)
			require.NoError(t, err)
			require.Equal(t, 0, probeRes.FoundDue)
			require.True(t, probeRes.HasNextConfirmWake)
			require.Equal(t, ci.LeaseExpiresAtMS, probeRes.NextConfirmWakeAtMS)
			require.True(t, hub.IsAwaitingConfirm(ptrA))

			// Non-blocking ClaimWork must not rush ptrA while awaiting confirmation.
			emptyResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{MaxItems: 1, OwnerID: [16]byte{3}})
			require.NoError(t, err)
			require.Empty(t, emptyResp.Items)

			if mode == "ConfirmLease" {
				require.NoError(t, follower.ConfirmLease(ctx, queue.ConfirmLeaseReq{
					ItemIDHash: ci.ItemIDHash, LeaseToken: ci.LeaseToken, LeaseTTLMS: 30000,
				}))
				// ConfirmLease on unhydrated delta must immediately unblock ptrA for ClaimWork!
				resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{MaxItems: 1, OwnerID: [16]byte{4}})
				require.NoError(t, cErr)
				require.Len(t, resp.Items, 1)
				require.Equal(t, ptrA, resp.Pointer)
				require.Equal(t, "cold-delta-2", string(resp.Items[0].ItemID))
			} else {
				clk.Advance(5000 * time.Millisecond)
				scavResp, sErr := follower.Scavenge(ctx, queue.ScavengeReq{MaxItems: 16})
				require.NoError(t, sErr)
				require.Equal(t, 1, scavResp.Requeued)

				got := make(map[string]bool, 2)
				for len(got) < 2 {
					resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{MaxItems: 1, OwnerID: [16]byte{5}})
					require.NoError(t, cErr)
					require.Len(t, resp.Items, 1)
					got[string(resp.Items[0].ItemID)] = true
					require.NoError(t, follower.AckLease(ctx, queue.AckLeaseReq{
						ItemIDHash: resp.Items[0].ItemIDHash, LeaseToken: resp.Items[0].LeaseToken,
					}))
				}
				require.True(t, got["cold-delta-1"])
				require.True(t, got["cold-delta-2"])
			}
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

func TestReadyHubBounded_DelayedProbeDoesNotRedeferConfirmedPointer(t *testing.T) {
	ctx := context.Background()
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:              clk,
		MaxEntries:         4,
		MaxEntriesPerScope: 4,
	})
	defer hub.Close()

	log := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:                  1,
		Log:                     log,
		Clock:                   clk,
		Observer:                hub,
		DefaultProvisionalTTLMS: 5000,
	})
	require.NoError(t, err)
	log.BindTable(tbl)
	defer func() { _ = tbl.Close() }()

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	ptrA := makeScopedPointer(10, 1, 1)
	enqueueReadyJob(t, tbl, ptrA, "p-1", gid, baseMS-500, []byte("1"))
	enqueueReadyJob(t, tbl, ptrA, "p-2", gid, baseMS-400, []byte("2"))

	deps := ClaimWorkDeps{
		Hub:   hub,
		Clock: clk,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
	}

	// 1. Provisional claim puts ptrA into AwaitingConfirm=true.
	provResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		OwnerID:     [16]byte{41},
	})
	require.NoError(t, err)
	require.Len(t, provResp.Items, 1)
	require.True(t, hub.IsAwaitingConfirm(ptrA))

	// 2. Simulate a probe snapshotting ptrA's deferred state under st.mu BEFORE ConfirmLease.
	st := tbl.stripeOf(ptrA)
	st.mu.Lock()
	ps := st.ptrs[ptrA]
	require.NotNil(t, ps)
	staleEvent := queue.ReadyEvent{
		Kind:                    queue.ReadyEventReady,
		Pointer:                 ptrA,
		MinAtMS:                 baseMS - 400,
		Count:                   ps.backlog(),
		Priority:                tbl.scopeCtrl.ResolvePriority(ptrA),
		ProvisionalCount:        ps.provisionalCount,
		AwaitingConfirm:         true,
		ProvisionalLeaseUntilMS: ps.provisionalLeaseUntilMS,
		EventSeq:                ps.readyEventSeq,
	}
	st.mu.Unlock()

	// 3. ConfirmLease commits and moves ptrA to selectable in ReadyHub (bumping authSeq).
	require.NoError(t, tbl.ConfirmLease(ctx, queue.ConfirmLeaseReq{
		ItemIDHash: provResp.Items[0].ItemIDHash,
		LeaseToken: provResp.Items[0].LeaseToken,
		LeaseTTLMS: 30000,
	}))
	require.False(t, hub.IsAwaitingConfirm(ptrA))

	// 4. Delayed probe now delivers its stale AwaitingConfirm=true snapshot into SeedOverflowReady:
	//    ReadyHub MUST reject it and keep ptrA selectable!
	hub.SeedOverflowReady([]queue.ReadyEvent{staleEvent}, false, baseMS)
	require.False(t, hub.IsAwaitingConfirm(ptrA), "delayed stale probe must never re-defer a confirmed selectable pointer")
	require.NoError(t, hub.VerifyInvariants())

	// 5. Immediate ClaimWork claims the remaining item on ptrA without waiting for the old deadline.
	nextResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  0,
		OwnerID:  [16]byte{42},
	})
	require.NoError(t, err)
	require.Len(t, nextResp.Items, 1)
	require.Equal(t, "p-2", string(nextResp.Items[0].ItemID))
}

func TestReadyHubBounded_ExpiredUnscavengedDeferralBehindFutureItemAtMaxEntriesOne(t *testing.T) {
	for _, lookaheadMS := range []int64{0, 500} {
		t.Run(fmt.Sprintf("Lookahead_%dms", lookaheadMS), func(t *testing.T) {
			ctx := context.Background()
			clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:              clk,
				MaxEntries:         1,
				MaxEntriesPerScope: 1,
			})
			defer hub.Close()

			log := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:                  1,
				Log:                     log,
				Clock:                   clk,
				Observer:                hub,
				DefaultProvisionalTTLMS: 1000,
			})
			require.NoError(t, err)
			log.BindTable(tbl)
			defer func() { _ = tbl.Close() }()

			baseMS := clk.NowMS()
			gid := makeULIDGroupID(baseMS, 1)
			ptrA := makeScopedPointer(10, 1, 1)
			ptrFuture := makeScopedPointer(20, 1, 1)

			// 1. Enqueue 2 due items on ptrA and claim 1 provisionally (deadline = baseMS + 1000ms).
			enqueueReadyJob(t, tbl, ptrA, "exp-prov-1", gid, baseMS-500, []byte("1"))
			enqueueReadyJob(t, tbl, ptrA, "exp-due-2", gid, baseMS-400, []byte("2"))

			deps := ClaimWorkDeps{
				Hub:   hub,
				Clock: clk,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
			}
			provResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems:    1,
				Provisional: true,
				LeaseTTLMS:  1000,
				OwnerID:     [16]byte{51},
			})
			require.NoError(t, err)
			require.Len(t, provResp.Items, 1)
			require.True(t, hub.IsAwaitingConfirm(ptrA))

			// 2. Enqueue a future item (now + 2s, within L0ImmediateHorizonMS so it enters
			//    HeadWindow and ReadyHub immediately): claimable entry evicts deferred ptrA from MaxEntries=1!
			enqueueReadyJob(t, tbl, ptrFuture, "future-slot0", gid, baseMS+2000, []byte("f"))
			require.Equal(t, 1, hub.Len())
			require.False(t, hub.IsAwaitingConfirm(ptrA))

			// 3. Before expiry (at +600ms, even with LookaheadMS=500ms -> cutoff=1100ms > 1000ms),
			//    provisional lease is NOT yet expired at nowMS, so ClaimWork must return empty.
			clk.Advance(600 * time.Millisecond)
			earlyResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems:    1,
				LookaheadMS: lookaheadMS,
				MaxWait:     0,
				OwnerID:     [16]byte{52},
			})
			require.NoError(t, err)
			require.Empty(t, earlyResp.Items, "unexpired provisional lease must not become claimable via LookaheadMS")

			// 4. Advance past provisional deadline (+500ms -> nowMS = baseMS+1100ms > 1000ms) WITHOUT
			//    running Scavenge: ProbeOverflowIntoHub must treat the expired provisional lease as
			//    claimable, evict ptrFuture from slot 0, and claim exp-due-2 immediately!
			clk.Advance(500 * time.Millisecond)
			claimResp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems:    1,
				LookaheadMS: lookaheadMS,
				MaxWait:     0,
				OwnerID:     [16]byte{53},
			})
			require.NoError(t, err)
			require.Len(t, claimResp.Items, 1, "expired unscavenged deferral must be rediscovered as claimable behind future slot 0")
			require.Equal(t, ptrA, claimResp.Pointer)
			require.Equal(t, "exp-due-2", string(claimResp.Items[0].ItemID))
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

func TestBoundedReadyHub_PickSelectableVictimLargeHubScaling(t *testing.T) {
	clk := sim.NewSimClock(time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	const capEntries = 4096
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                    clk,
		MaxEntries:               capEntries,
		MaxEntriesPerScope:       4,
		OverflowProbeInterval:    8,
		RotationDispatchInterval: 4,
	})
	defer hub.Close()

	baseMS := clk.NowMS()
	for s := uint32(1); s <= capEntries; s++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(s, 1, 1),
			MinAtMS: baseMS - 10_000 + int64(s),
			Count:   1,
		})
	}
	require.Equal(t, capEntries, hub.Len())
	require.NoError(t, hub.VerifyInvariants())

	// Seed rotating candidates up to RotationQueueCap and interleave earlier OnReadyEvent
	// arrivals + rotating probes across a full 4,096-entry hub.
	rotCap := hub.RotationQueueCap()
	require.Equal(t, 8, rotCap)
	rotPtrs := make([]queue.PointerKey, 0, rotCap)
	for i := 0; i < rotCap; i++ {
		p := makeScopedPointer(uint32(100_000+i), 1, 1)
		rotPtrs = append(rotPtrs, p)
		seeded := hub.SeedOverflowReady([]queue.ReadyEvent{{
			Kind:    queue.ReadyEventReady,
			Pointer: p,
			MinAtMS: baseMS,
			Count:   1,
		}}, true, baseMS)
		require.Equal(t, 1, seeded)
	}
	require.Equal(t, capEntries, hub.Len())

	// Flood 256 earlier OnReadyEvent arrivals at global cap: every queued rotation entry
	// must survive unprotected non-rotating arrivals in O(log N) per event.
	for i := 0; i < 256; i++ {
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(uint32(200_000+i), 1, 1),
			MinAtMS: baseMS - 50_000 - int64(i),
			Count:   1,
		})
	}
	require.Equal(t, capEntries, hub.Len())
	require.NoError(t, hub.VerifyInvariants())

	hub.mu.Lock()
	for _, rp := range rotPtrs {
		e, ok := hub.ready[rp]
		require.True(t, ok, "queued rotation entry must not be evicted by earlier OnReadyEvent arrivals")
		require.True(t, e.inRotationQueue)
	}
	hub.mu.Unlock()
}

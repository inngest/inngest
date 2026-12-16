package engine

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func TestReadyHub_CapRejectNoProbeStormWhenDueWorkExists(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	t.Run("AtGlobalCap", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                 clk,
			TopN:                  64,
			ScopeCap:              4,
			MaxEntries:            4,
			OverflowProbeInterval: 1000, // disable rotating probes for this test
		})
		defer hub.Close()

		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      ll,
			Clock:    clk,
			Observer: hub,
		})
		require.NoError(t, err)
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)
		tbl.SyncReadyHub(hub)

		deps := ClaimWorkDeps{
			Clock: clk,
			Hub:   hub,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
			Margin: -1,
		}

		nowMS := clk.NowMS()
		// Seed 4 due pointers (filling global cap) and prime SelectNext so
		// hasCutoff=true and dueTree.groups is populated.
		for i := 1; i <= 4; i++ {
			ptr := makeScopedPointer(uint32(i), 1, 1)
			for j := 1; j <= 3; j++ {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte(fmt.Sprintf("base-%d-%d", i, j)),
					AtMS:    nowMS - 1000 + int64(i*10+j),
				})
				require.NoError(t, err)
			}
		}
		_, _, _, _, ok := hub.SelectNext(nowMS, 0)
		require.True(t, ok)

		// First cap-reject transitions overflowed false -> true (bumps externalGen once).
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makeScopedPointer(100, 1, 1),
			ItemID:  []byte("first-overflow"),
			AtMS:    nowMS - 500,
		})
		require.NoError(t, err)
		require.True(t, hub.IsOverflowed())
		require.True(t, hub.HasUrgentExternalProbe())

		// Run one ClaimWork to clear the initial urgent externalGen transition.
		resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
		require.NoError(t, err)
		require.Len(t, resp.Items, 1)
		require.False(t, hub.HasUrgentExternalProbe())

		// Now enqueue 50 more due pointers (all later than the 4 resident pointers)
		// so every single one hits the atGlobalCap reject branch while hub has due work.
		extGenBefore := hub.ExternalGen()
		evictGenBefore := hub.OverflowEvictGen()
		probesBefore := hub.extProbeExecs.Load()

		for i := 101; i <= 150; i++ {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: makeScopedPointer(uint32(i), 1, 1),
				ItemID:  []byte(fmt.Sprintf("overflow-due-%d", i)),
				AtMS:    nowMS - 400 + int64(i-100),
			})
			require.NoError(t, err)
		}

		require.Equal(t, extGenBefore, hub.ExternalGen(),
			"cap-rejects while already overflowed with due work must not bump externalGen")
		require.False(t, hub.HasUrgentExternalProbe())
		require.Greater(t, hub.OverflowEvictGen(), evictGenBefore,
			"cap-rejects must still bump overflowEvictGen to invalidate lastEmptyExtProbe")
		require.True(t, hub.HasPendingExternalProbeAt(nowMS, 0),
			"nextExternalProbeAtMS wake hint must still be recorded")

		// Both RunClaimWork and TryClaimWorkOnce must skip pre-SelectNext external
		// probes while ReadyHub still has due work.
		for i := 0; i < 4; i++ {
			r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				OwnerID:  [16]byte{byte(i + 2)},
			})
			require.NoError(t, cErr)
			require.Len(t, r.Items, 1)
		}
		for i := 0; i < 4; i++ {
			tr, cErr := TryClaimWorkOnce(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				OwnerID:  [16]byte{byte(i + 10)},
			})
			require.NoError(t, cErr)
			require.Len(t, tr.Resp.Items, 1)
		}
		require.Equal(t, probesBefore, hub.extProbeExecs.Load(),
			"pre-SelectNext external probes must not run while ReadyHub has due work and !HasUrgentExternalProbe")

		// Verify all remaining overflowed items are still discovered and drained cleanly
		// once resident due entries run dry.
		claimed := 9 // 1 initial + 4 RunClaimWork + 4 TryClaimWorkOnce
		totalEnqueued := 4*3 + 1 + 50
		for claimed < totalEnqueued {
			r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				OwnerID:  [16]byte{99},
			})
			require.NoError(t, cErr)
			require.Len(t, r.Items, 1, "stopped early after claiming %d/%d items", claimed, totalEnqueued)
			require.NoError(t, tbl.AckLease(ctx, queue.AckLeaseReq{
				ItemIDHash: r.Items[0].ItemIDHash,
				LeaseToken: r.Items[0].LeaseToken,
			}))
			claimed++
		}
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("AtScopeCap_NoisyNeighbor", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                 clk,
			TopN:                  64,
			ScopeCap:              4,
			MaxEntries:            16,
			MaxEntriesPerScope:    2,
			OverflowProbeInterval: 1000,
		})
		defer hub.Close()

		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{
			VShard:   1,
			Log:      ll,
			Clock:    clk,
			Observer: hub,
		})
		require.NoError(t, err)
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)
		tbl.SyncReadyHub(hub)

		deps := ClaimWorkDeps{
			Clock: clk,
			Hub:   hub,
			WithTable: func(fn func(*Table) error) error {
				return fn(tbl)
			},
			Margin: -1,
		}

		nowMS := clk.NowMS()
		// Fill scope 1 to its per-scope cap (2) and also give scope 2 due work.
		for k := uint64(1); k <= 2; k++ {
			for j := 1; j <= 3; j++ {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: makeScopedPointer(1, 1, k),
					ItemID:  []byte(fmt.Sprintf("s1-p%d-i%d", k, j)),
					AtMS:    nowMS - 1000 + int64(k*10+uint64(j)),
				})
				require.NoError(t, err)
			}
		}
		for k := uint64(1); k <= 2; k++ {
			for j := 1; j <= 3; j++ {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: makeScopedPointer(2, 1, k),
					ItemID:  []byte(fmt.Sprintf("s2-p%d-i%d", k, j)),
					AtMS:    nowMS - 900 + int64(k*10+uint64(j)),
				})
				require.NoError(t, err)
			}
		}
		_, _, _, _, ok := hub.SelectNext(nowMS, 0)
		require.True(t, ok)

		// First noisy-neighbor cap-reject transitions overflowed false -> true.
		_, err = tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: makeScopedPointer(1, 1, 3),
			ItemID:  []byte("s1-overflow-init"),
			AtMS:    nowMS - 500,
		})
		require.NoError(t, err)
		require.True(t, hub.IsOverflowed())
		hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS-500, true)
		require.False(t, hub.HasUrgentExternalProbe())

		extGenBefore := hub.ExternalGen()
		evictGenBefore := hub.OverflowEvictGen()
		probesBefore := hub.extProbeExecs.Load()

		// Blast 50 more pointers into noisy scope 1 (hitting atScopeCap).
		for k := uint64(4); k <= 53; k++ {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: makeScopedPointer(1, 1, k),
				ItemID:  []byte(fmt.Sprintf("s1-noisy-%d", k)),
				AtMS:    nowMS - 400 + int64(k),
			})
			require.NoError(t, err)
		}

		require.Equal(t, extGenBefore, hub.ExternalGen(),
			"atScopeCap rejects while hub globally has due work must not bump externalGen")
		require.False(t, hub.HasUrgentExternalProbe())
		require.Greater(t, hub.OverflowEvictGen(), evictGenBefore)

		for i := 0; i < 4; i++ {
			r, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				OwnerID:  [16]byte{byte(i + 20)},
			})
			require.NoError(t, cErr)
			require.Len(t, r.Items, 1)
		}
		for i := 0; i < 4; i++ {
			tr, cErr := TryClaimWorkOnce(ctx, deps, queue.ClaimWorkReq{
				MaxItems: 1,
				OwnerID:  [16]byte{byte(i + 30)},
			})
			require.NoError(t, cErr)
			require.Len(t, tr.Resp.Items, 1)
		}
		require.Equal(t, probesBefore, hub.extProbeExecs.Load(),
			"noisy-neighbor atScopeCap rejects must not trigger pre-SelectNext extProbeExecs")
		require.NoError(t, hub.VerifyInvariants())
	})
}

func TestReadyHub_CapRejectWakesWhenZeroDueWorkOrParkedWaiter(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 12, 10, 0, 0, time.UTC)

	t.Run("FutureOnlyEntries_AlreadyOverflowed", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:              clk,
			MaxEntries:         2,
			MaxEntriesPerScope: 2,
		})
		defer hub.Close()

		var sinkWakes atomic.Int64
		hub.SetWakeSink(func(wake int) {
			if wake != 0 {
				sinkWakes.Add(1)
			}
		})

		nowMS := clk.NowMS()
		// Fill hub with 2 future entries and run SelectNext so hasCutoff=true and dueTree is empty.
		for i := 1; i <= 2; i++ {
			hub.OnReadyEvent(queue.ReadyEvent{
				Kind:    queue.ReadyEventReady,
				Pointer: makeScopedPointer(uint32(i), 1, 1),
				MinAtMS: nowMS + 1000 + int64(i*100),
				Count:   1,
			})
		}
		_, _, _, _, ok := hub.SelectNext(nowMS, 0)
		require.False(t, ok)

		// First cap-reject sets overflowed=true; clear urgent flag.
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(3, 1, 1),
			MinAtMS: nowMS + 5000,
			Count:   1,
		})
		require.True(t, hub.IsOverflowed())
		hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS+5000, true)

		extBefore := hub.ExternalGen()
		wakesBefore := sinkWakes.Load()

		// Subsequent cap-reject while hub has 0 due groups MUST still bump externalGen and wake sink.
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(4, 1, 1),
			MinAtMS: nowMS + 6000,
			Count:   1,
		})
		require.Greater(t, hub.ExternalGen(), extBefore,
			"cap-reject with 0 due groups must still bump externalGen even when already overflowed")
		require.True(t, hub.HasUrgentExternalProbe())
		require.Greater(t, sinkWakes.Load(), wakesBefore,
			"cap-reject with 0 due groups must still notify wakeSink for ClaimWorkNode waiters")
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("ParkedWaiter_WhileAlreadyOverflowed", func(t *testing.T) {
		for _, capKind := range []string{"AtGlobalCap", "AtScopeCap"} {
			t.Run(capKind, func(t *testing.T) {
				clk := sim.NewSimClock(baseTime)
				maxGlobal := 2
				maxScope := 2
				if capKind == "AtScopeCap" {
					maxGlobal = 8
					maxScope = 1
				}
				hub := NewReadyHubWithOptions(ReadyHubOptions{
					Clock:              clk,
					MaxEntries:         maxGlobal,
					MaxEntriesPerScope: maxScope,
				})
				defer hub.Close()

				nowMS := clk.NowMS()
				// Populate future entries so waiter can park cleanly.
				if capKind == "AtGlobalCap" {
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(1, 1, 1), MinAtMS: nowMS + 1000, Count: 1})
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(2, 1, 1), MinAtMS: nowMS + 1100, Count: 1})
					// Already overflowed before waiter parks.
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(3, 1, 1), MinAtMS: nowMS + 2000, Count: 1})
				} else {
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(1, 1, 1), MinAtMS: nowMS + 1000, Count: 1})
					hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(1, 1, 2), MinAtMS: nowMS + 2000, Count: 1})
				}
				require.True(t, hub.IsOverflowed())
				hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS+2000, true)

				extBefore := hub.ExternalGen()
				waitErrCh := make(chan error, 1)
				go func() {
					waitErrCh <- hub.WaitForReadyWithAbortAtGen(
						context.Background(), nil, nowMS, 0, nowMS+10_000, 5*time.Second, extBefore,
					)
				}()
				waitForHubWaiters(t, hub, 1)

				// Cap-reject another pointer while already overflowed with a parked waiter.
				var rejPtr queue.PointerKey
				if capKind == "AtGlobalCap" {
					rejPtr = makeScopedPointer(4, 1, 1)
				} else {
					rejPtr = makeScopedPointer(1, 1, 3)
				}
				hub.OnReadyEvent(queue.ReadyEvent{
					Kind:    queue.ReadyEventReady,
					Pointer: rejPtr,
					MinAtMS: nowMS + 3000,
					Count:   1,
				})

				require.Greater(t, hub.ExternalGen(), extBefore)
				select {
				case err := <-waitErrCh:
					require.NoError(t, err, "parked waiter must wake on cap-reject")
				case <-time.After(2 * time.Second):
					t.Fatal("parked waiter was not woken on cap-reject")
				}
				require.NoError(t, hub.VerifyInvariants())
			})
		}
	})
}

func TestReadyHub_RotLenAtomicAndNeedsRotateProbeInvariants(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 12, 20, 0, 0, time.UTC)

	for _, tc := range []struct {
		name       string
		maxEntries int
		wantRotCap int
	}{
		{name: "Unbounded", maxEntries: 0, wantRotCap: 32},
		{name: "MaxEntries1", maxEntries: 1, wantRotCap: 1},
		{name: "MaxEntries16", maxEntries: 16, wantRotCap: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := sim.NewSimClock(baseTime)
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:                    clk,
				MaxEntries:               tc.maxEntries,
				RotationDispatchInterval: 2,
			})
			defer hub.Close()

			nowMS := clk.NowMS()
			require.Equal(t, tc.wantRotCap, hub.RotationQueueCap())
			require.True(t, hub.NeedsRotateProbe())
			require.NoError(t, hub.VerifyInvariants())

			events := make([]queue.ReadyEvent, tc.wantRotCap)
			for i := 0; i < tc.wantRotCap; i++ {
				events[i] = queue.ReadyEvent{
					Kind:    queue.ReadyEventReady,
					Pointer: makeScopedPointer(uint32(i+1), 1, 1),
					MinAtMS: nowMS,
					Count:   1,
				}
			}
			seeded := hub.SeedOverflowReady(events, true, nowMS)
			require.Equal(t, tc.wantRotCap, seeded)
			require.False(t, hub.NeedsRotateProbe(), "full rotation queue must report NeedsRotateProbe=false")
			require.Equal(t, int32(tc.wantRotCap), hub.rotLenAtomic.Load())
			require.NoError(t, hub.VerifyInvariants())

			// White-box check: VerifyInvariants MUST detect rotLenAtomic drift.
			hub.rotLenAtomic.Store(int32(tc.wantRotCap + 1))
			require.Error(t, hub.VerifyInvariants(), "VerifyInvariants must catch rotLenAtomic mismatch")
			hub.rotLenAtomic.Store(int32(tc.wantRotCap))
			require.NoError(t, hub.VerifyInvariants())

			// SelectNext pops a rotation entry, reopening NeedsRotateProbe.
			_, _, _, _, ok := hub.SelectNext(nowMS, 0)
			require.True(t, ok)
			require.True(t, hub.NeedsRotateProbe())
			require.NoError(t, hub.VerifyInvariants())

			// Shrinking limits trims rotation queue and keeps rotLenAtomic in sync.
			if tc.maxEntries == 0 || tc.maxEntries > 4 {
				hub.SetLimits(4, 0)
				require.Equal(t, 1, hub.RotationQueueCap())
				require.NoError(t, hub.VerifyInvariants())
			}
		})
	}
}

func TestClaimWork_InlineRotateProbeSingleflight(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 12, 30, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                 clk,
		TopN:                  64,
		ScopeCap:              4,
		MaxEntries:            8,
		OverflowProbeInterval: 1, // trigger rotating probe on every eligible claim
	})
	defer hub.Close()

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      ll,
		Clock:    clk,
		Observer: hub,
	})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)
	tbl.SyncReadyHub(hub)

	nowMS := clk.NowMS()
	// Enqueue 24 due pointers across distinct scopes (10 items each) so hub
	// overflows and concurrent callers always have claimable items.
	for i := 1; i <= 24; i++ {
		ptr := makeScopedPointer(uint32(i), 1, 1)
		for j := 1; j <= 10; j++ {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("sf-rot-%d-%d", i, j)),
				AtMS:    nowMS - 500 + int64(i*10+j),
			})
			require.NoError(t, err)
		}
	}
	require.True(t, hub.IsOverflowed())
	// Prime SelectNext and clear initial urgent externalGen so callers go straight to ClaimBatch.
	_, _, _, _, ok := hub.SelectNext(nowMS, 0)
	require.True(t, ok)
	hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS-500, true)

	var (
		leaderWithTableCalls     atomic.Int32
		concurrentWithTableCalls atomic.Int32
		leaderEntered            = make(chan struct{})
		releaseLeader            = make(chan struct{})
	)

	leaderDeps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			callN := leaderWithTableCalls.Add(1)
			// Call 1 is ClaimBatch; Call 2 is the separate inline rotating probe
			// WithTable call (entered only after TryBeginInlineRotateProbe succeeded).
			if callN == 2 {
				require.True(t, hub.rotProbeInFlight.Load())
				close(leaderEntered)
				<-releaseLeader
			}
			return fn(tbl)
		},
		Margin: -1,
		// TriggerRotateProbe intentionally nil -> exercises single-flight inline fallback.
	}

	concurrentDeps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			concurrentWithTableCalls.Add(1)
			return fn(tbl)
		},
		Margin: -1,
	}

	// Start leader claim: it claims an item, acquires TryBeginInlineRotateProbe,
	// and blocks inside the rotating probe WithTable call.
	leaderDone := make(chan error, 1)
	go func() {
		r, cErr := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
		if cErr == nil && len(r.Items) != 1 {
			cErr = fmt.Errorf("expected 1 claimed item, got %d", len(r.Items))
		}
		leaderDone <- cErr
	}()

	select {
	case <-leaderEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not enter inline rotating probe")
	}

	// While leader's inline rotating probe is in-flight, 6 concurrent callers
	// (3 RunClaimWork + 3 TryClaimWorkOnce) must claim items and return IMMEDIATELY
	// without running duplicate rotating probes or blocking on the leader.
	var concurrentWG sync.WaitGroup
	concurrentErrs := make(chan error, 6)
	for i := 0; i < 3; i++ {
		concurrentWG.Add(1)
		go func(idx int) {
			defer concurrentWG.Done()
			r, cErr := RunClaimWork(ctx, concurrentDeps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  time.Second,
				OwnerID:  [16]byte{byte(idx + 2)},
			})
			if cErr == nil && len(r.Items) != 1 {
				cErr = fmt.Errorf("RunClaimWork %d expected 1 item, got %d", idx, len(r.Items))
			}
			concurrentErrs <- cErr
		}(i)
	}
	for i := 0; i < 3; i++ {
		concurrentWG.Add(1)
		go func(idx int) {
			defer concurrentWG.Done()
			tr, cErr := TryClaimWorkOnce(ctx, concurrentDeps, queue.ClaimWorkReq{
				MaxItems: 1,
				OwnerID:  [16]byte{byte(idx + 10)},
			})
			if cErr == nil && len(tr.Resp.Items) != 1 {
				cErr = fmt.Errorf("TryClaimWorkOnce %d expected 1 item, got %d", idx, len(tr.Resp.Items))
			}
			concurrentErrs <- cErr
		}(i)
	}

	doneAll := make(chan struct{})
	go func() {
		concurrentWG.Wait()
		close(doneAll)
	}()
	select {
	case <-doneAll:
	case <-time.After(2 * time.Second):
		t.Fatal("concurrent callers blocked while inline rotating probe was in-flight")
	}
	close(concurrentErrs)
	for err := range concurrentErrs {
		require.NoError(t, err)
	}

	// While leader is still blocked before ProbeOverflowIntoHub, no concurrent
	// caller could have run a rotating probe (rotLenAtomic remains 0 and
	// rotProbeInFlight stays true).
	require.True(t, hub.rotProbeInFlight.Load())
	require.Equal(t, int32(0), hub.rotLenAtomic.Load(),
		"concurrent callers must skip duplicate inline rotating probes while one is in-flight")
	require.Equal(t, int32(2), leaderWithTableCalls.Load(),
		"leader must execute ClaimBatch + 1 inline rotating probe")
	require.GreaterOrEqual(t, concurrentWithTableCalls.Load(), int32(6))

	close(releaseLeader)
	require.NoError(t, <-leaderDone)
	require.False(t, hub.rotProbeInFlight.Load())
	require.Greater(t, hub.rotLenAtomic.Load(), int32(0),
		"leader's inline rotating probe should seed rotation candidates once released")
	require.NoError(t, hub.VerifyInvariants())
}

func TestClaimWork_AsyncTriggerRotateProbeNonBlocking(t *testing.T) {
	for _, mode := range []string{"RunClaimWork", "TryClaimWorkOnce"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			baseTime := time.Date(2026, 12, 16, 12, 40, 0, 0, time.UTC)
			clk := sim.NewSimClock(baseTime)
			hub := NewReadyHubWithOptions(ReadyHubOptions{
				Clock:                 clk,
				TopN:                  64,
				ScopeCap:              4,
				MaxEntries:            4,
				OverflowProbeInterval: 1,
			})
			defer hub.Close()

			ll := NewLocalLog()
			tbl, err := NewTable(TableOptions{
				VShard:   1,
				Log:      ll,
				Clock:    clk,
				Observer: hub,
			})
			require.NoError(t, err)
			defer func() { _ = tbl.Close() }()
			ll.BindTable(tbl)
			tbl.SyncReadyHub(hub)

			nowMS := clk.NowMS()
			for i := 1; i <= 12; i++ {
				_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: makeScopedPointer(uint32(i), 1, 1),
					ItemID:  []byte(fmt.Sprintf("async-rot-%d", i)),
					AtMS:    nowMS - 200 + int64(i*10),
				})
				require.NoError(t, err)
			}
			require.True(t, hub.IsOverflowed())
			_, _, _, _, ok := hub.SelectNext(nowMS, 0)
			require.True(t, ok)
			hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS-200, true)

			probeStarted := make(chan struct{})
			releaseProbe := make(chan struct{})
			probeDone := make(chan struct{})
			var triggered atomic.Int32
			var gotNowMS, gotLookaheadMS atomic.Int64

			deps := ClaimWorkDeps{
				Clock: clk,
				Hub:   hub,
				WithTable: func(fn func(*Table) error) error {
					return fn(tbl)
				},
				Margin: -1,
				TriggerRotateProbe: func(pNowMS, pLookaheadMS int64) {
					if triggered.Add(1) == 1 {
						gotNowMS.Store(pNowMS)
						gotLookaheadMS.Store(pLookaheadMS)
						go func() {
							defer close(probeDone)
							close(probeStarted)
							<-releaseProbe
							_, _ = tbl.ProbeOverflowIntoHub(hub, pNowMS, pLookaheadMS, true)
						}()
					}
				},
			}

			// Claim must return immediately EVEN THOUGH ProbeOverflowIntoHub is blocked on releaseProbe!
			const wantLookahead int64 = 250
			if mode == "RunClaimWork" {
				resp, cErr := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					MaxItems:    1,
					LookaheadMS: wantLookahead,
					MaxWait:     0,
					OwnerID:     [16]byte{1},
				})
				require.NoError(t, cErr)
				require.Len(t, resp.Items, 1)
			} else {
				tr, cErr := TryClaimWorkOnce(ctx, deps, queue.ClaimWorkReq{
					MaxItems:    1,
					LookaheadMS: wantLookahead,
					OwnerID:     [16]byte{1},
				})
				require.NoError(t, cErr)
				require.Len(t, tr.Resp.Items, 1)
			}

			select {
			case <-probeStarted:
			case <-time.After(2 * time.Second):
				t.Fatal("async TriggerRotateProbe was not invoked")
			}
			require.Equal(t, int32(1), triggered.Load())
			require.Equal(t, nowMS, gotNowMS.Load())
			require.Equal(t, wantLookahead, gotLookaheadMS.Load())

			// Confirm the async probe is still blocked (proving Claim returned before probe finished).
			select {
			case <-probeDone:
				t.Fatal("async probe finished before releaseProbe was closed")
			default:
			}

			close(releaseProbe)
			select {
			case <-probeDone:
			case <-time.After(2 * time.Second):
				t.Fatal("async probe did not complete after release")
			}
			require.Greater(t, hub.rotLenAtomic.Load(), int32(0),
				"async rotating probe should have seeded rotation candidates")
			require.NoError(t, hub.VerifyInvariants())
		})
	}
}

func TestFinishExternalProbe_PreservesWakeHintAcrossSuppressedCapReject(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 12, 50, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:      clk,
		MaxEntries: 2,
	})
	defer hub.Close()

	nowMS := clk.NowMS()
	// Fill hub with 2 due entries and prime SelectNext so dueTree is non-empty.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(1, 1, 1), MinAtMS: nowMS - 100, Count: 1})
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(2, 1, 1), MinAtMS: nowMS - 90, Count: 1})
	_, _, _, _, ok := hub.SelectNext(nowMS, 0)
	require.True(t, ok)

	// Transition hub to overflowed once and clear urgent flag.
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(3, 1, 1), MinAtMS: nowMS + 50_000, Count: 1})
	require.True(t, hub.IsOverflowed())
	hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS+50_000, true)

	// Begin a non-rotating external probe flight at the current externalGen / evictGen.
	flight, isLeader, cached, skipped := hub.beginOrJoinExternalProbe(nowMS, 0, nowMS, false, nil)
	require.True(t, isLeader)
	require.False(t, cached)
	require.False(t, skipped)
	extGenBefore := hub.ExternalGen()

	// While the flight is in progress, a live cap-reject occurs with an earlier wake
	// timestamp while ReadyHub still has due work (suppressed externalGen bump).
	interveningWakeMS := nowMS + 2_000
	hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(4, 1, 1), MinAtMS: interveningWakeMS, Count: 1})
	require.Equal(t, extGenBefore, hub.ExternalGen(), "cap-reject should not bump externalGen while already overflowed with due work")
	require.Equal(t, interveningWakeMS, hub.nextExternalProbeAtMS.Load())

	// Completing the stale flight with no next wake (or a later wake) must NOT
	// clear or push back the earlier wake hint from the intervening cap-reject.
	hub.finishExternalProbe(flight, OverflowProbeResult{HasNextItemWake: false}, nil, nil, false, nil, 0)
	require.Equal(t, interveningWakeMS, hub.nextExternalProbeAtMS.Load(),
		"finishExternalProbe must not clobber nextExternalProbeAtMS recorded during the flight")
	require.True(t, hub.HasPendingExternalProbeAt(interveningWakeMS, 0))
	require.NoError(t, hub.VerifyInvariants())
}

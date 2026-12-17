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
		leaderSawInFlight        atomic.Bool
		concurrentWithTableCalls atomic.Int32
		leaderEntered            = make(chan struct{})
		releaseLeader            = make(chan struct{})
		releaseLeaderOnce        sync.Once
	)
	releaseLeaderFn := func() { releaseLeaderOnce.Do(func() { close(releaseLeader) }) }
	defer releaseLeaderFn()

	leaderDeps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			callN := leaderWithTableCalls.Add(1)
			// Call 1 is ClaimBatch; Call 2 is the separate inline rotating probe
			// WithTable call (entered only after TryBeginInlineRotateProbe succeeded).
			if callN == 2 {
				leaderSawInFlight.Store(hub.rotProbeInFlight.Load())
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
	require.True(t, leaderSawInFlight.Load())
	require.True(t, hub.rotProbeInFlight.Load())
	require.Equal(t, int32(0), hub.rotLenAtomic.Load(),
		"concurrent callers must skip duplicate inline rotating probes while one is in-flight")
	require.Equal(t, int32(2), leaderWithTableCalls.Load(),
		"leader must execute ClaimBatch + 1 inline rotating probe")
	require.GreaterOrEqual(t, concurrentWithTableCalls.Load(), int32(6))

	releaseLeaderFn()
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
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseProbe) }) }
			defer release()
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

			release()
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

// Regression test for Finding #1: stale lastCutoffMS from a prior LookaheadMS > 0
// caller, earlierThanResident cap-rejects, and SetExternalWaiterCheck waking a
// parked external multiplexer without bumping externalGen.
func TestReadyHub_CapRejectStaleCutoffEarlierAndExternalWaiterCheck(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)

	t.Run("StaleLastCutoffMS_FromPriorLookaheadCaller", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:      clk,
			MaxEntries: 2,
		})
		defer hub.Close()

		nowMS := clk.NowMS()
		// Insert 2 future entries at nowMS+2000 and nowMS+2100.
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(1, 1, 1), MinAtMS: nowMS + 2000, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(2, 1, 1), MinAtMS: nowMS + 2100, Count: 1})

		// A wide-lookahead caller leaves dueTree.groups populated at lastCutoffMS=nowMS+5000,
		// even though nothing is due at clock.NowMS()!
		_, _, _, _, ok := hub.SelectNext(nowMS, 5000)
		require.True(t, ok)

		// Transition to overflowed and clear urgent flag.
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(3, 1, 1), MinAtMS: nowMS + 4000, Count: 1})
		require.True(t, hub.IsOverflowed())
		hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS+4000, true)

		var sinkWakes atomic.Int64
		hub.SetWakeSink(func(wake int) {
			if wake != 0 {
				sinkWakes.Add(1)
			}
		})

		extBefore := hub.ExternalGen()
		// Cap-reject while nothing is actually due at clock.NowMS() MUST bump externalGen
		// and wake, despite stale dueTree.groups from the prior LookaheadMS=5000 call.
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(4, 1, 1), MinAtMS: nowMS + 3000, Count: 1})
		require.Greater(t, hub.ExternalGen(), extBefore)
		require.Greater(t, sinkWakes.Load(), int64(0))
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("EarlierThanResident_AtGlobalCap_BumpsExternalGen", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:      clk,
			MaxEntries: 1,
		})
		defer hub.Close()

		nowMS := clk.NowMS()
		// Put a single rotation-protected entry at MaxEntries=1 with minAtMS=nowMS-10
		// and mark overflowed with externalGen cleared.
		hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
		seeded := hub.SeedOverflowReady([]queue.ReadyEvent{{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(1, 1, 1),
			MinAtMS: nowMS - 10,
			Count:   1,
		}}, true, nowMS)
		require.Equal(t, 1, seeded)
		hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS-10, true)

		extBefore := hub.ExternalGen()
		// Incoming entry at nowMS-500 cannot evict the sole rotation-protected entry,
		// so it is cap-rejected; because it is strictly earlier than resident (-500 < -10),
		// capRejectNotifyLocked MUST treat it as urgent and bump externalGen.
		hub.OnReadyEvent(queue.ReadyEvent{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(2, 1, 1),
			MinAtMS: nowMS - 500,
			Count:   1,
		})
		require.Greater(t, hub.ExternalGen(), extBefore,
			"cap-rejected entry strictly earlier than resident entries must bump externalGen")
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("ExternalWaiterCheck_WakesWithoutBumpingExternalGen", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:      clk,
			MaxEntries: 2,
		})
		defer hub.Close()

		nowMS := clk.NowMS()
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(1, 1, 1), MinAtMS: nowMS - 100, Count: 1})
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(2, 1, 1), MinAtMS: nowMS - 90, Count: 1})
		_, _, _, _, ok := hub.SelectNext(nowMS, 0)
		require.True(t, ok)

		// Transition to overflowed and clear urgent flag.
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(3, 1, 1), MinAtMS: nowMS - 50, Count: 1})
		require.True(t, hub.IsOverflowed())
		hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS-50, true)

		var sinkWakes atomic.Int64
		var hasExtWaiter atomic.Bool
		hub.SetWakeSink(func(wake int) {
			if wake != 0 {
				sinkWakes.Add(1)
			}
		})
		hub.SetExternalWaiterCheck(hasExtWaiter.Load)

		// With no external waiters parked, cap-reject neither bumps externalGen nor wakes sink.
		extBefore := hub.ExternalGen()
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(4, 1, 1), MinAtMS: nowMS - 40, Count: 1})
		require.Equal(t, extBefore, hub.ExternalGen())
		require.Equal(t, int64(0), sinkWakes.Load())

		// With an external waiter parked (e.g. ClaimWorkNode in nodeQueueWakeHub),
		// cap-reject MUST wake sink WITHOUT bumping externalGen (no probe storm).
		hasExtWaiter.Store(true)
		hub.OnReadyEvent(queue.ReadyEvent{Kind: queue.ReadyEventReady, Pointer: makeScopedPointer(5, 1, 1), MinAtMS: nowMS - 30, Count: 1})
		require.Equal(t, extBefore, hub.ExternalGen(), "external waiter wake must not trigger externalGen probe storm")
		require.Equal(t, int64(1), sinkWakes.Load(), "parked external waiter must receive a wake on cap-reject")
		require.NoError(t, hub.VerifyInvariants())
	})
}

// Regression test for Finding #1b: draining the last resident due pointer via a
// provisional claim while an overflowed pointer is due (HasPendingExternalProbeAt)
// cascades WakeOne so a parked waiter immediately probes overflow.
func TestClaimWork_ProvisionalDrainLastResidentCascadesWakeWhenOverflowPending(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 13, 5, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                 clk,
		MaxEntries:            1,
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

	nowMS := clk.NowMS()
	ptr1 := makeScopedPointer(1, 1, 1)
	ptr2 := makeScopedPointer(2, 1, 1)

	// Enqueue 2 items on ptr1 (resident) and 1 item on ptr2 (cap-rejected overflow).
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte("p1-1"), AtMS: nowMS - 100})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr1, ItemID: []byte("p1-2"), AtMS: nowMS - 90})
	require.NoError(t, err)
	_, err = tbl.Enqueue(ctx, queue.EnqueueReq{Pointer: ptr2, ItemID: []byte("p2-1"), AtMS: nowMS - 50})
	require.NoError(t, err)
	require.True(t, hub.IsOverflowed())
	hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS-50, true)
	require.False(t, hub.HasUrgentExternalProbe())
	require.True(t, hub.HasPendingExternalProbeAt(nowMS, 0))

	var sinkWakes atomic.Int64
	hub.SetWakeSink(func(wake int) {
		if wake != 0 {
			sinkWakes.Add(1)
		}
	})

	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			return fn(tbl)
		},
		Margin: -1,
	}

	// Provisional claim on ptr1 defers ptr1 (AwaitingConfirm=true), leaving 0 resident
	// due work in hub, while ptr2 is due in overflow (HasPendingExternalProbeAt=true).
	tr, err := TryClaimWorkOnce(ctx, deps, queue.ClaimWorkReq{
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  5000,
		OwnerID:     [16]byte{1},
	})
	require.NoError(t, err)
	require.Len(t, tr.Resp.Items, 1)
	require.Equal(t, ptr1, tr.Resp.Pointer)
	require.False(t, hub.HasDueWork(nowMS, 0))
	require.Greater(t, sinkWakes.Load(), int64(0),
		"draining last resident due pointer with pending overflow must cascade WakeOne")
}

// Regression test for Finding #2 & #4: syncGen aborts stale seeds/commits across
// SyncReadyBounded/Fence/Unfence, and cursorGen prevents concurrent rotate=true
// vs rotate=false probes from rewinding cursors or falsely clearing overflowed.
func TestProbeOverflowIntoHub_SyncGenAndCursorGenSafety(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 13, 10, 0, 0, time.UTC)

	t.Run("SyncGenAbortsStaleSeedAndCursorCommitOnFence", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:      clk,
			MaxEntries: 4,
		})
		defer hub.Close()

		nowMS := clk.NowMS()
		// Prime overflow state and cache a lastEmptyExtProbe.
		hub.SyncReadyBounded(nil, true, dramProbeCursor{stripe: 1, offset: 2}, false, coldProbeCursor{}, 0, 0)
		var dummyReadyGen atomic.Uint64
		f, isLeader, _, _ := hub.beginOrJoinExternalProbe(nowMS, 0, nowMS, false, &dummyReadyGen)
		require.True(t, isLeader)
		hub.finishExternalProbe(f, OverflowProbeResult{}, nil, nil, false, &dummyReadyGen, 0)
		hub.mu.Lock()
		require.NotNil(t, hub.lastEmptyExtProbe)
		hub.mu.Unlock()

		// Capture a probe snapshot BEFORE fence/SyncReady(nil).
		staleSnap := hub.takeProbeCursorSnapshot()
		stalePauseGen := hub.ScopePauseGen()

		// Simulate Fence -> QueueShard.clearReadyAndReplay calls SyncReady(nil).
		hub.SyncReady(nil)
		hub.mu.Lock()
		require.Nil(t, hub.lastEmptyExtProbe, "SyncReadyBounded must clear lastEmptyExtProbe")
		hub.mu.Unlock()
		require.Equal(t, 0, hub.Len())

		// Stale probe finishes and tries to seed into the cleared fenced hub -> MUST be a no-op!
		seeded := hub.seedOverflowReadyGuarded([]queue.ReadyEvent{{
			Kind:    queue.ReadyEventReady,
			Pointer: makeScopedPointer(1, 1, 1),
			MinAtMS: nowMS - 10,
			Count:   1,
		}}, seedOverflowGuard{
			rotateAdmit:   true,
			wakeOnFirst:   true,
			cutoffMS:      nowMS,
			checkPauseGen: true,
			startPauseGen: stalePauseGen,
			checkSyncGen:  true,
			startSyncGen:  staleSnap.syncGen,
		})
		require.Equal(t, 0, seeded, "stale probe must not seed into hub after SyncReady/Fence")
		require.Equal(t, 0, hub.Len(), "fenced hub must remain empty")

		// Re-promote with new overflowed state and verify stale commitProbeCursors
		// cannot rewind cursors or clear overflowed.
		newDRAMCur := dramProbeCursor{stripe: 5, offset: 9}
		hub.SyncReadyBounded(nil, true, newDRAMCur, false, coldProbeCursor{}, 0, 0)
		hub.commitProbeCursors(
			dramProbeCursor{stripe: 0, offset: 0}, true, true, 0,
			coldProbeCursor{}, false, false,
			staleSnap.evictGen, true, staleSnap.syncGen, true, staleSnap.cursorGen,
		)
		require.True(t, hub.IsOverflowed(), "stale commitProbeCursors must not clear overflowed after SyncReadyBounded")
		gotDRAM, _, _ := hub.TakeProbeCursors()
		require.Equal(t, newDRAMCur, gotDRAM, "stale commitProbeCursors must not overwrite dramCursor")
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("CursorGenPreventsConcurrentProbeCursorRewind", func(t *testing.T) {
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:      clk,
			MaxEntries: 4,
		})
		defer hub.Close()

		hub.SyncReadyBounded(nil, true, dramProbeCursor{stripe: 1, offset: 0}, false, coldProbeCursor{}, 0, 0)

		// Two concurrent probes (e.g. rotate=true and rotate=false) snapshot the same cursorGen.
		snapA := hub.takeProbeCursorSnapshot()
		snapB := hub.takeProbeCursorSnapshot()
		require.Equal(t, snapA.cursorGen, snapB.cursorGen)

		// Probe B commits first and advances dramCursor to stripe 4, offset 12.
		advancedCur := dramProbeCursor{stripe: 4, offset: 12}
		hub.commitProbeCursors(
			advancedCur, true, false, 10,
			coldProbeCursor{}, false, false,
			snapB.evictGen, true, snapB.syncGen, true, snapB.cursorGen,
		)
		gotDRAM, _, _ := hub.TakeProbeCursors()
		require.Equal(t, advancedCur, gotDRAM)

		// Probe A finishes later with an older cursor and exhausted=true -> MUST NOT
		// rewind dramCursor back to stripe 2 or falsely clear dramOverflowed!
		hub.commitProbeCursors(
			dramProbeCursor{stripe: 2, offset: 0}, true, true, 0,
			coldProbeCursor{}, false, false,
			snapA.evictGen, true, snapA.syncGen, true, snapA.cursorGen,
		)
		gotDRAM, _, _ = hub.TakeProbeCursors()
		require.Equal(t, advancedCur, gotDRAM, "stale concurrent probe must not rewind dramCursor")
		require.True(t, hub.IsDRAMOverflowed(), "stale concurrent probe must not clear dramOverflowed")
		require.NoError(t, hub.VerifyInvariants())
	})

	t.Run("InlineRotateProbeRespectsFenceAndPropagatesFatalError", func(t *testing.T) {
		ctx := context.Background()
		clk := sim.NewSimClock(baseTime)
		hub := NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                 clk,
			MaxEntries:            2,
			OverflowProbeInterval: 1,
		})
		defer hub.Close()

		ll := NewLocalLog()
		tbl, err := NewTable(TableOptions{VShard: 1, Log: ll, Clock: clk, Observer: hub})
		require.NoError(t, err)
		defer func() { _ = tbl.Close() }()
		ll.BindTable(tbl)
		tbl.SyncReadyHub(hub)

		nowMS := clk.NowMS()
		for i := 1; i <= 5; i++ {
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: makeScopedPointer(uint32(i), 1, 1),
				ItemID:  []byte(fmt.Sprintf("fence-rot-%d", i)),
				AtMS:    nowMS - 100 + int64(i),
			})
			require.NoError(t, err)
		}
		require.True(t, hub.IsOverflowed())

		// Closed FenceCh must prevent inline rotating probe from calling WithTable.
		fenceCh := make(chan struct{})
		close(fenceCh)
		var withTableCalls atomic.Int32
		maybeTriggerRotateProbe(ClaimWorkDeps{
			Clock:   clk,
			Hub:     hub,
			FenceCh: fenceCh,
			WithTable: func(fn func(*Table) error) error {
				withTableCalls.Add(1)
				return fn(tbl)
			},
		}, false, nowMS, 0)
		require.Equal(t, int32(0), withTableCalls.Load(),
			"inline rotate probe must not enter WithTable when FenceCh is closed")

		// Fatal cold storage error (ErrColdIndexCorrupt) must be returned from the
		// WithTable callback so Shard.WithTable can latch RecordReadError.
		var observedFnErr error
		corruptIdx := &corruptScanColdIndex{ColdIndex: NewMemColdIndex(), scanErr: ErrColdIndexCorrupt}
		tbl2, err := NewTable(TableOptions{
			VShard:           2,
			Log:              NewLocalLog(),
			Clock:            clk,
			Observer:         hub,
			ColdIndex:        corruptIdx,
			AllowZeroMinKHot: true,
		})
		require.NoError(t, err)
		defer func() { _ = tbl2.Close() }()
		tbl2.evictedReadyPtrCount.Store(1)
		tbl2.currentSpillEpoch.Store(1)

		maybeTriggerRotateProbe(ClaimWorkDeps{
			Clock: clk,
			Hub:   hub,
			WithTable: func(fn func(*Table) error) error {
				observedFnErr = fn(tbl2)
				return observedFnErr
			},
		}, true, nowMS, 0)
		require.ErrorIs(t, observedFnErr, ErrColdIndexCorrupt,
			"inline rotate probe must propagate fatal cold storage error out of WithTable callback")
	})
}

type corruptScanColdIndex struct {
	ColdIndex
	scanErr error
}

func (c *corruptScanColdIndex) ScanReadyCandidates(ColdReadyScanOptions, uint64, []EpochRange) (ColdReadyScanResult, error) {
	return ColdReadyScanResult{}, c.scanErr
}

// Regression test for Finding #3b: RunClaimWork(MaxWait=0) re-probes before
// returning empty if an intervening cap-reject bumped overflowEvictGen during
// the pre-SelectNext external probe without bumping externalGen.
func TestRunClaimWork_ReprobesWhenEvictGenChangesDuringPreSelectProbe(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 13, 15, 0, 0, time.UTC)
	clk := sim.NewSimClock(baseTime)
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:                 clk,
		MaxEntries:            2,
		OverflowProbeInterval: 1000,
	})
	defer hub.Close()

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{VShard: 1, Log: ll, Clock: clk, Observer: hub})
	require.NoError(t, err)
	defer func() { _ = tbl.Close() }()
	ll.BindTable(tbl)
	tbl.SyncReadyHub(hub)

	nowMS := clk.NowMS()
	// Start with an overflowed empty hub and urgent externalGen so pre-SelectNext probe runs.
	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
	require.True(t, hub.HasUrgentExternalProbe())

	var withTableCount atomic.Int32
	deps := ClaimWorkDeps{
		Clock: clk,
		Hub:   hub,
		WithTable: func(fn func(*Table) error) error {
			callN := withTableCount.Add(1)
			err := fn(tbl)
			if callN == 1 {
				// Simulate an intervening cap-reject / eviction that bumps overflowEvictGen
				// (without bumping externalGen) and makes a due pointer available in DRAM
				// right after the pre-SelectNext probe returned empty!
				ptr := makeScopedPointer(9, 1, 1)
				_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
					Pointer: ptr,
					ItemID:  []byte("late-evicted-due"),
					AtMS:    nowMS - 10,
				})
				if enqErr != nil {
					return enqErr
				}
				// Remove from hub while keeping overflowed + bumped overflowEvictGen (no externalGen bump).
				hub.mu.Lock()
				if e, ok := hub.ready[ptr]; ok {
					hub.evictCapVictimLocked(e)
				}
				hub.mu.Unlock()
			}
			return err
		},
		Margin: -1,
	}

	resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
		MaxItems: 1,
		MaxWait:  0,
		OwnerID:  [16]byte{1},
	})
	require.NoError(t, err)
	require.Len(t, resp.Items, 1, "pre-park probe must re-run when overflowEvictGen changed after pre-SelectNext probe")
	require.Equal(t, "late-evicted-due", string(resp.Items[0].ItemID))
}

// Regression test for Finding #6: when rotate=true runs the cold anchor pass
// (rotateAdmit=false) and seeds exactly 1 due pointer, it MUST still wake a
// parked waiter (wakeOnFirst=true).
func TestProbeOverflowIntoHub_ColdAnchorPassSingleSeedWakesParkedWaiter(t *testing.T) {
	ctx := context.Background()
	var hub *ReadyHub
	tbl, clk, _, _, lockIdx, _ := openEvictableReadyStack(t, 8901, false, func(o *TableOptions) {
		hub = NewReadyHubWithOptions(ReadyHubOptions{
			Clock:                    o.Clock,
			MaxEntries:               4,
			MaxEntriesPerScope:       2,
			OverflowProbeInterval:    1,
			RotationDispatchInterval: 2,
		})
		t.Cleanup(hub.Close)
		o.Observer = hub
		o.MaxKHot = 1
		o.MinKHot = 0
		o.AllowZeroMinKHot = true
	})
	lockIdx.armed.Store(true)

	baseMS := clk.NowMS()
	gid := makeULIDGroupID(baseMS, 1)
	ptrCold := makeScopedPointer(55, 1, 1)
	enqueueReadyJob(t, tbl, ptrCold, "cold-anchor-single", gid, baseMS-100, []byte("anchor"))
	require.NoError(t, tbl.spillForArenaHeadroom())
	require.Equal(t, int64(1), tbl.evictedReadyPtrCount.Load())

	// Clear hub and park a waiter.
	hub.SyncReadyBounded(nil, false, dramProbeCursor{}, true, coldProbeCursor{}, 0, 0)
	extBefore := hub.ExternalGen()
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- hub.WaitForReadyWithAbortAtGen(
			ctx, nil, baseMS, 0, baseMS+10_000, 5*time.Second, extBefore,
		)
	}()
	waitForHubWaiters(t, hub, 1)

	// Rotating probe discovers the single evicted pointer in the cold anchor pass
	// (rotateAdmit=false, seeded=1); wakeOnFirst=true must wake the parked waiter!
	res, err := tbl.ProbeOverflowIntoHub(hub, baseMS, 0, true)
	require.NoError(t, err)
	require.Equal(t, 1, res.Seeded)

	select {
	case wErr := <-waitDone:
		require.NoError(t, wErr, "cold anchor pass seeding 1 entry must wake parked waiter")
	case <-time.After(2 * time.Second):
		t.Fatal("parked waiter was not woken after cold anchor pass seeded 1 pointer")
	}
	require.NoError(t, hub.VerifyInvariants())
}

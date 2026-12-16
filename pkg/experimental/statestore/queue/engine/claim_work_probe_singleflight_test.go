package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sim"
	"github.com/stretchr/testify/require"
)

func newBoundedSingleflightTestEnv(t *testing.T, start time.Time, maxEntries int) (*sim.SimClock, *ReadyHub, *Table, ClaimWorkDeps) {
	t.Helper()
	clk := sim.NewSimClock(start)
	hub := NewReadyHubWithOptions(ReadyHubOptions{
		Clock:      clk,
		TopN:       64,
		ScopeCap:   4,
		MaxEntries: maxEntries,
	})
	t.Cleanup(hub.Close)

	ll := NewLocalLog()
	tbl, err := NewTable(TableOptions{
		VShard:   1,
		Log:      ll,
		Clock:    clk,
		Observer: hub,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = tbl.Close() })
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
	return clk, hub, tbl, deps
}

func waitForActiveFlight(t *testing.T, hub *ReadyHub) *externalProbeFlight {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		f := hub.extProbeFlight
		hub.mu.Unlock()
		if f != nil {
			return f
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for active externalProbeFlight")
	return nil
}

func waitForNoActiveFlight(t *testing.T, hub *ReadyHub) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		f := hub.extProbeFlight
		hub.mu.Unlock()
		if f == nil {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("timed out waiting for externalProbeFlight to clear")
}

func TestClaimWorkExternalProbeSingleflight_NotifyExternalReady100Waiters(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	t.Run("ZeroDuePointers_FutureOverflow_SingleProbe", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk, hub, tbl, deps := newBoundedSingleflightTestEnv(t, baseTime, 4)
		nowMS := clk.NowMS()

		// Enqueue 12 future hot pointers (within L0ImmediateHorizonMS) so ReadyHub
		// overflows (MaxEntries=4) with zero currently due items.
		for i := 1; i <= 12; i++ {
			ptr := testReadyHubPtr(uint8(i), 1)
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("future-%d", i)),
				AtMS:    nowMS + L0ImmediateHorizonMS,
			})
			require.NoError(t, err)
		}
		require.True(t, hub.IsOverflowed())

		const numWaiters = 100
		var wg sync.WaitGroup
		errCh := make(chan error, numWaiters)
		for i := 0; i < numWaiters; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var owner [16]byte
				owner[0] = byte(idx + 1)
				_, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					OwnerID:  owner,
					ClientID: fmt.Sprintf("w-%d", idx),
					MaxItems: 1,
					MaxWait:  5 * time.Second,
				})
				errCh <- err
			}(i)
		}

		waitForHubWaiters(t, hub, numWaiters)

		// Wake all 100 parked waiters via NotifyExternalReady. Only 1 non-rotating
		// ProbeOverflowIntoHub should execute while the other 99 share the flight
		// (or reuse the cached empty probe if scheduled slightly after completion).
		probesBefore := hub.extProbeExecs.Load()
		hub.NotifyExternalReady()

		// Wait for all 100 waiters to finish their wake cycle and re-park.
		// Because NotifyExternalReady calls wakeAllLocked (dropping WaiterCount to 0),
		// waiting for WaiterCount to return to numWaiters guarantees all 100 completed.
		waitForHubWaiters(t, hub, numWaiters)
		probesAfter := hub.extProbeExecs.Load()

		require.Equal(t, uint64(1), probesAfter-probesBefore,
			"waking %d waiters on NotifyExternalReady should execute ProbeOverflowIntoHub once, got %d",
			numWaiters, probesAfter-probesBefore)

		cancel()
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.ErrorIs(t, err, context.Canceled)
		}
	})

	t.Run("100Waiters_WakeAndServe20ReadyOverflowPointers", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk, hub, tbl, deps := newBoundedSingleflightTestEnv(t, baseTime, 32)
		nowMS := clk.NowMS()

		// Pause an L4 scope, enqueue 20 due pointers under it plus 40 future
		// pointers in other scopes so ReadyHub is overflowed.
		var pausedL4 [16]byte
		pausedL4[0] = 0x77
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: pausedL4,
			Version: 1,
		}))

		for i := 1; i <= 20; i++ {
			ptr := queue.PointerKey{
				Scope: queue.ScopePath{L4: pausedL4, L3: [16]byte{byte(i)}},
			}
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("unpause-due-%d", i)),
				AtMS:    nowMS,
			})
			require.NoError(t, err)
		}
		for i := 1; i <= 40; i++ {
			ptr := testReadyHubPtr(uint8(i+100), 1)
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("future-bg-%d", i)),
				AtMS:    nowMS + L0ImmediateHorizonMS,
			})
			require.NoError(t, err)
		}
		require.True(t, hub.IsOverflowed())

		const numWaiters = 100
		type claimResult struct {
			resp queue.ClaimWorkResp
			err  error
		}
		resCh := make(chan claimResult, numWaiters)
		var wg sync.WaitGroup
		for i := 0; i < numWaiters; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var owner [16]byte
				owner[0] = byte(idx + 1)
				resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					OwnerID:  owner,
					ClientID: fmt.Sprintf("w-%d", idx),
					MaxItems: 1,
					MaxWait:  5 * time.Second,
				})
				resCh <- claimResult{resp: resp, err: err}
			}(i)
		}

		waitForHubWaiters(t, hub, numWaiters)
		probesBefore := hub.extProbeExecs.Load()

		// UnpauseScope emits ScopeUnpaused + NotifyExternalReady, waking all 100 waiters.
		require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: pausedL4,
			Version: 2,
		}))

		claimed := make(map[string]bool)
		deadline := time.After(5 * time.Second)
		for len(claimed) < 20 {
			select {
			case r := <-resCh:
				require.NoError(t, r.err)
				require.Len(t, r.resp.Items, 1)
				id := string(r.resp.Items[0].ItemID)
				require.False(t, claimed[id], "duplicate claim for %s", id)
				claimed[id] = true
			case <-deadline:
				t.Fatalf("only claimed %d/20 items after UnpauseScope", len(claimed))
			}
		}

		// Remaining 80 waiters should re-park cleanly.
		waitForHubWaiters(t, hub, numWaiters-20)
		probesDelta := hub.extProbeExecs.Load() - probesBefore
		require.Less(t, probesDelta, uint64(25),
			"expected strictly << 100 probes when waking 100 waiters for 20 ready pointers, got %d", probesDelta)

		cancel()
		wg.Wait()
	})

	t.Run("100Waiters_ServeAll100OverflowPointersExceedingHubCap", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		clk, hub, tbl, deps := newBoundedSingleflightTestEnv(t, baseTime, 32)
		nowMS := clk.NowMS()

		var pausedL4 [16]byte
		pausedL4[0] = 0x88
		require.NoError(t, tbl.PauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: pausedL4,
			Version: 1,
		}))

		const numItems = 100
		for i := 1; i <= numItems; i++ {
			ptr := queue.PointerKey{
				Scope: queue.ScopePath{L4: pausedL4, L3: [16]byte{byte(i)}},
			}
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte(fmt.Sprintf("burst-%d", i)),
				AtMS:    nowMS,
			})
			require.NoError(t, err)
		}

		type claimResult struct {
			resp queue.ClaimWorkResp
			err  error
		}
		resCh := make(chan claimResult, numItems)
		var wg sync.WaitGroup
		for i := 0; i < numItems; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				var owner [16]byte
				owner[0] = byte(idx + 1)
				resp, err := RunClaimWork(ctx, deps, queue.ClaimWorkReq{
					OwnerID:  owner,
					ClientID: fmt.Sprintf("burst-w-%d", idx),
					MaxItems: 1,
					MaxWait:  5 * time.Second,
				})
				resCh <- claimResult{resp: resp, err: err}
			}(i)
		}

		waitForHubWaiters(t, hub, numItems)
		probesBefore := hub.extProbeExecs.Load()

		require.NoError(t, tbl.UnpauseScope(ctx, queue.PauseScopeReq{
			Level:   queue.ScopeLevelL4,
			ScopeID: pausedL4,
			Version: 2,
		}))

		claimed := make(map[string]bool)
		deadline := time.After(5 * time.Second)
		for len(claimed) < numItems {
			select {
			case r := <-resCh:
				require.NoError(t, r.err)
				require.Len(t, r.resp.Items, 1)
				id := string(r.resp.Items[0].ItemID)
				require.False(t, claimed[id], "duplicate claim for %s", id)
				claimed[id] = true
			case <-deadline:
				t.Fatalf("only claimed %d/%d items after UnpauseScope", len(claimed), numItems)
			}
		}
		wg.Wait()

		probesDelta := hub.extProbeExecs.Load() - probesBefore
		require.Less(t, probesDelta, uint64(25),
			"expected strictly << 100 probes for 100 waiters with MaxEntries=32, got %d", probesDelta)
	})
}

func TestClaimWorkExternalProbeSingleflight_PreParkEmptyHubDeduplicates(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 10, 5, 0, 0, time.UTC)
	clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
	nowMS := clk.NowMS()

	// Seed 10 future hot pointers so ReadyHub overflows with 0 due items.
	for i := 1; i <= 10; i++ {
		ptr := testReadyHubPtr(uint8(i), 1)
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("prepark-%d", i)),
			AtMS:    nowMS + L0ImmediateHorizonMS,
		})
		require.NoError(t, err)
	}
	require.True(t, hub.IsOverflowed())
	// Mark external probe done at current externalGen so callers skip the
	// pre-SelectNext external probe and hit the pre-park overflow probe path.
	hub.MarkExternalProbeDone(hub.ExternalGen(), nowMS+L0ImmediateHorizonMS, true)
	require.False(t, hub.HasPendingExternalProbeAt(nowMS, 0))

	// Gate the first pre-park probe inside WithTable so all 49 other callers
	// arrive at the pre-park probe while the leader's flight is active.
	var totalWithTableCalls atomic.Int64
	leaderInProbe := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderOnce sync.Once

	leaderDeps := baseDeps
	leaderDeps.WithTable = func(fn func(*Table) error) error {
		totalWithTableCalls.Add(1)
		// RunClaimWork calls WithTable once for PromoteDue/UnparkExpired and
		// once inside runSingleflightExternalProbe (where hub.extProbeFlight is set).
		hub.mu.Lock()
		inFlight := hub.extProbeFlight != nil
		hub.mu.Unlock()
		if inFlight {
			leaderOnce.Do(func() {
				close(leaderInProbe)
				<-releaseLeader
			})
		}
		return fn(tbl)
	}

	const numCallers = 50
	probesBefore := hub.extProbeExecs.Load()

	var wg sync.WaitGroup
	errCh := make(chan error, numCallers)

	// Start leader first so it enters the pre-park flight and blocks on releaseLeader.
	wg.Add(1)
	go func() {
		defer wg.Done()
		resp, err := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
		if err == nil && len(resp.Items) != 0 {
			err = fmt.Errorf("expected empty resp, got %d items", len(resp.Items))
		}
		errCh <- err
	}()

	<-leaderInProbe

	// Launch 49 concurrent followers while leader is mid-probe.
	for i := 1; i < numCallers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var owner [16]byte
			owner[0] = byte(idx + 1)
			resp, err := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
				MaxItems: 1,
				MaxWait:  0,
				OwnerID:  owner,
			})
			if err == nil && len(resp.Items) != 0 {
				err = fmt.Errorf("expected empty resp, got %d items", len(resp.Items))
			}
			errCh <- err
		}(i)
	}

	// Give followers a brief window to join flight.done.
	time.Sleep(15 * time.Millisecond)
	close(releaseLeader)

	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}

	require.Equal(t, uint64(1), hub.extProbeExecs.Load()-probesBefore,
		"expected exactly 1 ProbeOverflowIntoHub across %d concurrent pre-park callers", numCallers)
	// Each caller runs WithTable once for PromoteDue/UnparkExpired (50) plus
	// only the single leader runs WithTable for the pre-park overflow probe (1).
	require.Equal(t, int64(numCallers+1), totalWithTableCalls.Load(),
		"expected only leader to invoke WithTable for the pre-park overflow probe")
}

func TestClaimWorkExternalProbeSingleflight_LeaderCancellationIsolation(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 10, 10, 0, 0, time.UTC)

	for _, tc := range []struct {
		name      string
		cancelErr error
	}{
		{name: "Canceled", cancelErr: context.Canceled},
		{name: "DeadlineExceeded", cancelErr: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
			nowMS := clk.NowMS()

			ptr := testReadyHubPtr(1, 1)
			_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: ptr,
				ItemID:  []byte("item-after-leader-cancel"),
				AtMS:    nowMS,
			})
			require.NoError(t, err)

			// Force overflowed empty hub with pending external probe.
			hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
			require.True(t, hub.HasPendingExternalProbeAt(nowMS, 0))

			leaderEntered := make(chan struct{})
			cancelLeaderCh := make(chan struct{})

			leaderDeps := baseDeps
			leaderDeps.WithTable = func(fn func(*Table) error) error {
				close(leaderEntered)
				<-cancelLeaderCh
				return tc.cancelErr
			}

			var followerWithTableCalls atomic.Int64
			followerDeps := baseDeps
			followerDeps.WithTable = func(fn func(*Table) error) error {
				followerWithTableCalls.Add(1)
				return fn(tbl)
			}

			leaderErrCh := make(chan error, 1)
			go func() {
				_, lErr := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  0,
					OwnerID:  [16]byte{1},
				})
				leaderErrCh <- lErr
			}()

			<-leaderEntered
			waitForActiveFlight(t, hub)

			type res struct {
				resp queue.ClaimWorkResp
				err  error
			}
			followerResCh := make(chan res, 1)
			go func() {
				r, fErr := RunClaimWork(ctx, followerDeps, queue.ClaimWorkReq{
					MaxItems: 1,
					MaxWait:  time.Second,
					OwnerID:  [16]byte{2},
				})
				followerResCh <- res{resp: r, err: fErr}
			}()

			// Wait briefly and assert follower is waiting on leader's flight, not calling WithTable.
			time.Sleep(15 * time.Millisecond)
			require.Equal(t, int64(0), followerWithTableCalls.Load())

			// Fail leader with context error; follower must retry and claim the item.
			close(cancelLeaderCh)

			require.ErrorIs(t, <-leaderErrCh, tc.cancelErr)
			select {
			case out := <-followerResCh:
				require.NoError(t, out.err, "live follower must not fail with leader's context error")
				require.Len(t, out.resp.Items, 1)
				require.Equal(t, "item-after-leader-cancel", string(out.resp.Items[0].ItemID))
			case <-time.After(2 * time.Second):
				t.Fatal("follower did not take over and claim item after leader cancellation")
			}
			waitForNoActiveFlight(t, hub)
		})
	}
}

func TestClaimWorkExternalProbeSingleflight_WaiterAbortResponsiveness(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 10, 15, 0, 0, time.UTC)
	clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
	nowMS := clk.NowMS()

	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
	require.True(t, hub.HasPendingExternalProbeAt(nowMS, 0))

	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderBlockOnce sync.Once
	leaderDeps := baseDeps
	leaderDeps.WithTable = func(fn func(*Table) error) error {
		leaderBlockOnce.Do(func() {
			close(leaderEntered)
			<-releaseLeader
		})
		return fn(tbl)
	}

	leaderDone := make(chan error, 1)
	go func() {
		_, err := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
		leaderDone <- err
	}()

	<-leaderEntered
	waitForActiveFlight(t, hub)

	// Follower 1: canceled context returns immediately while leader is still blocked.
	f1Ctx, f1Cancel := context.WithCancel(ctx)
	f1ErrCh := make(chan error, 1)
	go func() {
		_, err := RunClaimWork(f1Ctx, baseDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  time.Second,
			OwnerID:  [16]byte{2},
		})
		f1ErrCh <- err
	}()

	// Follower 2: FenceCh closes -> returns queue.ErrFenced immediately.
	fenceCh := make(chan struct{})
	f2Deps := baseDeps
	f2Deps.FenceCh = fenceCh
	f2ErrCh := make(chan error, 1)
	go func() {
		_, err := RunClaimWork(ctx, f2Deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  time.Second,
			OwnerID:  [16]byte{3},
		})
		f2ErrCh <- err
	}()

	// Follower 3: WallAbortCh closes -> returns (empty, nil) immediately.
	wallAbortCh := make(chan struct{})
	f3Deps := baseDeps
	f3Deps.WallAbortCh = wallAbortCh
	type f3Out struct {
		resp queue.ClaimWorkResp
		err  error
	}
	f3OutCh := make(chan f3Out, 1)
	go func() {
		r, err := RunClaimWork(ctx, f3Deps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  time.Second,
			OwnerID:  [16]byte{4},
		})
		f3OutCh <- f3Out{resp: r, err: err}
	}()

	time.Sleep(15 * time.Millisecond)

	f1Cancel()
	close(fenceCh)
	close(wallAbortCh)

	select {
	case err := <-f1ErrCh:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("follower 1 did not abort promptly on ctx cancel")
	}

	select {
	case err := <-f2ErrCh:
		require.ErrorIs(t, err, queue.ErrFenced)
	case <-time.After(time.Second):
		t.Fatal("follower 2 did not abort promptly on FenceCh close")
	}

	select {
	case out := <-f3OutCh:
		require.NoError(t, out.err)
		require.Empty(t, out.resp.Items)
	case <-time.After(time.Second):
		t.Fatal("follower 3 did not abort promptly on WallAbortCh close")
	}

	// Leader must still be blocked until released, then finish cleanly.
	select {
	case err := <-leaderDone:
		t.Fatalf("leader finished prematurely: %v", err)
	default:
	}

	close(releaseLeader)
	require.NoError(t, <-leaderDone)
	waitForNoActiveFlight(t, hub)
}

func TestClaimWorkExternalProbeSingleflight_TerminalErrorPropagation(t *testing.T) {
	baseTime := time.Date(2026, 12, 16, 10, 20, 0, 0, time.UTC)

	for _, termErr := range []error{queue.ErrFenced, queue.ErrClosed} {
		t.Run(termErr.Error(), func(t *testing.T) {
			ctx := context.Background()
			clk, hub, _, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
			nowMS := clk.NowMS()

			hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)
			require.True(t, hub.HasPendingExternalProbeAt(nowMS, 0))

			leaderEntered := make(chan struct{})
			releaseLeader := make(chan struct{})

			leaderDeps := baseDeps
			leaderDeps.WithTable = func(fn func(*Table) error) error {
				close(leaderEntered)
				<-releaseLeader
				return termErr
			}

			var followerWithTableCalls atomic.Int64
			followerDeps := baseDeps
			followerDeps.WithTable = func(fn func(*Table) error) error {
				followerWithTableCalls.Add(1)
				return termErr
			}

			lErrCh := make(chan error, 1)
			go func() {
				_, err := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{MaxItems: 1, OwnerID: [16]byte{1}})
				lErrCh <- err
			}()

			<-leaderEntered
			waitForActiveFlight(t, hub)

			fErrCh := make(chan error, 1)
			go func() {
				_, err := RunClaimWork(ctx, followerDeps, queue.ClaimWorkReq{MaxItems: 1, OwnerID: [16]byte{2}})
				fErrCh <- err
			}()

			time.Sleep(15 * time.Millisecond)
			close(releaseLeader)

			require.ErrorIs(t, <-lErrCh, termErr)
			require.ErrorIs(t, <-fErrCh, termErr)
			require.Equal(t, int64(0), followerWithTableCalls.Load(),
				"follower should receive shard terminal error directly from shared flight")
			waitForNoActiveFlight(t, hub)
		})
	}
}

func TestClaimWorkExternalProbeSingleflight_LeaderPanicSafety(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 10, 25, 0, 0, time.UTC)
	clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
	nowMS := clk.NowMS()

	ptr := testReadyHubPtr(1, 1)
	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("item-after-panic"),
		AtMS:    nowMS,
	})
	require.NoError(t, err)

	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)

	leaderEntered := make(chan struct{})
	triggerPanic := make(chan struct{})

	leaderDeps := baseDeps
	leaderDeps.WithTable = func(fn func(*Table) error) error {
		close(leaderEntered)
		<-triggerPanic
		panic("simulated leader probe panic")
	}

	leaderPanicked := make(chan any, 1)
	go func() {
		defer func() {
			leaderPanicked <- recover()
		}()
		_, _ = RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
	}()

	<-leaderEntered
	waitForActiveFlight(t, hub)

	type res struct {
		resp queue.ClaimWorkResp
		err  error
	}
	followerResCh := make(chan res, 1)
	go func() {
		r, fErr := RunClaimWork(ctx, baseDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  time.Second,
			OwnerID:  [16]byte{2},
		})
		followerResCh <- res{resp: r, err: fErr}
	}()

	time.Sleep(15 * time.Millisecond)
	close(triggerPanic)

	require.Equal(t, "simulated leader probe panic", <-leaderPanicked)

	select {
	case out := <-followerResCh:
		require.NoError(t, out.err)
		require.Len(t, out.resp.Items, 1)
		require.Equal(t, "item-after-panic", string(out.resp.Items[0].ItemID))
	case <-time.After(2 * time.Second):
		t.Fatal("follower deadlocked after leader panicked inside probe")
	}
	waitForNoActiveFlight(t, hub)
}

func TestClaimWorkExternalProbeSingleflight_MixedLookaheadSoundness(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 10, 30, 0, 0, time.UTC)
	clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
	nowMS := clk.NowMS()

	// Enqueue an item due at nowMS + 500ms and overflow it out of ReadyHub.
	ptr := testReadyHubPtr(1, 1)
	_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
		Pointer: ptr,
		ItemID:  []byte("lookahead-500ms"),
		AtMS:    nowMS + 500,
	})
	require.NoError(t, err)
	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)

	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderBlockOnce sync.Once

	leaderDeps := baseDeps
	leaderDeps.WithTable = func(fn func(*Table) error) error {
		leaderBlockOnce.Do(func() {
			close(leaderEntered)
			<-releaseLeader
		})
		return fn(tbl)
	}

	probesBefore := hub.extProbeExecs.Load()

	// Leader has LookaheadMS=0 (cutoff = nowMS).
	leaderErrCh := make(chan error, 1)
	go func() {
		resp, lErr := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems:    1,
			LookaheadMS: 0,
			MaxWait:     0,
			OwnerID:     [16]byte{1},
		})
		if lErr == nil && len(resp.Items) != 0 {
			lErr = errors.New("leader with 0 lookahead should not claim +500ms item")
		}
		leaderErrCh <- lErr
	}()

	<-leaderEntered
	waitForActiveFlight(t, hub)

	// FollowerNarrow has LookaheadMS=200 (cutoff = nowMS+200 < nowMS+500).
	// It should share leader's empty probe without running a new probe.
	narrowErrCh := make(chan error, 1)
	go func() {
		resp, fErr := RunClaimWork(ctx, baseDeps, queue.ClaimWorkReq{
			MaxItems:    1,
			LookaheadMS: 200,
			MaxWait:     0,
			OwnerID:     [16]byte{2},
		})
		if fErr == nil && len(resp.Items) != 0 {
			fErr = errors.New("narrow follower should not claim +500ms item")
		}
		narrowErrCh <- fErr
	}()

	// FollowerWide has LookaheadMS=600 (cutoff = nowMS+600 >= nowMS+500).
	// After leader returns FoundDue=0 with NextItemWakeAtMS=nowMS+500,
	// FollowerWide MUST loop, run its own probe, and claim the item!
	type wideRes struct {
		resp queue.ClaimWorkResp
		err  error
	}
	wideResCh := make(chan wideRes, 1)
	go func() {
		r, fErr := RunClaimWork(ctx, baseDeps, queue.ClaimWorkReq{
			MaxItems:    1,
			LookaheadMS: 600,
			MaxWait:     0,
			OwnerID:     [16]byte{3},
		})
		wideResCh <- wideRes{resp: r, err: fErr}
	}()

	time.Sleep(15 * time.Millisecond)
	close(releaseLeader)

	require.NoError(t, <-leaderErrCh)
	require.NoError(t, <-narrowErrCh)
	wideOut := <-wideResCh
	require.NoError(t, wideOut.err)
	require.Len(t, wideOut.resp.Items, 1)
	require.Equal(t, "lookahead-500ms", string(wideOut.resp.Items[0].ItemID))

	// Leader ran 1 probe (cutoff=nowMS), FollowerNarrow shared it, FollowerWide ran 1 probe (cutoff=nowMS+600).
	require.Equal(t, uint64(2), hub.extProbeExecs.Load()-probesBefore)

	// Also verify flightCoversCaller returns false when FoundDue==0, Seeded==0,
	// !HasNextItemWake, and myCutoffMS > flight.cutoffMS (wider lookahead).
	emptyNoWake := &externalProbeFlight{
		nowMS:    nowMS,
		cutoffMS: nowMS,
		res:      OverflowProbeResult{FoundDue: 0, Seeded: 0, HasNextItemWake: false},
	}
	require.True(t, flightCoversCaller(emptyNoWake, nowMS, nowMS))
	require.False(t, flightCoversCaller(emptyNoWake, nowMS, nowMS+1))
}

func TestClaimWorkExternalProbeSingleflight_ClockAdvancePastConfirmWake(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 10, 35, 0, 0, time.UTC)
	clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
	nowMS := clk.NowMS()

	// Enqueue 2 items on ptr so after provisional claim of item-1 (with 500ms
	// provisional TTL), ptr remains ready in DRAM with AwaitingConfirm until nowMS+500.
	ptr := testReadyHubPtr(1, 1)
	for _, id := range []string{"prov-1", "prov-2"} {
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(id),
			AtMS:    nowMS,
		})
		require.NoError(t, err)
	}

	provResp, err := RunClaimWork(ctx, baseDeps, queue.ClaimWorkReq{
		MaxItems:    1,
		Provisional: true,
		LeaseTTLMS:  500,
		OwnerID:     [16]byte{9},
		ClientID:    "prov-owner",
	})
	require.NoError(t, err)
	require.Len(t, provResp.Items, 1)

	// Force overflowed empty hub so ptr must be rediscovered via ProbeOverflowIntoHub.
	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)

	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	var leaderBlockOnce sync.Once

	leaderDeps := baseDeps
	leaderDeps.WithTable = func(fn func(*Table) error) error {
		leaderBlockOnce.Do(func() {
			close(leaderEntered)
			<-releaseLeader
		})
		return fn(tbl)
	}

	// Leader starts probe at nowMS (before provisional expiry at nowMS+500).
	leaderErrCh := make(chan error, 1)
	go func() {
		resp, lErr := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
		if lErr == nil && len(resp.Items) != 0 {
			lErr = errors.New("leader probing before provisional expiry should not claim")
		}
		leaderErrCh <- lErr
	}()

	<-leaderEntered
	waitForActiveFlight(t, hub)

	type res struct {
		resp queue.ClaimWorkResp
		err  error
	}
	followerResCh := make(chan res, 1)
	go func() {
		r, fErr := RunClaimWork(ctx, baseDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{2},
		})
		followerResCh <- res{resp: r, err: fErr}
	}()

	time.Sleep(15 * time.Millisecond)

	// Advance SimClock past the 500ms provisional deadline while leader's probe
	// (captured at nowMS) is still in flight.
	clk.Advance(600 * time.Millisecond)
	close(releaseLeader)

	require.NoError(t, <-leaderErrCh)

	// Follower wakes from leader's flight with HasNextConfirmWake=true and
	// NextConfirmWakeAtMS=nowMS+500 <= afterNowMS (nowMS+600), so follower MUST
	// loop, run a fresh probe at nowMS+600, and claim the expired provisional item!
	out := <-followerResCh
	require.NoError(t, out.err)
	require.Len(t, out.resp.Items, 1)
	require.Equal(t, "prov-1", string(out.resp.Items[0].ItemID))
}

func TestClaimWorkExternalProbeSingleflight_LostWakeupReadyGenSafety(t *testing.T) {
	ctx := context.Background()
	baseTime := time.Date(2026, 12, 16, 10, 40, 0, 0, time.UTC)
	clk, hub, tbl, baseDeps := newBoundedSingleflightTestEnv(t, baseTime, 4)
	nowMS := clk.NowMS()

	// Overflow hub with 10 future hot pointers so ProbeOverflowIntoHub finds 0 due items.
	for i := 1; i <= 10; i++ {
		ptr := testReadyHubPtr(uint8(i), 1)
		_, err := tbl.Enqueue(ctx, queue.EnqueueReq{
			Pointer: ptr,
			ItemID:  []byte(fmt.Sprintf("future-gen-%d", i)),
			AtMS:    nowMS + L0ImmediateHorizonMS,
		})
		require.NoError(t, err)
	}
	hub.SyncReadyBounded(nil, true, dramProbeCursor{}, false, coldProbeCursor{}, 0, 0)

	// Record pre-probe readyGen and externalGen.
	preProbeReadyGen := tbl.ReadyGen()
	leaderEntered := make(chan struct{})
	releaseLeader := make(chan struct{})
	var blockOnce sync.Once

	leaderDeps := baseDeps
	leaderDeps.WithTable = func(fn func(*Table) error) error {
		// Let fn sample readyGenPtr & tableReadyGen and run ProbeOverflowIntoHub,
		// then pause before finishExternalProbe so we can simulate a concurrent
		// Table readyGen bump without an externalGen bump while follower waits.
		err := fn(tbl)
		blockOnce.Do(func() {
			close(leaderEntered)
			<-releaseLeader
		})
		return err
	}

	leaderDone := make(chan error, 1)
	go func() {
		_, err := RunClaimWork(ctx, leaderDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  0,
			OwnerID:  [16]byte{1},
		})
		leaderDone <- err
	}()

	<-leaderEntered
	waitForActiveFlight(t, hub)

	// Follower directly calls runSingleflightExternalProbe to inspect the exact
	// shared readyGenPtr / tableReadyGen AND verifies end-to-end non-parking
	// behavior in WaitForReadyWithAbortAtGenCheck.
	type probeOut struct {
		out externalProbeOutcome
		err error
	}
	probeOutCh := make(chan probeOut, 1)
	go func() {
		out, _, err := runSingleflightExternalProbe(ctx, baseDeps, clk.NowMS, nowMS, 0, true, nil)
		probeOutCh <- probeOut{out: out, err: err}
	}()

	// Also start a full RunClaimWork follower with a 5s MaxWait. On its 2nd
	// WithTable call (after readyGenChanged bounces it out of WaitForReadyWithAbortAtGenCheck
	// without parking!), enqueue a due item so it claims and returns immediately
	// without advancing SimClock.
	var followerWithTableCalls atomic.Int64
	followerDeps := baseDeps
	followerDeps.WithTable = func(fn func(*Table) error) error {
		callN := followerWithTableCalls.Add(1)
		if callN == 2 {
			// Second iteration after WaitForReadyWithAbortAtGenCheck bounced
			// immediately on readyGenChanged(): now make an item claimable.
			latePtr := testReadyHubPtr(99, 1)
			_, enqErr := tbl.Enqueue(ctx, queue.EnqueueReq{
				Pointer: latePtr,
				ItemID:  []byte("bounced-by-readygen"),
				AtMS:    nowMS,
			})
			if enqErr != nil {
				return enqErr
			}
		}
		return fn(tbl)
	}
	type claimOut struct {
		resp queue.ClaimWorkResp
		err  error
	}
	followerClaimCh := make(chan claimOut, 1)
	go func() {
		r, err := RunClaimWork(ctx, followerDeps, queue.ClaimWorkReq{
			MaxItems: 1,
			MaxWait:  5 * time.Second,
			OwnerID:  [16]byte{2},
		})
		followerClaimCh <- claimOut{resp: r, err: err}
	}()

	time.Sleep(15 * time.Millisecond)

	// Simulate a concurrent Table readiness transition (bumping tbl.readyGen
	// without bumping hub.externalGen or inserting into hub) after the leader
	// sampled preProbeReadyGen.
	tbl.readyGen.Add(1)
	close(releaseLeader)

	require.NoError(t, <-leaderDone)

	po := <-probeOutCh
	require.NoError(t, po.err)
	require.Equal(t, &tbl.readyGen, po.out.readyGenPtr, "follower must inherit leader's readyGenPtr")
	require.Equal(t, preProbeReadyGen, po.out.tableReadyGen, "follower must inherit pre-probe tableReadyGen")
	require.NotEqual(t, po.out.tableReadyGen, po.out.readyGenPtr.Load(), "readyGen must reflect concurrent bump")

	// WaitForReadyWithAbortAtGenCheck must return immediately because
	// readyGenChanged() detects tbl.readyGen != preProbeReadyGen (no 5s park!).
	select {
	case out := <-followerClaimCh:
		require.NoError(t, out.err)
		require.Len(t, out.resp.Items, 1)
		require.Equal(t, "bounced-by-readygen", string(out.resp.Items[0].ItemID))
	case <-time.After(2 * time.Second):
		t.Fatal("follower missed concurrent Table readyGen bump and parked instead of bouncing immediately")
	}
}

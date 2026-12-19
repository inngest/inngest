package engine

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/inngest/inngest/pkg/experimental/statestore/queue"
	"github.com/inngest/inngest/pkg/experimental/statestore/sys"
)

// externalProbeFlight coordinates concurrent non-rotating ProbeOverflowIntoHub
// calls on a ReadyHub so that when NotifyExternalReady, scope pause/unpause, or
// pre-park probing wakes many ClaimWork waiters at once, only one leader scans
// overflowed DRAM / ColdIndex ready pointers while followers wait on done and
// share the result before calling SelectNext.
type externalProbeFlight struct {
	done chan struct{}

	// Probe parameters captured before the leader executes WithTable.
	nowMS    int64
	cutoffMS int64
	extGen   uint64
	evictGen uint64
	lossGen  uint64
	pauseGen uint64
	syncGen  uint64

	// Result fields populated by the leader strictly before closing done.
	res               OverflowProbeResult
	probeErr          error
	terminalErr       error
	retryForFollowers bool
	readyGenPtr       *atomic.Uint64
	tableReadyGen     uint64
}

type externalProbeOutcome struct {
	res           OverflowProbeResult
	probeErr      error
	extGen        uint64
	evictGen      uint64
	nowMS         int64
	readyGenPtr   *atomic.Uint64
	tableReadyGen uint64
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// flightCoversCaller reports whether a completed non-rotating probe flight
// validly covers a caller's (myNowMS, myCutoffMS) window without risking missed
// due items (wider lookahead) or missed provisional lease expirations (clock
// advancement).
func flightCoversCaller(f *externalProbeFlight, myNowMS, myCutoffMS int64) bool {
	if f.res.FoundDue == 0 && f.res.Seeded == 0 && f.missesItemsBefore(myCutoffMS) {
		return false
	}
	if myNowMS > f.nowMS && f.res.HasNextConfirmWake && f.res.NextConfirmWakeAtMS <= myNowMS {
		return false
	}
	return true
}

// missesItemsBefore reports whether an item that is due at cutoffMS can be
// absent from the result because the probe used an earlier cutoff.
func (f *externalProbeFlight) missesItemsBefore(cutoffMS int64) bool {
	return cutoffMS > f.cutoffMS && (!f.res.HasNextItemWake || f.res.NextItemWakeAtMS <= cutoffMS)
}

// foundOnlyHubEntriesLocked reports whether each due pointer that the probe
// found was in the hub and is still there.  the same probe then adds nothing.
// a pass that stopped early must run again because it continues at its cursor.
// caller locks h.mu.
func (h *ReadyHub) foundOnlyHubEntriesLocked(f *externalProbeFlight) bool {
	return f.res.Complete && f.lossGen == h.entryLossGen
}

// beginOrJoinExternalProbe atomically checks for an in-flight non-rotating
// external probe on ReadyHub, optionally short-circuiting when onlyIfPending is
// true and a prior leader already cleared HasPendingExternalProbeAt, or reusing
// lastEmptyExtProbe when table/hub generations, clock, and lookahead prove no
// new overflow work can have appeared.
//
// Return values:
//   - skipped=true: onlyIfPending was true and no external probe is pending or
//     in-flight anymore.
//   - cached=true: flight is an already-completed clean probe that added nothing
//     and still validly covers the caller; caller must not wait on flight.done.
//   - isLeader=true: caller owns flight and MUST invoke finishExternalProbe
//     (via defer) even on error or panic.
//   - isLeader=false (with !skipped && !cached): caller is a follower and must
//     wait on flight.done while remaining responsive to ctx/fence/abort.
//
// Lock ranking: acquires only h.mu (leaf lock) and releases it before returning.
func (h *ReadyHub) beginOrJoinExternalProbe(
	nowMS, lookaheadMS, cutoffMS int64,
	onlyIfPending bool,
	curReadyGenPtr *atomic.Uint64,
) (flight *externalProbeFlight, isLeader bool, cached bool, skipped bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.extProbeFlight != nil {
		return h.extProbeFlight, false, false, false
	}

	if onlyIfPending && !h.HasUrgentExternalProbe() {
		return nil, false, false, true
	}

	curExtGen := h.externalGen.Load()
	if !onlyIfPending {
		if c := h.lastEmptyExtProbe; c != nil &&
			curReadyGenPtr != nil &&
			!h.closed.Load() &&
			!h.resyncing.Load() &&
			c.extGen == curExtGen &&
			c.evictGen == h.overflowEvictGen &&
			c.pauseGen == h.scopePauseGen &&
			c.syncGen == h.syncGen &&
			c.readyGenPtr == curReadyGenPtr &&
			c.readyGenPtr.Load() == c.tableReadyGen &&
			(c.res.FoundDue == 0 || (h.foundOnlyHubEntriesLocked(c) && !c.missesItemsBefore(cutoffMS))) &&
			flightCoversCaller(c, nowMS, cutoffMS) {
			return c, false, true, false
		}
	}

	f := &externalProbeFlight{
		done:     make(chan struct{}),
		nowMS:    nowMS,
		cutoffMS: cutoffMS,
		extGen:   curExtGen,
		evictGen: h.overflowEvictGen,
		lossGen:  h.entryLossGen,
		pauseGen: h.scopePauseGen,
		syncGen:  h.syncGen,
	}
	h.extProbeFlight = f
	return f, true, false, false
}

// finishExternalProbe publishes the leader's probe result, updates ReadyHub's
// external probe completion state on clean success, clears the active flight
// pointer, and closes flight.done to wake all waiting followers.
//
// Lock ranking: acquires only h.mu (leaf lock) and releases it before closing
// flight.done.
func (h *ReadyHub) finishExternalProbe(
	flight *externalProbeFlight,
	res OverflowProbeResult,
	probeErr error,
	terminalErr error,
	retryForFollowers bool,
	readyGenPtr *atomic.Uint64,
	tableReadyGen uint64,
) {
	flight.res = res
	flight.probeErr = probeErr
	flight.terminalErr = terminalErr
	flight.retryForFollowers = retryForFollowers
	flight.readyGenPtr = readyGenPtr
	flight.tableReadyGen = tableReadyGen

	h.mu.Lock()
	if terminalErr == nil && !retryForFollowers && probeErr == nil && !res.NeedsRetry &&
		!h.closed.Load() && !h.resyncing.Load() && h.syncGen == flight.syncGen {
		if flight.extGen > h.probedExternalGen.Load() {
			h.probedExternalGen.Store(flight.extGen)
		}
		if h.externalGen.Load() == flight.extGen {
			if h.overflowEvictGen == flight.evictGen && h.scopePauseGen == flight.pauseGen {
				if res.HasNextItemWake && res.NextItemWakeAtMS > 0 {
					h.nextExternalProbeAtMS.Store(res.NextItemWakeAtMS)
				} else {
					h.nextExternalProbeAtMS.Store(0)
				}
				if res.HasNextConfirmWake && res.NextConfirmWakeAtMS > 0 {
					h.nextExternalConfirmAtMS.Store(res.NextConfirmWakeAtMS)
				} else {
					h.nextExternalConfirmAtMS.Store(0)
				}
			} else {
				// An intervening markOverflowedLocked or scope pause occurred
				// without bumping externalGen; only fold strictly earlier wake
				// hints so we never clobber a concurrent cap-reject wake hint.
				if res.HasNextItemWake && res.NextItemWakeAtMS > 0 {
					if cur := h.nextExternalProbeAtMS.Load(); cur == 0 || res.NextItemWakeAtMS < cur {
						h.nextExternalProbeAtMS.Store(res.NextItemWakeAtMS)
					}
				}
				if res.HasNextConfirmWake && res.NextConfirmWakeAtMS > 0 {
					if cur := h.nextExternalConfirmAtMS.Load(); cur == 0 || res.NextConfirmWakeAtMS < cur {
						h.nextExternalConfirmAtMS.Store(res.NextConfirmWakeAtMS)
					}
				}
			}
		}
		if res.Seeded == 0 && (res.FoundDue == 0 || h.foundOnlyHubEntriesLocked(flight)) &&
			h.externalGen.Load() == flight.extGen &&
			h.overflowEvictGen == flight.evictGen &&
			h.scopePauseGen == flight.pauseGen &&
			readyGenPtr != nil &&
			readyGenPtr.Load() == tableReadyGen {
			h.lastEmptyExtProbe = flight
		} else {
			h.lastEmptyExtProbe = nil
		}
	} else {
		h.lastEmptyExtProbe = nil
	}
	if h.extProbeFlight == flight {
		h.extProbeFlight = nil
	}
	h.mu.Unlock()

	close(flight.done)
}

// runSingleflightExternalProbe executes or joins a single-flighted non-rotating
// ProbeOverflowIntoHub pass on deps.Hub.
//
// Invariants:
//   - ReadyHub.mu is never held across deps.WithTable or ProbeOverflowIntoHub.
//   - Leader panics or context cancellations always release the active flight
//     via defer without poisoning live followers.
//   - Followers waiting on flight.done select on ctx.Done(), deps.FenceCh, and
//     deps.WallAbortCh (returning ErrWaitAborted on WallAbortCh).
//   - Mixed LookaheadMS and clock advancement across wake boundaries cause
//     affected followers to loop and run a fresh probe so due work is never
//     missed.
func runSingleflightExternalProbe(
	ctx context.Context,
	deps ClaimWorkDeps,
	nowMSFn func() int64,
	nowMS int64,
	lookaheadMS int64,
	onlyIfPending bool,
	curReadyGenPtr *atomic.Uint64,
) (externalProbeOutcome, bool, error) {
	deps.NowMS = nowMSFn
	return runSingleflightExternalProbeWithClock(ctx, &deps, deps.Clock, nowMS, lookaheadMS, onlyIfPending, curReadyGenPtr)
}

func runExternalProbeLeader(
	deps *ClaimWorkDeps,
	flight *externalProbeFlight,
	myNowMS int64,
	lookaheadMS int64,
) (externalProbeOutcome, error) {
	var (
		res           OverflowProbeResult
		probeErr      error
		withTableErr  error
		readyGenPtr   *atomic.Uint64
		tableReadyGen uint64
		completed     bool
	)
	defer func() {
		if !completed {
			// Panic safety: always clear the active flight and close
			// flight.done so waiting followers never deadlock.
			deps.Hub.finishExternalProbe(flight, OverflowProbeResult{}, nil, nil, true, nil, 0)
			return
		}
		if withTableErr != nil && isContextErr(withTableErr) {
			// Leader cancellation isolation: do not propagate the
			// leader's context error to live followers.
			deps.Hub.finishExternalProbe(flight, OverflowProbeResult{}, nil, nil, true, nil, 0)
			return
		}
		deps.Hub.finishExternalProbe(flight, res, probeErr, withTableErr, false, readyGenPtr, tableReadyGen)
	}()

	readyGenPtr, tableReadyGen, res, probeErr, withTableErr = claimProbeOverflow(deps, myNowMS, lookaheadMS)
	completed = true
	if withTableErr != nil {
		return externalProbeOutcome{}, withTableErr
	}
	return externalProbeOutcome{
		res:           res,
		probeErr:      probeErr,
		extGen:        flight.extGen,
		evictGen:      flight.evictGen,
		nowMS:         myNowMS,
		readyGenPtr:   readyGenPtr,
		tableReadyGen: tableReadyGen,
	}, nil
}

func runSingleflightExternalProbeWithClock(
	ctx context.Context,
	deps *ClaimWorkDeps,
	clk sys.Clock,
	nowMS int64,
	lookaheadMS int64,
	onlyIfPending bool,
	curReadyGenPtr *atomic.Uint64,
) (externalProbeOutcome, bool, error) {
	// Capture the caller's initial externalGen once so a follower that joins an
	// older flight (started before myExtGen) loops at most once for myExtGen.
	myExtGen := deps.Hub.ExternalGen()
	allowSkip := onlyIfPending

	for {
		if err := ctx.Err(); err != nil {
			return externalProbeOutcome{}, false, err
		}
		if deps.CheckPrimaryWrite != nil {
			if err := deps.CheckPrimaryWrite(); err != nil {
				return externalProbeOutcome{}, false, err
			}
		}
		if isClosedCh(deps.FenceCh) {
			return externalProbeOutcome{}, false, queue.ErrFenced
		}
		if isClosedCh(deps.WallAbortCh) {
			return externalProbeOutcome{}, false, ErrWaitAborted
		}
		if deps.Hub.closed.Load() {
			return externalProbeOutcome{}, false, queue.ErrClosed
		}

		myNowMS := nowMS
		if cur := claimNowMS(deps.NowMS, clk); cur > myNowMS {
			myNowMS = cur
		}
		myCutoffMS := myNowMS + lookaheadMS

		flight, isLeader, cached, skipped := deps.Hub.beginOrJoinExternalProbe(
			myNowMS, lookaheadMS, myCutoffMS, allowSkip, curReadyGenPtr,
		)
		if skipped {
			return externalProbeOutcome{}, true, nil
		}
		if cached {
			return externalProbeOutcome{
				res:           flight.res,
				probeErr:      flight.probeErr,
				extGen:        flight.extGen,
				evictGen:      flight.evictGen,
				nowMS:         myNowMS,
				readyGenPtr:   flight.readyGenPtr,
				tableReadyGen: flight.tableReadyGen,
			}, false, nil
		}

		if isLeader {
			out, err := runExternalProbeLeader(deps, flight, myNowMS, lookaheadMS)
			if err != nil {
				return externalProbeOutcome{}, false, err
			}
			return out, false, nil
		}

		select {
		case <-flight.done:
			if err := ctx.Err(); err != nil {
				return externalProbeOutcome{}, false, err
			}
			if deps.CheckPrimaryWrite != nil {
				if err := deps.CheckPrimaryWrite(); err != nil {
					return externalProbeOutcome{}, false, err
				}
			}
			if isClosedCh(deps.FenceCh) {
				return externalProbeOutcome{}, false, queue.ErrFenced
			}
			if isClosedCh(deps.WallAbortCh) {
				return externalProbeOutcome{}, false, ErrWaitAborted
			}
			if deps.Hub.closed.Load() {
				return externalProbeOutcome{}, false, queue.ErrClosed
			}
		case <-ctx.Done():
			return externalProbeOutcome{}, false, ctx.Err()
		case <-deps.FenceCh:
			return externalProbeOutcome{}, false, queue.ErrFenced
		case <-deps.WallAbortCh:
			return externalProbeOutcome{}, false, ErrWaitAborted
		}

		if flight.retryForFollowers {
			// Leader was canceled or panicked; retry so a live follower can
			// become the next leader.
			continue
		}
		if flight.terminalErr != nil {
			return externalProbeOutcome{}, false, flight.terminalErr
		}

		afterNowMS := myNowMS
		if cur := claimNowMS(deps.NowMS, clk); cur > afterNowMS {
			afterNowMS = cur
		}
		afterCutoffMS := afterNowMS + lookaheadMS

		// Loop for a fresh probe if the leader's window does not cover this
		// follower's lookahead/clock or if the flight began before myExtGen
		// and returned empty.
		if !flightCoversCaller(flight, afterNowMS, afterCutoffMS) ||
			(myExtGen > flight.extGen && flight.res.FoundDue == 0 && flight.res.Seeded == 0 && flight.probeErr == nil && !flight.res.NeedsRetry) {
			allowSkip = false
			continue
		}

		return externalProbeOutcome{
			res:           flight.res,
			probeErr:      flight.probeErr,
			extGen:        flight.extGen,
			evictGen:      flight.evictGen,
			nowMS:         afterNowMS,
			readyGenPtr:   flight.readyGenPtr,
			tableReadyGen: flight.tableReadyGen,
		}, false, nil
	}
}
